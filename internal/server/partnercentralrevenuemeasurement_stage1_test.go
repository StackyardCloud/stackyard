package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

func newPcrmTestServer(t *testing.T) (*Server, string, func(op string, in map[string]any) map[string]any) {
	t.Helper()
	srv, ts := newCBORTestServer(t)
	srv.partnerCentralRevenueMeasurement.delay = 0
	return srv, ts.URL, func(op string, in map[string]any) map[string]any { return cborOK(t, ts, pcrmAPI, op, in) }
}

func TestPartnerCentralRevenueMeasurementStage1CatalogMatchesModel(t *testing.T) {
	model := awsmodels.PartnerCentralRevenueMeasurementModel()
	if len(pcrmOperations) != 19 || len(model.Operations) != 19 || len(pcrmAPI.handlers) != 19 {
		t.Fatalf("catalog %d, model %d, handlers %d", len(pcrmOperations), len(model.Operations), len(pcrmAPI.handlers))
	}
	for _, op := range pcrmOperations {
		if _, ok := model.Operations[op.Name]; !ok || pcrmAPI.handlers[op.Name] == nil {
			t.Errorf("%s is not in the model or has no handler", op.Name)
		}
	}
}

func pcrmCode(t *testing.T, e map[string]any, name, want, reason string) {
	t.Helper()
	if name != want || (reason != "" && e["Reason"] != reason) || e["Message"] == nil {
		t.Fatalf("want %s/%s, got %s %v", want, reason, name, e)
	}
}

func TestPartnerCentralRevenueMeasurementStage1Attributions(t *testing.T) {
	_, _, call := newPcrmTestServer(t)
	created := call("CreateRevenueAttribution", map[string]any{"Catalog": "AWS", "ClientToken": "tok-1", "Name": "obs", "TenancyModel": "MULTI_TENANT",
		"ProductIdentifier": "prod-obs-0001", "Context": map[string]any{"region": "us-east-1"}, "Tags": []any{map[string]any{"Key": "team", "Value": "a"}}})
	id := created["Id"].(string)
	if !strings.HasPrefix(id, "ra-") || created["Revision"] != "1" {
		t.Fatalf("create: %v", created)
	}
	product, _ := created["MarketplaceProduct"].(map[string]any)
	if product["ProductCode"] != "prodobs0001" || product["ProductName"] != "Stackyard Observability Cloud" {
		t.Fatalf("product: %v", created)
	}
	// The same client token replays the create.
	if again := call("CreateRevenueAttribution", map[string]any{"Catalog": "AWS", "ClientToken": "tok-1", "Name": "obs", "TenancyModel": "MULTI_TENANT",
		"ProductIdentifier": "prod-obs-0001", "Context": map[string]any{"region": "us-east-1"}, "Tags": []any{map[string]any{"Key": "team", "Value": "a"}}}); again["Id"] != id {
		t.Fatalf("replay: %v", again)
	}

	upd := call("UpdateRevenueAttribution", map[string]any{"Catalog": "AWS", "Identifier": id, "Revision": "1", "Description": "v2"})
	if upd["LatestRevision"] != "2" || upd["Description"] != "v2" {
		t.Fatalf("update: %v", upd)
	}
	old := call("GetRevenueAttribution", map[string]any{"Catalog": "AWS", "Identifier": id, "Revision": "1"})
	if old["Revision"] != "1" || old["LatestRevision"] != "2" || old["Description"] != nil {
		t.Fatalf("revision 1: %v", old)
	}
	list := call("ListRevenueAttributions", map[string]any{"Catalog": "AWS", "ContextFilters": []any{map[string]any{"Key": "region", "Values": []any{"us-east-1"}}}})
	if items, _ := list["RevenueAttributionSummaries"].([]any); len(items) != 1 {
		t.Fatalf("list: %v", list)
	}
}

