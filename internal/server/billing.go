package server

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// AWS Billing: awsJson1_0, X-Amz-Target AWSBilling.*, signed billing, served
// through c9Serve (cloud9.go). Billing views with source views, data filters,
// health and segments live in billing_views.go; credits and billing
// preferences in billing_credits.go; private pricing contracts and their
// investments in billing_contracts.go; support charges, derived from the
// organization's accounts, in billing_support.go. The generic cost-management
// router (awscostmanagement.go) also lists the billing signing name, so this
// router runs ahead of it and claims only requests signed for billing.

const (
	billTargetPrefix = "AWSBilling."
	billAccount      = "123456789012"
	billMaxViews     = 100  // custom billing views
	billMaxCredits   = 1000 // credits across every account
	billMaxTokens    = 1000 // client tokens remembered for idempotent calls
	billMaxTags      = 200
	billMaxHistory   = 1000 // billing preference history entries kept
	billMaxPrefKeys  = 1000 // keys per billing preference feature
	billMaxAttest    = 500  // investment attestations
	billMaxRedeemed  = 1000 // promo codes remembered
)

var billAPI = &c9JSONAPI{
	prefix: billTargetPrefix, signing: "billing", host: "billing.", contentType: "application/x-amz-json-1.0",
	invalidCode: "ValidationException", model: awsmodels.BillingModel,
}

func init() {
	billAPI.handlers = map[string]c9Handler{
		"AssociateContract":                         (*Server).billAssociateContract,
		"AssociateSourceViews":                      (*Server).billAssociateSourceViews,
		"CancelContractualInvestmentAttestation":    (*Server).billCancelAttestation,
		"CreateBillingView":                         (*Server).billCreateView,
		"CreateContractualInvestmentAttestation":    (*Server).billCreateAttestation,
		"DeleteBillingView":                         (*Server).billDeleteView,
		"DisassociateContract":                      (*Server).billDisassociateContract,
		"DisassociateSourceViews":                   (*Server).billDisassociateSourceViews,
		"GetBillingPreferences":                     (*Server).billGetPreferences,
		"GetBillingView":                            (*Server).billGetView,
		"GetContractInformation":                    (*Server).billGetContract,
		"GetCreditAllocationHistory":                (*Server).billCreditAllocationHistory,
		"GetCredits":                                (*Server).billGetCredits,
		"GetEnterpriseSupportChargeSummary":         (*Server).billEnterpriseSummary,
		"GetEnterpriseSupportContractDetails":       (*Server).billEnterpriseContract,
		"GetResourcePolicy":                         (*Server).billGetResourcePolicy,
		"ListBillingViewSegments":                   (*Server).billListSegments,
		"ListBillingViews":                          (*Server).billListViews,
		"ListBusinessSupportAccountCharges":         (*Server).billBusinessCharges,
		"ListBusinessSupportSubscriptionHistory":    (*Server).billBusinessHistory,
		"ListContracts":                             (*Server).billListContracts,
		"ListContractualInvestmentAttestations":     (*Server).billListAttestations,
		"ListContractualInvestmentSummaries":        (*Server).billListInvestmentSummaries,
		"ListContractualInvestments":                (*Server).billListInvestments,
		"ListEnterpriseSupportLinkedAccountCharges": (*Server).billEnterpriseLinkedCharges,
		"ListSourceViewsForBillingView":             (*Server).billListSourceViews,
		"ListTagsForResource":                       (*Server).billListTags,
		"RedeemCredits":                             (*Server).billRedeemCredits,
		"SplitCredit":                               (*Server).billSplitCredit,
		"TagResource":                               (*Server).billTagResource,
		"TransferCredit":                            (*Server).billTransferCredit,
		"UntagResource":                             (*Server).billUntagResource,
		"UpdateBillingPreferences":                  (*Server).billUpdatePreferences,
		"UpdateBillingView":                         (*Server).billUpdateView,
	}
}

func (s *Server) handleBillingJSONRouter(w http.ResponseWriter, r *http.Request) bool {
	return s.c9Serve(w, r, billAPI, billOperationByName)
}

func billInvalid(format string, args ...any) *c9Err {
	e := c9Errorf(http.StatusBadRequest, "ValidationException", format, args...)
	e.reason = "other"
	return e
}

func billNotFound(format string, args ...any) *c9Err {
	return c9Errorf(http.StatusNotFound, "ResourceNotFoundException", format, args...)
}

func billConflict(format string, args ...any) *c9Err {
	return c9Errorf(http.StatusConflict, "ConflictException", format, args...)
}

func billQuota(format string, args ...any) *c9Err {
	return c9Errorf(http.StatusBadRequest, "ServiceQuotaExceededException", format, args...)
}

func billHealth(format string, args ...any) *c9Err {
	return c9Errorf(http.StatusBadRequest, "BillingViewHealthStatusException", format, args...)
}

type billStore struct {
	mu        sync.Mutex
	views     map[string]*billView
	credits   map[string]*billCredit
	nextCred  int64
	redeemed  map[string]bool
	prefs     map[string]map[string]string // feature -> key -> ENABLED/DISABLED
	history   []billPrefChange
	contracts map[string]*billContract
	attests   map[string]*billAttestation
	tokens    map[string]map[string]any // op + "#" + client token -> response it produced
}

