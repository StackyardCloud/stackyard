package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

func newWsdmTestServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	srv := New(Config{Addr: "127.0.0.1:0", AccessKey: testAccessKey, SecretKey: testSecretKey, LogLevel: "error"})
	srv.wisdom.delay, srv.qapps.delay = 0, 0
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts
}

// wsdmCall sends a request signed for service and decodes the JSON reply.
func wsdmCall(t *testing.T, ts *httptest.Server, service, method, path, body string, headers map[string]string) (int, map[string]any, http.Header) {
	t.Helper()
	var raw []byte
	if body != "" {
		raw = []byte(body)
	}
	resp := signedRequestWithService(t, method, ts.URL+path, raw, headers, service)
	data := mustBody(t, resp)
	out := map[string]any{}
	if len(strings.TrimSpace(string(data))) > 0 {
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatalf("%s %s: decode %q: %v", method, path, data, err)
		}
	}
	return resp.StatusCode, out, resp.Header
}

func wsdmOK(t *testing.T, ts *httptest.Server, method, path, body string, want int) map[string]any {
	t.Helper()
	status, out, _ := wsdmCall(t, ts, "wisdom", method, path, body, nil)
	if status != want {
		t.Fatalf("%s %s: want %d, got %d %v", method, path, want, status, out)
	}
	return out
}

// wsdmFail expects wantStatus and returns the X-Amzn-ErrorType code.
func wsdmFail(t *testing.T, ts *httptest.Server, method, path, body string, wantStatus int) string {
	t.Helper()
	status, out, hdr := wsdmCall(t, ts, "wisdom", method, path, body, nil)
	if status != wantStatus || out["message"] == nil {
		t.Fatalf("%s %s: want %d with a message, got %d %v", method, path, wantStatus, status, out)
	}
	return hdr.Get("X-Amzn-ErrorType")
}

func TestWisdomStage0CatalogsMatchModels(t *testing.T) {
	for _, c := range []struct {
		api   *wsdmAPI
		model *awsmodels.Model
		want  int
	}{{wisdomAPI, awsmodels.WisdomModel(), 41}, {qappsAPI, awsmodels.QAppsModel(), 35}} {
		if len(c.api.ops) != c.want || len(c.model.Operations) != c.want || len(c.api.handlers) != c.want {
			t.Fatalf("%s: catalog %d, model %d, handlers %d", c.api.signing, len(c.api.ops), len(c.model.Operations), len(c.api.handlers))
		}
		for _, op := range c.api.ops {
			if _, ok := c.model.Operations[op.Name]; !ok || c.api.handlers[op.Name] == nil {
				t.Errorf("%s: %s is not in the model or has no handler", c.api.signing, op.Name)
			}
		}
	}
}

// TestWisdomStage0RoutingKeepsNeighbourTraffic: Wisdom claims only
// wisdom-signed requests on its exact paths (qconnect-only paths fall
// through), Q Apps only qapps-signed ones, and Q Business and other /tags
// users keep their traffic.
func TestWisdomStage0RoutingKeepsNeighbourTraffic(t *testing.T) {
	_, ts := newWsdmTestServer(t)

	if out := wsdmOK(t, ts, http.MethodGet, "/assistants", "", http.StatusOK); out["assistantSummaries"] == nil {
		t.Fatalf("ListAssistants: %v", out)
	}
	// An Amazon Q in Connect path, signed wisdom, is not served by Wisdom.
	resp := signedRequestWithService(t, http.MethodGet, ts.URL+"/assistants/11111111-2222-4333-8444-555555555555/aiagents", nil, nil, "wisdom")
	if body := string(mustBody(t, resp)); strings.Contains(body, "Assistant 11111111") || strings.Contains(body, "aiAgentSummaries") {
		t.Fatalf("qconnect path was served by Wisdom: %d %s", resp.StatusCode, body)
	}
	// Q Business keeps its applications.
	status, out, _ := wsdmCall(t, ts, "qbusiness", http.MethodGet, "/applications", "", nil)
	if status != http.StatusOK || out["applications"] == nil {
		t.Fatalf("Q Business ListApplications: %d %v", status, out)
	}
	// CodeGuru Security keeps /tags.
	status, out, _ = wsdmCall(t, ts, "codeguru-security", http.MethodGet, "/tags/arn:aws:codeguru-security:us-east-1:123456789012:scans/x", "", nil)
	if status == http.StatusOK || out["resourceName"] != nil {
		t.Fatalf("codeguru-security /tags reached Wisdom: %d %v", status, out)
	}
	// Q Apps answers qapps-signed calls only.
	status, out, _ = wsdmCall(t, ts, "qapps", http.MethodGet, "/apps.list", "", map[string]string{"instance-id": "app-000001"})
	if status != http.StatusOK || out["apps"] == nil {
		t.Fatalf("ListQApps: %d %v", status, out)
	}
	status, _, _ = wsdmCall(t, ts, "qbusiness", http.MethodGet, "/apps.list", "", map[string]string{"instance-id": "app-000001"})
	if status == http.StatusOK {
		t.Fatalf("qbusiness-signed /apps.list was served as Q Apps")
	}

	// A chunked body of unknown length is refused.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/assistants", io.MultiReader(strings.NewReader(`{"name":"a","type":"AGENT"}`)))
	req.Host = "wisdom.us-east-1.amazonaws.com"
	r2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	if r2.StatusCode != http.StatusBadRequest {
		t.Fatalf("chunked body: %d", r2.StatusCode)
	}
}
