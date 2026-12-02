package server

import (
	"net/http"
	"testing"
)

func TestAgentRegistryDiscovery(t *testing.T) {
	_, ts := newAgrTestServer(t)
	reg := agrcNewRegistry(t, ts, `{"name":"disc","approvalConfiguration":{"autoApprovalRules":["APPROVE_ALL"]}}`)
	id := agrcRegistryID(reg)
	var recs []string
	for _, name := range []string{"weather", "tides", "draft-only"} {
		rec := agrcNewRecord(t, ts, reg, name)
		recs = append(recs, rec)
		if name != "draft-only" {
			_, recID := agrcRecordRef(rec)
			agrcDo(t, ts, "POST", "/registries/"+id+"/records/"+recID+"/submit-for-approval", "", http.StatusAccepted)
		}
	}
	out := agrcDo(t, ts, "POST", "/discoverable-records-batch", `{"entries":[{"registryId":"`+id+`","recordIds":["`+recs[0]+`","`+recs[2]+`"]}]}`, http.StatusOK)
	if got := out["registryRecords"].([]any); len(got) != 1 || got[0].(map[string]any)["name"] != "weather" {
		t.Fatalf("batch records: %v", out)
	}
	if errs := out["errors"].([]any); len(errs) != 1 || errs[0].(map[string]any)["errorCode"] != "RESOURCE_NOT_FOUND" {
		t.Fatalf("batch errors: %v", out)
	}
	search := func(body string) []any {
		return agrcDo(t, ts, "POST", "/discoverable-records-search", body, http.StatusOK)["registryRecords"].([]any)
	}
	if got := search(`{"registryIds":["` + id + `"],"searchQuery":"tides"}`); len(got) != 1 || got[0].(map[string]any)["name"] != "tides" {
		t.Fatalf("keyword: %v", got)
	}
	if got := search(`{"registryIds":["` + id + `"],"searchQuery":"","filters":{"$or":[{"name":{"$eq":"weather"}},{"name":{"$in":["tides"]}}]}}`); len(got) != 2 {
		t.Fatalf("$or: %v", got)
	}
	if got := search(`{"registryIds":["` + id + `"],"searchQuery":"","filters":{"customMetadata.env":{"$ne":"prod"}}}`); len(got) != 0 {
		t.Fatalf("$ne: %v", got)
	}
	for _, bad := range []string{`{"nope":{"$eq":"x"}}`, `{"name":{"$gt":"x"}}`, `{"name":{"$in":[{"a":1}]}}`, `{"$and":[]}`} {
		agrcDo(t, ts, "POST", "/discoverable-records-search", `{"registryIds":["`+id+`"],"searchQuery":"x","filters":`+bad+`}`, http.StatusBadRequest)
	}
	list := agrcDo(t, ts, "POST", "/registries/"+id+"/discoverable-records-list", `{"filters":[{"name":"descriptorType","values":["mcpServer"]}],"maxResults":1}`, http.StatusOK)
	if len(list["registryRecords"].([]any)) != 1 || list["nextToken"] == nil {
		t.Fatalf("list page: %v", list)
	}
	agrcDo(t, ts, "POST", "/registries/AAAAAAAAAAAA/discoverable-records-list", `{}`, http.StatusNotFound)
}
