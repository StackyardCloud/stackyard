package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

func mpdiscCall(t *testing.T, ts *httptest.Server, op, body string) (int, map[string]any) {
	t.Helper()
	path := ""
	for _, o := range mpdiscOperations {
		if o.Name == op {
			path = o.URI
		}
	}
	resp := signedRequestWithService(t, http.MethodPost, ts.URL+path, []byte(body), map[string]string{"Content-Type": "application/json"}, "aws-marketplace")
	raw := mustBody(t, resp)
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("%s: content type %q", op, ct)
	}
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%s: decode %q: %v", op, raw, err)
	}
	if resp.StatusCode != http.StatusOK {
		out["__status"] = float64(resp.StatusCode)
		out["__type"] = resp.Header.Get("X-Amzn-ErrorType")
	}
	return resp.StatusCode, out
}

func mpdiscOK(t *testing.T, ts *httptest.Server, op, body string) map[string]any {
	t.Helper()
	status, out := mpdiscCall(t, ts, op, body)
	if status != http.StatusOK {
		t.Fatalf("%s: %d %v", op, status, out)
	}
	return out
}

func mpdiscIDs(items any, key string) []string {
	var out []string
	list, _ := items.([]any)
	for _, it := range list {
		m, _ := it.(map[string]any)
		s, _ := m[key].(string)
		out = append(out, s)
	}
	return out
}

func TestMarketplaceDiscoveryStage1CatalogAndRouting(t *testing.T) {
	model := awsmodels.MarketplaceDiscoveryModel()
	if len(mpdiscOperations) != len(model.Operations) || len(mpdiscHandlers) != len(mpdiscOperations) {
		t.Fatalf("catalog %d, model %d, handlers %d", len(mpdiscOperations), len(model.Operations), len(mpdiscHandlers))
	}
	for _, op := range mpdiscOperations {
		if _, ok := model.Operations[op.Name]; !ok || mpdiscHandlers[op.Name] == nil {
			t.Errorf("%s is not in the model or has no handler", op.Name)
		}
	}

	_, ts := newPcbenTestServer(t)
	mpdiscOK(t, ts, "SearchListings", `{}`)

	// The Marketplace router keeps every other aws-marketplace request.
	resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/marketplace/list-entities", []byte(`{"Catalog":"AWSMarketplace","EntityType":"AmiProduct"}`),
		map[string]string{"Content-Type": "application/json"}, "aws-marketplace")
	if body := mustBody(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "EntitySummaryList") {
		t.Fatalf("marketplace list-entities: %d %s", resp.StatusCode, body)
	}
	resp = signedRequestWithService(t, http.MethodPost, ts.URL+"/marketplace/describe-entity", []byte(`{"EntityId":"entity-000001"}`),
		map[string]string{"Content-Type": "application/json"}, "aws-marketplace")
	if body := mustBody(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "DetailsDocument") {
		t.Fatalf("marketplace describe-entity: %d %s", resp.StatusCode, body)
	}
	// A Discovery path with another method, or signed for another service, isn't Discovery's.
	resp = signedRequestWithService(t, http.MethodGet, ts.URL+"/2026-02-05/getListing", nil, nil, "aws-marketplace")
	if body := mustBody(t, resp); strings.Contains(string(body), "listingName") {
		t.Fatalf("GET served as Discovery: %s", body)
	}
	resp = signedRequestWithService(t, http.MethodPost, ts.URL+"/2026-02-05/searchListings", []byte(`{}`), map[string]string{"Content-Type": "application/json"}, "s3")
	if body := mustBody(t, resp); strings.Contains(string(body), "listingSummaries") {
		t.Fatalf("s3-signed request served as Discovery: %s", body)
	}

	status, e := mpdiscCall(t, ts, "GetListing", `{"listingId":"listing-obs-0001","extra":1}`)
	if status != http.StatusBadRequest || e["reason"] != "MALFORMED_REQUEST_PARAMETERS" || e["message"] == nil {
		t.Fatalf("unknown member: %d %v", status, e)
	}
	if status, e := mpdiscCall(t, ts, "GetListing", `{"listingId":"listing-none"}`); status != http.StatusNotFound || e["__type"] != "ResourceNotFoundException" {
		t.Fatalf("missing listing: %d %v", status, e)
	}
	if status, e := mpdiscCall(t, ts, "SearchListings", `{"nextToken":"Zm9v"}`); status != http.StatusBadRequest || e["reason"] != "INVALID_PAGINATION_TOKEN" {
		t.Fatalf("bad token: %d %v", status, e)
	}
}

