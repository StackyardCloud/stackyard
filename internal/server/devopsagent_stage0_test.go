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

func newDvoaTestServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	srv := New(Config{Addr: "127.0.0.1:0", AccessKey: testAccessKey, SecretKey: testSecretKey, LogLevel: "error"})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts
}

// dvoaCall sends an aidevops-signed request and decodes the JSON reply.
func dvoaCall(t *testing.T, ts *httptest.Server, method, path, body string) (int, map[string]any) {
	t.Helper()
	var raw []byte
	if body != "" {
		raw = []byte(body)
	}
	resp := signedRequestWithService(t, method, ts.URL+path, raw, map[string]string{"Content-Type": "application/json"}, "aidevops")
	data := mustBody(t, resp)
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("%s %s: not served by DevOps Agent (%d %s)", method, path, resp.StatusCode, data)
	}
	out := map[string]any{}
	if len(data) > 0 {
		if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
			t.Fatalf("%s %s: content type %q", method, path, ct)
		}
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatalf("%s %s: decode %q: %v", method, path, data, err)
		}
	}
	if code := resp.Header.Get("X-Amzn-ErrorType"); code != "" {
		out["__type"] = code
	}
	return resp.StatusCode, out
}

func dvoaOK(t *testing.T, ts *httptest.Server, method, path, body string) map[string]any {
	t.Helper()
	status, out := dvoaCall(t, ts, method, path, body)
	if status >= 300 {
		t.Fatalf("%s %s: %d %v", method, path, status, out)
	}
	return out
}

// dvoaFail expects want and returns the error code.
func dvoaFail(t *testing.T, ts *httptest.Server, method, path, body string, want int) string {
	t.Helper()
	status, out := dvoaCall(t, ts, method, path, body)
	if status != want {
		t.Fatalf("%s %s: want %d, got %d %v", method, path, want, status, out)
	}
	code, _ := out["__type"].(string)
	return code
}

func TestDevOpsAgentStage0CatalogMatchesModel(t *testing.T) {
	model := awsmodels.DevOpsAgentModel()
	if len(dvoaOperations) != 65 || len(model.Operations) != 65 {
		t.Fatalf("catalog %d, model %d", len(dvoaOperations), len(model.Operations))
	}
	for _, op := range dvoaOperations {
		if _, ok := model.Operations[op.Name]; !ok {
			t.Errorf("%s is not in the model", op.Name)
		}
		if dvoaHandlers[op.Name] == nil && op.Name != "SendMessage" {
			t.Errorf("%s has no handler", op.Name)
		}
		// Every route resolves to its own operation.
		path := strings.NewReplacer("{agentSpaceId}", "space", "{path+}", "dir/file.md", "{", "", "}", "").Replace(op.URI)
		if got, _, ok := dvoaRoute(op.Method, path); !ok || got.Name != op.Name {
			t.Errorf("%s %s routes to %q", op.Method, path, got.Name)
		}
	}
	if len(dvoaHandlers) != 64 {
		t.Fatalf("handlers %d", len(dvoaHandlers))
	}
}

func TestDevOpsAgentStage0EveryOperationIsClaimed(t *testing.T) {
	_, ts := newDvoaTestServer(t)
	for _, op := range dvoaOperations {
		path := strings.NewReplacer("{agentSpaceId}", "missing-space", "{resourceArn}", "arn%3Aaws%3Aaidevops%3Aus-east-1%3A123456789012%3Aagentspace%2Fnope",
			"{service}", "mcpserver", "{path+}", "docs/readme.md").Replace(op.URI)
		for strings.Contains(path, "{") {
			i, j := strings.Index(path, "{"), strings.Index(path, "}")
			path = path[:i] + "missing" + path[j+1:]
		}
		status, out := dvoaCall(t, ts, op.Method, path, "")
		if status == http.StatusOK && op.Name != "ListAssetTypes" && op.Name != "ListAgentSpaces" &&
			op.Name != "ListServices" && op.Name != "ListPrivateConnections" && op.Name != "GetAccountUsage" {
			t.Errorf("%s: unexpected success %v", op.Name, out)
		}
		if status >= 500 {
			t.Errorf("%s: %d %v", op.Name, status, out)
		}
	}
}

func TestDevOpsAgentStage0Routing(t *testing.T) {
	_, ts := newDvoaTestServer(t)
	dvoaOK(t, ts, http.MethodGet, "/asset/types", "")

	// Neighbours keep their traffic: DevOps Guru, CodeGuru Reviewer,
	// Profiler and Security, and EKS, all on paths DevOps Agent also uses
	// or near them.
	for _, c := range []struct {
		service, method, path, body, want string
		headers                           map[string]string
	}{
		{"devops-guru", http.MethodPost, "/", `{}`, "OpenReactiveInsights", map[string]string{
			"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "DevOpsGuru_20200331.DescribeAccountHealth"}},
		{"codeguru-reviewer", http.MethodGet, "/associations", "", "RepositoryAssociationSummaries", nil},
		{"codeguru-profiler", http.MethodGet, "/profilingGroups", "", "profilingGroup", nil},
		{"codeguru-security", http.MethodGet, "/scans", "", "summaries", nil},
		{"eks", http.MethodGet, "/clusters", "", "clusters", nil},
	} {
		var body []byte
		if c.body != "" {
			body = []byte(c.body)
		}
		resp := signedRequestWithService(t, c.method, ts.URL+c.path, body, c.headers, c.service)
		data := mustBody(t, resp)
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), c.want) {
			t.Errorf("%s %s %s: %d %s", c.service, c.method, c.path, resp.StatusCode, data)
		}
	}

	// A request signed for another service on a DevOps Agent path isn't ours.
	resp := signedRequestWithService(t, http.MethodGet, ts.URL+"/asset/types", nil, nil, "codeguru-reviewer")
	if data := mustBody(t, resp); strings.Contains(string(data), "runbook") {
		t.Fatalf("codeguru-reviewer request served as DevOps Agent: %s", data)
	}

	// A chunked body of unknown length is refused; so is an oversized one.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/agentspaces", io.MultiReader(strings.NewReader(`{}`)))
	req.Host = "cp.aidevops.us-east-1.api.aws"
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Body.Close()
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("chunked body: %d", r.StatusCode)
	}
	big := `{"name":"` + strings.Repeat("x", dvoaMaxBody) + `"}`
	if code := dvoaFail(t, ts, http.MethodPost, "/v1/agentspaces", big, http.StatusRequestEntityTooLarge); code != "ContentSizeExceededException" {
		t.Fatalf("oversized body: %s", code)
	}
	if code := dvoaFail(t, ts, http.MethodPost, "/v1/agentspaces", `{"name":"a","nope":1}`, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("unknown member: %s", code)
	}
	if code := dvoaFail(t, ts, http.MethodPost, "/v1/agentspaces/list?nextToken=zzz", "", http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("bad token: %s", code)
	}
}
