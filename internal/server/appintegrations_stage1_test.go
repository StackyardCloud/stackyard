package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

func apintDo(t *testing.T, ts *httptest.Server, method, path, body string) (int, map[string]any) {
	t.Helper()
	return cnxDo(t, ts, "app-integrations", method, path, body, nil)
}

func apintOK(t *testing.T, ts *httptest.Server, method, path, body string) map[string]any {
	t.Helper()
	status, out := apintDo(t, ts, method, path, body)
	if status != http.StatusOK {
		t.Fatalf("%s %s: %d %v", method, path, status, out)
	}
	return out
}

func apintFail(t *testing.T, ts *httptest.Server, method, path, body string, want int) {
	t.Helper()
	status, out := apintDo(t, ts, method, path, body)
	if status != want || out["Message"] == nil {
		t.Fatalf("%s %s: want %d, got %d %v", method, path, want, status, out)
	}
}

func TestAppIntegrationsStage0CatalogAndRouting(t *testing.T) {
	ccmpCatalogCheck(t, "appintegrations", appIntegrationsOperations, awsmodels.AppIntegrationsModel(), func(n string) bool { return apintHandlers[n] != nil })
	_, ts := newConnectTestServer(t)
	apintOK(t, ts, http.MethodGet, "/applications", "")
	apintFail(t, ts, http.MethodGet, "/applications?maxResults=abc", "", http.StatusBadRequest)
	apintFail(t, ts, http.MethodPost, "/applications", `{"Name":`, http.StatusBadRequest)
	apintFail(t, ts, http.MethodPost, "/nope", `{}`, http.StatusNotFound)
	// /applications and /tags signed for other services stay theirs.
	if status, out := cnxDo(t, ts, "cases", http.MethodPost, "/domains-list", "", nil); status != http.StatusOK || out["domains"] == nil {
		t.Fatalf("cases: %d %v", status, out)
	}
	arn := url.PathEscape("arn:aws:cases:us-east-1:123456789012:domain/nope")
	if status, out := cnxDo(t, ts, "connect", http.MethodGet, "/tags/"+arn, "", nil); status != http.StatusOK || out["tags"] == nil {
		t.Fatalf("connect tags: %d %v", status, out)
	}
}

