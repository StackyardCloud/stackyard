package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// aaccReqOpts tunes one test request: the signing name ("" = unsigned), a
// Host header override and a bearer token.
type aaccReqOpts struct {
	service, host, bearer string
}

func newAaccTestServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	srv := New(Config{Addr: "127.0.0.1:0", AccessKey: testAccessKey, SecretKey: testSecretKey, LogLevel: "error"})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts
}

// aaccDo sends a request and decodes a JSON reply (empty bodies decode to an
// empty map).
func aaccDo(t *testing.T, ts *httptest.Server, method, path, body string, o aaccReqOpts) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(method, ts.URL+path, bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Host = req.URL.Host
	if o.host != "" {
		req.Host = o.host
	}
	if o.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+o.bearer)
	}
	if o.service != "" {
		amzDate := time.Now().UTC().Format("20060102T150405Z")
		req.Header.Set("x-amz-date", amzDate)
		hash := sha256Hex([]byte(body))
		req.Header.Set("x-amz-content-sha256", hash)
		signed := buildSignedHeaders(req)
		canonical, _ := buildCanonicalRequest(req, signed, hash, false)
		sig := signString(buildStringToSign(amzDate, testRegion, o.service, canonical), testRegion, o.service, testSecretKey)
		scope := amzDate[:8] + "/" + testRegion + "/" + o.service + "/aws4_request"
		req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+testAccessKey+"/"+scope+", SignedHeaders="+signed+", Signature="+sig)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	out := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 && strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("%s %s: decode %q: %v", method, path, raw, err)
		}
	} else if len(raw) > 0 {
		out["_raw"] = string(raw)
	}
	if code := resp.Header.Get("X-Amzn-ErrorType"); code != "" {
		out["_code"] = code
	}
	return resp.StatusCode, out
}

func aaccOK(t *testing.T, ts *httptest.Server, method, path, body string, o aaccReqOpts) map[string]any {
	t.Helper()
	status, out := aaccDo(t, ts, method, path, body, o)
	if status/100 != 2 {
		t.Fatalf("%s %s: %d %v", method, path, status, out)
	}
	return out
}

// aaccFail expects want and returns the error code.
func aaccFail(t *testing.T, ts *httptest.Server, method, path, body string, o aaccReqOpts, want int) string {
	t.Helper()
	status, out := aaccDo(t, ts, method, path, body, o)
	if status != want {
		t.Fatalf("%s %s: want %d, got %d %v", method, path, want, status, out)
	}
	code, _ := out["_code"].(string)
	return code
}

func TestIdentityBatchStage0CatalogsMatchModels(t *testing.T) {
	for name, c := range map[string]struct {
		api   *aaccAPI
		model *awsmodels.Model
	}{
		"account-access": {aaccAPIDef, awsmodels.AccountAccessModel()}, "account-access-runtime": {aartAPIDef, awsmodels.AccountAccessRuntimeModel()},
		"iam-toolbox": {iamtbAPIDef, awsmodels.IAMToolboxModel()}, "signin": {sginAPIDef, awsmodels.SigninModel()},
		"supportauthz": {sauthzAPIDef, awsmodels.SupportAuthZModel()}, "signer-data": {sgndAPIDef, awsmodels.SignerDataModel()},
	} {
		if len(c.api.routes) != len(c.model.Operations) || len(c.api.handlers) != len(c.api.routes) {
			t.Fatalf("%s: routes %d, model %d, handlers %d", name, len(c.api.routes), len(c.model.Operations), len(c.api.handlers))
		}
		for _, rt := range c.api.routes {
			if _, ok := c.model.Operations[rt.Name]; !ok || c.api.handlers[rt.Name] == nil {
				t.Errorf("%s: %s is not in the model or has no handler", name, rt.Name)
			}
		}
	}
}

func TestAccountAccessStage0Routing(t *testing.T) {
	_, ts := newAaccTestServer(t)
	aa := aaccReqOpts{service: "account-access"}

	// The control plane serves its paths; the runtime takes /access, by path,
	// even when signed for account-access, and wants a bearer token there.
	out := aaccOK(t, ts, http.MethodPost, "/applications-list", `{}`, aa)
	if _, ok := out["applications"]; !ok {
		t.Fatalf("ListApplications: %v", out)
	}
	if code := aaccFail(t, ts, http.MethodGet, "/access?tenantId=aa-abc", "", aa, http.StatusUnauthorized); code != "UnauthorizedException" {
		t.Fatalf("signed runtime call: %s", code)
	}
	if code := aaccFail(t, ts, http.MethodGet, "/access?tenantId=aa-abc", "", aaccReqOpts{bearer: "nope"}, http.StatusUnauthorized); code != "UnauthorizedException" {
		t.Fatalf("bad bearer: %s", code)
	}
	// A bearer token on a control-plane path is not runtime traffic.
	if status, out := aaccDo(t, ts, http.MethodPost, "/applications-list", `{}`, aaccReqOpts{bearer: "x"}); status == http.StatusOK && out["applications"] != nil {
		t.Fatalf("bearer request served by the control plane: %v", out)
	}
	// Requests signed for another service are left alone.
	if status, out := aaccDo(t, ts, http.MethodPost, "/applications-list", `{}`, aaccReqOpts{service: "s3"}); status == http.StatusOK && out["applications"] != nil {
		t.Fatalf("s3-signed request served as account-access: %v", out)
	}
	// Unknown members, oversized and chunked bodies are refused.
	if code := aaccFail(t, ts, http.MethodPost, "/applications-list", `{"nope":1}`, aa, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("unknown member: %s", code)
	}
	big := `{"nextToken":"` + strings.Repeat("x", aaccMaxBody) + `"}`
	if code := aaccFail(t, ts, http.MethodPost, "/applications-list", big, aa, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("oversized: %s", code)
	}
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/applications-list", io.MultiReader(strings.NewReader(`{}`)))
	req.Host = "account-access.us-east-1.amazonaws.com"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("chunked body: %d", resp.StatusCode)
	}
	if code := aaccFail(t, ts, http.MethodGet, "/no-such-path", "", aa, http.StatusNotFound); code != "UnknownOperationException" {
		t.Fatalf("unknown path: %s", code)
	}
	if code := aaccFail(t, ts, http.MethodPost, "/applications-list?nextToken=1", `{"nextToken":"zz"}`, aa, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("bad token: %s", code)
	}
}

