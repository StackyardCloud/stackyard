package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func pcchanOpNames() []string {
	var out []string
	for _, op := range pcchanOperations {
		out = append(out, op.Name)
	}
	return out
}

func pcchanJSON(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

// pcchanNewPMA creates a PMA for account and returns its ID and the ID of
// the handshake that was sent for it.
func pcchanNewPMA(t *testing.T, ts *httptest.Server, name, account string) (string, string) {
	t.Helper()
	out := pcbenOK(t, ts, pcchanAPI, "CreateProgramManagementAccount", pcchanJSON(map[string]any{"catalog": "AWS",
		"program": "MANAGED_SERVICES_PROVIDER", "displayName": name, "accountId": account}))
	pma := out["programManagementAccountDetail"].(map[string]any)["id"].(string)
	hs := pcbenOK(t, ts, pcchanAPI, "ListChannelHandshakes", pcchanJSON(map[string]any{"catalog": "AWS",
		"handshakeType": "PROGRAM_MANAGEMENT_ACCOUNT", "participantType": "SENDER", "associatedResourceIdentifiers": []string{pma}}))["items"].([]any)
	if len(hs) != 1 {
		t.Fatalf("PMA handshakes: %v", hs)
	}
	return pma, hs[0].(map[string]any)["id"].(string)
}

func pcchanNewRel(t *testing.T, ts *httptest.Server, pma, assoc, account string) string {
	t.Helper()
	out := pcbenOK(t, ts, pcchanAPI, "CreateRelationship", pcchanJSON(map[string]any{"catalog": "AWS", "associationType": assoc,
		"programManagementAccountIdentifier": pma, "associatedAccountId": account, "displayName": "cust", "sector": "COMMERCIAL"}))
	return out["relationshipDetail"].(map[string]any)["id"].(string)
}

func pcchanPMAStatus(t *testing.T, ts *httptest.Server, pma string) string {
	t.Helper()
	for _, it := range pcbenOK(t, ts, pcchanAPI, "ListProgramManagementAccounts", `{"catalog":"AWS"}`)["items"].([]any) {
		if m := it.(map[string]any); m["id"] == pma {
			return m["status"].(string)
		}
	}
	return ""
}

func TestPartnerCentralChannelStage1ProgramManagementAccounts(t *testing.T) {
	_, ts := newPcbenTestServer(t)
	pma, hs := pcchanNewPMA(t, ts, "msp", pcbenAccount)
	if s := pcchanPMAStatus(t, ts, pma); s != "PENDING" {
		t.Fatalf("new PMA: %s", s)
	}
	pcbenFail(t, ts, pcchanAPI, "CreateProgramManagementAccount", `{"catalog":"AWS","program":"DISTRIBUTION","displayName":"msp","accountId":"210987654321"}`, http.StatusConflict, "ConflictException")
	// Relationships need an ACTIVE PMA.
	pcbenFail(t, ts, pcchanAPI, "CreateRelationship", pcchanJSON(map[string]any{"catalog": "AWS", "associationType": "END_CUSTOMER",
		"programManagementAccountIdentifier": pma, "associatedAccountId": "210987654321", "displayName": "c", "sector": "COMMERCIAL"}), http.StatusConflict, "ConflictException")

	// This account receives its own PMA's handshake, so it can accept it once.
	out := pcbenOK(t, ts, pcchanAPI, "AcceptChannelHandshake", `{"catalog":"AWS","identifier":"`+hs+`"}`)
	if out["channelHandshakeDetail"].(map[string]any)["status"] != "ACCEPTED" || pcchanPMAStatus(t, ts, pma) != "ACTIVE" {
		t.Fatalf("accept: %v", out)
	}
	e := pcbenFail(t, ts, pcchanAPI, "RejectChannelHandshake", `{"catalog":"AWS","identifier":"`+hs+`"}`, http.StatusBadRequest, "ValidationException")
	if e["reason"] != "BUSINESS_VALIDATION_FAILED" {
		t.Fatalf("reject after accept: %v", e)
	}

	// A PMA for another account: only that account may accept; we may cancel.
	other, otherHS := pcchanNewPMA(t, ts, "dist", "210987654321")
	pcbenFail(t, ts, pcchanAPI, "AcceptChannelHandshake", `{"catalog":"AWS","identifier":"`+otherHS+`"}`, http.StatusForbidden, "AccessDeniedException")
	pcbenOK(t, ts, pcchanAPI, "CancelChannelHandshake", `{"catalog":"AWS","identifier":"`+otherHS+`"}`)
	if s := pcchanPMAStatus(t, ts, other); s != "INACTIVE" {
		t.Fatalf("canceled PMA: %s", s)
	}
	recv := pcbenOK(t, ts, pcchanAPI, "ListChannelHandshakes", `{"catalog":"AWS","handshakeType":"PROGRAM_MANAGEMENT_ACCOUNT","participantType":"RECEIVER"}`)["items"].([]any)
	if len(recv) != 1 {
		t.Fatalf("received handshakes: %v", recv)
	}

	// Updates check the revision.
	pcbenFail(t, ts, pcchanAPI, "UpdateProgramManagementAccount", `{"catalog":"AWS","identifier":"`+pma+`","revision":"7","displayName":"x"}`, http.StatusConflict, "ConflictException")
	up := pcbenOK(t, ts, pcchanAPI, "UpdateProgramManagementAccount", `{"catalog":"AWS","identifier":"`+pma+`","revision":"1","displayName":"renamed"}`)
	if d := up["programManagementAccountDetail"].(map[string]any); d["revision"] != "2" || d["displayName"] != "renamed" {
		t.Fatalf("update: %v", up)
	}

	// A PMA with relationships can't be deleted.
	rel := pcchanNewRel(t, ts, pma, "END_CUSTOMER", "210987654321")
	pcbenFail(t, ts, pcchanAPI, "CreateRelationship", pcchanJSON(map[string]any{"catalog": "AWS", "associationType": "END_CUSTOMER",
		"programManagementAccountIdentifier": pma, "associatedAccountId": "210987654321", "displayName": "c", "sector": "COMMERCIAL"}), http.StatusConflict, "ConflictException")
	pcbenFail(t, ts, pcchanAPI, "DeleteProgramManagementAccount", `{"catalog":"AWS","identifier":"`+pma+`"}`, http.StatusConflict, "ConflictException")
	pcbenOK(t, ts, pcchanAPI, "DeleteRelationship", `{"catalog":"AWS","identifier":"`+rel+`","programManagementAccountIdentifier":"`+pma+`"}`)
	pcbenOK(t, ts, pcchanAPI, "DeleteProgramManagementAccount", `{"catalog":"AWS","identifier":"`+pma+`"}`)
	e = pcbenFail(t, ts, pcchanAPI, "UpdateProgramManagementAccount", `{"catalog":"AWS","identifier":"`+pma+`"}`, http.StatusNotFound, "ResourceNotFoundException")
	if e["resourceId"] != pma || e["message"] == nil {
		t.Fatalf("not found shape: %v", e)
	}
}

func TestPartnerCentralChannelStage1ServicePeriodsAndContracts(t *testing.T) {
	srv, ts := newPcbenTestServer(t)
	pma, hs := pcchanNewPMA(t, ts, "msp", pcbenAccount)
	pcbenOK(t, ts, pcchanAPI, "AcceptChannelHandshake", `{"catalog":"AWS","identifier":"`+hs+`"}`)
	rel := pcchanNewRel(t, ts, pma, "MANAGED_SERVICES_END_CUSTOMER", pcbenAccount)

	start := func(extra map[string]any) (int, map[string]any) {
		p := map[string]any{"programManagementAccountIdentifier": pma, "servicePeriodType": "MINIMUM_NOTICE_PERIOD", "minimumNoticeDays": "30"}
		for k, v := range extra {
			p[k] = v
		}
		return pcbenCall(t, ts, pcchanAPI, "CreateChannelHandshake", pcchanJSON(map[string]any{"catalog": "AWS",
			"handshakeType": "START_SERVICE_PERIOD", "associatedResourceIdentifier": rel, "payload": map[string]any{"startServicePeriodPayload": p}}))
	}
	if status, _ := start(map[string]any{"servicePeriodType": "FIXED_COMMITMENT_PERIOD", "endDate": "2020-01-01T00:00:00Z"}); status != http.StatusBadRequest {
		t.Fatalf("past fixed commitment: %d", status)
	}
	status, out := start(nil)
	if status != http.StatusOK {
		t.Fatalf("start: %d %v", status, out)
	}
	if status, _ := start(nil); status != http.StatusConflict {
		t.Fatalf("second pending start: %d", status)
	}
	sh := out["channelHandshakeDetail"].(map[string]any)["id"].(string)
	pcbenOK(t, ts, pcchanAPI, "AcceptChannelHandshake", `{"catalog":"AWS","identifier":"`+sh+`"}`)
	got := pcbenOK(t, ts, pcchanAPI, "GetRelationship", `{"catalog":"AWS","programManagementAccountIdentifier":"`+pma+`","identifier":"`+rel+`"}`)["relationshipDetail"].(map[string]any)
	if got["startDate"] == nil || got["endDate"] != nil {
		t.Fatalf("service period started: %v", got)
	}
	if status, _ := start(nil); status != http.StatusBadRequest {
		t.Fatalf("start while active: %d", status)
	}

	// Contracts: PENDING until the customer countersigns, then ACCEPTED.
	contract := func(relID string) (int, map[string]any) {
		return pcbenCall(t, ts, pcchanAPI, "CreateChannelContract", pcchanJSON(map[string]any{"catalog": "AWS",
			"contractType": "MANAGED_SERVICES_ATTESTATION", "payload": map[string]any{"managedServicesAttestationPayload": map[string]any{
				"legalEntityName": "Cust Inc", "relationshipIdentifier": relID, "programManagementAccountIdentifier": pma,
				"endDate": time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339), "supportedServices": []string{"MONITORING"},
				"legalEntityAddress": map[string]any{"city": "Seattle", "stateOrRegion": "WA", "postalCode": "98101", "countryCode": "US", "addressLine": "1 Main"},
				"signatoryName":      "Sam", "signatoryEmail": "sam@example.com"}}}))
	}
	seller := pcchanNewRel(t, ts, pma, "DOWNSTREAM_SELLER", "210987654321")
	if status, _ := contract(seller); status != http.StatusBadRequest {
		t.Fatalf("contract on a seller relationship: %d", status)
	}
	status, out = contract(rel)
	if status != http.StatusOK {
		t.Fatalf("contract: %d %v", status, out)
	}
	cc := out["channelContractDetail"].(map[string]any)["id"].(string)
	if status, _ := contract(rel); status != http.StatusConflict {
		t.Fatalf("second contract: %d", status)
	}
	get := func() map[string]any {
		return pcbenOK(t, ts, pcchanAPI, "GetChannelContract", `{"catalog":"AWS","identifier":"`+cc+`"}`)["channelContractDetail"].(map[string]any)
	}
	if d := get(); d["status"] != "PENDING" || d["details"].(map[string]any)["managedServicesAttestationDetails"].(map[string]any)["legalEntityName"] != "Cust Inc" {
		t.Fatalf("new contract: %v", d)
	}
	st := srv.partnerCentralChannel
	st.mu.Lock()
	st.contracts[cc].acceptAt = time.Now().Add(-time.Second)
	st.mu.Unlock()
	if d := get(); d["status"] != "ACCEPTED" || d["respondedAt"] == nil {
		t.Fatalf("countersigned: %v", d)
	}
	rd := pcbenOK(t, ts, pcchanAPI, "GetRelationship", `{"catalog":"AWS","programManagementAccountIdentifier":"`+pma+`","identifier":"`+rel+`"}`)["relationshipDetail"].(map[string]any)
	if rd["channelContractId"] != cc {
		t.Fatalf("relationship contract: %v", rd)
	}
	pcbenFail(t, ts, pcchanAPI, "DeleteRelationship", `{"catalog":"AWS","identifier":"`+rel+`","programManagementAccountIdentifier":"`+pma+`"}`, http.StatusConflict, "ConflictException")
	list := pcbenOK(t, ts, pcchanAPI, "ListChannelContracts", `{"catalog":"AWS","contractType":"MANAGED_SERVICES_ATTESTATION","statuses":["ACCEPTED"]}`)["items"].([]any)
	if len(list) != 1 {
		t.Fatalf("accepted contracts: %v", list)
	}
	out = pcbenOK(t, ts, pcchanAPI, "CancelChannelContract", `{"catalog":"AWS","identifier":"`+cc+`","reason":"churned"}`)
	if d := out["channelContractDetail"].(map[string]any); d["status"] != "CANCELED" || d["cancellationReason"] != "churned" {
		t.Fatalf("cancel: %v", out)
	}
	pcbenFail(t, ts, pcchanAPI, "CancelChannelContract", `{"catalog":"AWS","identifier":"`+cc+`"}`, http.StatusConflict, "ConflictException")

	// Revoking ends the service period.
	out = pcbenOK(t, ts, pcchanAPI, "CreateChannelHandshake", pcchanJSON(map[string]any{"catalog": "AWS", "handshakeType": "REVOKE_SERVICE_PERIOD",
		"associatedResourceIdentifier": rel, "payload": map[string]any{"revokeServicePeriodPayload": map[string]any{"programManagementAccountIdentifier": pma}}}))
	pcbenOK(t, ts, pcchanAPI, "AcceptChannelHandshake", `{"catalog":"AWS","identifier":"`+out["channelHandshakeDetail"].(map[string]any)["id"].(string)+`"}`)
	rd = pcbenOK(t, ts, pcchanAPI, "GetRelationship", `{"catalog":"AWS","programManagementAccountIdentifier":"`+pma+`","identifier":"`+rel+`"}`)["relationshipDetail"].(map[string]any)
	if rd["endDate"] == nil {
		t.Fatalf("revoked: %v", rd)
	}
}

