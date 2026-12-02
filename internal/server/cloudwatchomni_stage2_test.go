package server

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// cwoSeedLogs writes JSON log events to a CloudWatch Logs group.
func cwoSeedLogs(srv *Server, group string, messages ...string) {
	events := []any{}
	for i, m := range messages {
		events = append(events, map[string]any{"timestamp": float64(time.Now().UnixMilli() + int64(i)), "message": m})
	}
	srv.cloudwatchlogs.Handle("CreateLogGroup", map[string]any{"logGroupName": group})
	srv.cloudwatchlogs.Handle("PutLogEvents", map[string]any{"logGroupName": group, "logStreamName": "web-1", "logEvents": events})
}

func TestCloudWatchOmniStage2TelemetryQueriesReadCloudWatchLogs(t *testing.T) {
	srv, ts := newOmniTestServer(t)
	cwoSeedLogs(srv, "/app/api",
		`{"level":"error","latency":250,"http":{"status":500}}`,
		`{"level":"info","latency":40}`,
		`{"level":"error","latency":90}`,
		`plain text line`)
	call := func(op string, in map[string]any) map[string]any { return cborOK(t, ts, cwoAPI, op, in) }

	session := call("StartTelemetryQuerySession", map[string]any{"sessionName": "triage"})["sessionId"].(string)
	run := func(q string) map[string]any {
		id := call("StartTelemetryQuery", map[string]any{"sessionId": session, "queryString": q})["queryId"].(string)
		return call("GetTelemetryQueryResults", map[string]any{"queryId": id})
	}
	out := run(`SELECT level, latency FROM "/app/api" WHERE level = 'error' AND latency > 100`)
	rows := out["rows"].([]any)
	if out["status"] != "Complete" || len(rows) != 1 || rows[0].(map[string]any)["latency"] != "250" {
		t.Fatalf("filtered query: %v", out)
	}
	stats := out["statistics"].(map[string]any)
	if stats["recordsScanned"] != int64(4) || stats["recordsMatched"] != int64(1) || stats["percentComplete"] != int64(100) {
		t.Fatalf("statistics: %v", stats)
	}
	if out := run(`SELECT COUNT(*) FROM "/app/api" WHERE @message LIKE '%error%'`); out["rows"].([]any)[0].(map[string]any)["count"] != "2" {
		t.Fatalf("count: %v", out)
	}
	if out := run(`SELECT latency FROM "/app/api" WHERE latency >= 40 ORDER BY latency DESC LIMIT 2`); len(out["rows"].([]any)) != 2 || out["rows"].([]any)[0].(map[string]any)["latency"] != "250" {
		t.Fatalf("order and limit: %v", out)
	}
	// Paging through results.
	id := call("StartTelemetryQuery", map[string]any{"sessionId": session, "queryString": `SELECT * FROM "/app/api"`})["queryId"].(string)
	page := call("GetTelemetryQueryResults", map[string]any{"queryId": id, "maxResults": 3})
	if len(page["rows"].([]any)) != 3 || page["nextToken"] != "3" {
		t.Fatalf("page: %v", page)
	}
	// A missing log group fails the query; bad SQL is refused up front.
	if out := run(`SELECT * FROM "/no/such/group"`); out["status"] != "Failed" {
		t.Fatalf("missing dataset: %v", out)
	}
	for _, bad := range []string{"DELETE FROM x", `SELECT * FROM "/app/api" LIMIT 0`, `SELECT * FROM "/app/api" WHERE level ~ 'x'`, `SELECT * FROM 'unterminated`} {
		if name, _ := cborFail(t, ts, cwoAPI, "StartTelemetryQuery", map[string]any{"sessionId": session, "queryString": bad}, http.StatusBadRequest); name != "ValidationException" {
			t.Errorf("%q: %s", bad, name)
		}
	}

	// Views wrap a query; outer conditions are added to the view's.
	if name, _ := cborFail(t, ts, cwoAPI, "CreateView", map[string]any{"name": "view.nested", "definition": "SELECT * FROM view.other"}, http.StatusBadRequest); name != "ValidationException" {
		t.Fatalf("view of a view: %s", name)
	}
	call("CreateView", map[string]any{"name": "view.api_errors", "definition": `SELECT * FROM "/app/api" WHERE level = 'error'`, "description": "errors"})
	if out := run(`SELECT COUNT(*) FROM view.api_errors WHERE latency < 100`); out["rows"].([]any)[0].(map[string]any)["count"] != "1" {
		t.Fatalf("query over view: %v", out)
	}
	if name, _ := cborFail(t, ts, cwoAPI, "CreateView", map[string]any{"name": "view.api_errors", "definition": `SELECT * FROM "/app/api"`}, http.StatusConflict); name != "ConflictException" {
		t.Fatalf("duplicate view: %s", name)
	}
	call("UpdateView", map[string]any{"name": "view.api_errors", "definition": `SELECT * FROM "/app/api" WHERE level = 'info'`})
	if out := run(`SELECT COUNT(*) FROM view.api_errors`); out["rows"].([]any)[0].(map[string]any)["count"] != "1" {
		t.Fatalf("updated view: %v", out)
	}
	if items := call("ListViews", map[string]any{"type": "MANAGED"})["items"].([]any); len(items) != 0 {
		t.Fatalf("managed views: %v", items)
	}

	// Fields come from the log group's JSON messages.
	fields := call("ListTelemetryFields", map[string]any{"dataSetName": "/app/api"})["fields"].([]any)
	names := []string{}
	for _, f := range fields {
		fm := f.(map[string]any)
		names = append(names, fm["name"].(string))
		if fm["name"] == "http" && fm["children"].([]any)[0].(map[string]any)["name"] != "status" {
			t.Fatalf("nested field: %v", fm)
		}
	}
	if strings.Join(names, ",") != "@log,@logStream,@message,@timestamp,http,latency,level" {
		t.Fatalf("fields: %v", names)
	}
	if name, _ := cborFail(t, ts, cwoAPI, "ListTelemetryFields", map[string]any{"dataSetName": "/missing"}, http.StatusNotFound); name != "ResourceNotFoundException" {
		t.Fatalf("fields of missing group: %s", name)
	}

	// Running queries can be stopped; stopping the session cancels the rest.
	srv.cloudWatchOmni.mu.Lock()
	srv.cloudWatchOmni.step = time.Hour
	srv.cloudWatchOmni.mu.Unlock()
	q1 := call("StartTelemetryQuery", map[string]any{"sessionId": session, "queryString": `SELECT * FROM "/app/api"`})["queryId"].(string)
	q2 := call("StartTelemetryQuery", map[string]any{"sessionId": session, "queryString": `SELECT * FROM "/app/api"`})["queryId"].(string)
	if out := call("GetTelemetryQueryResults", map[string]any{"queryId": q1}); out["status"] != "Running" || out["rows"] != nil {
		t.Fatalf("running: %v", out)
	}
	call("StopTelemetryQuery", map[string]any{"queryId": q1})
	if name, _ := cborFail(t, ts, cwoAPI, "StopTelemetryQuery", map[string]any{"queryId": q1}, http.StatusConflict); name != "ConflictException" {
		t.Fatalf("stop twice: %s", name)
	}
	if sessions := call("ListTelemetryQuerySessions", map[string]any{})["sessions"].([]any); len(sessions) != 1 || sessions[0].(map[string]any)["sessionName"] != "triage" {
		t.Fatalf("sessions: %v", sessions)
	}
	call("StopTelemetryQuerySession", map[string]any{"sessionId": session})
	if out := call("GetTelemetryQueryResults", map[string]any{"queryId": q2}); out["status"] != "Cancelled" {
		t.Fatalf("after session stop: %v", out)
	}
	if name, _ := cborFail(t, ts, cwoAPI, "StartTelemetryQuery", map[string]any{"sessionId": session, "queryString": `SELECT * FROM "/app/api"`}, http.StatusNotFound); name != "ResourceNotFoundException" {
		t.Fatalf("query in stopped session: %s", name)
	}
}