func TestIdentityBatchStage0NeighboursKeepTraffic(t *testing.T) {
	_, ts := newAaccTestServer(t)

	// IAM keeps its query API although IAM Toolbox also signs as iam.
	resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte("Action=GetUser&UserName=stackyard&Version=2010-05-08"),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, "iam")
	if body := mustBody(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "GetUserResponse") {
		t.Fatalf("iam GetUser: %d %s", resp.StatusCode, body)
	}
	// IAM Toolbox answers only its own paths.
	if code := aaccFail(t, ts, http.MethodGet, "/authorization-details/abc123", "", aaccReqOpts{service: "iam"}, http.StatusNotFound); code != "ResourceNotFoundException" {
		t.Fatalf("iam-toolbox: %s", code)
	}

	// Signer keeps GetRevocationStatus on its own host; data-signer.* goes to
	// Signer Data, which validates the ARNs Signer accepts loosely.
	q := "/revocations?signatureTimestamp=2026-01-01T00:00:00Z&platformId=AWSLambda-SHA384-ECDSA&profileVersionArn=arn:aws:signer:us-east-1:123456789012:/signing-profiles/p&jobArn=arn:aws:signer:us-east-1:123456789012:/signing-jobs/j&certificateHashes=abc"
	status, out := aaccDo(t, ts, http.MethodGet, q, "", aaccReqOpts{service: "signer"})
	if status != http.StatusOK || out["revokedEntities"] == nil {
		t.Fatalf("signer GetRevocationStatus: %d %v", status, out)
	}
	if code := aaccFail(t, ts, http.MethodGet, q, "", aaccReqOpts{service: "signer", host: "data-signer.us-east-1.amazonaws.com"}, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("signer-data: %s", code)
	}
	// Other Signer paths on the data host are not Signer Data operations.
	if code := aaccFail(t, ts, http.MethodGet, "/signing-profiles", "", aaccReqOpts{service: "signer", host: "data-signer.us-east-1.amazonaws.com"}, http.StatusNotFound); code != "UnknownOperationException" {
		t.Fatalf("data host, control path: %s", code)
	}
	// And Signer still lists its profiles.
	if status, out := aaccDo(t, ts, http.MethodGet, "/signing-profiles", "", aaccReqOpts{service: "signer"}); status != http.StatusOK || out["profiles"] == nil {
		t.Fatalf("signer ListSigningProfiles: %d %v", status, out)
	}

	// Sign-In: the token endpoint is open (noAuth); control-plane paths must
	// be signed and are not claimed unsigned.
	if code := aaccFail(t, ts, http.MethodPost, "/v1/token", `{"clientId":"arn:aws:signin:::devtools/same-device","grantType":"authorization_code"}`, aaccReqOpts{}, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("unsigned CreateOAuth2Token: %s", code)
	}
	if status, out := aaccDo(t, ts, http.MethodPost, "/list-sessions", `{}`, aaccReqOpts{}); status == http.StatusOK && out["items"] != nil {
		t.Fatalf("unsigned ListSessions was served: %v", out)
	}
	if _, ok := aaccOK(t, ts, http.MethodPost, "/list-sessions", `{}`, aaccReqOpts{service: "signin"})["items"]; !ok {
		t.Fatal("signed ListSessions has no items")
	}
	// The query parameter picks the operation on /v1/token.
	out = aaccOK(t, ts, http.MethodPost, "/v1/token?x-amz-client-auth-method=iam", `{"grant_type":"client_credentials","resource":"https://example.com"}`, aaccReqOpts{service: "signin"})
	if out["token_type"] != "Bearer" {
		t.Fatalf("CreateOAuth2TokenWithIAM: %v", out)
	}
	// SupportAuthZ answers only requests signed for it.
	if status, out := aaccDo(t, ts, http.MethodGet, "/support-permits", "", aaccReqOpts{service: "s3"}); status == http.StatusOK && out["supportPermits"] != nil {
		t.Fatalf("s3-signed request served as supportauthz: %v", out)
	}
	aaccOK(t, ts, http.MethodGet, "/support-permits", "", aaccReqOpts{service: "supportauthz"})
}
