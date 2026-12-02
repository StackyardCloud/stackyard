package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

func TestMarketplaceEntitlementServiceStage1CatalogMatchesModel(t *testing.T) {
	model := awsmodels.MarketplaceEntitlementServiceModel()
	if len(mpentOperations) != 1 || len(model.Operations) != 1 || len(mpentAPI.handlers) != 1 {
		t.Fatalf("catalog %d, model %d, handlers %d", len(mpentOperations), len(model.Operations), len(mpentAPI.handlers))
	}
	if _, ok := model.Operations["GetEntitlements"]; !ok || mpentAPI.handlers["GetEntitlements"] == nil {
		t.Fatal("GetEntitlements is not in the model or has no handler")
	}
}

func mpentItems(out map[string]any) []map[string]any {
	var items []map[string]any
	list, _ := out["Entitlements"].([]any)
	for _, it := range list {
		if m, ok := it.(map[string]any); ok {
			items = append(items, m)
		}
	}
	return items
}

// The CLI speaks awsJson (botocore prefers json over rpc-v2-cbor), so CBOR
// is exercised here directly, with both protocols reaching the same data.
func TestMarketplaceEntitlementServiceStage1CatalogContracts(t *testing.T) {
	_, ts := newCBORTestServer(t)
	out := cborOK(t, ts, mpentAPI, "GetEntitlements", map[string]any{"ProductCode": "prodobs0001"})
	items := mpentItems(out)
	if len(items) != len(mpentSubscribers) {
		t.Fatalf("CBOR entitlements: %v", out)
	}
	first := items[0]
	value, _ := first["Value"].(map[string]any)
	if first["Dimension"] != "users" || first["CustomerAWSAccountId"] != "111122223333" || value["IntegerValue"] != int64(100) {
		t.Fatalf("CBOR entitlement: %v", first)
	}
	if !strings.HasPrefix(first["LicenseArn"].(string), "arn:aws:license-manager::111122223333:license:l-") || first["ExpirationDate"] == nil {
		t.Fatalf("license and expiry: %v", first)
	}

	js := cborJSONOK(t, ts, mpentAPI, "GetEntitlements", `{"ProductCode":"prodobs0001","Filter":{"CUSTOMER_AWS_ACCOUNT_ID":["444455556666"]}}`)
	if got := mpentItems(js); len(got) != 1 || got[0]["CustomerIdentifier"] != "cust-mkt-000102" {
		t.Fatalf("JSON filtered: %v", js)
	}
	// Usage-priced products grant no contract entitlements.
	if got := mpentItems(cborOK(t, ts, mpentAPI, "GetEntitlements", map[string]any{"ProductCode": "prodsec0001"})); len(got) != 0 {
		t.Fatalf("usage product: %v", got)
	}

	// Paging with an opaque token.
	page := cborOK(t, ts, mpentAPI, "GetEntitlements", map[string]any{"ProductCode": "prodobs0001", "MaxResults": 1})
	if len(mpentItems(page)) != 1 || page["NextToken"] == nil {
		t.Fatalf("page 1: %v", page)
	}
	page2 := cborOK(t, ts, mpentAPI, "GetEntitlements", map[string]any{"ProductCode": "prodobs0001", "MaxResults": 1, "NextToken": page["NextToken"]})
	if len(mpentItems(page2)) != 1 || page2["NextToken"] != nil {
		t.Fatalf("page 2: %v", page2)
	}

	if name, e := cborFail(t, ts, mpentAPI, "GetEntitlements", map[string]any{"ProductCode": "prodobs0001", "NextToken": "zz"}, http.StatusBadRequest); name != "InvalidParameterException" || e["message"] == nil {
		t.Fatalf("bad token: %s %v", name, e)
	}
	if name, _ := cborFail(t, ts, mpentAPI, "GetEntitlements", map[string]any{"ProductCode": "prodobs0001", "MaxResults": 26}, http.StatusBadRequest); name != "InvalidParameterException" {
		t.Fatalf("page size: %s", name)
	}
	if name, _ := cborFail(t, ts, mpentAPI, "GetEntitlements", map[string]any{}, http.StatusBadRequest); name != "InvalidParameterException" {
		t.Fatalf("missing product: %s", name)
	}
	values := make([]any, mpentMaxFilterValues+1)
	for i := range values {
		values[i] = "x"
	}
	cborFail(t, ts, mpentAPI, "GetEntitlements", map[string]any{"ProductCode": "p", "Filter": map[string]any{"DIMENSION": values}}, http.StatusBadRequest)
}

func TestMarketplaceEntitlementServiceStage1FollowsAgreements(t *testing.T) {
	srv, ts := newCBORTestServer(t)
	got := mpentItems(cborOK(t, ts, mpentAPI, "GetEntitlements", map[string]any{"ProductCode": "prod-000001"}))
	if len(got) != 1 || got[0]["CustomerAWSAccountId"] != "123456789012" || got[0]["CustomerIdentifier"] != "cust-000001" {
		t.Fatalf("agreement entitlement: %v", got)
	}
	// An agreement that is no longer ACTIVE grants nothing.
	srv.marketplace.mu.Lock()
	srv.marketplace.agreements["agr-000001"]["Status"] = "TERMINATED"
	srv.marketplace.mu.Unlock()
	if got := mpentItems(cborOK(t, ts, mpentAPI, "GetEntitlements", map[string]any{"ProductCode": "prod-000001"})); len(got) != 0 {
		t.Fatalf("terminated agreement: %v", got)
	}
}

func TestMarketplaceEntitlementServiceStage1MarketplaceKeepsItsTraffic(t *testing.T) {
	_, ts := newCBORTestServer(t)
	// The Marketplace router's own aws-marketplace routes still answer.
	resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/marketplace/get-entitlements", []byte(`{}`),
		map[string]string{"Content-Type": "application/json"}, "aws-marketplace")
	if body := mustBody(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "Entitlements") || strings.Contains(string(body), "LicenseArn") {
		t.Fatalf("marketplace get-entitlements: %d %s", resp.StatusCode, body)
	}
	resp = signedRequestWithService(t, http.MethodPost, ts.URL+"/marketplace/list-entities", []byte(`{"Catalog":"AWSMarketplace","EntityType":"AmiProduct"}`),
		map[string]string{"Content-Type": "application/json"}, "aws-marketplace")
	if body := mustBody(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "EntitySummaryList") {
		t.Fatalf("marketplace list-entities: %d %s", resp.StatusCode, body)
	}
	// An entitlement target signed for another service is not served here.
	resp = signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte(`{"ProductCode":"prodobs0001"}`), map[string]string{
		"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "AWSMPEntitlementService.GetEntitlements"}, "partnercentral-selling")
	if body := mustBody(t, resp); strings.Contains(string(body), "LicenseArn") {
		t.Fatalf("selling-signed request was served as Entitlement: %s", body)
	}
}