func TestPartnerCentralRevenueMeasurementStage1Errors(t *testing.T) {
	srv, ts := newCBORTestServer(t)
	srv.partnerCentralRevenueMeasurement.delay = 0
	id := cborOK(t, ts, pcrmAPI, "CreateRevenueAttribution", map[string]any{"Catalog": "AWS", "Name": "a", "TenancyModel": "SINGLE_TENANT"})["Id"].(string)

	name, e := cborFail(t, ts, pcrmAPI, "UpdateRevenueAttribution", map[string]any{"Catalog": "AWS", "Identifier": id, "Revision": "7"}, http.StatusConflict)
	pcrmCode(t, e, name, "ConflictException", "REVISION_MISMATCH")
	name, e = cborFail(t, ts, pcrmAPI, "CreateRevenueAttribution", map[string]any{"Catalog": "AWS", "Name": "a", "TenancyModel": "SINGLE_TENANT"}, http.StatusConflict)
	pcrmCode(t, e, name, "ConflictException", "RESOURCE_ALREADY_EXISTS")
	name, e = cborFail(t, ts, pcrmAPI, "CreateRevenueAttribution", map[string]any{"Catalog": "AWS", "Name": "b", "TenancyModel": "SINGLE_TENANT", "ProductIdentifier": "prod-nope"}, http.StatusNotFound)
	pcrmCode(t, e, name, "ResourceNotFoundException", "")
	name, e = cborFail(t, ts, pcrmAPI, "GetRevenueAttribution", map[string]any{"Catalog": "Sandbox", "Identifier": id}, http.StatusNotFound)
	pcrmCode(t, e, name, "ResourceNotFoundException", "")
	name, e = cborFail(t, ts, pcrmAPI, "GetRevenueAttribution", map[string]any{"Catalog": "AWS", "Identifier": id, "Bogus": 1}, http.StatusBadRequest)
	pcrmCode(t, e, name, "ValidationException", "REQUEST_VALIDATION_FAILED")
	cborOK(t, ts, pcrmAPI, "CreateRevenueAttribution", map[string]any{"Catalog": "AWS", "ClientToken": "t", "Name": "c", "TenancyModel": "SINGLE_TENANT"})
	name, e = cborFail(t, ts, pcrmAPI, "CreateRevenueAttribution", map[string]any{"Catalog": "AWS", "ClientToken": "t", "Name": "d", "TenancyModel": "SINGLE_TENANT"}, http.StatusConflict)
	pcrmCode(t, e, name, "ConflictException", "CONFLICT_CLIENT_TOKEN")
	// Quota is re-checked on every create.
	srv.partnerCentralRevenueMeasurement.mu.Lock()
	for i := len(srv.partnerCentralRevenueMeasurement.attributions); i < pcrmMaxResources; i++ {
		srv.partnerCentralRevenueMeasurement.attributions["ra-fill"+cborRandomID(8)] = &pcrmAttribution{catalog: "Sandbox"}
	}
	srv.partnerCentralRevenueMeasurement.mu.Unlock()
	name, e = cborFail(t, ts, pcrmAPI, "CreateRevenueAttribution", map[string]any{"Catalog": "AWS", "Name": "e", "TenancyModel": "SINGLE_TENANT"}, http.StatusPaymentRequired)
	pcrmCode(t, e, name, "ServiceQuotaExceededException", "")
}

