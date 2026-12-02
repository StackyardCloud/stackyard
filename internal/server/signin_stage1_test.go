package server

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const (
	sginTestClient   = "arn:aws:signin:::devtools/same-device"
	sginTestRedirect = "http://127.0.0.1:8400/oauth/callback"
	sginTestVerifier = "stackyard-test-verifier-0123456789abcdefghijklmnopqrstuvwxyz"
)

var sginSigned = aaccReqOpts{service: "signin"}

func sginChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// sginAuthorize calls the authorize helper and returns its status and body.
func sginAuthorize(t *testing.T, ts *httptest.Server, extra string) (int, map[string]any) {
	t.Helper()
	body := `{"clientId":"` + sginTestClient + `","redirectUri":"` + sginTestRedirect + `","codeChallenge":"` + sginChallenge(sginTestVerifier) + `","codeChallengeMethod":"S256"` + extra + `}`
	resp, err := http.Post(ts.URL+"/_stackyard/signin/authorize", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out := map[string]any{}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, out
}

func sginExchange(t *testing.T, ts *httptest.Server, code, verifier string) (int, map[string]any) {
	t.Helper()
	return aaccDo(t, ts, http.MethodPost, "/v1/token", `{"clientId":"`+sginTestClient+`","grantType":"authorization_code","code":"`+code+`","redirectUri":"`+sginTestRedirect+`","codeVerifier":"`+verifier+`"}`, aaccReqOpts{})
}

func sginRefresh(t *testing.T, ts *httptest.Server, refresh string) (int, map[string]any) {
	t.Helper()
	return aaccDo(t, ts, http.MethodPost, "/v1/token", `{"clientId":"`+sginTestClient+`","grantType":"refresh_token","refreshToken":"`+refresh+`"}`, aaccReqOpts{})
}

// sginLogin runs the authorize helper and code exchange and returns the
// token output.
func sginLogin(t *testing.T, ts *httptest.Server) map[string]any {
	t.Helper()
	status, auth := sginAuthorize(t, ts, "")
	if status != http.StatusOK {
		t.Fatalf("authorize: %d %v", status, auth)
	}
	status, out := sginExchange(t, ts, auth["code"].(string), sginTestVerifier)
	if status != http.StatusOK {
		t.Fatalf("exchange: %d %v", status, out)
	}
	return out
}

func TestSigninStage1AuthorizationCodeAndRefresh(t *testing.T) {
	_, ts := newAaccTestServer(t)

	// A wrong verifier fails, and burns the code.
	_, auth := sginAuthorize(t, ts, "")
	if status, out := sginExchange(t, ts, auth["code"].(string), sginTestVerifier+"x"); status != http.StatusForbidden || out["error"] != "access_denied" {
		t.Fatalf("wrong verifier: %d %v", status, out)
	}
	if status, _ := sginExchange(t, ts, auth["code"].(string), sginTestVerifier); status != http.StatusForbidden {
		t.Fatalf("reused code: %d", status)
	}
	if status, _ := sginAuthorize(t, ts, `,"principalArn":"arn:aws:iam::123456789012:user/nobody"`); status != http.StatusNotFound {
		t.Fatalf("unknown principal: %d", status)
	}

	out := sginLogin(t, ts)
	if creds := out["accessToken"].(map[string]any); !strings.HasPrefix(creds["accessKeyId"].(string), "ASIA") || out["tokenType"] != "aws_sigv4" || out["expiresIn"].(float64) != 900 {
		t.Fatalf("token output: %v", out)
	}
	refresh := out["refreshToken"].(string)

	// Refresh tokens rotate: the old one stops working.
	status, next := sginRefresh(t, ts, refresh)
	if status != http.StatusOK || next["refreshToken"] == refresh {
		t.Fatalf("refresh: %d %v", status, next)
	}
	if status, _ := sginRefresh(t, ts, refresh); status != http.StatusForbidden {
		t.Fatalf("rotated refresh token reused: %d", status)
	}
	refresh = next["refreshToken"].(string)

	intro := aaccOK(t, ts, http.MethodPost, "/v1/introspect?x-amz-client-auth-method=iam", `{"token":"`+refresh+`"}`, sginSigned)
	if intro["active"] != true || intro["token_type"] != "refresh_token" || intro["signin_session"] == nil {
		t.Fatalf("introspect: %v", intro)
	}
	session := intro["signin_session"].(string)

	// Sessions: visible to their principal only; Get never returns tokens.
	got := aaccOK(t, ts, http.MethodPost, "/get-session", `{"sessionArn":"`+session+`"}`, sginSigned)
	raw, _ := json.Marshal(got)
	if got["status"] != "ACTIVE" || strings.Contains(string(raw), refresh) || strings.Contains(string(raw), "ASOR") {
		t.Fatalf("get-session: %v", got)
	}
	aaccOK(t, ts, http.MethodPost, "/get-session", `{"sessionArn":"`+session+`","principalArn":"`+sginCaller+`"}`, sginSigned)
	all := aaccOK(t, ts, http.MethodPost, "/list-sessions", `{"status":"ACTIVE"}`, sginSigned)["items"].([]any)
	if len(all) != 1 {
		t.Fatalf("list-sessions: %v", all)
	}

	// Revoking the session ends its refresh token.
	rev := aaccOK(t, ts, http.MethodPost, "/batch-revoke-sessions", `{"sessionArns":["`+session+`","arn:aws:signin:us-east-1:123456789012:session/none"]}`, sginSigned)
	if len(rev["revokedSessions"].([]any)) != 1 || len(rev["errors"].([]any)) != 1 {
		t.Fatalf("batch revoke: %v", rev)
	}
	if status, _ := sginRefresh(t, ts, refresh); status != http.StatusForbidden {
		t.Fatalf("refresh after revoke: %d", status)
	}
	if aaccOK(t, ts, http.MethodPost, "/v1/introspect?x-amz-client-auth-method=iam", `{"token":"`+refresh+`"}`, sginSigned)["active"] != false {
		t.Fatal("revoked token still active")
	}
	if n := len(aaccOK(t, ts, http.MethodPost, "/list-sessions", `{"status":"REVOKED"}`, sginSigned)["items"].([]any)); n != 1 {
		t.Fatalf("revoked sessions: %d", n)
	}

	// RevokeOAuth2TokenWithIAM ends a fresh session's chain.
	fresh := sginLogin(t, ts)["refreshToken"].(string)
	aaccOK(t, ts, http.MethodPost, "/v1/revoke?x-amz-client-auth-method=iam", `{"token":"`+fresh+`"}`, sginSigned)
	if status, _ := sginRefresh(t, ts, fresh); status != http.StatusForbidden {
		t.Fatalf("refresh after token revoke: %d", status)
	}
	aaccOK(t, ts, http.MethodPost, "/v1/revoke?x-amz-client-auth-method=iam", `{"token":"ASORunknown"}`, sginSigned)
}

func TestSigninStage1BearerTokens(t *testing.T) {
	srv, ts := newAaccTestServer(t)
	bearer := aaccOK(t, ts, http.MethodPost, "/v1/token?x-amz-token-request-type=bearer", `{"grant_type":"client_credentials","resource":"https://api.example.com","duration":300}`, sginSigned)
	if bearer["expires_in"].(float64) != 300 || !strings.HasPrefix(bearer["access_token"].(string), "ASOA") {
		t.Fatalf("bearer: %v", bearer)
	}
	aaccFail(t, ts, http.MethodPost, "/v1/token?x-amz-token-request-type=bearer", `{"grant_type":"client_credentials","resource":"r","duration":100}`, sginSigned, http.StatusBadRequest)
	aaccFail(t, ts, http.MethodPost, "/v1/token?x-amz-token-request-type=bearer", `{"grant_type":"client_credentials","resource":"r","duration":86400}`, sginSigned, http.StatusBadRequest)

	iam := aaccOK(t, ts, http.MethodPost, "/v1/token?x-amz-client-auth-method=iam", `{"grant_type":"client_credentials","resource":"https://api.example.com"}`, sginSigned)
	tok := iam["access_token"].(string)
	intro := aaccOK(t, ts, http.MethodPost, "/v1/introspect?x-amz-client-auth-method=iam", `{"token":"`+tok+`","token_type_hint":"access_token"}`, sginSigned)
	if intro["active"] != true || intro["aud"] != "https://api.example.com" || intro["account_id"] != "123456789012" {
		t.Fatalf("introspect access: %v", intro)
	}

	// Token exchange (unauthenticated) narrows a valid subject token.
	ex := aaccOK(t, ts, http.MethodPost, "/v1/token?x-amz-oauth-token-method=token-exchange",
		`{"grant_type":"urn:ietf:params:oauth:grant-type:token-exchange","subject_token":"`+tok+`","subject_token_type":"urn:ietf:params:oauth:token-type:access_token","resource":"https://other.example.com"}`, aaccReqOpts{})
	if ex["resource"] != "https://other.example.com" || ex["access_token"] == tok {
		t.Fatalf("exchange: %v", ex)
	}
	if code := aaccFail(t, ts, http.MethodPost, "/v1/token?x-amz-oauth-token-method=token-exchange",
		`{"grant_type":"urn:ietf:params:oauth:grant-type:token-exchange","subject_token":"ASOAforged","subject_token_type":"urn:ietf:params:oauth:token-type:access_token"}`, aaccReqOpts{}, http.StatusBadRequest); code != "InvalidGrantException" {
		t.Fatalf("forged subject: %s", code)
	}
	// An ID token from a sign-in works as a jwt-bearer assertion.
	idTok := sginLogin(t, ts)["idToken"].(string)
	aaccOK(t, ts, http.MethodPost, "/v1/token?x-amz-oauth-token-method=token-exchange",
		`{"grant_type":"urn:ietf:params:oauth:grant-type:jwt-bearer","assertion":"`+idTok+`","client_id":"`+sginTestClient+`"}`, aaccReqOpts{})

	// Expired tokens are inactive.
	srv.signin.mu.Lock()
	for _, t := range srv.signin.tokens {
		t.expires = time.Now().Add(-time.Second)
	}
	srv.signin.mu.Unlock()
	if aaccOK(t, ts, http.MethodPost, "/v1/introspect?x-amz-client-auth-method=iam", `{"token":"`+tok+`"}`, sginSigned)["active"] != false {
		t.Fatal("expired token still active")
	}
}

func TestSigninStage1ResourcePolicyAndConsole(t *testing.T) {
	_, ts := newAaccTestServer(t)
	aaccFail(t, ts, http.MethodPost, "/get-resource-policy", `{}`, sginSigned, http.StatusNotFound)
	aaccFail(t, ts, http.MethodPost, "/put-resource-permission-statement", `{}`, sginSigned, http.StatusBadRequest)
	aaccFail(t, ts, http.MethodPost, "/put-resource-permission-statement", `{"sourceIp":"not-an-ip"}`, sginSigned, http.StatusBadRequest)

	// Sign-in from loopback is allowed by a 127.0.0.0/8 perimeter and denied
	// by a TEST-NET one.
	allow := aaccOK(t, ts, http.MethodPost, "/put-resource-permission-statement", `{"sourceIp":"127.0.0.0/8","clientToken":"tok-1"}`, sginSigned)["statementId"].(string)
	if again := aaccOK(t, ts, http.MethodPost, "/put-resource-permission-statement", `{"sourceIp":"127.0.0.0/8","clientToken":"tok-1"}`, sginSigned)["statementId"]; again != allow {
		t.Fatalf("idempotent put: %v", again)
	}
	if code := aaccFail(t, ts, http.MethodPost, "/put-resource-permission-statement", `{"sourceIp":"127.0.0.0/8"}`, sginSigned, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("duplicate statement: %s", code)
	}
	sginLogin(t, ts)
	deny := aaccOK(t, ts, http.MethodPost, "/put-resource-permission-statement", `{"sourceIp":"203.0.113.0/24","requestedRegion":"eu-west-1"}`, sginSigned)["statementId"].(string)
	status, denied := sginAuthorize(t, ts, "")
	if status != http.StatusForbidden || denied["authorizationId"] == nil {
		t.Fatalf("denied sign-in: %d %v", status, denied)
	}
	// Sign-in to the Region the perimeter allows is not denied.
	if status, _ := sginAuthorize(t, ts, `,"region":"eu-west-1"`); status != http.StatusOK {
		t.Fatalf("other region: %d", status)
	}
	// An excluded principal is exempt.
	exempt := aaccOK(t, ts, http.MethodPost, "/put-resource-permission-statement", `{"sourceVpc":"vpc-0123456789abcdef0","excludedPrincipal":"arn:aws:iam::123456789012:role/stackyard-role"}`, sginSigned)["statementId"].(string)
	aaccOK(t, ts, http.MethodPost, "/delete-resource-permission-statement", `{"statementId":"`+deny+`"}`, sginSigned)
	if status, _ := sginAuthorize(t, ts, `,"principalArn":"arn:aws:iam::123456789012:role/stackyard-role"`); status != http.StatusOK {
		t.Fatalf("excluded principal: %d", status)
	}
	if status, _ := sginAuthorize(t, ts, ""); status != http.StatusForbidden {
		t.Fatalf("vpc perimeter: %d", status)
	}

	policy := aaccOK(t, ts, http.MethodPost, "/get-resource-policy", `{}`, sginSigned)["signinResourceBasedPolicy"].(map[string]any)
	if len(policy["Statement"].([]any)) != 2 {
		t.Fatalf("policy: %v", policy)
	}
	stmts := aaccOK(t, ts, http.MethodPost, "/list-resource-permission-statements", `{"maxResults":1}`, sginSigned)
	if len(stmts["permissionStatements"].([]any)) != 1 || stmts["nextToken"] == nil {
		t.Fatalf("list statements: %v", stmts)
	}
	aaccOK(t, ts, http.MethodPost, "/delete-resource-permission-statement", `{"statementId":"`+exempt+`"}`, sginSigned)
	aaccFail(t, ts, http.MethodPost, "/delete-resource-permission-statement", `{"statementId":"`+exempt+`"}`, sginSigned, http.StatusNotFound)

	// Console authorization: scope follows the target, checked against
	// Organizations.
	got := aaccOK(t, ts, http.MethodPost, "/get-console-authorization-configuration", `{}`, sginSigned)
	if got["targetId"] != "123456789012" || got["scope"] != "ACCOUNT" || got["consoleAuthorizationEnabled"] != false {
		t.Fatalf("default config: %v", got)
	}
	put := aaccOK(t, ts, http.MethodPost, "/put-console-authorization-configuration", `{"targetId":"210987654321"}`, sginSigned)
	if put["scope"] != "ACCOUNT" || put["consoleAuthorizationEnabled"] != true {
		t.Fatalf("put member account: %v", put)
	}
	aaccFail(t, ts, http.MethodPost, "/put-console-authorization-configuration", `{"targetId":"999999999999"}`, sginSigned, http.StatusNotFound)
	aaccFail(t, ts, http.MethodPost, "/put-console-authorization-configuration", `{"targetId":"o-abcdefghij"}`, sginSigned, http.StatusNotFound)
	if !aaccOK(t, ts, http.MethodPost, "/get-console-authorization-configuration", `{"targetId":"210987654321"}`, sginSigned)["consoleAuthorizationEnabled"].(bool) {
		t.Fatal("put did not persist")
	}
	if aaccOK(t, ts, http.MethodPost, "/delete-console-authorization-configuration", `{"targetId":"210987654321"}`, sginSigned)["consoleAuthorizationEnabled"] != false {
		t.Fatal("delete did not disable")
	}
}

// sginSessionFor signs principal in through the authorize helper and returns
// the new session's ARN.
func sginSessionFor(t *testing.T, ts *httptest.Server, principal string) string {
	t.Helper()
	status, auth := sginAuthorize(t, ts, `,"principalArn":"`+principal+`"`)
	if status != http.StatusOK {
		t.Fatalf("authorize %s: %d %v", principal, status, auth)
	}
	status, out := sginExchange(t, ts, auth["code"].(string), sginTestVerifier)
	if status != http.StatusOK {
		t.Fatalf("exchange: %d %v", status, out)
	}
	return aaccOK(t, ts, http.MethodPost, "/v1/introspect?x-amz-client-auth-method=iam", `{"token":"`+out["refreshToken"].(string)+`"}`, sginSigned)["signin_session"].(string)
}

// Session ownership comes from the SigV4 caller, never from principalArn.
func TestSigninSessionsOwnedByAuthenticatedCaller(t *testing.T) {
	_, ts := newAaccTestServer(t)
	const other = "arn:aws:iam::123456789012:role/stackyard-role"
	theirs := sginSessionFor(t, ts, other)
	mine := sginSessionFor(t, ts, sginCaller)

	for _, claim := range []string{other, "arn:aws:iam::123456789012:*"} {
		p := `,"principalArn":"` + claim + `"`
		if code := aaccFail(t, ts, http.MethodPost, "/get-session", `{"sessionArn":"`+theirs+`"`+p+`}`, sginSigned, http.StatusForbidden); code != "AccessDeniedException" {
			t.Fatalf("get-session as %s: %s", claim, code)
		}
		aaccFail(t, ts, http.MethodPost, "/list-sessions", `{`+p[1:]+`}`, sginSigned, http.StatusForbidden)
		aaccFail(t, ts, http.MethodPost, "/batch-revoke-sessions", `{"sessionArns":["`+theirs+`"]`+p+`}`, sginSigned, http.StatusForbidden)
	}
	// Without a claim the other principal's session is simply not the caller's.
	aaccFail(t, ts, http.MethodPost, "/get-session", `{"sessionArn":"`+theirs+`"}`, sginSigned, http.StatusNotFound)
	rev := aaccOK(t, ts, http.MethodPost, "/batch-revoke-sessions", `{"sessionArns":["`+theirs+`"]}`, sginSigned)
	if len(rev["revokedSessions"].([]any)) != 0 || len(rev["errors"].([]any)) != 1 {
		t.Fatalf("revoked another principal's session: %v", rev)
	}

	// The caller's own sessions still work, with or without naming itself.
	items := aaccOK(t, ts, http.MethodPost, "/list-sessions", `{"principalArn":"`+sginCaller+`"}`, sginSigned)["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["sessionArn"] != mine {
		t.Fatalf("list own sessions: %v", items)
	}
	if got := aaccOK(t, ts, http.MethodPost, "/get-session", `{"sessionArn":"`+mine+`"}`, sginSigned); got["status"] != "ACTIVE" {
		t.Fatalf("get own session: %v", got)
	}
	rev = aaccOK(t, ts, http.MethodPost, "/batch-revoke-sessions", `{"sessionArns":["`+mine+`"],"principalArn":"`+sginCaller+`"}`, sginSigned)
	if len(rev["revokedSessions"].([]any)) != 1 {
		t.Fatalf("revoke own session: %v", rev)
	}
}
