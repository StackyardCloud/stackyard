package server

import (
	"fmt"
	"hash/fnv"
	"net/http"
	"sort"
	"strings"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// AWS Marketplace Entitlement Service: rpc-v2-cbor and awsJson (cbor_rpc.go),
// service AWSMPEntitlementService, signed aws-marketplace like the Marketplace
// router (marketplace.go). It claims only /service/AWSMPEntitlementService/...
// paths and AWSMPEntitlementService.* targets, so every other aws-marketplace
// request (including the legacy /marketplace/get-entitlements route) stays
// with the Marketplace router.
//
// Entitlements are derived, not stored:
//   - the Marketplace store's entitlement records, granted to the acceptor of
//     every ACTIVE agreement there (an agreement that isn't ACTIVE grants
//     nothing), and
//   - the CONTRACT offers of the Marketplace Discovery catalog: the grant of
//     their fixed upfront pricing term, held by a small fixed set of
//     subscribers until the end of the 12-month agreement.

const (
	mpentDefaultPage = 25
	// ponytail: a filter can list every customer of a product; 100 values per
	// filter name is far above that and bounds the per-request match work.
	mpentMaxFilterValues = 100
)

var mpentAPI = &cborAPI{
	service: "AWSMPEntitlementService", namespace: "com.amazonaws.marketplaceentitlementservice", signing: "aws-marketplace",
	host: "entitlement.marketplace.", messageKey: "message", invalid: mpentInvalid, model: awsmodels.MarketplaceEntitlementServiceModel,
}

func init() {
	mpentAPI.handlers = map[string]cborHandler{"GetEntitlements": (*Server).mpentGetEntitlements}
}

func (s *Server) handleMarketplaceEntitlementServiceRouter(w http.ResponseWriter, r *http.Request) bool {
	return s.cborServe(w, r, mpentAPI)
}

func mpentInvalid(msg string) *cborErr {
	return cborErrorf(http.StatusBadRequest, "InvalidParameterException", "%s", msg)
}

// mpentSubscribers hold the Discovery catalog's CONTRACT offers.
var mpentSubscribers = []struct {
	customer, account string
	quantity          int
}{
	{"cust-mkt-000101", "111122223333", 100},
	{"cust-mkt-000102", "444455556666", 25},
}

// mpentProductCode is the product code of a Discovery catalog product (codes
// are alphanumeric; catalog product IDs carry dashes).
func mpentProductCode(productID string) string {
	return strings.ReplaceAll(productID, "-", "")
}

type mpentEntitlement struct {
	product, dimension, customer, account, license string
	value                                          map[string]any
	expires                                        any
}

func (e mpentEntitlement) payload() map[string]any {
	out := map[string]any{"ProductCode": e.product, "Dimension": e.dimension, "CustomerIdentifier": e.customer,
		"CustomerAWSAccountId": e.account, "Value": e.value}
	if e.license != "" {
		out["LicenseArn"] = e.license
	}
	if e.expires != nil {
		out["ExpirationDate"] = e.expires
	}
	return out
}

func (e mpentEntitlement) field(filter string) string {
	switch filter {
	case "CUSTOMER_IDENTIFIER":
		return e.customer
	case "DIMENSION":
		return e.dimension
	case "CUSTOMER_AWS_ACCOUNT_ID":
		return e.account
	case "LICENSE_ARN":
		return e.license
	}
	return ""
}

func mpentLicense(product, account string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(product + "|" + account))
	return fmt.Sprintf("arn:aws:license-manager::%s:license:l-%016x", account, h.Sum64())
}

// mpentValue turns a Marketplace store value into an EntitlementValue.
func mpentValue(rec map[string]any) map[string]any {
	switch v := rec["IntegerValue"].(type) {
	case int:
		return map[string]any{"IntegerValue": float64(v)}
	case float64:
		return map[string]any{"IntegerValue": v}
	}
	for _, k := range []string{"DoubleValue", "BooleanValue", "StringValue"} {
		if v, ok := rec[k]; ok {
			return map[string]any{k: v}
		}
	}
	return map[string]any{"BooleanValue": true}
}

// mpentFromMarketplace reads the Marketplace store (under its own lock) and
// returns the entitlements its ACTIVE agreements grant.
func (s *Server) mpentFromMarketplace(product string) []mpentEntitlement {
	st := s.marketplace
	st.mu.Lock()
	defer st.mu.Unlock()
	var acceptors []string
	seen := map[string]bool{}
	for _, agreement := range marketplaceSortedMaps(st.agreements) {
		if status, _ := agreement["Status"].(string); status != "ACTIVE" {
			continue
		}
		acceptor, _ := agreement["Acceptor"].(map[string]any)
		account, _ := acceptor["AccountId"].(string)
		if account != "" && !seen[account] {
			seen[account] = true
			acceptors = append(acceptors, account)
		}
	}
	var out []mpentEntitlement
	for _, rec := range st.entitlements {
		code, _ := rec["ProductCode"].(string)
		dimension, _ := rec["Dimension"].(string)
		if code != product || dimension == "" {
			continue
		}
		for i, account := range acceptors {
			out = append(out, mpentEntitlement{product: code, dimension: dimension, customer: fmt.Sprintf("cust-%06d", i+1),
				account: account, value: mpentValue(rec)})
		}
	}
	return out
}

// mpentFromCatalog returns the entitlements the Discovery catalog's CONTRACT
// offers grant for product.
func mpentFromCatalog(product string) []mpentEntitlement {
	var out []mpentEntitlement
	for i := range mpdiscCatalog {
		l := &mpdiscCatalog[i]
		if mpentProductCode(l.productID) != product {
			continue
		}
		for _, o := range l.offers {
			if o.model != "CONTRACT" || o.private {
				continue
			}
			for _, sub := range mpentSubscribers {
				out = append(out, mpentEntitlement{product: product, dimension: strings.ToLower(l.units[0]), customer: sub.customer,
					account: sub.account, license: mpentLicense(product, sub.account),
					value: map[string]any{"IntegerValue": float64(sub.quantity)}, expires: cborEpoch(mpdiscEpoch.AddDate(1, 0, 0))})
			}
		}
	}
	return out
}

func (s *Server) mpentGetEntitlements(req cborRequest) (map[string]any, *cborErr) {
	product := cborStr(req.in, "ProductCode")
	filters := map[string][]string{}
	for name := range cborObj(req.in, "Filter") {
		values := cborStrings(cborObj(req.in, "Filter"), name)
		if len(values) > mpentMaxFilterValues {
			return nil, mpentInvalid(fmt.Sprintf("a filter can list at most %d values", mpentMaxFilterValues))
		}
		filters[name] = values
	}
	all := append(s.mpentFromMarketplace(product), mpentFromCatalog(product)...)
	matched := make([]mpentEntitlement, 0, len(all))
	for _, e := range all {
		ok := true
		for name, values := range filters {
			if !pcbenContains(values, e.field(name)) {
				ok = false
				break
			}
		}
		if ok {
			matched = append(matched, e)
		}
	}
	sort.SliceStable(matched, func(i, j int) bool {
		if matched[i].customer != matched[j].customer {
			return matched[i].customer < matched[j].customer
		}
		return matched[i].dimension < matched[j].dimension
	})
	start, end, next, err := cborPage(cborStr(req.in, "NextToken"), len(matched), cborNum(req.in, "MaxResults", mpentDefaultPage), mpentInvalid)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, end-start)
	for _, e := range matched[start:end] {
		items = append(items, e.payload())
	}
	return map[string]any{"Entitlements": items, "NextToken": next}, nil
}