func TestCloudWatchOmniStage2AlertsEvaluateAgainstLogs(t *testing.T) {
	srv, ts := newOmniTestServer(t)
	cwoSeedLogs(srv, "/app/api", `{"level":"error","latency":900}`, `{"level":"error","latency":300}`, `{"level":"info","latency":5}`)
	call := func(op string, in map[string]any) map[string]any { return cborOK(t, ts, cwoAPI, op, in) }
	domain := call("CreateDomain", map[string]any{"name": "obs", "identityProviders": []any{"IAM"}})["domain"].(map[string]any)["domainId"]
	space := call("CreateSpace", map[string]any{"name": "prod", "domainId": domain, "dataAccessRoleArn": "arn:aws:iam::123456789012:role/D"})["space"].(map[string]any)["spaceId"].(string)
	profile := call("CreateAccessProfile", map[string]any{"spaceId": space, "name": "runner"})["accessProfile"].(map[string]any)["profileId"].(string)

	rule := func(lang, expr, mode string, warn, crit float64) map[string]any {
		cond := map[string]any{"thresholdMode": mode, "comparator": "GT", "warningThreshold": warn, "criticalThreshold": crit}
		if mode == "FIELD_VALUE" {
			cond["thresholdField"] = "latency"
		}
		return map[string]any{"telemetryRule": map[string]any{
			"query": map[string]any{"language": lang, "expression": expr}, "condition": cond,
			"evaluation": map[string]any{"intervalSeconds": 60}, "noData": map[string]any{"treatAs": "OK"},
		}}
	}
	create := func(name string, r map[string]any) map[string]any {
		return call("CreateAlert", map[string]any{"spaceId": space, "profileId": profile, "name": name, "rule": r,
			"notificationRules": []any{map[string]any{"trigger": map[string]any{"stateValues": []any{"CRITICAL"}},
				"target": map[string]any{"type": "sns", "arn": "arn:aws:sns:us-east-1:123456789012:pager"}}}})["alert"].(map[string]any)
	}
	errors := create("errors", rule("SQL", `SELECT * FROM "/app/api" WHERE level = 'error'`, "COUNT_OF_RESULTS", 1, 5))
	if errors["state"].(map[string]any)["value"] != "WARNING" || errors["notificationStatus"] != "ENABLED" || len(errors["alertId"].(string)) != 32 {
		t.Fatalf("count alert: %v", errors)
	}
	latency := create("latency", rule("SQL", `SELECT latency FROM "/app/api"`, "FIELD_VALUE", 100, 500))
	st := latency["state"].(map[string]any)
	if st["value"] != "CRITICAL" || st["data"].(map[string]any)["thresholdBreached"] != 900.0 ||
		st["contributorSummary"].(map[string]any)["criticalCount"] != int64(1) || st["contributorSummary"].(map[string]any)["warningCount"] != int64(2) {
		t.Fatalf("field alert: %v", st)
	}
	// PromQL has no samples here: the no-data treatment applies.
	prom := create("prom", rule("PROMQL", `rate(http_requests_total[5m])`, "COUNT_OF_RESULTS", 1, 2))
	if prom["state"].(map[string]any)["value"] != "OK" {
		t.Fatalf("promql alert: %v", prom["state"])
	}
	// Bad rules and targets are refused.
	if name, _ := cborFail(t, ts, cwoAPI, "CreateAlert", map[string]any{"spaceId": space, "profileId": profile, "name": "bad", "rule": rule("SQL", "SELEC nothing", "COUNT_OF_RESULTS", 1, 2)}, http.StatusBadRequest); name != "ValidationException" {
		t.Fatalf("bad SQL: %s", name)
	}
	if name, _ := cborFail(t, ts, cwoAPI, "CreateAlert", map[string]any{"spaceId": space, "profileId": profile, "name": "slack", "rule": rule("PROMQL", "up", "COUNT_OF_RESULTS", 1, 2),
		"notificationRules": []any{map[string]any{"trigger": map[string]any{}, "target": map[string]any{"type": "slack", "arn": "arn:aws:cloudwatch-omni:us-east-1:123456789012:integration/int-x"}}}}, http.StatusNotFound); name != "ResourceNotFoundException" {
		t.Fatalf("slack target without integration: %s", name)
	}
	if name, _ := cborFail(t, ts, cwoAPI, "CreateAlert", map[string]any{"spaceId": space, "profileId": "ap-missing", "name": "x", "rule": rule("PROMQL", "up", "COUNT_OF_RESULTS", 1, 2)}, http.StatusNotFound); name != "ResourceNotFoundException" {
		t.Fatalf("missing profile: %s", name)
	}

	// The evaluation follows the log group: an update re-evaluates.
	cwoSeedLogs(srv, "/app/api", `{"level":"error"}`, `{"level":"error"}`, `{"level":"error"}`, `{"level":"error"}`)
	call("UpdateAlert", map[string]any{"spaceId": space, "alertId": errors["alertId"], "notificationsEnabled": false, "rule": rule("SQL", `SELECT * FROM "/app/api" WHERE level = 'error'`, "COUNT_OF_RESULTS", 1, 5)})
	got := call("GetAlert", map[string]any{"spaceId": space, "alertId": errors["alertId"]})["alert"].(map[string]any)
	if got["state"].(map[string]any)["value"] != "CRITICAL" || got["notificationStatus"] != "DISABLED" {
		t.Fatalf("re-evaluated: %v", got)
	}
	// Listing filters and sorts by state.
	items := call("ListAlerts", map[string]any{"spaceId": space, "sortBy": "STATE"})["items"].([]any)
	if len(items) != 3 || items[0].(map[string]any)["state"].(map[string]any)["value"] != "CRITICAL" || items[2].(map[string]any)["name"] != "prom" {
		t.Fatalf("by state: %v", items)
	}
	if items := call("ListAlerts", map[string]any{"spaceId": space, "filterCriteria": map[string]any{"notificationsEnabled": false}})["items"].([]any); len(items) != 1 {
		t.Fatalf("filter: %v", items)
	}
	// A profile an alert runs as can't be deleted.
	if name, _ := cborFail(t, ts, cwoAPI, "DeleteAccessProfile", map[string]any{"spaceId": space, "profileId": profile}, http.StatusConflict); name != "ConflictException" {
		t.Fatalf("delete busy profile: %s", name)
	}
	call("DeleteAlert", map[string]any{"spaceId": space, "alertId": prom["alertId"]})
	if name, _ := cborFail(t, ts, cwoAPI, "GetAlert", map[string]any{"spaceId": space, "alertId": prom["alertId"]}, http.StatusNotFound); name != "ResourceNotFoundException" {
		t.Fatalf("deleted alert: %s", name)
	}
}