func newBillingStore() *billStore {
	now := time.Now().UTC()
	st := &billStore{
		views: map[string]*billView{}, credits: map[string]*billCredit{}, nextCred: 100000000001,
		redeemed: map[string]bool{}, prefs: map[string]map[string]string{},
		contracts: billSeedContracts(), attests: map[string]*billAttestation{}, tokens: map[string]map[string]any{},
	}
	primary := &billView{
		arn: billViewARN("primary"), name: "Primary View", description: "Billing data for the whole organization",
		typ: "PRIMARY", created: billPrimaryCreated, updated: billPrimaryCreated, defUpdated: billPrimaryCreated, tags: map[string]string{},
	}
	st.views[primary.arn] = primary
	start := billMonthStart(now).AddDate(0, -6, 0)
	st.addCredit(billAccount, "Promotional", "AWS Activate credits", 500_00, start, start.AddDate(2, 0, 0), nil)
	st.addCredit(billAccount, "Proof of Concept", "Migration proof of concept", 1000_00, start.AddDate(0, 3, 0), start.AddDate(1, 3, 0),
		[]string{"Amazon Elastic Compute Cloud", "Amazon Simple Storage Service"})
	st.addCredit("210987654321", "Promotional", "Startup credits", 250_00, start, start.AddDate(1, 0, 0), nil)
	return st
}

// ---- shared helpers ----

func billNewID(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// billHash is a deterministic number derived from parts.
func billHash(parts ...string) uint64 {
	sum := sha256.Sum256([]byte(strings.Join(parts, "#")))
	return binary.BigEndian.Uint64(sum[:8])
}

// billMoney formats cents as a currency amount ("12.34").
func billMoney(cents int64) string {
	sign := ""
	if cents < 0 {
		sign, cents = "-", -cents
	}
	return fmt.Sprintf("%s%d.%02d", sign, cents/100, cents%100)
}

func billAmount(cents int64) map[string]any {
	return map[string]any{"currencyCode": "USD", "currencyAmount": billMoney(cents)}
}

// billParseMoney parses a non-negative decimal amount into cents; amounts
// finer than a cent or above a trillion dollars are refused.
func billParseMoney(v string) (int64, bool) {
	whole, frac, _ := strings.Cut(v, ".")
	if whole == "" || len(whole) > 12 || len(frac) > 6 {
		return 0, false
	}
	n, err := strconv.ParseInt(whole, 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	frac += "00"
	if strings.Trim(frac[2:], "0") != "" {
		return 0, false
	}
	c, err := strconv.ParseInt(frac[:2], 10, 64)
	if err != nil {
		return 0, false
	}
	return n*100 + c, true
}

func billMonthStart(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// billParseMonth reads a YYYY-MM billing month.
func billParseMonth(v string) (time.Time, *c9Err) {
	t, err := time.Parse("2006-01", v)
	if err != nil {
		return time.Time{}, billInvalid("billingMonth must be YYYY-MM.")
	}
	return t.UTC(), nil
}

// billRemember records a client token's response, bounded; callers hold st.mu.
func (st *billStore) remember(key string, out map[string]any) {
	if len(st.tokens) >= billMaxTokens {
		for k := range st.tokens {
			delete(st.tokens, k)
			break
		}
	}
	st.tokens[key] = out
}

// billPage slices n sorted items with an offset token.
func billPage(in map[string]any, n, def int) (int, int, string, *c9Err) {
	start, end, next, err := c9Page(c9Str(in, "nextToken"), n, c9Int(in, "maxResults", def), "ValidationException")
	if err != nil {
		err.reason = "other"
	}
	return start, end, next, err
}

func billSortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ---- tags ----

// billRetag merges add into cur and drops remove, returning a new map.
func billRetag(cur map[string]string, add []any, remove []string) (map[string]string, *c9Err) {
	next := make(map[string]string, len(cur)+len(add))
	for k, v := range cur {
		next[k] = v
	}
	for _, t := range add {
		tm, _ := t.(map[string]any)
		k := c9Str(tm, "key")
		if strings.HasPrefix(strings.ToLower(k), "aws:") {
			return nil, billInvalid("Tag keys starting with aws: are reserved.")
		}
		next[k] = c9Str(tm, "value")
	}
	for _, k := range remove {
		delete(next, k)
	}
	if len(next) > billMaxTags {
		return nil, billQuota("A resource can have at most %d tags.", billMaxTags)
	}
	return next, nil
}

func (s *Server) billTagResource(req c9Request) (map[string]any, *c9Err) {
	return s.billTag(c9Str(req.in, "resourceArn"), c9List(req.in, "resourceTags"), nil)
}

func (s *Server) billUntagResource(req c9Request) (map[string]any, *c9Err) {
	return s.billTag(c9Str(req.in, "resourceArn"), nil, c9Strings(req.in, "resourceTagKeys"))
}

func (s *Server) billTag(arn string, add []any, remove []string) (map[string]any, *c9Err) {
	st := s.billing
	st.mu.Lock()
	defer st.mu.Unlock()
	v := st.views[arn]
	if v == nil {
		return nil, billNotFound("Resource %s doesn't exist.", arn)
	}
	next, err := billRetag(v.tags, add, remove)
	if err != nil {
		return nil, err
	}
	v.tags = next
	return map[string]any{}, nil
}

func (s *Server) billListTags(req c9Request) (map[string]any, *c9Err) {
	arn := c9Str(req.in, "resourceArn")
	st := s.billing
	st.mu.Lock()
	defer st.mu.Unlock()
	v := st.views[arn]
	if v == nil {
		return nil, billNotFound("Resource %s doesn't exist.", arn)
	}
	return map[string]any{"resourceTags": c9TagList(v.tags, "key", "value")}, nil
}
