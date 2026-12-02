package server

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

var rh2Opts = aaccReqOpts{service: "resiliencehub"}

func TestResilienceHubV2Stage0CatalogMatchesModel(t *testing.T) {
	m := awsmodels.ResilienceHubV2Model()
	if len(rh2Routes) != 73 || len(rh2Routes) != len(m.Operations) || len(rh2API.handlers) != len(rh2Routes) {
		t.Fatalf("routes %d, model %d, handlers %d", len(rh2Routes), len(m.Operations), len(rh2API.handlers))
	}
	for _, rt := range rh2Routes {
		if _, ok := m.Operations[rt.Name]; !ok || rh2API.handlers[rt.Name] == nil {
			t.Errorf("%s is not in the model or has no handler", rt.Name)
		}
		if !strings.HasPrefix(rt.URI, "/v2/") {
			t.Errorf("%s: %s is outside /v2/", rt.Name, rt.URI)
		}
	}
}

// Resilience Hub (v1) shares the resiliencehub signing name: v2 claims only
// its own /v2/ operation paths and v1 keeps all of its traffic.
func TestResilienceHubV2Stage0V1KeepsTraffic(t *testing.T) {
	_, ts := newAaccTestServer(t)

	out := aaccOK(t, ts, http.MethodGet, "/v2/list-systems", "", rh2Opts)
	if _, ok := out["systemSummaries"]; !ok {
		t.Fatalf("v2 ListSystems: %v", out)
	}
	// v1 operations, on their own paths, are still answered by v1.
	out = aaccOK(t, ts, http.MethodGet, "/list-apps", "", rh2Opts)
	if _, ok := out["appSummaries"]; !ok {
		t.Fatalf("v1 ListApps: %v", out)
	}
	v1App := url.PathEscape("arn:aws:resiliencehub:us-east-1:123456789012:app/stackyard-app")
	out = aaccOK(t, ts, http.MethodGet, "/tags/"+v1App, "", rh2Opts)
	if tags, _ := out["tags"].(map[string]any); tags["stackyard"] != "true" {
		t.Fatalf("v1 ListTagsForResource: %v", out)
	}
	for _, rt := range resilienceHubOperations {
		if strings.HasPrefix(rt.URI, "/v2/") {
			t.Fatalf("v1 operation %s lives under /v2/", rt.Name)
		}
		segs := splitPathSegments(rt.URI)
		if _, _, ok := rh2API.match(rt.Method, segs, url.Values{}); ok {
			t.Errorf("v1 %s %s matches a v2 route", rt.Method, rt.URI)
		}
	}
	// The v2 tag path is v2's; it doesn't know v1's app.
	if code := aaccFail(t, ts, http.MethodGet, "/v2/tags/"+v1App, "", rh2Opts, http.StatusNotFound); code != "ResourceNotFoundException" {
		t.Fatalf("v2 ListTagsForResource on a v1 ARN: %s", code)
	}
	// Unknown /v2/ paths and wrong methods fall through to v1, which refuses them.
	status, out := aaccDo(t, ts, http.MethodGet, "/v2/no-such-operation", "", rh2Opts)
	if status != http.StatusBadRequest || out["message"] != "unknown action" {
		t.Fatalf("unknown v2 path: %d %v", status, out)
	}
	status, out = aaccDo(t, ts, http.MethodDelete, "/v2/create-system", "", rh2Opts)
	if status != http.StatusBadRequest || out["message"] != "unknown action" {
		t.Fatalf("wrong method: %d %v", status, out)
	}
	// Requests signed for another service, or unsigned, are not v2's.
	for _, o := range []aaccReqOpts{{service: "s3"}, {}} {
		if status, out := aaccDo(t, ts, http.MethodGet, "/v2/list-systems", "", o); status == http.StatusOK && out["systemSummaries"] != nil {
			t.Fatalf("%q-signed request served as resiliencehubv2: %v", o.service, out)
		}
	}
}

func TestResilienceHubV2Stage0RequestValidation(t *testing.T) {
	_, ts := newAaccTestServer(t)
	if code := aaccFail(t, ts, http.MethodPost, "/v2/create-system", `{"name":"ok-name","bogus":1}`, rh2Opts, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("unknown member: %s", code)
	}
	if code := aaccFail(t, ts, http.MethodPost, "/v2/create-system", `{"name":"bad name!"}`, rh2Opts, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("pattern: %s", code)
	}
	if code := aaccFail(t, ts, http.MethodPost, "/v2/create-system", `{}`, rh2Opts, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("missing name: %s", code)
	}
	if code := aaccFail(t, ts, http.MethodGet, "/v2/list-systems?maxResults=500", "", rh2Opts, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("maxResults range: %s", code)
	}
	if code := aaccFail(t, ts, http.MethodGet, "/v2/list-systems?nextToken=99", "", rh2Opts, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("bad token: %s", code)
	}
	big := `{"name":"big","description":"` + strings.Repeat("x", aaccMaxBody) + `"}`
	if code := aaccFail(t, ts, http.MethodPost, "/v2/create-system", big, rh2Opts, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("oversized: %s", code)
	}
	// A chunked body (no declared length) is refused before it is read.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v2/create-system", io.MultiReader(strings.NewReader(`{"name":"chunked"}`)))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+testAccessKey+"/20260101/us-east-1/resiliencehub/aws4_request, SignedHeaders=host, Signature=00")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || resp.Header.Get("X-Amzn-ErrorType") != "ValidationException" {
		t.Fatalf("chunked body: %d %s", resp.StatusCode, resp.Header.Get("X-Amzn-ErrorType"))
	}
	// A bad signature is refused.
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/v2/list-systems", nil)
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+testAccessKey+"/20260101/us-east-1/resiliencehub/aws4_request, SignedHeaders=host, Signature=00")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 4 {
		t.Fatalf("bad signature: %d", resp.StatusCode)
	}
}