func TestPartnerCentralRevenueMeasurementStage1AllocationTasks(t *testing.T) {
	_, _, call := newPcrmTestServer(t)
	id := call("CreateRevenueAttribution", map[string]any{"Catalog": "AWS", "Name": "a", "TenancyModel": "MULTI_TENANT"})["Id"].(string)
	rec := func(action, alloc, entity, percent, from, until string) map[string]any {
		r := map[string]any{"Action": action, "EntityType": "OFFER", "EntityIdentifier": entity, "CustomerAwsAccountId": "111122223333",
			"RevenueSharePercent": percent, "EffectiveFrom": from, "EffectiveUntil": until}
		if alloc != "" {
			r["RevenueAttributionAllocationId"] = alloc
		}
		return r
	}
	task := call("StartRevenueAttributionAllocationsTask", map[string]any{"Catalog": "AWS", "RevenueAttributionIdentifier": id, "RevenueAttributionRevision": "1",
		"RevenueShareAllocations": []any{rec("CREATE", "", "offer-obs-public", "10", "2026-01-01", "2026-12-31"),
			rec("CREATE", "", "offer-nope", "10", "2026-01-01", "2026-12-31"), rec("CREATE", "", "offer-obs-public", "101", "2026-01-01", "2026-12-31"),
			rec("UPDATE", "alloc-0000000000000", "offer-obs-public", "5", "2026-01-01", "2026-12-31")}})
	if task["Status"] != "IN_PROGRESS" || task["TotalRevenueAttributionAllocationRecords"] != int64(4) {
		t.Fatalf("start: %v", task)
	}
	done := call("GetRevenueAttributionAllocationsTask", map[string]any{"Catalog": "AWS", "RevenueAttributionIdentifier": id})
	errs, _ := done["ErrorDetailList"].([]any)
	if done["Status"] != "COMPLETE" || len(errs) != 3 || done["RevenueAttributionLatestRevision"] != "2" {
		t.Fatalf("task: %v", done)
	}
	codes := map[string]bool{}
	for _, e := range errs {
		codes[e.(map[string]any)["ErrorCode"].(string)] = true
	}
	if !codes["RESOURCE_NOT_FOUND"] || !codes["INVALID_VALUE"] {
		t.Fatalf("error codes: %v", codes)
	}
	allocs := call("ListRevenueAttributionAllocations", map[string]any{"Catalog": "AWS", "RevenueAttributionIdentifier": id, "EntityTypeFilters": []any{"OFFER"}})
	items := allocs["RevenueAttributionAllocationSummaries"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["EntityName"] != "Observability Cloud annual" {
		t.Fatalf("allocations: %v", allocs)
	}
	alloc := items[0].(map[string]any)["RevenueAttributionAllocationId"].(string)
	got := call("GetRevenueAttribution", map[string]any{"Catalog": "AWS", "Identifier": id})
	if got["TotalActiveRevenueAttributionAllocationCount"] != int64(1) || got["EffectiveFrom"] != "2026-01-01" {
		t.Fatalf("attribution counts: %v", got)
	}

	// An UPDATE can't move the allocation to another entity.
	call("StartRevenueAttributionAllocationsTask", map[string]any{"Catalog": "AWS", "RevenueAttributionIdentifier": id, "RevenueAttributionRevision": "2",
		"RevenueShareAllocations": []any{rec("UPDATE", alloc, "offer-k8s-public", "5", "2026-01-01", "2026-12-31")}})
	failed := call("GetRevenueAttributionAllocationsTask", map[string]any{"Catalog": "AWS", "RevenueAttributionIdentifier": id})
	if failed["Status"] != "FAILED" || failed["ErrorDetailList"].([]any)[0].(map[string]any)["ErrorCode"] != "IMMUTABLE_ALLOCATION" {
		t.Fatalf("immutable: %v", failed)
	}
	call("StartRevenueAttributionAllocationsTask", map[string]any{"Catalog": "AWS", "RevenueAttributionIdentifier": id, "RevenueAttributionRevision": "2",
		"RevenueShareAllocations": []any{func() map[string]any {
			r := rec("UPDATE", alloc, "offer-obs-public", "5", "2026-01-01", "2026-12-31")
			r["Status"] = "INACTIVE"
			return r
		}()}})
	one := call("GetRevenueAttributionAllocation", map[string]any{"Catalog": "AWS", "RevenueAttributionIdentifier": id, "RevenueAttributionAllocationId": alloc})
	if one["Status"] != "INACTIVE" || one["RevenueSharePercent"] != "5" || one["RevenueAttributionRevision"] != "3" {
		t.Fatalf("updated allocation: %v", one)
	}
}

func TestPartnerCentralRevenueMeasurementStage1Shares(t *testing.T) {
	srv, ts := newCBORTestServer(t)
	srv.partnerCentralRevenueMeasurement.delay = 0
	call := func(op string, in map[string]any) map[string]any { return cborOK(t, ts, pcrmAPI, op, in) }
	products := []any{map[string]any{"ProductId": "prod-obs-0001", "Accounts": []any{map[string]any{"AccountType": "DEPLOYMENT", "AccountIds": []any{"111122223333", "444455556666"}}}}}
	created := call("CreateMarketplaceRevenueShare", map[string]any{"Catalog": "AWS", "Products": products})
	id := created["Id"].(string)
	p0 := created["Products"].([]any)[0].(map[string]any)
	if p0["ProductCode"] != "prodobs0001" || p0["Accounts"].([]any)[0].(map[string]any)["Count"] != int64(2) {
		t.Fatalf("create: %v", created)
	}
	alloc := call("CreateMarketplaceRevenueShareAllocation", map[string]any{"Catalog": "AWS", "MarketplaceRevenueShareIdentifier": id, "MarketplaceRevenueShareRevision": "1",
		"EffectiveFrom": "2026-01-01", "EffectiveUntil": "2026-06-30", "RevenueSharePercent": "10"})
	allocID := alloc["MarketplaceRevenueShareAllocationId"].(string)
	name, e := cborFail(t, ts, pcrmAPI, "CreateMarketplaceRevenueShareAllocation", map[string]any{"Catalog": "AWS", "MarketplaceRevenueShareIdentifier": id,
		"MarketplaceRevenueShareRevision": "1", "EffectiveFrom": "2026-03-01", "EffectiveUntil": "2026-09-30", "RevenueSharePercent": "5"}, http.StatusConflict)
	pcrmCode(t, e, name, "ConflictException", "RESOURCE_ALREADY_EXISTS")
	name, e = cborFail(t, ts, pcrmAPI, "CreateMarketplaceRevenueShareAllocation", map[string]any{"Catalog": "AWS", "MarketplaceRevenueShareIdentifier": id,
		"MarketplaceRevenueShareRevision": "1", "EffectiveFrom": "2026-09-01", "EffectiveUntil": "2026-08-01", "RevenueSharePercent": "5"}, http.StatusBadRequest)
	pcrmCode(t, e, name, "ValidationException", "BUSINESS_VALIDATION_FAILED")

	upd := call("UpdateMarketplaceRevenueShare", map[string]any{"Catalog": "AWS", "Identifier": id, "Revision": "1", "Products": []any{}})
	if upd["LatestRevision"] != "2" {
		t.Fatalf("update: %v", upd)
	}
	name, e = cborFail(t, ts, pcrmAPI, "UpdateMarketplaceRevenueShareAllocation", map[string]any{"Catalog": "AWS", "MarketplaceRevenueShareIdentifier": id,
		"MarketplaceRevenueShareAllocationId": allocID, "MarketplaceRevenueShareRevision": "1", "Status": "INACTIVE"}, http.StatusConflict)
	pcrmCode(t, e, name, "ConflictException", "REVISION_MISMATCH")
	got := call("UpdateMarketplaceRevenueShareAllocation", map[string]any{"Catalog": "AWS", "MarketplaceRevenueShareIdentifier": id,
		"MarketplaceRevenueShareAllocationId": allocID, "MarketplaceRevenueShareRevision": "2", "Status": "INACTIVE"})
	if got["Status"] != "INACTIVE" || got["MarketplaceRevenueShareRevision"] != "2" {
		t.Fatalf("update allocation: %v", got)
	}
	share := call("GetMarketplaceRevenueShare", map[string]any{"Catalog": "AWS", "Identifier": id, "Revision": "1"})
	if len(share["Products"].([]any)) != 1 || share["LatestRevision"] != "2" || share["TotalActiveMarketplaceRevenueShareAllocationCount"] != int64(0) {
		t.Fatalf("get revision 1: %v", share)
	}
	list := call("ListMarketplaceRevenueShares", map[string]any{"Catalog": "AWS", "ProductCodes": []any{"prodobs0001"}})
	if items := list["MarketplaceRevenueShareSummaries"].([]any); len(items) != 0 {
		t.Fatalf("latest revision has no products, so no match: %v", list)
	}
	if items := call("ListMarketplaceRevenueShareAllocations", map[string]any{"Catalog": "AWS", "MarketplaceRevenueShareIdentifier": id,
		"StatusFilter": "INACTIVE"})["MarketplaceRevenueShareAllocationSummaries"].([]any); len(items) != 1 {
		t.Fatalf("list allocations: %v", items)
	}

	// Tags on a share.
	arn := created["Arn"].(string)
	call("TagResource", map[string]any{"resourceArn": arn, "tags": []any{map[string]any{"Key": "env", "Value": "dev"}}})
	if tags := call("ListTagsForResource", map[string]any{"resourceArn": arn})["tags"].([]any); len(tags) != 1 {
		t.Fatalf("tags: %v", tags)
	}
	call("UntagResource", map[string]any{"resourceArn": arn, "tagKeys": []any{"env"}})
	if tags := call("ListTagsForResource", map[string]any{"resourceArn": arn}); tags["tags"] != nil {
		t.Fatalf("untag: %v", tags)
	}
	name, e = cborFail(t, ts, pcrmAPI, "ListTagsForResource", map[string]any{"resourceArn": strings.Replace(arn, id, "mrs-0000000000000", 1)}, http.StatusNotFound)
	pcrmCode(t, e, name, "ResourceNotFoundException", "")
}

func TestPartnerCentralRevenueMeasurementStage1Routing(t *testing.T) {
	_, ts := newCBORTestServer(t)
	cborOK(t, ts, pcrmAPI, "ListRevenueAttributions", map[string]any{"Catalog": "AWS"})
	// Neighbours that share the partnercentral family keep their traffic.
	out := pcbenOK(t, ts, pcbenAPI, "ListBenefits", `{"Catalog":"AWS"}`)
	if _, ok := out["BenefitSummaries"]; !ok {
		t.Fatalf("benefits: %v", out)
	}
	resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte(`{"Catalog":"AWS"}`), map[string]string{
		"Content-Type": "application/x-amz-json-1.0", "X-Amz-Target": "AWSPartnerCentralSelling.ListOpportunities"}, "partnercentral-selling")
	if body := mustBody(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "OpportunitySummaries") {
		t.Fatalf("selling: %d %s", resp.StatusCode, body)
	}
	// A revenue measurement path signed for another service is not served here.
	resp = signedRequestWithService(t, http.MethodPost, ts.URL+"/service/PartnerCentralRevenueMeasurement/operation/ListRevenueAttributions", []byte{0xa1, 0x67, 'C', 'a', 't', 'a', 'l', 'o', 'g', 0x63, 'A', 'W', 'S'},
		map[string]string{"Smithy-Protocol": "rpc-v2-cbor", "Content-Type": "application/cbor"}, "partnercentral-benefits")
	if body := mustBody(t, resp); strings.Contains(string(body), "RevenueAttributionSummaries") {
		t.Fatalf("benefits-signed request was served: %s", body)
	}
}
