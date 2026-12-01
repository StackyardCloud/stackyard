package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func nsmOK(t *testing.T, ts *httptest.Server, method, path string, body any, want int) map[string]any {
	t.Helper()
	status, out := ctmCall(t, ts, "network-security-manager", method, path, body)
	if status != want {
		t.Fatalf("%s %s: want %d, got %d %v", method, path, want, status, out)
	}
	return out
}

func nsmFail(t *testing.T, ts *httptest.Server, method, path string, body any, want int) map[string]any {
	t.Helper()
	status, out := ctmCall(t, ts, "network-security-manager", method, path, body)
	if status != want {
		t.Fatalf("%s %s: want %d, got %d %v", method, path, want, status, out)
	}
	if _, ok := out["message"].(string); !ok {
		t.Fatalf("%s %s: error without message: %v", method, path, out)
	}
	return out
}

func TestNetworkSecurityManagerStage0Routing(t *testing.T) {
	_, ts := newCtmTestServer(t)
	if out := nsmOK(t, ts, http.MethodGet, "/scopes", nil, http.StatusOK); out["scopes"] == nil {
		t.Fatalf("ListScopes: %v", out)
	}

	// Network Firewall keeps its JSON traffic.
	resp := networkFirewallRequest(t, ts, "ListFirewallPolicies", `{}`)
	if body := mustBody(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "FirewallPolicies") {
		t.Fatalf("network-firewall ListFirewallPolicies: %d %s", resp.StatusCode, body)
	}
	// Firewall Manager keeps its JSON traffic.
	resp = signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte(`{}`), map[string]string{
		"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "AWSFMS_20180101.ListPolicies",
	}, "fms")
	if body := mustBody(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "PolicyList") {
		t.Fatalf("fms ListPolicies: %d %s", resp.StatusCode, body)
	}
	// EC2 keeps its query traffic.
	resp = signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte("Action=DescribeVpcs&Version=2016-11-15"), map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
	}, "ec2")
	if body := mustBody(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "DescribeVpcsResponse") {
		t.Fatalf("ec2 DescribeVpcs: %d %s", resp.StatusCode, body)
	}
	// NSM paths signed for another service are never served as NSM.
	resp = signedRequestWithService(t, http.MethodGet, ts.URL+"/policies", nil, nil, "network-firewall")
	if body := mustBody(t, resp); strings.Contains(string(body), `"policies"`) {
		t.Fatalf("network-firewall-signed request was served as NSM: %s", body)
	}

	out := nsmFail(t, ts, http.MethodPost, "/rules", map[string]any{"ruleName": "r"}, http.StatusBadRequest)
	if out["__code"] != "ValidationException" || out["reason"] != "FIELD_VALIDATION_FAILED" {
		t.Fatalf("missing members: %v", out)
	}
	if out := nsmFail(t, ts, http.MethodGet, "/rules/nope", nil, http.StatusNotFound); out["resourceType"] != "Rule" {
		t.Fatalf("missing rule: %v", out)
	}
	if out := nsmFail(t, ts, http.MethodGet, "/policies?nextToken=bad!", nil, http.StatusBadRequest); out["__code"] != "ValidationException" {
		t.Fatalf("bad token: %v", out)
	}
}
