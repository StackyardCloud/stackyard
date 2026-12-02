package server

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

const ccmp2Campaign = `{"name":"journey","connectInstanceId":"instance-000001",
	"channelSubtypeConfig":{
		"telephony":{"connectQueueId":"queue-000001","outboundMode":{"predictive":{"bandwidthAllocation":1}},
			"defaultOutboundConfig":{"connectContactFlowId":"contact-flow-000001"}},
		"sms":{"outboundMode":{"agentless":{}},"defaultOutboundConfig":{
			"connectSourcePhoneNumberArn":"arn:aws:connect:us-east-1:123456789012:phone-number/p1",
			"wisdomTemplateArn":"arn:aws:wisdom:us-east-1:123456789012:template/t1"}}},
	"schedule":{"startTime":1767225600,"endTime":1798761600},
	"communicationTimeConfig":{"localTimeZoneConfig":{"defaultTimeZone":"UTC"},
		"telephony":{"openHours":{"dailyHours":{"MONDAY":[{"startTime":"T09:00","endTime":"T17:00"}]}}},
		"sms":{"openHours":{"dailyHours":{"MONDAY":[{"startTime":"T09:00","endTime":"T17:00"}]}}}},
	"entryLimitsConfig":{"maxEntryCount":3,"minEntryInterval":"PT1H"}}`

