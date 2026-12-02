package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

func newPcbenTestServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	srv := New(Config{Addr: "127.0.0.1:0", AccessKey: testAccessKey, SecretKey: testSecretKey, LogLevel: "error"})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts
}

// pcbenCall sends a signed awsJson request for api and decodes the reply.
func pcbenCall(t *testing.T, ts *httptest.Server, api *pcbenJSONAPI, op, body string) (int, map[string]any) {
	t.Helper()
	resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte(body), map[string]string{
		"Content-Type": api.contentType, "X-Amz-Target": api.prefix + op,
	}, api.signing)
	raw := mustBody(t, resp)
	if ct := resp.Header.Get("Content-Type"); ct != api.contentType {
		t.Fatalf("%s: content type %q (%s)", op, ct, raw)
	}
	out := map[string]any{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("%s: decode %q: %v", op, raw, err)
		}
	}
	return resp.StatusCode, out
}

func pcbenOK(t *testing.T, ts *httptest.Server, api *pcbenJSONAPI, op, body string) map[string]any {
	t.Helper()
	status, out := pcbenCall(t, ts, api, op, body)
	if status != http.StatusOK {
		t.Fatalf("%s: %d %v", op, status, out)
	}
	return out
}

// pcbenFail expects wantStatus and returns the error body.
func pcbenFail(t *testing.T, ts *httptest.Server, api *pcbenJSONAPI, op, body string, wantStatus int, wantCode string) map[string]any {
	t.Helper()
	status, out := pcbenCall(t, ts, api, op, body)
	if status != wantStatus || out["__type"] != wantCode {
		t.Fatalf("%s: want %d %s, got %d %v", op, wantStatus, wantCode, status, out)
	}
	return out
}

func TestPartnerCentralBenefitsStage1CatalogsMatchModels(t *testing.T) {
	for _, c := range []struct {
		name  string
		ops   []string
		model *awsmodels.Model
		api   *pcbenJSONAPI
	}{
		{"partnercentralbenefits", pcbenOpNames(), awsmodels.PartnerCentralBenefitsModel(), pcbenAPI},
		{"partnercentralchannel", pcchanOpNames(), awsmodels.PartnerCentralChannelModel(), pcchanAPI},
		{"marketplacecommerceanalytics", mpcaOpNames(), awsmodels.MarketplaceCommerceAnalyticsModel(), mpcaAPI},
	} {
		if len(c.ops) != len(c.model.Operations) || len(c.api.handlers) != len(c.ops) {
			t.Fatalf("%s: catalog %d, model %d, handlers %d", c.name, len(c.ops), len(c.model.Operations), len(c.api.handlers))
		}
		for _, op := range c.ops {
			if _, ok := c.model.Operations[op]; !ok || c.api.handlers[op] == nil {
				t.Errorf("%s: %s is not in the model or has no handler", c.name, op)
			}
		}
	}
}

func pcbenOpNames() []string {
	var out []string
	for _, op := range pcbenOperations {
		out = append(out, op.Name)
	}
	return out
}

func TestPartnerCentralBenefitsStage1Routing(t *testing.T) {
	_, ts := newPcbenTestServer(t)
	out := pcbenOK(t, ts, pcbenAPI, "ListBenefits", `{"Catalog":"AWS"}`)
	if items, _ := out["BenefitSummaries"].([]any); len(items) != len(pcbenBenefits) {
		t.Fatalf("ListBenefits: %v", out)
	}

	// Partner Central Selling keeps its traffic.
	resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte(`{"Catalog":"AWS"}`), map[string]string{
		"Content-Type": "application/x-amz-json-1.0", "X-Amz-Target": "AWSPartnerCentralSelling.ListOpportunities",
	}, "partnercentral-selling")
	if body := mustBody(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "OpportunitySummaries") {
		t.Fatalf("selling ListOpportunities: %d %s", resp.StatusCode, body)
	}
	// A Benefits target signed for Selling is not served as Benefits.
	resp = signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte(`{"Catalog":"AWS"}`), map[string]string{
		"Content-Type": "application/x-amz-json-1.0", "X-Amz-Target": pcbenAPI.prefix + "ListBenefits",
	}, "partnercentral-selling")
	if body := mustBody(t, resp); strings.Contains(string(body), "BenefitSummaries") {
		t.Fatalf("selling-signed request was served as Benefits: %s", body)
	}

	// A chunked body of unknown length is refused.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/", io.MultiReader(strings.NewReader(`{}`)))
	req.Header.Set("X-Amz-Target", pcbenAPI.prefix+"ListBenefits")
	req.Host = "partnercentral-benefits.us-east-1.api.aws"
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("chunked body: %d", r.StatusCode)
	}

	big := `{"Catalog":"AWS","NextToken":"` + strings.Repeat("x", pcbenMaxBody) + `"}`
	pcbenFail(t, ts, pcbenAPI, "ListBenefits", big, http.StatusBadRequest, "ValidationException")
	e := pcbenFail(t, ts, pcbenAPI, "ListBenefits", `{"Catalog":"AWS","Nope":1}`, http.StatusBadRequest, "ValidationException")
	if e["Message"] == nil || e["Reason"] != "fieldValidationFailed" {
		t.Fatalf("unknown member error shape: %v", e)
	}
	pcbenFail(t, ts, pcbenAPI, "ListBenefits", `{"Catalog":"Nope"}`, http.StatusBadRequest, "ValidationException")
	pcbenFail(t, ts, pcbenAPI, "ListBenefits", `{"Catalog":"AWS","NextToken":"zz"}`, http.StatusBadRequest, "ValidationException")
}

