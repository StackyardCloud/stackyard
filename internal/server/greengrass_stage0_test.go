package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

func ggv1Do(t *testing.T, ts *httptest.Server, method, path, body string) (int, map[string]any) {
	t.Helper()
	return cnxDo(t, ts, "greengrass", method, path, body, nil)
}

func ggv1OK(t *testing.T, ts *httptest.Server, method, path, body string) map[string]any {
	t.Helper()
	status, out := ggv1Do(t, ts, method, path, body)
	if status != http.StatusOK && status != http.StatusNoContent {
		t.Fatalf("%s %s: %d %v", method, path, status, out)
	}
	return out
}

func ggv1Fail(t *testing.T, ts *httptest.Server, method, path, body string, want int) string {
	t.Helper()
	status, out := ggv1Do(t, ts, method, path, body)
	msg, _ := out["Message"].(string)
	if status != want || msg == "" {
		t.Fatalf("%s %s: want %d, got %d %v", method, path, want, status, out)
	}
	return msg
}

func TestGreengrassStage0CatalogMatchesModel(t *testing.T) {
	if len(ggv1Operations) != 92 {
		t.Fatalf("catalog has %d operations, want 92", len(ggv1Operations))
	}
	ccmpCatalogCheck(t, "greengrass", ggv1Operations, awsmodels.GreengrassModel(), func(n string) bool { return ggv1Handlers[n] != nil })
}

// V1 and V2 both sign greengrass. V1 takes its own routes and V1 tag ARNs;
// V2 keeps /greengrass/v2/, V2 tag ARNs and the shared routes, which it
// serves from the one account-level state.
func TestGreengrassStage0RoutingBetweenV1AndV2(t *testing.T) {
	srv, ts := newConnectTestServer(t)

	// V1 routes.
	if out := ggv1OK(t, ts, http.MethodGet, "/greengrass/groups", ""); out["Groups"] == nil {
		t.Fatalf("ListGroups: %v", out)
	}
	ggv1Fail(t, ts, http.MethodGet, "/greengrass/definition/cores/missing", "", http.StatusNotFound)
	v1ARN := url.PathEscape(ggv1ARNPrefix + "groups/missing")
	ggv1Fail(t, ts, http.MethodGet, "/tags/"+v1ARN, "", http.StatusNotFound)

	// V2 routes keep going to V2.
	status, out := ggv1Do(t, ts, http.MethodGet, "/greengrass/v2/components?maxResults=1", "")
	if status != http.StatusOK || out["components"] == nil {
		t.Fatalf("V2 ListComponents: %d %v", status, out)
	}
	v2ARN := url.PathEscape("arn:aws:greengrass:us-east-1:123456789012:components:stackyard-component")
	status, out = ggv1Do(t, ts, http.MethodGet, "/tags/"+v2ARN, "")
	if status != http.StatusOK || out["tags"] == nil || out["Message"] != nil {
		t.Fatalf("V2 ListTagsForResource: %d %v", status, out)
	}
	status, out = ggv1Do(t, ts, http.MethodPost, "/greengrass/v2/unknown-route", "{}")
	if status != http.StatusBadRequest || !strings.Contains(out["message"].(string), "unknown action") {
		t.Fatalf("V2 unknown route: %d %v", status, out)
	}

	// Shared routes: one state, whichever API the client thinks it calls.
	srv.iam.getOrCreateRole("gg-service")
	role := "arn:aws:iam::123456789012:role/gg-service"
	ggv1OK(t, ts, http.MethodPut, "/greengrass/servicerole", `{"RoleArn":"`+role+`"}`)
	if out := ggv1OK(t, ts, http.MethodGet, "/greengrass/servicerole", ""); out["RoleArn"] != role {
		t.Fatalf("GetServiceRoleForAccount: %v", out)
	}
	ggv1Fail(t, ts, http.MethodPut, "/greengrass/servicerole", `{"RoleArn":"arn:aws:iam::123456789012:role/nope"}`, http.StatusBadRequest)
	ggv1OK(t, ts, http.MethodPut, "/greengrass/things/core1/connectivityInfo", `{"ConnectivityInfo":[{"Id":"a","HostAddress":"10.0.0.1","PortNumber":8883}]}`)
	if out := ggv1OK(t, ts, http.MethodGet, "/greengrass/things/core1/connectivityInfo", ""); len(ccmpList(out, "ConnectivityInfo")) != 1 {
		t.Fatalf("GetConnectivityInfo: %v", out)
	}

	// Requests signed for other services are never claimed.
	for _, tc := range []struct {
		service, method, path string
		want                  bool
	}{
		{"greengrass", http.MethodGet, "/greengrass/groups", true},
		{"greengrass", http.MethodGet, "/greengrass/things/x/runtimeconfig", true},
		{"greengrass", http.MethodGet, "/tags/" + v1ARN, true},
		{"greengrass", http.MethodGet, "/tags/" + v2ARN, false},
		{"greengrass", http.MethodGet, "/greengrass/v2/components", false},
		{"greengrass", http.MethodGet, "/greengrass/servicerole", false},
		{"greengrass", http.MethodGet, "/greengrass/things/x/connectivityInfo", false},
		{"iot", http.MethodGet, "/greengrass/groups", false},
		{"lambda", http.MethodGet, "/tags/" + v1ARN, false},
	} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=AKID/20260101/us-east-1/"+tc.service+"/aws4_request, SignedHeaders=host, Signature=x")
		if got := ggv1Claims(r); got != tc.want {
			t.Errorf("%s %s %s: claimed %v, want %v", tc.service, tc.method, tc.path, got, tc.want)
		}
	}
}
