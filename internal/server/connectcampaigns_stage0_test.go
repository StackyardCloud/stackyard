package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// ccmpCatalogCheck proves a catalog matches its model and every URI template
// routes back to its own operation.
func ccmpCatalogCheck(t *testing.T, name string, ops []ccmpRESTOp, model *awsmodels.Model, handled func(string) bool) {
	t.Helper()
	if len(ops) != len(model.Operations) {
		t.Fatalf("%s: catalog has %d operations, model %d", name, len(ops), len(model.Operations))
	}
	fill := strings.NewReplacer("{", "x", "}", "")
	for _, op := range ops {
		if _, ok := model.Operations[op.Name]; !ok {
			t.Errorf("%s: %s is not in the model", name, op.Name)
		}
		if !handled(op.Name) {
			t.Errorf("%s: %s has no handler", name, op.Name)
		}
		if got, _, _ := ccmpRoute(ops, op.Method, fill.Replace(op.URI)); got.Name != op.Name {
			t.Errorf("%s: %s %s routes to %q", name, op.Method, op.URI, got.Name)
		}
	}
}

func TestConnectCampaignsStage0CatalogsMatchModels(t *testing.T) {
	ccmpCatalogCheck(t, "v1", connectCampaignsOperations, awsmodels.ConnectCampaignsModel(), func(n string) bool { return ccmpV1Handlers[n] != nil })
	ccmpCatalogCheck(t, "v2", connectCampaignsV2Operations, awsmodels.ConnectCampaignsV2Model(), func(n string) bool { return ccmp2Handlers[n] != nil })
}

func ccmpDo(t *testing.T, ts *httptest.Server, method, path, body string) (int, map[string]any) {
	t.Helper()
	return cnxDo(t, ts, "connect-campaigns", method, path, body, nil)
}

func ccmpOK(t *testing.T, ts *httptest.Server, method, path, body string) map[string]any {
	t.Helper()
	status, out := ccmpDo(t, ts, method, path, body)
	if status != http.StatusOK {
		t.Fatalf("%s %s: %d %v", method, path, status, out)
	}
	return out
}

func ccmpFail(t *testing.T, ts *httptest.Server, method, path, body string, want int, code string) map[string]any {
	t.Helper()
	status, out := ccmpDo(t, ts, method, path, body)
	if msg, _ := out["message"].(string); status != want || out["xAmzErrorType"] != code || msg == "" {
		t.Fatalf("%s %s: want %d %s with a message, got %d %v", method, path, want, code, status, out)
	}
	return out
}

// Outbound Campaigns v1 and v2 share a signing name and are split by path;
// Connect, Connect Cases, Contact Lens and Participant keep their traffic.
func TestConnectCampaignsStage0Routing(t *testing.T) {
	_, ts := newConnectTestServer(t)
	if out := ccmpOK(t, ts, http.MethodPost, "/campaigns-summary", `{}`); out["campaignSummaryList"] == nil {
		t.Fatalf("v1 list: %v", out)
	}
	if out := ccmpOK(t, ts, http.MethodPost, "/v2/campaigns-summary", `{}`); out["campaignSummaryList"] == nil {
		t.Fatalf("v2 list: %v", out)
	}
	ccmpFail(t, ts, http.MethodGet, "/instance", "", http.StatusNotFound, "UnknownOperationException")
	ccmpFail(t, ts, http.MethodGet, "/v2/campaigns-summary", "", http.StatusNotFound, "UnknownOperationException")
	ccmpFail(t, ts, http.MethodPost, "/campaigns-summary", `{"maxResults":500}`, http.StatusBadRequest, "ValidationException")
	ccmpFail(t, ts, http.MethodPost, "/campaigns-summary", `{"maxResults":`, http.StatusBadRequest, "ValidationException")
	ccmpFail(t, ts, http.MethodDelete, "/v2/campaigns/c1/channel-subtype-config?channelSubtype=FAX", "", http.StatusBadRequest, "ValidationException")
	ccmpFail(t, ts, http.MethodDelete, "/v2/campaigns/c1/channel-subtype-config", "", http.StatusBadRequest, "ValidationException")

	// Connect keeps its own paths and the campaigns paths signed for it.
	if status, out := cnxDo(t, ts, "connect", http.MethodGet, "/instance", "", nil); status != http.StatusOK || out["InstanceSummaryList"] == nil {
		t.Fatalf("connect ListInstances: %d %v", status, out)
	}
	if status, out := cnxDo(t, ts, "connect", http.MethodPost, "/campaigns-summary", "{}", nil); status == http.StatusOK || out["xAmzErrorType"] != nil {
		t.Fatalf("connect-signed campaigns path reached campaigns: %d %v", status, out)
	}
	if status, out := cnxDo(t, ts, "cases", http.MethodPost, "/domains-list", "", nil); status != http.StatusOK || out["domains"] == nil {
		t.Fatalf("cases ListDomains: %d %v", status, out)
	}
	if status, out := cnxDo(t, ts, "connect", http.MethodPost, cnlPath, `{"InstanceId":"instance-000001","ContactId":"nope"}`, nil); status != http.StatusNotFound || out["__type"] != "ResourceNotFoundException" {
		t.Fatalf("contact lens: %d %v", status, out)
	}
	contact, conn := cnpStartChat(t, ts, "hello")
	if contact == "" || conn == "" {
		t.Fatal("participant chat did not start")
	}

	// Each version's router leaves the other's paths alone, whatever the order.
	srv, _ := newConnectTestServer(t)
	for _, c := range []struct {
		path   string
		v1, v2 bool
	}{{"/campaigns-summary", true, false}, {"/v2/campaigns-summary", false, true}} {
		req := httptest.NewRequest(http.MethodPost, c.path, strings.NewReader(`{}`))
		req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=x/20260101/us-east-1/connect-campaigns/aws4_request, SignedHeaders=host, Signature=00")
		if got := srv.handleConnectCampaignsRESTRouter(httptest.NewRecorder(), req); got != c.v1 {
			t.Errorf("v1 router claims %s: %v", c.path, got)
		}
		if got := srv.handleConnectCampaignsV2RESTRouter(httptest.NewRecorder(), req); got != c.v2 {
			t.Errorf("v2 router claims %s: %v", c.path, got)
		}
	}

	// A chunked body is refused on both versions.
	for _, path := range []string{"/campaigns", "/v2/campaigns"} {
		req, _ := http.NewRequest(http.MethodPut, ts.URL+path, io.MultiReader(strings.NewReader(`{}`)))
		req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=x/20260101/us-east-1/connect-campaigns/aws4_request, SignedHeaders=host, Signature=00")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s chunked: %d", path, resp.StatusCode)
		}
	}
}
