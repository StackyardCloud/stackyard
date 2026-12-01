package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// aartSignIn gets a runtime bearer token for user in tenant.
func aartSignIn(t *testing.T, ts *httptest.Server, tenant, user string) (int, map[string]any) {
	t.Helper()
	resp, err := http.Post(ts.URL+"/_stackyard/account-access/tenants/"+tenant+"/tokens", "application/json", strings.NewReader(`{"userId":"`+user+`"}`))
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

func TestAccountAccessRuntimeStage1Credentials(t *testing.T) {
	srv, ts := newAaccTestServer(t)
	app, tenant := aaccActiveApp(t, ts)
	// The seed user gets one role directly and one through the seed group.
	aaccEntitle(t, ts, app, `"userId":"`+aaccTestUser+`"`, aaccTestRole)
	aaccEntitle(t, ts, app, `"groupId":"`+aaccTestGroup+`"`, "arn:aws:iam::210987654321:role/Ops")

	if status, _ := aartSignIn(t, ts, tenant, "no-such-user"); status != http.StatusNotFound {
		t.Fatalf("unknown user sign-in: %d", status)
	}
	if status, _ := aartSignIn(t, ts, "aa-wrongtenant", aaccTestUser); status != http.StatusNotFound {
		t.Fatalf("unknown tenant sign-in: %d", status)
	}
	status, signIn := aartSignIn(t, ts, tenant, aaccTestUser)
	if status != http.StatusOK || signIn["tokenType"] != "Bearer" {
		t.Fatalf("sign-in: %d %v", status, signIn)
	}
	tok := signIn["accessToken"].(string)
	bearer := aaccReqOpts{bearer: tok}

	roles := aaccOK(t, ts, http.MethodGet, "/access?tenantId="+tenant, "", bearer)["roles"].([]any)
	if len(roles) != 2 {
		t.Fatalf("roles: %v", roles)
	}
	page := aaccOK(t, ts, http.MethodGet, "/access?tenantId="+tenant+"&maxResults=1", "", bearer)
	if page["nextToken"] == nil {
		t.Fatalf("paging: %v", page)
	}

	creds := func(role, extra string) (int, map[string]any) {
		return aaccDo(t, ts, http.MethodGet, "/access/credentials?tenantId="+tenant+"&accessType=PROGRAMMATIC_ACCESS&roleArn="+url.QueryEscape(role)+extra, "", bearer)
	}
	status, first := creds(aaccTestRole, "&sessionDuration=900")
	if status != http.StatusOK {
		t.Fatalf("credentials: %d %v", status, first)
	}
	pa := first["credentialsDetails"].(map[string]any)["programmaticAccess"].(map[string]any)
	if !strings.HasPrefix(pa["accessKeyId"].(string), "ASIA") || pa["secretAccessKey"] == "" || pa["sessionToken"] == "" {
		t.Fatalf("credentials: %v", pa)
	}
	if exp := time.Unix(int64(pa["expiresAt"].(float64)), 0); exp.Before(time.Now().Add(14*time.Minute)) || exp.After(time.Now().Add(16*time.Minute)) {
		t.Fatalf("expiresAt %v is not 15 minutes out", exp)
	}
	_, second := creds(aaccTestRole, "")
	if second["credentialsDetails"].(map[string]any)["programmaticAccess"].(map[string]any)["accessKeyId"] == pa["accessKeyId"] {
		t.Fatal("credentials are not random")
	}
	// The role's IAM maximum session (one hour by default) bounds the duration.
	if status, out := creds(aaccTestRole, "&sessionDuration=7200"); status != http.StatusBadRequest {
		t.Fatalf("long session: %d %v", status, out)
	}
	if status, out := creds("arn:aws:iam::123456789012:role/not-entitled", ""); status != http.StatusForbidden || out["_code"] != "AccessDeniedException" ||
		!strings.Contains(out["message"].(string), "not entitled") {
		t.Fatalf("not entitled: %d %v", status, out)
	}

	// Tokens are bound to their tenant and expire.
	if code := aaccFail(t, ts, http.MethodGet, "/access?tenantId=aa-othertenant", "", bearer, http.StatusUnauthorized); code != "UnauthorizedException" {
		t.Fatalf("other tenant: %s", code)
	}
	srv.accountAccess.mu.Lock()
	for _, tk := range srv.accountAccess.tokens {
		tk.expires = time.Now().Add(-time.Second)
	}
	srv.accountAccess.mu.Unlock()
	aaccFail(t, ts, http.MethodGet, "/access?tenantId="+tenant, "", bearer, http.StatusUnauthorized)

	// Deleting the application ends its tokens.
	_, signIn = aartSignIn(t, ts, tenant, aaccTestUser)
	fresh := aaccReqOpts{bearer: signIn["accessToken"].(string)}
	aaccOK(t, ts, http.MethodGet, "/access?tenantId="+tenant, "", fresh)
	aaccOK(t, ts, http.MethodDelete, "/applications/"+url.PathEscape(app), "", aaccSigned)
	aaccFail(t, ts, http.MethodGet, "/access?tenantId="+tenant, "", fresh, http.StatusUnauthorized)
}