func TestCloudWatchOmniStage2DashboardsIntegrationsAndGraph(t *testing.T) {
	srv, ts := newOmniTestServer(t)
	call := func(op string, in map[string]any) map[string]any { return cborOK(t, ts, cwoAPI, op, in) }
	domain := call("CreateDomain", map[string]any{"name": "obs", "identityProviders": []any{"IAM"}})["domain"].(map[string]any)["domainId"]
	space := call("CreateSpace", map[string]any{"name": "prod", "domainId": domain, "dataAccessRoleArn": "arn:aws:iam::123456789012:role/D"})["space"].(map[string]any)["spaceId"].(string)

	if name, _ := cborFail(t, ts, cwoAPI, "CreateOmniDashboard", map[string]any{"spaceId": space, "name": "x", "body": "not json"}, http.StatusBadRequest); name != "ValidationException" {
		t.Fatalf("bad body: %s", name)
	}
	dash := call("CreateOmniDashboard", map[string]any{"spaceId": space, "name": "ops", "body": `{"widgets":[]}`, "tags": map[string]any{"team": "sre"}})["omniDashboard"].(map[string]any)
	updated := call("UpdateOmniDashboard", map[string]any{"spaceId": space, "dashboardId": dash["dashboardId"], "body": `{"widgets":[1]}`})["omniDashboard"].(map[string]any)
	if updated["body"] != `{"widgets":[1]}` || updated["tags"].(map[string]any)["team"] != "sre" {
		t.Fatalf("dashboard update: %v", updated)
	}
	if items := call("ListOmniDashboards", map[string]any{"spaceId": space, "namePrefix": "op"})["items"].([]any); len(items) != 1 || items[0].(map[string]any)["body"] != nil {
		t.Fatalf("dashboards: %v", items)
	}

	// Slack waits for OAuth; AWS integrations finish setting up later.
	srv.cloudWatchOmni.mu.Lock()
	srv.cloudWatchOmni.step = time.Hour
	srv.cloudWatchOmni.mu.Unlock()
	slack := call("CreateIntegration", map[string]any{"integrationType": "SLACK", "name": "chat"})["integration"].(map[string]any)
	if slack["status"] != "PENDING_OAUTH" || slack["authorizationUrl"] == nil {
		t.Fatalf("slack: %v", slack)
	}
	ident := map[string]any{"integrationName": "chat"}
	done := call("UpdateIntegration", map[string]any{"identifier": ident, "credential": map[string]any{"oauthCodeCredential": map[string]any{"authCode": "c0de"}}})["integration"].(map[string]any)
	if done["status"] != "ACTIVE" || done["credentialArn"] == nil || done["authorizationUrl"] != nil || strings.Contains(fmt.Sprint(done), "c0de") {
		t.Fatalf("slack authorized: %v", done)
	}
	if name, _ := cborFail(t, ts, cwoAPI, "CreateIntegration", map[string]any{"integrationType": "AWS_INTEGRATION", "name": "cfg"}, http.StatusBadRequest); name != "ValidationException" {
		t.Fatalf("AWS integration without role: %s", name)
	}
	aws := call("CreateIntegration", map[string]any{"integrationType": "AWS_INTEGRATION", "name": "cfg", "roleArn": "arn:aws:iam::123456789012:role/C"})["integration"].(map[string]any)
	if aws["status"] != "PENDING" {
		t.Fatalf("aws integration: %v", aws)
	}
	if items := call("ListIntegrations", map[string]any{"status": "ACTIVE"})["items"].([]any); len(items) != 1 {
		t.Fatalf("active integrations: %v", items)
	}
	call("DeleteIntegration", map[string]any{"identifier": map[string]any{"integrationArn": aws["integrationArn"]}})
	if name, _ := cborFail(t, ts, cwoAPI, "GetIntegration", map[string]any{"identifier": map[string]any{"integrationId": aws["integrationId"]}}, http.StatusNotFound); name != "ResourceNotFoundException" {
		t.Fatalf("deleted integration: %s", name)
	}

	// Intelligence configuration.
	if name, _ := cborFail(t, ts, cwoAPI, "PutIntelligenceConfiguration", map[string]any{"kmsKeyArn": "arn:aws:kms:us-east-1:123456789012:key/1234abcd-12ab-34cd-56ef-1234567890ab", "removeKmsKey": true}, http.StatusBadRequest); name != "ValidationException" {
		t.Fatalf("key and remove: %s", name)
	}
	call("PutIntelligenceConfiguration", map[string]any{"kmsKeyArn": "arn:aws:kms:us-east-1:123456789012:key/1234abcd-12ab-34cd-56ef-1234567890ab"})
	if got := call("GetIntelligenceConfiguration", map[string]any{}); got["kmsKeyArn"] != "arn:aws:kms:us-east-1:123456789012:key/1234abcd-12ab-34cd-56ef-1234567890ab" {
		t.Fatalf("intelligence: %v", got)
	}

	// The context graph shows CloudWatch Logs groups and CloudWatch alarms.
	cwoSeedLogs(srv, "/app/graph", `{"a":1}`)
	resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte(url.Values{"Action": {"PutMetricAlarm"}, "Version": {"2010-08-01"}, "AlarmName": {"high-latency"}}.Encode()),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, "monitoring")
	mustBody(t, resp)
	now := time.Now()
	graph := call("GetContextGraph", map[string]any{"startTime": now.Add(-time.Hour), "endTime": now.Add(time.Hour), "includeMetadata": true})["nodes"].([]any)
	found := map[string]bool{}
	for _, n := range graph {
		found[n.(map[string]any)["nodeId"].(string)] = true
	}
	if !found["logs:/app/graph"] || !found["alarm:high-latency"] {
		t.Fatalf("graph nodes: %v", found)
	}
	logsOnly := call("GetContextGraph", map[string]any{"startTime": now.Add(-time.Hour), "endTime": now.Add(time.Hour), "nodeFilters": map[string]any{"namespace": []any{"AWS/Logs"}, "name": "graph"}})["nodes"].([]any)
	if len(logsOnly) != 1 || logsOnly[0].(map[string]any)["metadata"] != nil {
		t.Fatalf("filtered graph: %v", logsOnly)
	}
	if name, _ := cborFail(t, ts, cwoAPI, "GetContextGraph", map[string]any{"startTime": now, "endTime": now.Add(-time.Hour)}, http.StatusBadRequest); name != "ValidationException" {
		t.Fatalf("backwards window: %s", name)
	}
}