// pcbenSettle makes every pending review due now.
func pcbenSettle(srv *Server) {
	st := srv.partnerCentralBenefits
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, a := range st.apps {
		a.reviewAt = time.Now().Add(-time.Second)
	}
}

func pcbenCreateApp(t *testing.T, ts *httptest.Server, token, extra string) string {
	t.Helper()
	out := pcbenOK(t, ts, pcbenAPI, "CreateBenefitApplication", `{"Catalog":"AWS","ClientToken":"`+token+
		`","BenefitIdentifier":"ben-poccredits0001","BenefitApplicationDetails":{"ProjectName":"p"}`+extra+`}`)
	id, _ := out["Id"].(string)
	if !strings.HasPrefix(id, "benappl-") || out["Revision"] != "1" {
		t.Fatalf("create: %v", out)
	}
	return id
}

func pcbenGet(t *testing.T, ts *httptest.Server, id string) map[string]any {
	t.Helper()
	return pcbenOK(t, ts, pcbenAPI, "GetBenefitApplication", `{"Catalog":"AWS","Identifier":"`+id+`"}`)
}

func TestPartnerCentralBenefitsStage1Lifecycle(t *testing.T) {
	srv, ts := newPcbenTestServer(t)
	id := pcbenCreateApp(t, ts, "tok-1", `,"PartnerContacts":[{"Email":"p@example.com"}]`)

	// The same ClientToken returns the same application.
	if again := pcbenCreateApp(t, ts, "tok-1", ""); again != id {
		t.Fatalf("idempotent create: %s vs %s", again, id)
	}
	pcbenFail(t, ts, pcbenAPI, "CreateBenefitApplication", `{"Catalog":"AWS","ClientToken":"tok-1","BenefitIdentifier":"ben-mdfcashfund001"}`, http.StatusConflict, "ConflictException")
	pcbenFail(t, ts, pcbenAPI, "CreateBenefitApplication", `{"Catalog":"AWS","ClientToken":"t2","BenefitIdentifier":"ben-legacyisv00001"}`, http.StatusConflict, "ConflictException")
	pcbenFail(t, ts, pcbenAPI, "CreateBenefitApplication", `{"Catalog":"AWS","ClientToken":"t3","BenefitIdentifier":"ben-zzzzzzzzzzzzzz"}`, http.StatusNotFound, "ResourceNotFoundException")
	pcbenFail(t, ts, pcbenAPI, "CreateBenefitApplication", `{"Catalog":"AWS","ClientToken":"t4","BenefitIdentifier":"ben-poccredits0001","FulfillmentTypes":["CASH"]}`, http.StatusBadRequest, "ValidationException")
	pcbenFail(t, ts, pcbenAPI, "CreateBenefitApplication", `{"Catalog":"AWS","ClientToken":"t5","BenefitIdentifier":"ben-poccredits0001","FileDetails":[{"FileURI":"s3://b/run.exe"}]}`, http.StatusBadRequest, "ValidationException")
	pcbenFail(t, ts, pcbenAPI, "GetBenefitApplication", `{"Catalog":"Sandbox","Identifier":"`+id+`"}`, http.StatusNotFound, "ResourceNotFoundException")

	// Submitting without the fields the benefit's schema requires fails.
	e := pcbenFail(t, ts, pcbenAPI, "SubmitBenefitApplication", `{"Catalog":"AWS","Identifier":"`+id+`"}`, http.StatusBadRequest, "ValidationException")
	if fields, _ := e["FieldList"].([]any); len(fields) != 1 || e["Reason"] != "BUSINESS_VALIDATION_FAILED" {
		t.Fatalf("missing details: %v", e)
	}
	schema := pcbenOK(t, ts, pcbenAPI, "GetBenefit", `{"Catalog":"AWS","Identifier":"ben-poccredits0001"}`)["BenefitRequestSchema"].(map[string]any)
	if req, _ := schema["required"].([]any); len(req) != 2 {
		t.Fatalf("schema: %v", schema)
	}

	// Updates need the current revision and keep the application a draft.
	pcbenFail(t, ts, pcbenAPI, "UpdateBenefitApplication", `{"Catalog":"AWS","ClientToken":"u1","Identifier":"`+id+`","Revision":"9"}`, http.StatusConflict, "ConflictException")
	up := pcbenOK(t, ts, pcbenAPI, "UpdateBenefitApplication", `{"Catalog":"AWS","ClientToken":"u1","Identifier":"`+id+`","Revision":"1","BenefitApplicationDetails":{"ProjectName":"p","CustomerName":"c"}}`)
	if up["Revision"] != "2" {
		t.Fatalf("update: %v", up)
	}
	// A retried update is not applied twice.
	if again := pcbenOK(t, ts, pcbenAPI, "UpdateBenefitApplication", `{"Catalog":"AWS","ClientToken":"u1","Identifier":"`+id+`","Revision":"1"}`); again["Revision"] != "2" {
		t.Fatalf("retried update: %v", again)
	}

	pcbenOK(t, ts, pcbenAPI, "SubmitBenefitApplication", `{"Catalog":"AWS","Identifier":"`+id+`"}`)
	if got := pcbenGet(t, ts, id); got["Status"] != "IN_REVIEW" {
		t.Fatalf("after submit: %v", got)
	}
	pcbenFail(t, ts, pcbenAPI, "UpdateBenefitApplication", `{"Catalog":"AWS","ClientToken":"u2","Identifier":"`+id+`","Revision":"3"}`, http.StatusConflict, "ConflictException")
	pcbenSettle(srv)
	got := pcbenGet(t, ts, id)
	if got["Status"] != "APPROVED" || got["Stage"] != "Approved" {
		t.Fatalf("after review: %v", got)
	}

	// Approval allocated the benefit.
	allocs := pcbenOK(t, ts, pcbenAPI, "ListBenefitAllocations", `{"Catalog":"AWS","BenefitApplicationIdentifiers":["`+id+`"]}`)["BenefitAllocationSummaries"].([]any)
	if len(allocs) != 1 {
		t.Fatalf("allocations: %v", allocs)
	}
	allocID := allocs[0].(map[string]any)["Id"].(string)
	alloc := pcbenOK(t, ts, pcbenAPI, "GetBenefitAllocation", `{"Catalog":"AWS","Identifier":"`+allocID+`"}`)
	credit, _ := alloc["FulfillmentDetail"].(map[string]any)["CreditDetails"].(map[string]any)
	if alloc["Status"] != "ACTIVE" || credit == nil || credit["AllocatedAmount"].(map[string]any)["Amount"] != "10000" {
		t.Fatalf("allocation: %v", alloc)
	}
	pcbenFail(t, ts, pcbenAPI, "GetBenefitAllocation", `{"Catalog":"AWS","Identifier":"benalloc-zzzzzzzzzzzzzz"}`, http.StatusNotFound, "ResourceNotFoundException")
	pcbenFail(t, ts, pcbenAPI, "CancelBenefitApplication", `{"Catalog":"AWS","ClientToken":"c1","Identifier":"`+id+`"}`, http.StatusConflict, "ConflictException")

	// Approved applications can be amended (with the current revision).
	rev := got["Revision"].(string)
	pcbenFail(t, ts, pcbenAPI, "AmendBenefitApplication", `{"Catalog":"AWS","ClientToken":"a1","Revision":"1","Identifier":"`+id+`","AmendmentReason":"r","Amendments":[{"FieldPath":"Name","NewValue":"n"}]}`, http.StatusConflict, "ConflictException")
	pcbenFail(t, ts, pcbenAPI, "AmendBenefitApplication", `{"Catalog":"AWS","ClientToken":"a1","Revision":"`+rev+`","Identifier":"`+id+`","AmendmentReason":"r","Amendments":[{"FieldPath":"Status","NewValue":"x"}]}`, http.StatusBadRequest, "ValidationException")
	pcbenOK(t, ts, pcbenAPI, "AmendBenefitApplication", `{"Catalog":"AWS","ClientToken":"a1","Revision":"`+rev+`","Identifier":"`+id+`","AmendmentReason":"r","Amendments":[{"FieldPath":"BenefitApplicationDetails.CustomerName","NewValue":"New Co"}]}`)
	if d := pcbenGet(t, ts, id)["BenefitApplicationDetails"].(map[string]any); d["CustomerName"] != "New Co" {
		t.Fatalf("amended details: %v", d)
	}
}

