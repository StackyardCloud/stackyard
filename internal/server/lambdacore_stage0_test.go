package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// newLcoreTestServer starts a server whose Lambda Core, Web and MicroVMs
// stores settle after delay.
func newLcoreTestServer(t *testing.T, delay time.Duration) (*Server, *httptest.Server) {
	t.Helper()
	srv := New(Config{Addr: "127.0.0.1:0", AccessKey: testAccessKey, SecretKey: testSecretKey, LogLevel: "error"})
	srv.lcore.delay, srv.lweb.delay, srv.lmvm.delay = delay, delay, delay
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts
}

// lcoreCall sends a lambda-signed JSON request and decodes the reply.
func lcoreCall(t *testing.T, ts *httptest.Server, method, path, body string) (int, map[string]any, http.Header) {
	t.Helper()
	var raw []byte
	if body != "" {
		raw = []byte(body)
	}
	resp := lambdaRequest(t, ts, method, path, raw)
	data := mustBody(t, resp)
	out := map[string]any{}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatalf("%s %s: decode %q: %v", method, path, data, err)
		}
	}
	return resp.StatusCode, out, resp.Header
}

func lcoreOK(t *testing.T, ts *httptest.Server, method, path, body string, want int) map[string]any {
	t.Helper()
	status, out, _ := lcoreCall(t, ts, method, path, body)
	if status != want {
		t.Fatalf("%s %s: want %d, got %d %v", method, path, want, status, out)
	}
	return out
}

// lcoreFail expects wantStatus and returns the X-Amzn-ErrorType code.
func lcoreFail(t *testing.T, ts *httptest.Server, method, path, body string, wantStatus int) string {
	t.Helper()
	status, out, hdr := lcoreCall(t, ts, method, path, body)
	if status != wantStatus {
		t.Fatalf("%s %s: want %d, got %d %v", method, path, wantStatus, status, out)
	}
	if out["message"] == nil {
		t.Fatalf("%s %s: error without a message: %v", method, path, out)
	}
	return hdr.Get("X-Amzn-ErrorType")
}

func TestLambdaCoreStage0CatalogsMatchModels(t *testing.T) {
	for _, c := range []struct {
		name  string
		api   *lcoreAPI
		model *awsmodels.Model
	}{
		{"lambda-core", lcoreService, awsmodels.LambdaCoreModel()},
		{"lambda-web", lwebService, awsmodels.LambdaWebModel()},
		{"lambda-microvms", lmvmService, awsmodels.LambdaMicrovmsModel()},
	} {
		if len(c.api.ops) != len(c.model.Operations) || len(c.api.handlers) != len(c.api.ops) {
			t.Fatalf("%s: catalog %d, model %d, handlers %d", c.name, len(c.api.ops), len(c.model.Operations), len(c.api.handlers))
		}
		for _, op := range c.api.ops {
			if _, ok := c.model.Operations[op.Name]; !ok || c.api.handlers[op.Name] == nil {
				t.Errorf("%s: %s is not in the model or has no handler", c.name, op.Name)
			}
		}
	}
}

