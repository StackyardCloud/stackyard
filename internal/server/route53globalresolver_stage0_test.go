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

func newR53grTestServer(t *testing.T, delay time.Duration) (*Server, *httptest.Server) {
	t.Helper()
	srv := New(Config{Addr: "127.0.0.1:0", AccessKey: testAccessKey, SecretKey: testSecretKey, LogLevel: "error"})
	srv.r53gr.delay = delay
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts
}

// r53grCall sends a route53globalresolver-signed request and decodes the reply.
func r53grCall(t *testing.T, ts *httptest.Server, method, path, body string) (int, map[string]any, http.Header) {
	t.Helper()
	var raw []byte
	headers := map[string]string{}
	if body != "" {
		raw = []byte(body)
		headers["Content-Type"] = "application/json"
	}
	resp := signedRequestWithService(t, method, ts.URL+path, raw, headers, r53grSigningName)
	data := mustBody(t, resp)
	out := map[string]any{}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatalf("%s %s: decode %q: %v", method, path, data, err)
		}
	}
	return resp.StatusCode, out, resp.Header
}

func r53grOK(t *testing.T, ts *httptest.Server, method, path, body string) map[string]any {
	t.Helper()
	status, out, _ := r53grCall(t, ts, method, path, body)
	if status != http.StatusOK {
		t.Fatalf("%s %s: want 200, got %d %v", method, path, status, out)
	}
	return out
}

// r53grFail expects status and returns the X-Amzn-ErrorType code.
func r53grFail(t *testing.T, ts *httptest.Server, method, path, body string, status int) string {
	t.Helper()
	got, out, hdr := r53grCall(t, ts, method, path, body)
	if got != status {
		t.Fatalf("%s %s: want %d, got %d %v", method, path, status, got, out)
	}
	if out["message"] == nil {
		t.Fatalf("%s %s: error without a message: %v", method, path, out)
	}
	return hdr.Get("X-Amzn-ErrorType")
}

func TestRoute53GlobalResolverStage0CatalogMatchesModel(t *testing.T) {
	model := awsmodels.Route53GlobalResolverModel()
	if len(r53grOperations) != len(model.Operations) || len(r53grHandlers) != len(r53grOperations) || len(r53grOperations) != 53 {
		t.Fatalf("catalog %d, model %d, handlers %d", len(r53grOperations), len(model.Operations), len(r53grHandlers))
	}
	for _, op := range r53grOperations {
		if _, ok := model.Operations[op.Name]; !ok || r53grHandlers[op.Name] == nil {
			t.Errorf("%s is not in the model or has no handler", op.Name)
		}
	}
}

func TestRoute53GlobalResolverStage0Match(t *testing.T) {
	for _, c := range []struct{ method, path, op, param, value string }{
		{"GET", "/global-resolver", "ListGlobalResolvers", "", ""},
		{"GET", "/global-resolver/gr-1", "GetGlobalResolver", "globalResolverId", "gr-1"},
		{"GET", "/tokens/dns-view/dv-1", "ListAccessTokens", "dnsViewId", "dv-1"},
		{"GET", "/tokens/at-1", "GetAccessToken", "accessTokenId", "at-1"},
		{"PATCH", "/dns-views/dv-1/disable", "DisableDNSView", "dnsViewId", "dv-1"},
		{"POST", "/firewall-rules/batch-create", "BatchCreateFirewallRule", "", ""},
		{"DELETE", "/hosted-zone-associations/hosted-zone/Z1/resource-arn/arn%3Aaws%3Aroute53globalresolver%3A%3A1%3Adns-view/dv-1", "DisassociateHostedZone", "resourceArn", "arn:aws:route53globalresolver::1:dns-view/dv-1"},
	} {
		op, params := r53grMatch(c.method, c.path)
		if op == nil || op.Name != c.op || (c.param != "" && params[c.param] != c.value) {
			t.Errorf("%s %s: got %v %v", c.method, c.path, op, params)
		}
	}
	if op, _ := r53grMatch("DELETE", "/hosted-zone-associations/hosted-zone/Z1/resource-arn"); op != nil {
		t.Errorf("greedy label matched an empty remainder: %v", op)
	}
}

// TestRoute53GlobalResolverStage0RoutingKeepsNeighbours proves Route 53,
// Route 53 Resolver, Route 53 Profiles, Route 53 Domains and Network Manager
// keep their traffic, and generic paths signed for others never reach here.
func TestRoute53GlobalResolverStage0RoutingKeepsNeighbours(t *testing.T) {
	_, ts := newR53grTestServer(t, 0)
	send := func(service, method, path, target, body string) (int, string) {
		t.Helper()
		headers := map[string]string{}
		if target != "" {
			headers["X-Amz-Target"] = target
			headers["Content-Type"] = "application/x-amz-json-1.1"
		}
		var raw []byte
		if body != "" {
			raw = []byte(body)
		}
		resp := signedRequestWithService(t, method, ts.URL+path, raw, headers, service)
		return resp.StatusCode, string(mustBody(t, resp))
	}
	for _, c := range []struct{ service, method, path, target, body, want string }{
		{"route53", "GET", "/2013-04-01/hostedzone", "", "", "ListHostedZonesResponse"},
		{"route53resolver", "POST", "/", "Route53Resolver.ListResolverEndpoints", "{}", "ResolverEndpoints"},
		{"route53profiles", "GET", "/profiles", "", "", "ProfileSummaries"},
		{"route53domains", "POST", "/", "Route53Domains_v20140515.ListDomains", "{}", "Domains"},
		{"networkmanager", "GET", "/global-networks", "", "", "GlobalNetworks"},
		{r53grSigningName, "GET", "/global-resolver", "", "", "globalResolvers"},
	} {
		status, body := send(c.service, c.method, c.path, c.target, c.body)
		if status != http.StatusOK || !strings.Contains(body, c.want) {
			t.Errorf("%s %s %s: %d %s", c.service, c.method, c.path, status, body)
		}
	}
	// Generic paths signed for other services are never served here.
	for _, path := range []string{"/global-resolver", "/get-all-tags", "/tokens/x"} {
		if _, body := send("s3", "GET", path, "", ""); strings.Contains(body, "globalResolvers") || strings.Contains(body, "UnknownOperationException") {
			t.Errorf("s3-signed %s reached Route 53 Global Resolver: %s", path, body)
		}
	}
	// A Route 53 path signed for this service stays here.
	if code := r53grFail(t, ts, "GET", "/2013-04-01/hostedzone", "", http.StatusNotFound); code != "UnknownOperationException" {
		t.Errorf("route53 path signed for route53globalresolver: %s", code)
	}
	// A chunked body of unknown length is refused.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/global-resolver", io.MultiReader(strings.NewReader(`{"name":"x"}`)))
	req.Host = "route53globalresolver.us-east-2.api.aws"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("chunked body: %d", resp.StatusCode)
	}
}
