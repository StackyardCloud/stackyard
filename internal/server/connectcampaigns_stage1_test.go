package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

// ccmpOnboard onboards instance-000001 under prefix ("" or "/v2") and waits
// for the job to succeed.
func ccmpOnboard(t *testing.T, ts *httptest.Server, prefix string) {
	t.Helper()
	base := prefix + "/connect-instance/instance-000001/onboarding"
	ccmpOK(t, ts, http.MethodPut, base, `{"encryptionConfig":{"enabled":false}}`)
	for range 50 {
		job := ccmpOK(t, ts, http.MethodGet, base, "")["connectInstanceOnboardingJobStatus"].(map[string]any)
		if job["status"] == "SUCCEEDED" {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("onboarding never succeeded")
}

const ccmpV1Campaign = `{"name":%q,"connectInstanceId":"instance-000001",
	"dialerConfig":{"progressiveDialerConfig":{"bandwidthAllocation":0.5}},
	"outboundCallConfig":{"connectContactFlowId":%q,"connectQueueId":"queue-000001"},"tags":{"team":"sales"}}`

func TestConnectCampaignsStage1Lifecycle(t *testing.T) {
	_, ts := newConnectTestServer(t)
	flow := "arn:aws:connect:us-east-1:123456789012:instance/instance-000001/contact-flow/contact-flow-000001"

	// Campaigns need an onboarded instance, and onboarding needs Connect.
	ccmpFail(t, ts, http.MethodPut, "/campaigns", fmt.Sprintf(ccmpV1Campaign, "early", flow), http.StatusNotFound, "ResourceNotFoundException")
	ccmpFail(t, ts, http.MethodPut, "/connect-instance/nope/onboarding", `{"encryptionConfig":{"enabled":false}}`, http.StatusNotFound, "ResourceNotFoundException")
	ccmpFail(t, ts, http.MethodPut, "/connect-instance/instance-000001/onboarding", `{"encryptionConfig":{"enabled":true}}`, http.StatusBadRequest, "ValidationException")
	ccmpFail(t, ts, http.MethodGet, "/connect-instance/instance-000001/config", "", http.StatusNotFound, "ResourceNotFoundException")
	ccmpOnboard(t, ts, "")
	cfg := ccmpOK(t, ts, http.MethodGet, "/connect-instance/instance-000001/config", "")["connectInstanceConfig"].(map[string]any)
	if cfg["connectInstanceId"] != "instance-000001" || cfg["serviceLinkedRoleArn"] == "" {
		t.Fatalf("config: %v", cfg)
	}

	// Connect references are checked.
	ccmpFail(t, ts, http.MethodPut, "/campaigns", fmt.Sprintf(ccmpV1Campaign, "c", "missing-flow"), http.StatusNotFound, "ResourceNotFoundException")
	ccmpFail(t, ts, http.MethodPut, "/campaigns", `{"name":"c","connectInstanceId":"instance-000001","dialerConfig":{"predictiveDialerConfig":{"bandwidthAllocation":1}},"outboundCallConfig":{"connectContactFlowId":"contact-flow-000001"}}`,
		http.StatusBadRequest, "ValidationException")
	ccmpFail(t, ts, http.MethodPut, "/campaigns", `{"name":"c","connectInstanceId":"instance-000001","dialerConfig":{},"outboundCallConfig":{"connectContactFlowId":"contact-flow-000001"}}`,
		http.StatusBadRequest, "ValidationException")
	created := ccmpOK(t, ts, http.MethodPut, "/campaigns", fmt.Sprintf(ccmpV1Campaign, "spring", flow))
	id, arn := created["id"].(string), created["arn"].(string)
	other := ccmpOK(t, ts, http.MethodPut, "/campaigns", `{"name":"robo","connectInstanceId":"instance-000001","dialerConfig":{"agentlessDialerConfig":{}},"outboundCallConfig":{"connectContactFlowId":"contact-flow-000001"}}`)["id"].(string)

	// State machine.
	get := func() string { return ccmpOK(t, ts, http.MethodGet, "/campaigns/"+id+"/state", "")["state"].(string) }
	if get() != "Initialized" {
		t.Fatalf("new campaign: %s", get())
	}
	dial := func(token string, expires time.Time) map[string]any {
		return ccmpOK(t, ts, http.MethodPut, "/campaigns/"+id+"/dial-requests", fmt.Sprintf(
			`{"dialRequests":[{"clientToken":%q,"phoneNumber":"+15550100","expirationTime":%d,"attributes":{"k":"v"}}]}`, token, expires.Unix()))
	}
	out := ccmpFail(t, ts, http.MethodPut, "/campaigns/"+id+"/dial-requests",
		`{"dialRequests":[{"clientToken":"a","phoneNumber":"+15550100","expirationTime":4102444800,"attributes":{}}]}`, http.StatusConflict, "InvalidCampaignStateException")
	if out["state"] != "Initialized" {
		t.Fatalf("state in error: %v", out)
	}
	ccmpFail(t, ts, http.MethodPost, "/campaigns/"+id+"/pause", "", http.StatusConflict, "InvalidCampaignStateException")
	ccmpOK(t, ts, http.MethodPost, "/campaigns/"+id+"/start", "")
	ccmpFail(t, ts, http.MethodPost, "/campaigns/"+id+"/start", "", http.StatusConflict, "InvalidCampaignStateException")
	first := dial("tok-1", time.Now().Add(time.Hour))["successfulRequests"].([]any)[0].(map[string]any)["id"]
	again := dial("tok-1", time.Now().Add(time.Hour))["successfulRequests"].([]any)[0].(map[string]any)["id"]
	if first == nil || first != again {
		t.Fatalf("client tokens are idempotent: %v %v", first, again)
	}
	if failed := dial("tok-2", time.Now().Add(-time.Hour))["failedRequests"].([]any); len(failed) != 1 || failed[0].(map[string]any)["failureCode"] != "InvalidInput" {
		t.Fatalf("expired request: %v", failed)
	}
	ccmpOK(t, ts, http.MethodPost, "/campaigns/"+id+"/pause", "")
	ccmpOK(t, ts, http.MethodPost, "/campaigns/"+id+"/resume", "")
	ccmpOK(t, ts, http.MethodPost, "/campaigns/"+id+"/stop", "")
	ccmpFail(t, ts, http.MethodPost, "/campaigns/"+id+"/resume", "", http.StatusConflict, "InvalidCampaignStateException")
	if get() != "Stopped" {
		t.Fatalf("stopped: %s", get())
	}
	batch := ccmpOK(t, ts, http.MethodPost, "/campaigns-state", fmt.Sprintf(`{"campaignIds":[%q,%q,"gone"]}`, id, other))
	if len(batch["successfulRequests"].([]any)) != 2 || len(batch["failedRequests"].([]any)) != 1 {
		t.Fatalf("state batch: %v", batch)
	}

	// Updates are reflected by Describe.
	ccmpOK(t, ts, http.MethodPost, "/campaigns/"+id+"/name", `{"name":"summer"}`)
	ccmpOK(t, ts, http.MethodPost, "/campaigns/"+id+"/dialer-config", `{"dialerConfig":{"predictiveDialerConfig":{"bandwidthAllocation":0.2}}}`)
	ccmpFail(t, ts, http.MethodPost, "/campaigns/"+id+"/outbound-call-config", `{"connectContactFlowId":"nope"}`, http.StatusNotFound, "ResourceNotFoundException")
	ccmpOK(t, ts, http.MethodPost, "/campaigns/"+id+"/outbound-call-config", `{"connectSourcePhoneNumber":"+15550199"}`)
	c := ccmpOK(t, ts, http.MethodGet, "/campaigns/"+id, "")["campaign"].(map[string]any)
	call := c["outboundCallConfig"].(map[string]any)
	if c["name"] != "summer" || c["dialerConfig"].(map[string]any)["predictiveDialerConfig"] == nil ||
		call["connectSourcePhoneNumber"] != "+15550199" || call["connectQueueId"] != "queue-000001" || c["tags"].(map[string]any)["team"] != "sales" {
		t.Fatalf("describe: %v", c)
	}

	// Tags.
	tagPath := "/tags/" + url.PathEscape(arn)
	ccmpOK(t, ts, http.MethodPost, tagPath, `{"tags":{"env":"test"}}`)
	ccmpFail(t, ts, http.MethodPost, tagPath, `{"tags":{"aws:x":"y"}}`, http.StatusBadRequest, "ValidationException")
	ccmpOK(t, ts, http.MethodDelete, tagPath+"?tagKeys=team", "")
	if tags := ccmpOK(t, ts, http.MethodGet, tagPath, "")["tags"].(map[string]any); len(tags) != 1 || tags["env"] != "test" {
		t.Fatalf("tags: %v", tags)
	}
	ccmpFail(t, ts, http.MethodGet, "/tags/"+url.PathEscape("arn:aws:connect-campaigns:us-east-1:123456789012:campaign/nope"), "", http.StatusNotFound, "ResourceNotFoundException")

	// Listing pages and filters by instance.
	page := ccmpOK(t, ts, http.MethodPost, "/campaigns-summary", `{"maxResults":1,"filters":{"instanceIdFilter":{"value":"instance-000001","operator":"Eq"}}}`)
	if len(page["campaignSummaryList"].([]any)) != 1 || page["nextToken"] != "1" {
		t.Fatalf("page: %v", page)
	}
	if rest := ccmpOK(t, ts, http.MethodPost, "/campaigns-summary", `{"nextToken":"1"}`); len(rest["campaignSummaryList"].([]any)) != 1 || rest["nextToken"] != nil {
		t.Fatalf("second page: %v", rest)
	}
	if none := ccmpOK(t, ts, http.MethodPost, "/campaigns-summary", `{"filters":{"instanceIdFilter":{"value":"other","operator":"Eq"}}}`); len(none["campaignSummaryList"].([]any)) != 0 {
		t.Fatalf("filter: %v", none)
	}
	ccmpFail(t, ts, http.MethodPost, "/campaigns-summary", `{"nextToken":"99"}`, http.StatusBadRequest, "ValidationException")

	// Offboarding waits for the campaigns to go.
	ccmpFail(t, ts, http.MethodDelete, "/connect-instance/instance-000001/config", "", http.StatusConflict, "InvalidStateException")
	ccmpOK(t, ts, http.MethodDelete, "/campaigns/"+id, "")
	ccmpOK(t, ts, http.MethodDelete, "/campaigns/"+other, "")
	ccmpFail(t, ts, http.MethodGet, "/campaigns/"+id, "", http.StatusNotFound, "ResourceNotFoundException")
	ccmpOK(t, ts, http.MethodDelete, "/connect-instance/instance-000001/onboarding", "")
	ccmpFail(t, ts, http.MethodGet, "/connect-instance/instance-000001/onboarding", "", http.StatusNotFound, "ResourceNotFoundException")
	ccmpOK(t, ts, http.MethodDelete, "/connect-instance/instance-000001/config", "")
	ccmpFail(t, ts, http.MethodGet, "/connect-instance/instance-000001/config", "", http.StatusNotFound, "ResourceNotFoundException")
}
