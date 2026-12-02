package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

func mhcfgCall(t *testing.T, ts *httptest.Server, op, body string) (int, map[string]any) {
	t.Helper()
	resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte(body), map[string]string{
		"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": mhcfgTargetPrefix + op,
	}, "mgh")
	out := map[string]any{}
	raw := mustBody(t, resp)
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%s: %q", op, raw)
	}
	return resp.StatusCode, out
}

func TestMigrationHubConfigCatalogMatchesModel(t *testing.T) {
	model := awsmodels.MigrationHubConfigModel()
	if len(mhcfgOperations) != len(model.Operations) || len(mhcfgHandlers) != len(model.Operations) {
		t.Fatalf("catalog %d, handlers %d, model %d", len(mhcfgOperations), len(mhcfgHandlers), len(model.Operations))
	}
	for _, op := range mhcfgOperations {
		if _, ok := model.Operations[op.Name]; !ok || mhcfgHandlers[op.Name] == nil {
			t.Errorf("%s is not in the model or has no handler", op.Name)
		}
	}
}

func TestMigrationHubConfigHomeRegionControl(t *testing.T) {
	_, ts := newRjdTestServer(t)
	if status, out := mhcfgCall(t, ts, "GetHomeRegion", `{}`); status != http.StatusOK || out["HomeRegion"] != nil {
		t.Fatalf("no home region yet: %d %v", status, out)
	}
	if status, out := mhcfgCall(t, ts, "CreateHomeRegionControl", `{"HomeRegion":"us-west-2","Target":{"Type":"ACCOUNT"},"DryRun":true}`); status != http.StatusBadRequest || out["__type"] != "DryRunOperation" {
		t.Fatalf("dry run: %d %v", status, out)
	}
	if status, out := mhcfgCall(t, ts, "CreateHomeRegionControl", `{"HomeRegion":"mars-north-1","Target":{"Type":"ACCOUNT"}}`); status != http.StatusBadRequest || out["__type"] != "InvalidInputException" {
		t.Fatalf("unknown region: %d %v", status, out)
	}
	if status, out := mhcfgCall(t, ts, "CreateHomeRegionControl", `{"HomeRegion":"us-west-2","Target":{"Type":"ACCOUNT","Id":"210987654321"}}`); status != http.StatusForbidden || out["__type"] != "AccessDeniedException" {
		t.Fatalf("other account: %d %v", status, out)
	}
	_, out := mhcfgCall(t, ts, "CreateHomeRegionControl", `{"HomeRegion":"us-west-2","Target":{"Type":"ACCOUNT"}}`)
	control, _ := out["HomeRegionControl"].(map[string]any)
	id, _ := control["ControlId"].(string)
	if !strings.HasPrefix(id, "hrc-") || len(id) != 16 {
		t.Fatalf("control: %v", out)
	}
	// Repeating the same request is idempotent; another region is refused.
	if _, again := mhcfgCall(t, ts, "CreateHomeRegionControl", `{"HomeRegion":"us-west-2","Target":{"Type":"ACCOUNT"}}`); again["HomeRegionControl"].(map[string]any)["ControlId"] != id {
		t.Fatalf("repeat create: %v", again)
	}
	if status, _ := mhcfgCall(t, ts, "CreateHomeRegionControl", `{"HomeRegion":"eu-west-1","Target":{"Type":"ACCOUNT"}}`); status != http.StatusBadRequest {
		t.Fatalf("second region: %d", status)
	}
	if _, out := mhcfgCall(t, ts, "GetHomeRegion", `{}`); out["HomeRegion"] != "us-west-2" {
		t.Fatalf("home region: %v", out)
	}
	if _, out := mhcfgCall(t, ts, "DescribeHomeRegionControls", `{"HomeRegion":"eu-west-1"}`); len(out["HomeRegionControls"].([]any)) != 0 {
		t.Fatalf("filter: %v", out)
	}
	if _, out := mhcfgCall(t, ts, "DescribeHomeRegionControls", `{"ControlId":"`+id+`"}`); len(out["HomeRegionControls"].([]any)) != 1 {
		t.Fatalf("describe: %v", out)
	}
	if status, _ := mhcfgCall(t, ts, "DeleteHomeRegionControl", `{"ControlId":"hrc-000000000000"}`); status != http.StatusBadRequest {
		t.Fatalf("delete unknown: %d", status)
	}
	if status, _ := mhcfgCall(t, ts, "DeleteHomeRegionControl", `{"ControlId":"`+id+`"}`); status != http.StatusOK {
		t.Fatalf("delete: %d", status)
	}
	if status, out := mhcfgCall(t, ts, "DescribeHomeRegionControls", `{"Nope":1}`); status != http.StatusBadRequest || out["__type"] != "InvalidInputException" {
		t.Fatalf("unknown member: %d %v", status, out)
	}
}

func TestMigrationHubConfigRouting(t *testing.T) {
	_, ts := newRjdTestServer(t)
	// Migration Hub signs mgh too and keeps its AWSMigrationHub.* traffic.
	if status, out := mghCall(t, ts, "ListProgressUpdateStreams", `{}`); status != http.StatusOK || out["ProgressUpdateStreamSummaryList"] == nil {
		t.Fatalf("migration hub: %d %v", status, out)
	}
	if status, _ := mhcfgCall(t, ts, "GetHomeRegion", `{}`); status != http.StatusOK {
		t.Fatalf("config: %d", status)
	}
	if status, out := mhcfgCall(t, ts, "Nope", `{}`); status != http.StatusBadRequest || out["__type"] != "UnknownOperationException" {
		t.Fatalf("unknown op: %d %v", status, out)
	}
}
