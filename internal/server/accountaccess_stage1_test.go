package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

const (
	aaccTestInstance = "arn:aws:sso:::instance/ssoins-0000000000000000"
	aaccTestUser     = identityStoreSeedUserID
	aaccTestGroup    = identityStoreSeedGroupID
	aaccTestRole     = "arn:aws:iam::123456789012:role/stackyard-role"
)

var aaccSigned = aaccReqOpts{service: "account-access"}

// aaccActiveApp creates the account's application and waits for ACTIVE.
func aaccActiveApp(t *testing.T, ts *httptest.Server) (string, string) {
	t.Helper()
	arn := aaccOK(t, ts, http.MethodPost, "/applications", `{"identitySource":{"identityCenter":{"instanceArn":"`+aaccTestInstance+`"}},"tags":{"team":"iam"}}`, aaccSigned)["applicationArn"].(string)
	for range 50 {
		out := aaccOK(t, ts, http.MethodGet, "/applications/"+url.PathEscape(arn), "", aaccSigned)
		if out["status"] == "ACTIVE" {
			return arn, out["tenantId"].(string)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("application never became ACTIVE")
	return "", ""
}

func aaccEntitle(t *testing.T, ts *httptest.Server, app, principal, role string) string {
	t.Helper()
	body := `{"applicationArn":"` + app + `","entitlement":{"principalRole":{"principal":{"identityCenter":{` + principal + `}},"roleArn":"` + role + `"}}}`
	return aaccOK(t, ts, http.MethodPost, "/entitlements", body, aaccSigned)["entitlementId"].(string)
}

func TestAccountAccessStage1Applications(t *testing.T) {
	_, ts := newAaccTestServer(t)

	// An unknown Identity Center instance fails the create asynchronously.
	bad := aaccOK(t, ts, http.MethodPost, "/applications", `{"identitySource":{"identityCenter":{"instanceArn":"arn:aws:sso:::instance/ssoins-1111111111111111"}}}`, aaccSigned)["applicationArn"].(string)
	got := aaccOK(t, ts, http.MethodGet, "/applications/"+url.PathEscape(bad), "", aaccSigned)
	if got["status"] != "CREATE_IN_PROGRESS" {
		t.Fatalf("new application: %v", got)
	}
	time.Sleep(aaccProvisionDelay + 50*time.Millisecond)
	got = aaccOK(t, ts, http.MethodGet, "/applications/"+url.PathEscape(bad), "", aaccSigned)
	if errInfo, _ := got["error"].(map[string]any); got["status"] != "CREATE_FAILED" || errInfo["code"] != "RESOURCE_NOT_FOUND_ERROR" {
		t.Fatalf("failed application: %v", got)
	}

	// A failed application is replaced; the create is then idempotent, and a
	// different instance conflicts with it.
	app, tenant := aaccActiveApp(t, ts)
	if app == bad || !strings.HasPrefix(tenant, "aa-") {
		t.Fatalf("app %s tenant %s", app, tenant)
	}
	again := aaccOK(t, ts, http.MethodPost, "/applications", `{"identitySource":{"identityCenter":{"instanceArn":"`+aaccTestInstance+`"}}}`, aaccSigned)
	if again["applicationArn"] != app {
		t.Fatalf("idempotent create: %v", again)
	}
	if code := aaccFail(t, ts, http.MethodPost, "/applications", `{"identitySource":{"identityCenter":{"instanceArn":"arn:aws:sso:::instance/ssoins-2222222222222222"}}}`, aaccSigned, http.StatusBadRequest); code != "AlreadyCreatedException" {
		t.Fatalf("second instance: %s", code)
	}
	list := aaccOK(t, ts, http.MethodPost, "/applications-list", `{"maxResults":1}`, aaccSigned)["applications"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["tenantId"] != tenant {
		t.Fatalf("list: %v", list)
	}

	// Tags.
	tagPath := "/tags/" + url.PathEscape(app)
	aaccOK(t, ts, http.MethodPost, tagPath, `{"tags":{"env":"dev"}}`, aaccSigned)
	aaccOK(t, ts, http.MethodDelete, tagPath+"?tagKeys=team", "", aaccSigned)
	tags := aaccOK(t, ts, http.MethodGet, tagPath, "", aaccSigned)["tags"].(map[string]any)
	if len(tags) != 1 || tags["env"] != "dev" {
		t.Fatalf("tags: %v", tags)
	}
	if code := aaccFail(t, ts, http.MethodPost, tagPath, `{"tags":{"aws:x":"y"}}`, aaccSigned, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("aws: tag: %s", code)
	}

	// Delete is idempotent for this application and 404 for a stranger.
	aaccOK(t, ts, http.MethodDelete, "/applications/"+url.PathEscape(app), "", aaccSigned)
	aaccOK(t, ts, http.MethodDelete, "/applications/"+url.PathEscape(app), "", aaccSigned)
	aaccFail(t, ts, http.MethodGet, "/applications/"+url.PathEscape(app), "", aaccSigned, http.StatusNotFound)
	aaccFail(t, ts, http.MethodDelete, "/applications/"+url.PathEscape("arn:aws:account-access:us-east-1:123456789012:application/app-unknown00000000"), "", aaccSigned, http.StatusNotFound)
}

func TestAccountAccessStage1Entitlements(t *testing.T) {
	_, ts := newAaccTestServer(t)
	pending := aaccOK(t, ts, http.MethodPost, "/applications", `{"identitySource":{"identityCenter":{"instanceArn":"`+aaccTestInstance+`"}}}`, aaccSigned)["applicationArn"].(string)
	body := `{"applicationArn":"` + pending + `","entitlement":{"principalRole":{"principal":{"identityCenter":{"userId":"` + aaccTestUser + `"}},"roleArn":"` + aaccTestRole + `"}}}`
	if code := aaccFail(t, ts, http.MethodPost, "/entitlements", body, aaccSigned, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("entitlement before ACTIVE: %s", code)
	}
	app, _ := aaccActiveApp(t, ts)

	id := aaccEntitle(t, ts, app, `"userId":"`+aaccTestUser+`"`, aaccTestRole)
	if again := aaccEntitle(t, ts, app, `"userId":"`+aaccTestUser+`"`, aaccTestRole); again != id {
		t.Fatalf("idempotent entitlement: %s vs %s", again, id)
	}
	// A member account role is accepted with the account's Organizations name.
	member := aaccEntitle(t, ts, app, `"groupId":"`+aaccTestGroup+`"`, "arn:aws:iam::210987654321:role/Ops")

	for _, c := range []struct{ principal, role string }{
		{`"userId":"99999999-9999-9999-9999-999999999999"`, aaccTestRole},
		{`"userId":"` + aaccTestUser + `"`, "arn:aws:iam::123456789012:role/missing"},
		{`"userId":"` + aaccTestUser + `"`, "arn:aws:iam::999999999999:role/Ops"},
	} {
		b := `{"applicationArn":"` + app + `","entitlement":{"principalRole":{"principal":{"identityCenter":{` + c.principal + `}},"roleArn":"` + c.role + `"}}}`
		if code := aaccFail(t, ts, http.MethodPost, "/entitlements", b, aaccSigned, http.StatusNotFound); code != "ResourceNotFoundException" {
			t.Fatalf("%s %s: %s", c.principal, c.role, code)
		}
	}
	both := `{"applicationArn":"` + app + `","entitlement":{"principalRole":{"principal":{"identityCenter":{"userId":"99999999-9999-9999-9999-999999999999","groupId":"99999999-9999-9999-9999-999999999998"}},"roleArn":"` + aaccTestRole + `"}}}`
	aaccFail(t, ts, http.MethodPost, "/entitlements", both, aaccSigned, http.StatusBadRequest)

	got := aaccOK(t, ts, http.MethodGet, "/entitlements/"+member+"?applicationArn="+url.QueryEscape(app), "", aaccSigned)
	pr := got["entitlement"].(map[string]any)["principalRole"].(map[string]any)
	if pr["account"] != "210987654321" || pr["accountName"] != "stackyard-created-account" {
		t.Fatalf("member entitlement: %v", pr)
	}
	aaccFail(t, ts, http.MethodGet, "/entitlements/"+member, "", aaccSigned, http.StatusBadRequest) // applicationArn is required

	list := func(filter string) []any {
		return aaccOK(t, ts, http.MethodPost, "/entitlements-list", `{"applicationArn":"`+app+`","filter":{"principalRole":`+filter+`}}`, aaccSigned)["entitlements"].([]any)
	}
	if n := len(list(`{}`)); n != 2 {
		t.Fatalf("all entitlements: %d", n)
	}
	if l := list(`{"account":"210987654321"}`); len(l) != 1 || l[0].(map[string]any)["entitlementId"] != member {
		t.Fatalf("by account: %v", l)
	}
	if l := list(`{"principal":{"identityCenter":{"userId":"` + aaccTestUser + `"}}}`); len(l) != 1 {
		t.Fatalf("by user: %v", l)
	}
	page := aaccOK(t, ts, http.MethodPost, "/entitlements-list", `{"applicationArn":"`+app+`","filter":{"principalRole":{}},"maxResults":1}`, aaccSigned)
	if page["nextToken"] == nil || len(page["entitlements"].([]any)) != 1 {
		t.Fatalf("paging: %v", page)
	}

	// Delete is idempotent.
	del := "/entitlements/" + id + "?applicationArn=" + url.QueryEscape(app)
	aaccOK(t, ts, http.MethodDelete, del, "", aaccSigned)
	aaccOK(t, ts, http.MethodDelete, del, "", aaccSigned)
	aaccFail(t, ts, http.MethodGet, del, "", aaccSigned, http.StatusNotFound)
	aaccFail(t, ts, http.MethodDelete, "/entitlements/ent-unknown?applicationArn="+url.QueryEscape(app), "", aaccSigned, http.StatusNotFound)
}