func TestPartnerCentralBenefitsStage1ReviewOutcomes(t *testing.T) {
	srv, ts := newPcbenTestServer(t)
	details := `,"BenefitApplicationDetails":{"ProjectName":"p","CustomerName":"c"}`

	// No partner contact: review asks for action; an amendment resubmits.
	id := pcbenCreateApp(t, ts, "n1", "")
	pcbenOK(t, ts, pcbenAPI, "UpdateBenefitApplication", `{"Catalog":"AWS","ClientToken":"u","Identifier":"`+id+`","Revision":"1"`+details+`}`)
	pcbenOK(t, ts, pcbenAPI, "SubmitBenefitApplication", `{"Catalog":"AWS","Identifier":"`+id+`"}`)
	pcbenSettle(srv)
	got := pcbenGet(t, ts, id)
	if got["Status"] != "ACTION_REQUIRED" || got["StatusReasonCode"] != "MISSING_PARTNER_CONTACT" {
		t.Fatalf("no contact: %v", got)
	}
	pcbenOK(t, ts, pcbenAPI, "UpdateBenefitApplication", `{"Catalog":"AWS","ClientToken":"u2","Identifier":"`+id+`","Revision":"`+got["Revision"].(string)+`","PartnerContacts":[{"Email":"p@example.com"}]}`)
	pcbenOK(t, ts, pcbenAPI, "SubmitBenefitApplication", `{"Catalog":"AWS","Identifier":"`+id+`"}`)
	pcbenSettle(srv)
	if got := pcbenGet(t, ts, id); got["Status"] != "APPROVED" {
		t.Fatalf("resubmitted: %v", got)
	}

	// Recall returns a submitted application to draft; cancel ends it.
	id2 := pcbenCreateApp(t, ts, "n2", `,"PartnerContacts":[{"Email":"p@example.com"}]`)
	pcbenFail(t, ts, pcbenAPI, "RecallBenefitApplication", `{"Catalog":"AWS","Identifier":"`+id2+`","Reason":"r"}`, http.StatusConflict, "ConflictException")
	pcbenOK(t, ts, pcbenAPI, "UpdateBenefitApplication", `{"Catalog":"AWS","ClientToken":"u3","Identifier":"`+id2+`","Revision":"1"`+details+`}`)
	pcbenOK(t, ts, pcbenAPI, "SubmitBenefitApplication", `{"Catalog":"AWS","Identifier":"`+id2+`"}`)
	pcbenOK(t, ts, pcbenAPI, "RecallBenefitApplication", `{"Catalog":"AWS","Identifier":"`+id2+`","Reason":"edit"}`)
	if got := pcbenGet(t, ts, id2); got["Status"] != "PENDING_SUBMISSION" || got["StatusReason"] != "edit" {
		t.Fatalf("recalled: %v", got)
	}
	pcbenOK(t, ts, pcbenAPI, "CancelBenefitApplication", `{"Catalog":"AWS","ClientToken":"c","Identifier":"`+id2+`","Reason":"done"}`)
	pcbenOK(t, ts, pcbenAPI, "CancelBenefitApplication", `{"Catalog":"AWS","ClientToken":"c","Identifier":"`+id2+`"}`)
	if got := pcbenGet(t, ts, id2); got["Status"] != "CANCELED" {
		t.Fatalf("canceled: %v", got)
	}
	pcbenFail(t, ts, pcbenAPI, "AssociateBenefitApplicationResource", `{"Catalog":"AWS","BenefitApplicationIdentifier":"`+id2+`","ResourceArn":"arn:aws:partnercentral:us-east-1:123456789012:catalog/AWS/opportunity/O1"}`, http.StatusConflict, "ConflictException")

	// Filters see statuses.
	list := pcbenOK(t, ts, pcbenAPI, "ListBenefitApplications", `{"Catalog":"AWS","Status":["CANCELED"]}`)["BenefitApplicationSummaries"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["Id"] != id2 {
		t.Fatalf("status filter: %v", list)
	}
}

func TestPartnerCentralBenefitsStage1ResourcesAndTags(t *testing.T) {
	_, ts := newPcbenTestServer(t)
	id := pcbenCreateApp(t, ts, "r1", "")
	opp := "arn:aws:partnercentral:us-east-1:123456789012:catalog/AWS/opportunity/O"
	for i := 0; i < pcbenMaxResources; i++ {
		pcbenOK(t, ts, pcbenAPI, "AssociateBenefitApplicationResource", `{"Catalog":"AWS","BenefitApplicationIdentifier":"`+id+`","ResourceArn":"`+opp+string(rune('a'+i))+`"}`)
	}
	pcbenFail(t, ts, pcbenAPI, "AssociateBenefitApplicationResource", `{"Catalog":"AWS","BenefitApplicationIdentifier":"`+id+`","ResourceArn":"`+opp+`z"}`, http.StatusPaymentRequired, "ServiceQuotaExceededException")
	list := pcbenOK(t, ts, pcbenAPI, "ListBenefitApplications", `{"Catalog":"AWS","AssociatedResourceArns":["`+opp+`c"]}`)["BenefitApplicationSummaries"].([]any)
	if len(list) != 1 {
		t.Fatalf("resource filter: %v", list)
	}
	out := pcbenOK(t, ts, pcbenAPI, "DisassociateBenefitApplicationResource", `{"Catalog":"AWS","BenefitApplicationIdentifier":"`+id+`","ResourceArn":"`+opp+`a"}`)
	if out["Revision"] != "12" {
		t.Fatalf("disassociate: %v", out)
	}
	pcbenFail(t, ts, pcbenAPI, "DisassociateBenefitApplicationResource", `{"Catalog":"AWS","BenefitApplicationIdentifier":"`+id+`","ResourceArn":"`+opp+`a"}`, http.StatusNotFound, "ResourceNotFoundException")

	arn := pcbenGet(t, ts, id)["Arn"].(string)
	pcbenOK(t, ts, pcbenAPI, "TagResource", `{"resourceArn":"`+arn+`","tags":[{"Key":"a","Value":"1"},{"Key":"b","Value":"2"}]}`)
	pcbenOK(t, ts, pcbenAPI, "UntagResource", `{"resourceArn":"`+arn+`","tagKeys":["a"]}`)
	tags := pcbenOK(t, ts, pcbenAPI, "ListTagsForResource", `{"resourceArn":"`+arn+`"}`)["tags"].([]any)
	if len(tags) != 1 || tags[0].(map[string]any)["Key"] != "b" {
		t.Fatalf("tags: %v", tags)
	}
	pcbenFail(t, ts, pcbenAPI, "TagResource", `{"resourceArn":"`+arn+`","tags":[{"Key":"aws:x","Value":"1"}]}`, http.StatusBadRequest, "ValidationException")
	pcbenFail(t, ts, pcbenAPI, "ListTagsForResource", `{"resourceArn":"arn:aws:partnercentral:us-east-1:123456789012:catalog/AWS/benefit-application/benappl-zzzzzzzzzzzzzz"}`, http.StatusNotFound, "ResourceNotFoundException")
	var many []string
	for i := 0; i < pcbenMaxTags; i++ {
		many = append(many, `{"Key":"k`+strings.Repeat("x", i%5)+string(rune('A'+i%26))+string(rune('a'+i/26))+`","Value":"v"}`)
	}
	pcbenFail(t, ts, pcbenAPI, "TagResource", `{"resourceArn":"`+arn+`","tags":[`+strings.Join(many, ",")+`]}`, http.StatusPaymentRequired, "ServiceQuotaExceededException")
}
