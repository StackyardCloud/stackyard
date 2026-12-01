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

func newCtmTestServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	srv := New(Config{Addr: "127.0.0.1:0", AccessKey: testAccessKey, SecretKey: testSecretKey, LogLevel: "error"})
	srv.continuum.delay = 0
	srv.networkSecurityManager.delay = 0
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts
}

// ctmCall sends a signed REST JSON request and decodes the reply.
func ctmCall(t *testing.T, ts *httptest.Server, signing, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	resp := signedRequestWithService(t, method, ts.URL+path, raw, map[string]string{"Content-Type": "application/json"}, signing)
	data := mustBody(t, resp)
	out := map[string]any{}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatalf("%s %s: decode %q: %v", method, path, data, err)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
			t.Fatalf("%s %s: content type %q", method, path, ct)
		}
	}
	if resp.StatusCode >= 400 {
		out["__code"] = resp.Header.Get("X-Amzn-ErrorType")
	}
	return resp.StatusCode, out
}

func ctmOK(t *testing.T, ts *httptest.Server, method, path string, body any, want int) map[string]any {
	t.Helper()
	status, out := ctmCall(t, ts, "continuum", method, path, body)
	if status != want {
		t.Fatalf("%s %s: want %d, got %d %v", method, path, want, status, out)
	}
	return out
}

func ctmFail(t *testing.T, ts *httptest.Server, method, path string, body any, want int) string {
	t.Helper()
	status, out := ctmCall(t, ts, "continuum", method, path, body)
	if status != want {
		t.Fatalf("%s %s: want %d, got %d %v", method, path, want, status, out)
	}
	if _, ok := out["message"].(string); !ok {
		t.Fatalf("%s %s: error without message: %v", method, path, out)
	}
	code, _ := out["__code"].(string)
	return code
}

func TestContinuumStage0CatalogsMatchModels(t *testing.T) {
	for _, c := range []struct {
		name     string
		ops      []ctmOp
		model    *awsmodels.Model
		handlers map[string]ctmHandler
	}{
		{"continuum", ctmOperations, awsmodels.ContinuumModel(), ctmHandlers},
		{"networksecuritymanager", nsmOperations, awsmodels.NetworkSecurityManagerModel(), nsmHandlers},
	} {
		if len(c.ops) != len(c.model.Operations) || len(c.handlers) != len(c.ops) {
			t.Fatalf("%s: catalog %d, model %d, handlers %d", c.name, len(c.ops), len(c.model.Operations), len(c.handlers))
		}
		for _, op := range c.ops {
			if _, ok := c.model.Operations[op.Name]; !ok || c.handlers[op.Name] == nil {
				t.Errorf("%s: %s is not in the model or has no handler", c.name, op.Name)
			}
		}
	}
}

func TestContinuumStage0Routing(t *testing.T) {
	_, ts := newCtmTestServer(t)
	out := ctmOK(t, ts, http.MethodGet, "/environments", nil, http.StatusOK)
	if _, ok := out["items"].([]any); !ok {
		t.Fatalf("ListEnvironments: %v", out)
	}

	// CodeGuru Security keeps its REST traffic.
	status, cgs := ctmCall(t, ts, "codeguru-security", http.MethodGet, "/scans", nil)
	if status != http.StatusOK || cgs["summaries"] == nil {
		t.Fatalf("codeguru-security ListScans: %d %v", status, cgs)
	}
	// CodeCommit keeps its JSON traffic.
	resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte(`{}`), map[string]string{
		"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "CodeCommit_20150413.ListRepositories",
	}, "codecommit")
	if body := mustBody(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "repositories") {
		t.Fatalf("codecommit ListRepositories: %d %s", resp.StatusCode, body)
	}
	// Signed for another service: never served as Continuum.
	resp = signedRequestWithService(t, http.MethodGet, ts.URL+"/environments", nil, nil, "s3")
	if body := mustBody(t, resp); strings.Contains(string(body), `"items"`) {
		t.Fatalf("s3-signed request was served as Continuum: %s", body)
	}

	// A chunked body of unknown length is refused.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/environments", io.MultiReader(strings.NewReader(`{}`)))
	req.Host = "continuum.us-east-1.amazonaws.com"
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("chunked body: %d", r.StatusCode)
	}

	// Oversized bodies, unknown members, bad tokens and unknown routes.
	big := map[string]any{"name": strings.Repeat("x", ctmMaxBody)}
	if code := ctmFail(t, ts, http.MethodPost, "/environments", big, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("oversized body: %s", code)
	}
	if code := ctmFail(t, ts, http.MethodPost, "/environments", map[string]any{"name": "a", "nope": 1}, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("unknown member: %s", code)
	}
	if code := ctmFail(t, ts, http.MethodGet, "/environments?nextToken=zzz", nil, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("bad token: %s", code)
	}
	if code := ctmFail(t, ts, http.MethodGet, "/environments?maxResults=1000", nil, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("maxResults out of range: %s", code)
	}
	if code := ctmFail(t, ts, http.MethodGet, "/nowhere", nil, http.StatusNotFound); code != "UnknownOperationException" {
		t.Fatalf("unknown route: %s", code)
	}
}
