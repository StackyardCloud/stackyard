package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestIAMToolboxStage1DeniedSignIn(t *testing.T) {
	srv, ts := newAaccTestServer(t)
	iam := aaccReqOpts{service: "iam"}
	aaccFail(t, ts, http.MethodGet, "/authorization-details/missing", "", iam, http.StatusNotFound)
	aaccFail(t, ts, http.MethodGet, "/authorization-details/NotLowerCase", "", iam, http.StatusBadRequest)

	aaccOK(t, ts, http.MethodPost, "/put-resource-permission-statement", `{"sourceIp":"203.0.113.0/24"}`, sginSigned)
	status, denied := sginAuthorize(t, ts, "")
	if status != http.StatusForbidden {
		t.Fatalf("sign-in was not denied: %d %v", status, denied)
	}
	id := denied["authorizationId"].(string)
	if !strings.Contains(denied["message"].(string), id) {
		t.Fatalf("denial message does not carry the authorization ID: %v", denied)
	}

	details := aaccOK(t, ts, http.MethodGet, "/authorization-details/"+id, "", iam)
	ctx := details["requestContext"].(map[string]any)
	if ctx["aws:SourceIp"] != "127.0.0.1" || ctx["aws:PrincipalArn"] != sginCaller {
		t.Fatalf("request context: %v", ctx)
	}
	eval := details["evaluations"].([]any)[0].(map[string]any)
	if eval["evaluatedEffect"] != "EXPLICIT_DENY" || eval["action"] != "signin:AuthorizeOAuth2Access" {
		t.Fatalf("evaluation: %v", eval)
	}
	policy := details["policies"].([]any)[0].(map[string]any)
	uri := policy["uri"].(string)
	if policy["type"] != "RESOURCE_BASED_POLICY" {
		t.Fatalf("policy: %v", policy)
	}

	// The captured document is the policy as it was: later changes don't
	// show in it.
	aaccOK(t, ts, http.MethodPost, "/put-resource-permission-statement", `{"requestedRegion":"eu-west-1"}`, sginSigned)
	doc := aaccOK(t, ts, http.MethodGet, "/authorization-details/"+id+"/policy?policyUri="+url.QueryEscape(uri), "", iam)["policyDocument"].(map[string]any)
	if n := len(doc["Statement"].([]any)); n != 1 {
		t.Fatalf("captured statements: %d", n)
	}
	raw, _ := json.Marshal(doc)
	if !json.Valid(raw) {
		t.Fatal("document is not JSON")
	}
	aaccFail(t, ts, http.MethodGet, "/authorization-details/"+id+"/policy?policyUri=arn:aws:iam::aws:policy/Nope", "", iam, http.StatusNotFound)
	aaccFail(t, ts, http.MethodGet, "/authorization-details/"+id+"/policy?policyUri=not-an-arn", "", iam, http.StatusBadRequest)
	aaccFail(t, ts, http.MethodGet, "/authorization-details/"+id+"/policy", "", iam, http.StatusBadRequest)

	// Records are bounded.
	for range iamtbMaxRecords + 5 {
		srv.iamToolbox.record(&iamtbRecord{context: map[string]string{}})
	}
	srv.iamToolbox.mu.Lock()
	n := len(srv.iamToolbox.records)
	srv.iamToolbox.mu.Unlock()
	if n != iamtbMaxRecords {
		t.Fatalf("records: %d", n)
	}
	aaccFail(t, ts, http.MethodGet, "/authorization-details/"+id, "", iam, http.StatusNotFound)
}