func TestMarketplaceDiscoveryStage1Browse(t *testing.T) {
	_, ts := newPcbenTestServer(t)

	all := mpdiscOK(t, ts, "SearchListings", `{"maxResults":3,"sortBy":"AVERAGE_CUSTOMER_RATING","sortOrder":"DESCENDING"}`)
	if ids := mpdiscIDs(all["listingSummaries"], "listingId"); all["totalResults"] != float64(len(mpdiscCatalog)) || len(ids) != 3 || ids[0] != "listing-k8s-0001" {
		t.Fatalf("by rating: %v", all)
	}
	next := mpdiscOK(t, ts, "SearchListings", `{"maxResults":3,"sortBy":"AVERAGE_CUSTOMER_RATING","sortOrder":"DESCENDING","nextToken":"`+all["nextToken"].(string)+`"}`)
	if ids := mpdiscIDs(next["listingSummaries"], "listingId"); len(ids) != 1 || ids[0] != "listing-mig-0001" || next["nextToken"] != nil {
		t.Fatalf("page 2: %v", next)
	}
	for body, want := range map[string]string{
		`{"searchText":"kubernetes"}`: "listing-k8s-0001",
		`{"filters":[{"filterType":"FULFILLMENT_OPTION_TYPE","filterValues":["AMAZON_MACHINE_IMAGE"]}]}`:                                               "listing-sec-0001",
		`{"filters":[{"filterType":"PUBLISHER","filterValues":["seller-acme-analytics"]},{"filterType":"PRICING_MODEL","filterValues":["CONTRACT"]}]}`: "listing-obs-0001",
		`{"filters":[{"filterType":"MAX_AVERAGE_CUSTOMER_RATING","filterValues":["4.1"]}]}`:                                                            "listing-mig-0001",
		`{"filters":[{"filterType":"CERTIFICATES","filterValues":["FIPS140"]}]}`:                                                                       "listing-sec-0001",
	} {
		if ids := mpdiscIDs(mpdiscOK(t, ts, "SearchListings", body)["listingSummaries"], "listingId"); len(ids) != 1 || ids[0] != want {
			t.Errorf("%s: %v", body, ids)
		}
	}
	if status, _ := mpdiscCall(t, ts, "SearchListings", `{"filters":[{"filterType":"MIN_AVERAGE_CUSTOMER_RATING","filterValues":["high"]}]}`); status != http.StatusBadRequest {
		t.Fatalf("non-numeric rating: %d", status)
	}

	facets := mpdiscOK(t, ts, "SearchFacets", `{"searchText":"cloud","facetTypes":["PUBLISHER","CATEGORY"]}`)
	pubs := facets["listingFacets"].(map[string]any)["PUBLISHER"].([]any)
	if facets["totalResults"] != float64(2) || len(pubs) != 2 {
		t.Fatalf("facets: %v", facets)
	}

	listing := mpdiscOK(t, ts, "GetListing", `{"listingId":"listing-obs-0001","locale":"de-DE"}`)
	if listing["locale"] != "de-DE" || listing["listingName"] != "Stackyard Observability Cloud" || len(listing["associatedEntities"].([]any)) != 1 {
		t.Fatalf("listing: %v", listing)
	}
	product := mpdiscOK(t, ts, "GetProduct", `{"productId":"prod-obs-0001"}`)
	if product["listingId"] != "listing-obs-0001" || product["deployedOnAws"] != "DEPLOYED" {
		t.Fatalf("product: %v", product)
	}
	offer := mpdiscOK(t, ts, "GetOffer", `{"offerId":"offer-obs-private"}`)
	if offer["pricingModel"].(map[string]any)["pricingModelType"] != "USAGE" || len(offer["badges"].([]any)) != 1 {
		t.Fatalf("offer: %v", offer)
	}
	set := mpdiscOK(t, ts, "GetOfferSet", `{"offerSetId":"offerset-obs-0001"}`)
	if len(set["associatedEntities"].([]any)) != 1 {
		t.Fatalf("offer set: %v", set)
	}
	terms := mpdiscOK(t, ts, "GetOfferTerms", `{"offerId":"offer-sec-public","maxResults":4}`)
	if len(terms["offerTerms"].([]any)) != 4 || terms["nextToken"] == nil {
		t.Fatalf("terms page 1: %v", terms)
	}
	rest := mpdiscOK(t, ts, "GetOfferTerms", `{"offerId":"offer-sec-public","nextToken":"`+terms["nextToken"].(string)+`"}`)
	if last := rest["offerTerms"].([]any); len(last) != 1 || last[0].(map[string]any)["freeTrialPricingTerm"] == nil {
		t.Fatalf("terms page 2: %v", rest)
	}
	opts := mpdiscOK(t, ts, "ListFulfillmentOptions", `{"productId":"prod-sec-0001"}`)["fulfillmentOptions"].([]any)
	if len(opts) != 1 || opts[0].(map[string]any)["amazonMachineImageFulfillmentOption"] == nil {
		t.Fatalf("fulfillment: %v", opts)
	}
	attrs := mpdiscOK(t, ts, "ListListingAttributes", `{"listingId":"listing-obs-0001","attributeTypes":["TRUST_CENTER_CERTIFICATION"]}`)["listingAttributes"].([]any)
	if len(attrs) != 2 {
		t.Fatalf("attributes: %v", attrs)
	}
	po := mpdiscOK(t, ts, "ListPurchaseOptions", `{"filters":[{"filterType":"VISIBILITY_SCOPE","filterValues":["PRIVATE"]}]}`)["purchaseOptions"].([]any)
	if ids := mpdiscIDs(po, "purchaseOptionId"); len(ids) != 2 || ids[0] != "offer-obs-private" || ids[1] != "offerset-obs-0001" {
		t.Fatalf("private purchase options: %v", ids)
	}
	for _, c := range []struct{ op, body string }{
		{"GetProduct", `{"productId":"prod-none"}`}, {"GetOffer", `{"offerId":"offer-none"}`},
		{"GetOfferSet", `{"offerSetId":"set-none"}`}, {"GetOfferTerms", `{"offerId":"offer-none"}`},
		{"ListFulfillmentOptions", `{"productId":"prod-none"}`}, {"ListListingAttributes", `{"listingId":"l-none","attributeTypes":["CASE_STUDY"]}`},
	} {
		if status, _ := mpdiscCall(t, ts, c.op, c.body); status != http.StatusNotFound {
			t.Errorf("%s: %d", c.op, status)
		}
	}
}