// TestLambdaCoreStage0RoutingKeepsLambdaTraffic proves both sides: Lambda's
// own operations still reach Lambda, and each new path reaches its service.
func TestLambdaCoreStage0RoutingKeepsLambdaTraffic(t *testing.T) {
	_, ts := newLcoreTestServer(t, 0)

	// Lambda: functions, versions, aliases, URLs, layers, event source mappings, tags.
	fn := lcoreOK(t, ts, http.MethodPost, "/2015-03-31/functions", `{"FunctionName":"route-fn","Role":"arn:aws:iam::123456789012:role/r","Runtime":"provided.al2","Handler":"bootstrap","Code":{"ZipFile":"c3RhY2t5YXJk"},"Tags":{"team":"core"}}`, http.StatusCreated)
	fnArn, _ := fn["FunctionArn"].(string)
	if !strings.Contains(fnArn, ":function:route-fn") {
		t.Fatalf("CreateFunction: %v", fn)
	}
	lcoreOK(t, ts, http.MethodGet, "/2015-03-31/functions/route-fn", "", http.StatusOK)
	lcoreOK(t, ts, http.MethodPost, "/2015-03-31/functions/route-fn/versions", `{}`, http.StatusCreated)
	lcoreOK(t, ts, http.MethodPost, "/2015-03-31/functions/route-fn/aliases", `{"Name":"live","FunctionVersion":"1"}`, http.StatusCreated)
	lcoreOK(t, ts, http.MethodGet, "/2015-03-31/functions/route-fn/aliases/live", "", http.StatusOK)
	lcoreOK(t, ts, http.MethodPost, "/2021-10-31/functions/route-fn/url", `{"AuthType":"NONE"}`, http.StatusCreated)
	lcoreOK(t, ts, http.MethodGet, "/2021-10-31/functions/route-fn/url", "", http.StatusOK)
	if out := lcoreOK(t, ts, http.MethodGet, "/2018-10-31/layers", "", http.StatusOK); out["Layers"] == nil {
		t.Fatalf("ListLayers: %v", out)
	}
	if out := lcoreOK(t, ts, http.MethodGet, "/2015-03-31/event-source-mappings", "", http.StatusOK); out["EventSourceMappings"] == nil {
		t.Fatalf("ListEventSourceMappings: %v", out)
	}
	tags := lcoreOK(t, ts, http.MethodGet, "/2017-03-31/tags/"+url.PathEscape(fnArn), "", http.StatusOK)
	if got, _ := tags["Tags"].(map[string]any); got["team"] != "core" {
		t.Fatalf("Lambda ListTags on a function: %v", tags)
	}

	// New services: each prefix reaches its own service.
	if out := lcoreOK(t, ts, http.MethodGet, "/2026-04-04/network-connectors", "", http.StatusOK); out["NetworkConnectors"] == nil {
		t.Fatalf("ListNetworkConnectors: %v", out)
	}
	if out := lcoreOK(t, ts, http.MethodGet, "/2026-10-01/runtimes", "", http.StatusOK); out["Items"] == nil {
		t.Fatalf("ListRuntimes: %v", out)
	}
	if out := lcoreOK(t, ts, http.MethodGet, "/2025-03-07/web-account-settings", "", http.StatusOK); out["accountQuotas"] == nil {
		t.Fatalf("GetWebAccountSettings: %v", out)
	}
	if out := lcoreOK(t, ts, http.MethodPost, "/2025-03-07/web-functions", `{}`, http.StatusOK); out["functions"] == nil {
		t.Fatalf("ListWebFunctions: %v", out)
	}
	if out := lcoreOK(t, ts, http.MethodGet, "/2025-09-09/managed-microvm-images", "", http.StatusOK); out["items"] == nil {
		t.Fatalf("ListManagedMicrovmImages: %v", out)
	}
	if out := lcoreOK(t, ts, http.MethodGet, "/2025-09-09/microvms", "", http.StatusOK); out["items"] == nil {
		t.Fatalf("ListMicrovms: %v", out)
	}

	// Lambda's tag path: microvm-image and network-connector ARNs go to MicroVMs.
	imageArn := "arn:aws:lambda:us-east-1:123456789012:microvm-image:nope"
	if code := lcoreFail(t, ts, http.MethodGet, "/2017-03-31/tags/"+url.PathEscape(imageArn), "", http.StatusNotFound); code != "ResourceNotFoundException" {
		t.Fatalf("ListTags on a microvm image: %s", code)
	}
	lcoreOK(t, ts, http.MethodPost, "/2026-04-04/network-connectors", lcoreConnectorBody("route-nc", ""), http.StatusAccepted)
	ncArn := "arn:aws:lambda:us-east-1:123456789012:network-connector:route-nc"
	lcoreOK(t, ts, http.MethodPost, "/2017-03-31/tags/"+url.PathEscape(ncArn), `{"Tags":{"env":"dev"}}`, http.StatusNoContent)
	if out := lcoreOK(t, ts, http.MethodGet, "/2017-03-31/tags/"+ncArn, "", http.StatusOK); out["Tags"].(map[string]any)["env"] != "dev" {
		t.Fatalf("ListTags on a network connector: %v", out)
	}

	// Signed for another service: never served by the new routers.
	for _, path := range []string{"/2025-09-09/microvms", "/2026-10-01/runtimes", "/2025-03-07/web-account-settings"} {
		resp := signedRequestWithService(t, http.MethodGet, ts.URL+path, nil, nil, "s3")
		body := string(mustBody(t, resp))
		if strings.Contains(body, `"items"`) || strings.Contains(body, `"Items"`) || strings.Contains(body, "accountQuotas") {
			t.Fatalf("s3-signed %s was served by a Lambda service: %s", path, body)
		}
	}

	// A chunked body of unknown length is refused.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/2026-10-01/runtimes", io.MultiReader(strings.NewReader(`{"Name":"rt"}`)))
	req.Host = "lambda.us-east-1.amazonaws.com"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("chunked body: %d", resp.StatusCode)
	}
}

func TestLambdaCoreStage0PathClaims(t *testing.T) {
	for path, want := range map[string]string{
		"/2017-03-31/tags/arn%3Aaws%3Alambda%3Aus-east-1%3A123456789012%3Amicrovm-image%3Ax":     "microvm-image",
		"/2017-03-31/tags/arn:aws:lambda:us-east-1:123456789012:network-connector:x":             "network-connector",
		"/2017-03-31/tags/arn:aws:lambda:us-east-1:123456789012:function:x":                      "",
		"/2017-03-31/tags/arn:aws:lambda:us-east-1:123456789012:layer:x":                         "",
		"/2017-03-31/tags/arn:aws:lambda:us-east-1:123456789012:capacity-provider:x":             "",
		"/2017-03-31/tags/arn:aws:lambda:us-east-1:123456789012:microvm-image:x/extra":           "",
		"/2015-03-31/functions/arn:aws:lambda:us-east-1:123456789012:microvm-image:x":            "",
		"/2017-03-31/tags/arn:aws:lambda:us-east-1:123456789012:event-source-mapping:microvm-im": "",
	} {
		if got := lmvmTaggedType(path); got != want {
			t.Errorf("lmvmTaggedType(%s) = %q, want %q", path, got, want)
		}
	}
	for path, want := range map[string]bool{
		"/2026-10-01/runtimes":           true,
		"/2026-10-01/runtimes/x":         true,
		"/2026-10-01/runtimesx":          false,
		"/2015-03-31/functions":          false,
		"/2025-03-07/web-functions/a/b":  true,
		"/2025-03-07/web-functionsplus":  false,
		"/2026-04-04/network-connectors": true,
	} {
		got := lcoreHasPrefix(path, "/2026-04-04/network-connectors", "/2026-10-01/runtimes", "/2025-03-07/web-functions")
		if got != want {
			t.Errorf("lcoreHasPrefix(%s) = %v, want %v", path, got, want)
		}
	}
}

func lcoreConnectorBody(name, types string) string {
	assoc := ""
	if types != "" {
		assoc = `,"AssociatedComputeResourceTypes":["` + types + `"]`
	}
	return `{"Name":"` + name + `","Configuration":{"VpcEgressConfiguration":{"SubnetIds":["subnet-0abc"],"SecurityGroupIds":["sg-0abc"]` + assoc + `}}}`
}