func TestPartnerCentralChannelStage1ListsAndTags(t *testing.T) {
	_, ts := newPcbenTestServer(t)
	for _, name := range []string{"a", "b", "c"} {
		pcchanNewPMA(t, ts, name, pcbenAccount)
	}
	page := pcbenOK(t, ts, pcchanAPI, "ListProgramManagementAccounts", `{"catalog":"AWS","maxResults":2,"sort":{"sortOrder":"Ascending","sortBy":"UpdatedAt"}}`)
	items := page["items"].([]any)
	if len(items) != 2 || items[0].(map[string]any)["displayName"] != "a" || page["nextToken"] == nil {
		t.Fatalf("page 1: %v", page)
	}
	page = pcbenOK(t, ts, pcchanAPI, "ListProgramManagementAccounts", `{"catalog":"AWS","nextToken":"`+page["nextToken"].(string)+`","sort":{"sortOrder":"Ascending","sortBy":"UpdatedAt"}}`)
	if items := page["items"].([]any); len(items) != 1 || items[0].(map[string]any)["displayName"] != "c" {
		t.Fatalf("page 2: %v", page)
	}
	if items := pcbenOK(t, ts, pcchanAPI, "ListProgramManagementAccounts", `{"catalog":"Sandbox"}`)["items"].([]any); len(items) != 0 {
		t.Fatalf("other catalog: %v", items)
	}
	pcbenFail(t, ts, pcchanAPI, "ListProgramManagementAccounts", `{"catalog":"Nope"}`, http.StatusBadRequest, "ValidationException")

	pma, _ := pcchanNewPMA(t, ts, "tagged", pcbenAccount)
	arn := "arn:aws:partnercentral:us-east-1:123456789012:catalog/AWS/program-management-account/" + pma
	pcbenOK(t, ts, pcchanAPI, "TagResource", `{"resourceArn":"`+arn+`","tags":[{"key":"team","value":"channel"},{"key":"env","value":"dev"}]}`)
	pcbenOK(t, ts, pcchanAPI, "UntagResource", `{"resourceArn":"`+arn+`","tagKeys":["env"]}`)
	tags := pcbenOK(t, ts, pcchanAPI, "ListTagsForResource", `{"resourceArn":"`+arn+`"}`)["tags"].([]any)
	if len(tags) != 1 || tags[0].(map[string]any)["key"] != "team" {
		t.Fatalf("tags: %v", tags)
	}
	pcbenFail(t, ts, pcchanAPI, "TagResource", `{"resourceArn":"`+strings.Replace(arn, pma, "pma-zzzzzzzzzzzzz", 1)+`","tags":[{"key":"a","value":"b"}]}`, http.StatusNotFound, "ResourceNotFoundException")
	var many []string
	for i := 0; i <= pcchanMaxTags; i++ {
		many = append(many, `{"key":"k`+string(rune('A'+i%26))+string(rune('a'+i/26))+`","value":"v"}`)
	}
	pcbenFail(t, ts, pcchanAPI, "TagResource", `{"resourceArn":"`+arn+`","tags":[`+strings.Join(many, ",")+`]}`, http.StatusPaymentRequired, "ServiceQuotaExceededException")
}