func TestConnectCampaignsV2Stage1Lifecycle(t *testing.T) {
	_, ts := newConnectTestServer(t)
	ccmpFail(t, ts, http.MethodPut, "/v2/campaigns", ccmp2Campaign, http.StatusNotFound, "ResourceNotFoundException")
	ccmpOnboard(t, ts, "/v2")
	// V1 keeps its own onboarding state.
	ccmpFail(t, ts, http.MethodGet, "/connect-instance/instance-000001/config", "", http.StatusNotFound, "ResourceNotFoundException")

	ccmpFail(t, ts, http.MethodPut, "/v2/campaigns", `{"name":"x","connectInstanceId":"instance-000001","channelSubtypeConfig":{"telephony":{"outboundMode":{"progressive":{"bandwidthAllocation":1}},"defaultOutboundConfig":{"connectContactFlowId":"contact-flow-000001"}}}}`,
		http.StatusBadRequest, "ValidationException")
	ccmpFail(t, ts, http.MethodPut, "/v2/campaigns", `{"name":"x","connectInstanceId":"instance-000001","schedule":{"startTime":1798761600,"endTime":1767225600}}`,
		http.StatusBadRequest, "ValidationException")
	id := ccmpOK(t, ts, http.MethodPut, "/v2/campaigns", ccmp2Campaign)["id"].(string)
	// V1 doesn't see v2 campaigns.
	ccmpFail(t, ts, http.MethodGet, "/campaigns/"+id, "", http.StatusNotFound, "ResourceNotFoundException")

	list := ccmpOK(t, ts, http.MethodPost, "/v2/campaigns-summary", `{}`)["campaignSummaryList"].([]any)
	if len(list) != 1 || fmt.Sprint(list[0].(map[string]any)["channelSubtypes"]) != "[SMS TELEPHONY]" {
		t.Fatalf("list: %v", list)
	}

	// Per-channel deletes and updates.
	base := "/v2/campaigns/" + id
	ccmpOK(t, ts, http.MethodDelete, base+"/channel-subtype-config?channelSubtype=SMS", "")
	ccmpFail(t, ts, http.MethodDelete, base+"/channel-subtype-config?channelSubtype=SMS", "", http.StatusNotFound, "ResourceNotFoundException")
	ccmpOK(t, ts, http.MethodDelete, base+"/communication-time?config=SMS", "")
	ccmpOK(t, ts, http.MethodDelete, base+"/entry-limits", "")
	ccmpOK(t, ts, http.MethodPost, base+"/communication-limits", `{"communicationLimitsOverride":{"allChannelSubtypes":{"communicationLimitsList":[{"maxCountPerRecipient":2,"frequency":1,"unit":"DAY"}]}}}`)
	ccmpOK(t, ts, http.MethodPost, base+"/flow", `{"connectCampaignFlowArn":"arn:aws:connect:us-east-1:123456789012:instance/instance-000001/contact-flow/contact-flow-000001"}`)
	ccmpOK(t, ts, http.MethodPost, base+"/source", `{"source":{"eventTrigger":{"customerProfilesDomainArn":"arn:aws:profile:us-east-1:123456789012:domains/d1"}}}`)
	bad := ccmpFail(t, ts, http.MethodPost, base+"/schedule", `{"schedule":{"startTime":1798761600,"endTime":1767225600}}`, http.StatusBadRequest, "ValidationException")
	if !strings.Contains(bad["message"].(string), "endTime must be after startTime") {
		t.Fatalf("schedule error: %v", bad)
	}
	ccmpFail(t, ts, http.MethodPost, base+"/channel-subtype-config", `{"channelSubtypeConfig":{"telephony":{"connectQueueId":"nope","outboundMode":{"progressive":{"bandwidthAllocation":1}},"defaultOutboundConfig":{"connectContactFlowId":"contact-flow-000001"}}}}`,
		http.StatusNotFound, "ResourceNotFoundException")
	c := ccmpOK(t, ts, http.MethodGet, base, "")["campaign"].(map[string]any)
	if c["channelSubtypeConfig"].(map[string]any)["sms"] != nil || c["communicationTimeConfig"].(map[string]any)["sms"] != nil ||
		c["entryLimitsConfig"] != nil || c["communicationLimitsOverride"] == nil || c["connectCampaignFlowArn"] == nil || c["lastModifiedTime"] == nil {
		t.Fatalf("describe: %v", c)
	}

	// Outbound requests need a running campaign and a configured channel.
	exp := time.Now().Add(time.Hour).Unix()
	send := fmt.Sprintf(`{"outboundRequests":[
		{"clientToken":"t1","expirationTime":%d,"channelSubtypeParameters":{"telephony":{"destinationPhoneNumber":"+15550100","attributes":{}}}},
		{"clientToken":"t2","expirationTime":%d,"channelSubtypeParameters":{"email":{"destinationEmailAddress":"a@example.com","templateParameters":{}}}}]}`, exp, exp)
	ccmpFail(t, ts, http.MethodPut, base+"/outbound-requests", send, http.StatusConflict, "InvalidCampaignStateException")
	ccmpOK(t, ts, http.MethodPost, base+"/start", "")
	out := ccmpOK(t, ts, http.MethodPut, base+"/outbound-requests", send)
	if len(out["successfulRequests"].([]any)) != 1 || out["failedRequests"].([]any)[0].(map[string]any)["failureCode"] != "InvalidInput" {
		t.Fatalf("outbound: %v", out)
	}
	prof := ccmpOK(t, ts, http.MethodPut, base+"/profile-outbound-requests", `{"profileOutboundRequests":[{"clientToken":"p1","profileId":"0123456789abcdef0123456789abcdef"}]}`)
	if len(prof["successfulRequests"].([]any)) != 1 {
		t.Fatalf("profile outbound (event-trigger source): %v", prof)
	}

	// Instance integrations and limits.
	inst := "/v2/connect-instance/instance-000001"
	lambda := `{"lambda":{"functionArn":"arn:aws:lambda:us-east-1:123456789012:function:f1"}}`
	ccmpOK(t, ts, http.MethodPut, inst+"/integrations", `{"integrationConfig":`+lambda+`}`)
	ccmpOK(t, ts, http.MethodPut, inst+"/integrations", `{"integrationConfig":{"qConnect":{"knowledgeBaseArn":"arn:aws:wisdom:us-east-1:123456789012:knowledge-base/k1"}}}`)
	page := ccmpOK(t, ts, http.MethodGet, inst+"/integrations?maxResults=1", "")
	if len(page["integrationSummaryList"].([]any)) != 1 || page["nextToken"] != "1" {
		t.Fatalf("integrations: %v", page)
	}
	ccmpOK(t, ts, http.MethodPost, inst+"/integrations/delete", `{"integrationIdentifier":`+lambda+`}`)
	ccmpFail(t, ts, http.MethodPost, inst+"/integrations/delete", `{"integrationIdentifier":`+lambda+`}`, http.StatusNotFound, "ResourceNotFoundException")
	ccmpOK(t, ts, http.MethodPut, inst+"/communication-limits", `{"communicationLimitsConfig":{"allChannelSubtypes":{"communicationLimitsList":[{"maxCountPerRecipient":5,"frequency":7,"unit":"DAY"}]}}}`)
	lim := ccmpOK(t, ts, http.MethodGet, inst+"/communication-limits", "")["communicationLimitsConfig"].(map[string]any)
	if lim["allChannelSubtypes"] == nil {
		t.Fatalf("limits: %v", lim)
	}

	// DELETE_ALL offboarding removes the instance's campaigns.
	ccmpOK(t, ts, http.MethodDelete, inst+"/config?campaignDeletionPolicy=DELETE_ALL", "")
	ccmpFail(t, ts, http.MethodGet, base, "", http.StatusNotFound, "ResourceNotFoundException")
	ccmpFail(t, ts, http.MethodGet, inst+"/communication-limits", "", http.StatusNotFound, "ResourceNotFoundException")
}
