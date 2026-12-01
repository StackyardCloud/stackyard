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

var sauthzSigned = aaccReqOpts{service: "supportauthz"}

func sauthzPermitBody(name, key, extra string) string {
	return `{"name":"` + name + `","permit":{"actions":{"actions":["ec2:DescribeInstances"]},"resources":{"allResourcesInRegion":{}}` + extra + `},"signingKeyInfo":{"kmsKey":"` + key + `"},"supportCaseDisplayId":"case-42","tags":{"team":"ops"}}`
}

func sauthzOperatorRequest(t *testing.T, ts *httptest.Server, caseID string) string {
	t.Helper()
	resp, err := http.Post(ts.URL+"/_stackyard/supportauthz/permit-requests", "application/json",
		strings.NewReader(`{"supportCaseDisplayId":"`+caseID+`","permit":{"actions":{"allActions":{}},"resources":{"resources":["arn:aws:ec2:us-east-1:123456789012:instance/i-1"]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out := map[string]any{}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("permit request: %d %v %v", resp.StatusCode, out, err)
	}
	return out["requestArn"].(string)
}

func TestSupportAuthZStage1Permits(t *testing.T) {
	srv, ts := newAaccTestServer(t)
	signing, err := srv.kms.CreateKey("permits", "SIGN_VERIFY", "ECC_NIST_P384")
	if err != nil {
		t.Fatal(err)
	}
	rsa, err := srv.kms.CreateKey("wrong", "SIGN_VERIFY", "RSA_2048")
	if err != nil {
		t.Fatal(err)
	}
	if code := aaccFail(t, ts, http.MethodPost, "/support-permits", sauthzPermitBody("p1", rsa.Arn, ""), sauthzSigned, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("RSA key: %s", code)
	}
	aaccFail(t, ts, http.MethodPost, "/support-permits", sauthzPermitBody("p1", "arn:aws:kms:us-east-1:123456789012:key/missing", ""), sauthzSigned, http.StatusBadRequest)
	both := `{"name":"p1","permit":{"actions":{"allActions":{},"actions":["ec2:DescribeInstances"]},"resources":{"allResourcesInRegion":{}}},"signingKeyInfo":{"kmsKey":"` + signing.Arn + `"}}`
	aaccFail(t, ts, http.MethodPost, "/support-permits", both, sauthzSigned, http.StatusBadRequest)
	unknown := strings.Replace(sauthzPermitBody("p1", signing.Arn, ""), "ec2:DescribeInstances", "ec2:TerminateInstances", 1)
	aaccFail(t, ts, http.MethodPost, "/support-permits", unknown, sauthzSigned, http.StatusBadRequest)

	// A pending operator request for the case is accepted by the permit.
	accepted := sauthzOperatorRequest(t, ts, "case-42")
	created := aaccOK(t, ts, http.MethodPost, "/support-permits", sauthzPermitBody("p1", signing.Arn, ""), sauthzSigned)
	arn := created["arn"].(string)
	if created["status"] != "ACTIVE" {
		t.Fatalf("create: %v", created)
	}
	if status, out := aaccDo(t, ts, http.MethodPost, "/support-permits", sauthzPermitBody("p1", signing.Arn, ""), sauthzSigned); status != http.StatusConflict ||
		out["resourceId"] != arn || out["resourceType"] != "SupportPermit" || out["message"] == nil {
		t.Fatalf("duplicate name: %d %v", status, out)
	}
	// A permit whose window has not opened is INACTIVE.
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	later := aaccOK(t, ts, http.MethodPost, "/support-permits", sauthzPermitBody("p2", signing.Arn, `,"conditions":[{"allowAfter":"`+future+`"}]`), sauthzSigned)
	if later["status"] != "INACTIVE" {
		t.Fatalf("future window: %v", later)
	}
	aaccFail(t, ts, http.MethodPost, "/support-permits", sauthzPermitBody("p3", signing.Arn, `,"conditions":[{"allowAfter":"`+future+`","allowBefore":"2020-01-01T00:00:00Z"}]`), sauthzSigned, http.StatusBadRequest)

	if got := aaccOK(t, ts, http.MethodGet, "/support-permits/p1", "", sauthzSigned); got["arn"] != arn || got["tags"] == nil {
		t.Fatalf("get by name: %v", got)
	}
	active := aaccOK(t, ts, http.MethodGet, "/support-permits?supportPermitStatuses=ACTIVE", "", sauthzSigned)["supportPermits"].([]any)
	if len(active) != 1 {
		t.Fatalf("active permits: %v", active)
	}

	// Requests: the accepted one can't be rejected; a fresh one can.
	if code := aaccFail(t, ts, http.MethodPut, "/support-permit-requests/"+url.PathEscape(accepted)+"/reject", "", sauthzSigned, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("reject accepted: %s", code)
	}
	pending := sauthzOperatorRequest(t, ts, "case-7")
	aaccOK(t, ts, http.MethodPut, "/support-permit-requests/"+url.PathEscape(pending)+"/reject", "", sauthzSigned)
	reqs := aaccOK(t, ts, http.MethodGet, "/support-permit-requests?supportCaseDisplayId=case-7", "", sauthzSigned)["supportPermitRequests"].([]any)
	if len(reqs) != 1 || reqs[0].(map[string]any)["status"] != "REJECTED" {
		t.Fatalf("requests: %v", reqs)
	}
	aaccFail(t, ts, http.MethodPut, "/support-permit-requests/"+url.PathEscape("arn:aws:supportauthz:us-east-1:123456789012:support-permit-request/none")+"/reject", "", sauthzSigned, http.StatusNotFound)

	// Tags.
	tagPath := "/tags/" + url.PathEscape(arn)
	aaccOK(t, ts, http.MethodPost, tagPath, `{"tags":{"env":"prod"}}`, sauthzSigned)
	aaccOK(t, ts, http.MethodDelete, tagPath+"?tagKeys=team", "", sauthzSigned)
	if tags := aaccOK(t, ts, http.MethodGet, tagPath, "", sauthzSigned)["tags"].(map[string]any); len(tags) != 1 || tags["env"] != "prod" {
		t.Fatalf("tags: %v", tags)
	}

	// Delete reports DELETING, then the permit is gone.
	if del := aaccOK(t, ts, http.MethodDelete, "/support-permits/"+url.PathEscape(arn), "", sauthzSigned); del["status"] != "DELETING" {
		t.Fatalf("delete: %v", del)
	}
	time.Sleep(sauthzDeleteDelay + 50*time.Millisecond)
	if code := aaccFail(t, ts, http.MethodGet, "/support-permits/p1", "", sauthzSigned, http.StatusNotFound); code != "ResourceNotFoundException" {
		t.Fatalf("deleted permit: %s", code)
	}

	// Actions.
	if got := aaccOK(t, ts, http.MethodGet, "/actions/rds:RebootDBInstance", "", sauthzSigned); got["service"] != "rds" {
		t.Fatalf("get action: %v", got)
	}
	aaccFail(t, ts, http.MethodGet, "/actions/rds:DropDatabase", "", sauthzSigned, http.StatusNotFound)
	if n := len(aaccOK(t, ts, http.MethodGet, "/actions?service=ec2", "", sauthzSigned)["actionSummaries"].([]any)); n != 3 {
		t.Fatalf("ec2 actions: %d", n)
	}
	aaccFail(t, ts, http.MethodGet, "/actions", "", sauthzSigned, http.StatusBadRequest)
}
