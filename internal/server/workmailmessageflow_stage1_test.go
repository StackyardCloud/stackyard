package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

func TestWorkMailMessageFlowCatalogMatchesModel(t *testing.T) {
	model := awsmodels.WorkMailMessageFlowModel()
	if len(wmmfOperations) != len(model.Operations) {
		t.Fatalf("catalog %d, model %d", len(wmmfOperations), len(model.Operations))
	}
	for _, op := range wmmfOperations {
		if _, ok := model.Operations[op.Name]; !ok {
			t.Errorf("%s is not in the model", op.Name)
		}
	}
}

func wmmfInject(t *testing.T, ts *httptest.Server, org, query, msg string) (int, map[string]any) {
	t.Helper()
	resp, err := http.Post(ts.URL+"/_stackyard/workmailmessageflow/organizations/"+org+"/messages"+query, "message/rfc822", strings.NewReader(msg))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]any{}
	_ = json.Unmarshal(mustBody(t, resp), &out)
	return resp.StatusCode, out
}

func TestWorkMailMessageFlowRoundTrip(t *testing.T) {
	srv, ts := newRjdTestServer(t)
	org, _ := srv.workmail.Handle("CreateOrganization", map[string]any{"Alias": "acme"})["OrganizationId"].(string)
	msg := "From: a@example.org\r\nTo: bob@acme.example.com\r\nSubject: hi\r\n\r\n<script>alert(1)</script>\r\n"
	if status, _ := wmmfInject(t, ts, "m-missing", "", msg); status != http.StatusNotFound {
		t.Fatalf("unknown org: %d", status)
	}
	if status, _ := wmmfInject(t, ts, org, "", strings.Replace(msg, "acme.example.com", "elsewhere.com", 1)); status != http.StatusBadRequest {
		t.Fatalf("recipient outside the org: %d", status)
	}
	_, out := wmmfInject(t, ts, org, "", msg)
	id, _ := out["messageId"].(string)
	if id == "" {
		t.Fatalf("inject: %v", out)
	}
	resp := signedRequestWithService(t, http.MethodGet, ts.URL+"/messages/"+id, nil, nil, "workmailmessageflow")
	body := mustBody(t, resp)
	if resp.StatusCode != http.StatusOK || string(body) != msg || resp.Header.Get("Content-Type") != "application/octet-stream" || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("get: %d %q %v", resp.StatusCode, body, resp.Header)
	}
	if _, err := srv.s3.CreateBucket("mail"); err != nil {
		t.Fatal(err)
	}
	rewritten := "From: a@example.org\r\nTo: bob@acme.example.com\r\nSubject: [redacted]\r\n\r\nredacted\r\n"
	if _, err := srv.s3.PutObject("mail", "rewrites/one", "message/rfc822", []byte(rewritten), nil, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.s3.PutObject("mail", "rewrites/bad", "text/plain", []byte("not mime"), nil, "", ""); err != nil {
		t.Fatal(err)
	}
	put := func(key string) (int, map[string]any) {
		return rjdCall(t, ts, "workmailmessageflow", "POST", "/messages/"+id, `{"content":{"s3Reference":{"bucket":"mail","key":"`+key+`"}}}`)
	}
	if status, _ := put("rewrites/one"); status != http.StatusOK {
		t.Fatalf("put: %d", status)
	}
	if got := string(mustBody(t, signedRequestWithService(t, http.MethodGet, ts.URL+"/messages/"+id, nil, nil, "workmailmessageflow"))); got != rewritten {
		t.Fatalf("after put: %q", got)
	}
	if status, out := put("rewrites/missing"); status != http.StatusBadRequest || out["__code"] != "InvalidContentLocation" {
		t.Fatalf("missing object: %d %v", status, out)
	}
	if status, out := put("rewrites/bad"); status != http.StatusBadRequest || out["__code"] != "MessageRejected" {
		t.Fatalf("bad mime: %d %v", status, out)
	}
	_, frozen := wmmfInject(t, ts, org, "?frozen=true", msg)
	if status, out := rjdCall(t, ts, "workmailmessageflow", "POST", "/messages/"+frozen["messageId"].(string), `{"content":{"s3Reference":{"bucket":"mail","key":"rewrites/one"}}}`); status != http.StatusBadRequest || out["__code"] != "MessageFrozen" {
		t.Fatalf("frozen: %d %v", status, out)
	}
	if status, out := rjdCall(t, ts, "workmailmessageflow", "GET", "/messages/nope", ""); status != http.StatusNotFound || out["__code"] != "ResourceNotFoundException" {
		t.Fatalf("missing message: %d %v", status, out)
	}
	// WorkMail keeps its own JSON traffic.
	resp = signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte(`{}`), map[string]string{"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "WorkMailService.ListOrganizations"}, "workmail")
	if b := mustBody(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(string(b), org) {
		t.Fatalf("workmail: %d %s", resp.StatusCode, b)
	}
}