func TestAppIntegrationsStage1Resources(t *testing.T) {
	_, ts := newConnectTestServer(t)

	// Applications: unique namespace, idempotent client token, typed listing.
	app := `{"Name":"crm","Namespace":"crm.app","ClientToken":"tok","ApplicationSourceConfig":{"ExternalUrlConfig":{"AccessUrl":"https://crm.example.com"}},"Tags":{"team":"cx"}}`
	created := apintOK(t, ts, http.MethodPost, "/applications", app)
	if again := apintOK(t, ts, http.MethodPost, "/applications", app); again["Id"] != created["Id"] {
		t.Fatalf("client token: %v %v", created, again)
	}
	apintFail(t, ts, http.MethodPost, "/applications", `{"Name":"crm2","Namespace":"crm.app","ApplicationSourceConfig":{"ExternalUrlConfig":{"AccessUrl":"https://x.example.com"}}}`, http.StatusConflict)
	apintFail(t, ts, http.MethodPost, "/applications", `{"Name":"crm3","Namespace":"other","ApplicationSourceConfig":{}}`, http.StatusBadRequest)
	id := created["Id"].(string)
	// Stored settings are bounded per resource.
	pubs := make([]any, 10)
	for i := range pubs {
		pubs[i] = map[string]any{"Event": fmt.Sprintf("big.app::E%d", i), "Schema": strings.Repeat("x", 10000)}
	}
	big, _ := json.Marshal(map[string]any{"Name": "big", "Namespace": "big.app", "Publications": pubs,
		"ApplicationSourceConfig": map[string]any{"ExternalUrlConfig": map[string]any{"AccessUrl": "https://big.example.com"}}})
	apintFail(t, ts, http.MethodPost, "/applications", string(big), http.StatusBadRequest)
	apintOK(t, ts, http.MethodPatch, "/applications/"+id, `{"Description":"updated","ApplicationType":"MCP_SERVER"}`)
	got := apintOK(t, ts, http.MethodGet, "/applications/"+url.PathEscape(created["Arn"].(string)), "")
	if got["Description"] != "updated" || got["Namespace"] != "crm.app" || got["Tags"].(map[string]any)["team"] != "cx" {
		t.Fatalf("get application: %v", got)
	}
	if apps := apintOK(t, ts, http.MethodGet, "/applications?applicationType=STANDARD", "")["Applications"].([]any); len(apps) != 0 {
		t.Fatalf("type filter: %v", apps)
	}
	if assoc := apintOK(t, ts, http.MethodGet, "/applications/"+id+"/associations", "")["ApplicationAssociations"].([]any); len(assoc) != 0 {
		t.Fatalf("associations: %v", assoc)
	}

	// Data integrations with associations that execute.
	di := apintOK(t, ts, http.MethodPost, "/dataIntegrations", `{"Name":"orders","KmsKey":"alias/k","SourceURI":"Salesforce://AppFlow/orders","ScheduleConfig":{"ScheduleExpression":"rate(1 hour)","Object":"Order"}}`)
	if di["ScheduleConfiguration"] == nil || di["Arn"] == nil {
		t.Fatalf("create data integration: %v", di)
	}
	apintFail(t, ts, http.MethodPost, "/dataIntegrations", `{"Name":"orders","KmsKey":"alias/k"}`, http.StatusConflict)
	diID := di["Id"].(string)
	apintFail(t, ts, http.MethodPost, "/dataIntegrations/"+diID+"/associations", `{"ExecutionConfiguration":{"ExecutionMode":"ON_DEMAND"}}`, http.StatusBadRequest)
	assoc := apintOK(t, ts, http.MethodPost, "/dataIntegrations/"+diID+"/associations", `{"ClientId":"connect","DestinationURI":"arn://connect/x","ExecutionConfiguration":{"ExecutionMode":"ON_DEMAND","OnDemandConfiguration":{"StartTime":"1"}}}`)
	list := func() map[string]any {
		return apintOK(t, ts, http.MethodGet, "/dataIntegrations/orders/associations", "")["DataIntegrationAssociations"].([]any)[0].(map[string]any)
	}
	if list()["LastExecutionStatus"].(map[string]any)["ExecutionStatus"] != "IN_PROGRESS" {
		t.Fatalf("new association: %v", list())
	}
	time.Sleep(apintRunTime)
	if list()["LastExecutionStatus"].(map[string]any)["ExecutionStatus"] != "COMPLETED" {
		t.Fatalf("finished association: %v", list())
	}
	apintOK(t, ts, http.MethodPatch, "/dataIntegrations/"+diID+"/associations/"+assoc["DataIntegrationAssociationId"].(string),
		`{"ExecutionConfiguration":{"ExecutionMode":"SCHEDULED","ScheduleConfiguration":{"ScheduleExpression":"rate(1 day)"}}}`)
	if l := list(); l["ExecutionConfiguration"].(map[string]any)["ExecutionMode"] != "SCHEDULED" {
		t.Fatalf("updated association: %v", l)
	}
	apintOK(t, ts, http.MethodPatch, "/dataIntegrations/"+diID, `{"Description":"orders feed"}`)
	if g := apintOK(t, ts, http.MethodGet, "/dataIntegrations/"+diID, ""); g["Description"] != "orders feed" {
		t.Fatalf("get data integration: %v", g)
	}
	apintFail(t, ts, http.MethodDelete, "/dataIntegrations/"+diID, "", http.StatusBadRequest)

	// Event integrations need an EventBridge bus that exists.
	apintFail(t, ts, http.MethodPost, "/eventIntegrations", `{"Name":"ev","EventFilter":{"Source":"aws.cases"},"EventBridgeBus":"missing"}`, http.StatusNotFound)
	ev := apintOK(t, ts, http.MethodPost, "/eventIntegrations", `{"Name":"ev","EventFilter":{"Source":"aws.cases"},"EventBridgeBus":"default"}`)
	apintFail(t, ts, http.MethodPost, "/eventIntegrations", `{"Name":"ev","EventFilter":{"Source":"aws.cases"},"EventBridgeBus":"default"}`, http.StatusConflict)
	apintOK(t, ts, http.MethodPatch, "/eventIntegrations/ev", `{"Description":"cases"}`)
	if g := apintOK(t, ts, http.MethodGet, "/eventIntegrations/ev", ""); g["Description"] != "cases" || g["EventBridgeBus"] != "default" {
		t.Fatalf("get event integration: %v", g)
	}
	apintOK(t, ts, http.MethodGet, "/eventIntegrations/ev/associations", "")
	apintFail(t, ts, http.MethodGet, "/eventIntegrations/nope/associations", "", http.StatusNotFound)

	// Tags on any of the three.
	tagPath := "/tags/" + url.PathEscape(ev["EventIntegrationArn"].(string))
	apintOK(t, ts, http.MethodPost, tagPath, `{"tags":{"a":"1","b":"2"}}`)
	apintOK(t, ts, http.MethodDelete, tagPath+"?tagKeys=a", "")
	if tags := apintOK(t, ts, http.MethodGet, tagPath, "")["tags"].(map[string]any); len(tags) != 1 || tags["b"] != "2" {
		t.Fatalf("tags: %v", tags)
	}

	// Paging and deletes.
	apintOK(t, ts, http.MethodPost, "/dataIntegrations", `{"Name":"second","KmsKey":"alias/k"}`)
	page := apintOK(t, ts, http.MethodGet, "/dataIntegrations?maxResults=1", "")
	if len(page["DataIntegrations"].([]any)) != 1 || page["NextToken"] != "1" {
		t.Fatalf("page: %v", page)
	}
	apintOK(t, ts, http.MethodDelete, "/dataIntegrations/second", "")
	apintOK(t, ts, http.MethodDelete, "/eventIntegrations/ev", "")
	apintOK(t, ts, http.MethodDelete, "/applications/"+id, "")
	apintFail(t, ts, http.MethodGet, "/applications/"+id, "", http.StatusNotFound)
	apintFail(t, ts, http.MethodGet, "/eventIntegrations/ev", "", http.StatusNotFound)
}
