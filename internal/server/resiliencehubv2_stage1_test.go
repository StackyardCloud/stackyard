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

	"github.com/stackyard/stackyard/internal/services/dynamodb"
	"github.com/stackyard/stackyard/internal/services/rds"
)

func rh2Post(t *testing.T, ts *httptest.Server, op string, body map[string]any) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(body)
	return aaccOK(t, ts, http.MethodPost, "/v2/"+op, string(raw), rh2Opts)
}

func rh2PostFail(t *testing.T, ts *httptest.Server, op string, body map[string]any, want int) string {
	t.Helper()
	raw, _ := json.Marshal(body)
	return aaccFail(t, ts, http.MethodPost, "/v2/"+op, string(raw), rh2Opts, want)
}

func rh2Get(t *testing.T, ts *httptest.Server, op string, q map[string]string) map[string]any {
	t.Helper()
	v := url.Values{}
	for k, val := range q {
		v.Set(k, val)
	}
	return aaccOK(t, ts, http.MethodGet, "/v2/"+op+"?"+v.Encode(), "", rh2Opts)
}

func rh2Path(m map[string]any, keys ...string) any {
	var cur any = m
	for _, k := range keys {
		mm, _ := cur.(map[string]any)
		cur = mm[k]
	}
	return cur
}

func rh2S(m map[string]any, keys ...string) string {
	s, _ := rh2Path(m, keys...).(string)
	return s
}

// rh2Age moves every clock the store keeps back by d, so async work can be
// observed without waiting.
func rh2Age(srv *Server, d time.Duration) {
	st := srv.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, svc := range st.services {
		svc.depChanged = svc.depChanged.Add(-d)
		for _, a := range svc.assessments {
			a.started = a.started.Add(-d)
		}
		for _, run := range svc.runs {
			run.started = run.started.Add(-d)
			if !run.stopAt.IsZero() {
				run.stopAt = run.stopAt.Add(-d)
			}
		}
		if svc.insights != nil {
			svc.insights.started = svc.insights.started.Add(-d)
		}
	}
	for _, rep := range st.reports {
		rep.created = rep.created.Add(-d)
	}
}

type rh2Fixture struct {
	system, journey, policy, service, function string
}

func rh2Setup(t *testing.T, ts *httptest.Server, name string, resources []string) rh2Fixture {
	t.Helper()
	var f rh2Fixture
	f.system = rh2S(rh2Post(t, ts, "create-system", map[string]any{"name": name + "-sys", "tags": map[string]any{"team": "sre"}}), "system", "systemArn")
	f.journey = rh2S(rh2Post(t, ts, "create-user-journey", map[string]any{"systemArn": f.system, "name": "checkout"}), "userJourney", "userJourneyId")
	f.policy = rh2S(rh2Post(t, ts, "create-policy", map[string]any{"name": name + "-pol", "availabilitySlo": map[string]any{"target": 99.9},
		"multiAz": map[string]any{"rtoInMinutes": 30, "rpoInMinutes": 5}, "multiRegion": map[string]any{"rtoInMinutes": 60}}), "policy", "policyArn")
	f.service = rh2S(rh2Post(t, ts, "create-service", map[string]any{
		"name": name, "regions": []any{"us-east-1"}, "permissionModel": map[string]any{"invokerRoleName": "rh-role"}, "policyArn": f.policy,
		"dependencyDiscovery": "ENABLED", "associatedSystems": []any{map[string]any{"systemArn": f.system, "userJourneyIds": []any{f.journey}}},
		"reportConfiguration": map[string]any{"reportOutputs": []any{map[string]any{"s3": map[string]any{"bucketPath": "rh2-reports/out", "bucketOwner": "123456789012"}}}},
	}), "service", "serviceArn")
	f.function = rh2S(rh2Post(t, ts, "create-service-function", map[string]any{"serviceArn": f.service, "name": "api", "criticality": "PRIMARY"}),
		"serviceFunction", "serviceFunctionId")
	if len(resources) > 0 {
		rh2Post(t, ts, "create-service-function-resources", map[string]any{"serviceArn": f.service, "serviceFunctionId": f.function, "resources": resources})
	}
	return f
}

func TestResilienceHubV2Stage1SystemsPoliciesServices(t *testing.T) {
	_, ts := newAaccTestServer(t)
	f := rh2Setup(t, ts, "shop", nil)

	// Names are unique; references must exist.
	if code := rh2PostFail(t, ts, "create-system", map[string]any{"name": "shop-sys"}, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("duplicate system: %s", code)
	}
	missing := "arn:aws:resiliencehub:us-east-1:123456789012:system/00000000-0000-4000-8000-000000000000"
	status, out := aaccDo(t, ts, http.MethodPost, "/v2/create-service", fmt.Sprintf(
		`{"name":"x2","regions":["us-east-1"],"permissionModel":{"invokerRoleName":"r"},"associatedSystems":[{"systemArn":%q}]}`, missing), rh2Opts)
	if status != http.StatusNotFound || out["resourceType"] != "System" || out["resourceId"] != missing {
		t.Fatalf("missing system: %d %v", status, out)
	}

	svc := rh2Get(t, ts, "get-service", map[string]string{"serviceArn": f.service})
	if rh2Path(svc, "service", "effectivePolicyValues", "availabilitySlo", "value") != 99.9 ||
		rh2Path(svc, "service", "associatedSystems").([]any)[0].(map[string]any)["systemName"] != "shop-sys" {
		t.Fatalf("GetService: %v", svc)
	}
	if rh2S(svc, "service", "dependencyDiscovery", "status") != "INITIALIZING" {
		t.Fatalf("discovery right after enabling: %v", rh2Path(svc, "service", "dependencyDiscovery"))
	}
	if n := rh2Path(rh2Get(t, ts, "get-policy", map[string]string{"policyArn": f.policy}), "policy", "associatedServiceCount"); n != float64(1) {
		t.Fatalf("associatedServiceCount: %v", n)
	}
	sums := rh2Get(t, ts, "list-systems", nil)["systemSummaries"].([]any)
	if s := sums[0].(map[string]any); s["servicesCount"] != float64(1) || s["userJourneysCount"] != float64(1) {
		t.Fatalf("ListSystems: %v", sums)
	}
	if got := rh2Get(t, ts, "list-services", map[string]string{"userJourneyId": f.journey})["serviceSummaries"].([]any); len(got) != 1 {
		t.Fatalf("ListServices by journey: %v", got)
	}

	// A system with services can't be deleted; deleting the journey keeps the association.
	if code := rh2PostFail(t, ts, "delete-system", map[string]any{"systemArn": f.system}, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("delete system in use: %s", code)
	}
	rh2Post(t, ts, "delete-user-journey", map[string]any{"systemArn": f.system, "userJourneyId": f.journey})
	if ids := rh2Path(rh2Get(t, ts, "get-service", map[string]string{"serviceArn": f.service}), "service", "associatedSystems").([]any)[0].(map[string]any)["userJourneyIds"]; len(ids.([]any)) != 0 {
		t.Fatalf("journey still associated: %v", ids)
	}

	// Deleting the policy detaches it and records events on both sides.
	if rh2S(rh2Post(t, ts, "delete-policy", map[string]any{"policyArn": f.policy}), "policyArn") != f.policy {
		t.Fatal("DeletePolicy")
	}
	if p := rh2S(rh2Get(t, ts, "get-service", map[string]string{"serviceArn": f.service}), "service", "policyArn"); p != "" {
		t.Fatalf("policy still attached: %s", p)
	}
	events := rh2Get(t, ts, "list-service-events", map[string]string{"serviceArn": f.service, "eventTypes": "SERVICE_POLICY_DISASSOCIATED"})["events"].([]any)
	if len(events) != 1 || rh2S(events[0].(map[string]any), "eventDetails", "eventMetadata", "servicePolicyDisassociated", "reason") != "POLICY_DELETED" {
		t.Fatalf("service events: %v", events)
	}
	sysEvents := rh2Get(t, ts, "list-system-events", map[string]string{"systemArn": f.system})["events"].([]any)
	if len(sysEvents) < 4 {
		t.Fatalf("system events: %v", sysEvents)
	}

	// Tags and paging.
	aaccOK(t, ts, http.MethodPost, "/v2/tags/"+url.PathEscape(f.system), `{"tags":{"env":"dev"}}`, rh2Opts)
	aaccOK(t, ts, http.MethodDelete, "/v2/tags/"+url.PathEscape(f.system)+"?tagKeys=team", "", rh2Opts)
	if tags := aaccOK(t, ts, http.MethodGet, "/v2/tags/"+url.PathEscape(f.system), "", rh2Opts)["tags"].(map[string]any); len(tags) != 1 || tags["env"] != "dev" {
		t.Fatalf("tags: %v", tags)
	}
	rh2Post(t, ts, "create-system", map[string]any{"name": "second"})
	page := rh2Get(t, ts, "list-systems", map[string]string{"maxResults": "1"})
	if len(page["systemSummaries"].([]any)) != 1 || page["nextToken"] != "1" {
		t.Fatalf("page 1: %v", page)
	}
	if page = rh2Get(t, ts, "list-systems", map[string]string{"maxResults": "1", "nextToken": "1"}); page["nextToken"] != nil {
		t.Fatalf("page 2: %v", page)
	}

	// Client tokens make creates idempotent.
	a := rh2Post(t, ts, "create-assertion", map[string]any{"serviceArn": f.service, "text": "Orders survive an AZ loss", "clientToken": "tok-1"})
	b := rh2Post(t, ts, "create-assertion", map[string]any{"serviceArn": f.service, "text": "Orders survive an AZ loss", "clientToken": "tok-1"})
	if rh2S(a, "assertion", "assertionId") != rh2S(b, "assertion", "assertionId") {
		t.Fatalf("idempotent create: %v / %v", a, b)
	}
	if code := rh2PostFail(t, ts, "create-assertion", map[string]any{"serviceArn": f.service, "text": "Orders survive an AZ loss"}, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("duplicate assertion: %s", code)
	}
}

func TestResilienceHubV2Stage1AssessmentFindings(t *testing.T) {
	srv, ts := newAaccTestServer(t)
	rsv, err := srv.ec2.RunInstances("ami-12345678", "t3.micro", "", "", "", nil, 2, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.dynamodb.CreateTable("orders", []dynamodb.AttributeDefinition{{AttributeName: "id", AttributeType: "S"}},
		[]dynamodb.KeySchemaElement{{AttributeName: "id", KeyType: "HASH"}}, "PAY_PER_REQUEST", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.rds.CreateDBInstance(rds.CreateDBInstanceInput{Identifier: "ledger", Engine: "postgres", DBInstanceClass: "db.t3.micro",
		AllocatedStorage: 20, MasterUsername: "admin", MasterUserPassword: "Passw0rd!x"}); err != nil {
		t.Fatal(err)
	}
	resources := []string{
		"arn:aws:ec2:us-east-1:123456789012:instance/" + rsv.Instances[0].ID, "arn:aws:ec2:us-east-1:123456789012:instance/" + rsv.Instances[1].ID,
		"arn:aws:dynamodb:us-east-1:123456789012:table/orders", "arn:aws:rds:us-east-1:123456789012:db:ledger",
		"arn:aws:lambda:us-east-1:123456789012:function:gone",
	}
	f := rh2Setup(t, ts, "orders", resources)

	res := rh2Get(t, ts, "list-resources", map[string]string{"serviceArn": f.service, "billable": "true"})["serviceResources"].([]any)
	if len(res) != 4 {
		t.Fatalf("billable resources (the missing function isn't): %v", res)
	}
	if az := rh2S(res[0].(map[string]any), "resource", "availabilityZoneName"); az == "" {
		t.Fatalf("EC2 zone not resolved: %v", res[0])
	}
	edges := rh2Get(t, ts, "list-service-topology-edges", map[string]string{"serviceArn": f.service})["serviceTopologyEdgeSummaries"].([]any)
	if len(edges) < 4 {
		t.Fatalf("topology edges: %v", edges)
	}

	started := rh2Post(t, ts, "start-failure-mode-assessment", map[string]any{"serviceArn": f.service})
	if started["assessmentStatus"] != "PENDING" {
		t.Fatalf("StartFailureModeAssessment: %v", started)
	}
	if code := rh2PostFail(t, ts, "start-failure-mode-assessment", map[string]any{"serviceArn": f.service}, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("second assessment: %s", code)
	}
	if n := len(rh2Get(t, ts, "list-failure-mode-findings", map[string]string{"serviceArn": f.service})["findingsSummary"].([]any)); n != 0 {
		t.Fatalf("findings before the assessment finished: %d", n)
	}
	rh2Age(srv, time.Minute)
	list := rh2Get(t, ts, "list-failure-mode-assessments", map[string]string{"serviceArn": f.service})["assessmentSummaries"].([]any)
	if a := list[0].(map[string]any); a["assessmentStatus"] != "SUCCESS" || a["billableAssessmentUnitCount"] != float64(5) {
		t.Fatalf("assessment: %v", a)
	}
	findings := rh2Get(t, ts, "list-failure-mode-findings", map[string]string{"serviceArn": f.service})["findingsSummary"].([]any)
	names := map[string]map[string]any{}
	for _, item := range findings {
		m := item.(map[string]any)
		names[m["name"].(string)] = m
	}
	for _, want := range []string{"EC2 capacity in a single Availability Zone", "Single-instance database", "Point-in-time recovery disabled",
		"Resource not found", "Service runs in one Region"} {
		if names[want] == nil {
			t.Errorf("missing finding %q in %v", want, findings)
		}
	}
	if names["Automated backups disabled"] != nil {
		t.Errorf("backups are retained, yet flagged")
	}
	svc := rh2Get(t, ts, "get-service", map[string]string{"serviceArn": f.service})
	if rh2S(svc, "service", "achievability", "dataRecoveryTimeBetweenBackups") != "NOT_ACHIEVABLE" || rh2Path(svc, "service", "openFindingsCount") != float64(len(findings)) {
		t.Fatalf("service after assessment: %v", svc["service"])
	}

	// A finding marked resolved stays resolved; fixing the table drops its finding.
	pitr := names["Point-in-time recovery disabled"]["findingId"].(string)
	missing := names["Resource not found"]["findingId"].(string)
	got := rh2Post(t, ts, "update-failure-mode-finding", map[string]any{"serviceArn": f.service, "findingId": missing, "status": "RESOLVED", "comment": "decommissioned"})
	if rh2S(got, "finding", "status") != "RESOLVED" || rh2S(got, "finding", "comment") != "decommissioned" {
		t.Fatalf("UpdateFailureModeFinding: %v", got)
	}
	if _, err := srv.dynamodb.UpdateContinuousBackups("orders", true); err != nil {
		t.Fatal(err)
	}
	rh2Post(t, ts, "start-failure-mode-assessment", map[string]any{"serviceArn": f.service})
	rh2Age(srv, time.Minute)
	if code := aaccFail(t, ts, http.MethodGet, "/v2/get-failure-mode-finding?serviceArn="+url.QueryEscape(f.service)+"&findingId="+pitr, "", rh2Opts, http.StatusNotFound); code != "ResourceNotFoundException" {
		t.Fatalf("fixed finding still present: %s", code)
	}
	kept := rh2Get(t, ts, "get-failure-mode-finding", map[string]string{"serviceArn": f.service, "findingId": missing})
	if rh2S(kept, "finding", "status") != "RESOLVED" {
		t.Fatalf("resolution lost on reassessment: %v", kept)
	}
	if n := rh2Path(rh2Get(t, ts, "get-service", map[string]string{"serviceArn": f.service}), "service", "resolvedFindingsCount"); n != float64(1) {
		t.Fatalf("resolvedFindingsCount: %v", n)
	}

	// Dependencies were discovered from the table and the database.
	deps := rh2Get(t, ts, "list-dependencies", map[string]string{"serviceArn": f.service})["dependencySummaries"].([]any)
	if len(deps) != 2 {
		t.Fatalf("dependencies: %v", deps)
	}
	dep := deps[0].(map[string]any)
	if pts := rh2Path(dep, "queryRange", "dataPoints").([]any); len(pts) != 24 {
		t.Fatalf("data points: %d", len(pts))
	}
	upd := rh2Post(t, ts, "update-dependency", map[string]any{"serviceArn": f.service, "dependencyId": dep["dependencyId"], "criticality": "HARD", "comment": "orders"})
	if upd["criticality"] != "HARD" {
		t.Fatalf("UpdateDependency: %v", upd)
	}
	if rh2PostFail(t, ts, "update-dependency", map[string]any{"serviceArn": f.service, "dependencyId": dep["dependencyId"], "comment": strings.Repeat("c", 2000)}, http.StatusBadRequest) != "ValidationException" {
		t.Fatal("unbounded comment accepted")
	}

	// Insights: in progress, then completed from the dependencies.
	if code := aaccFail(t, ts, http.MethodGet, "/v2/get-dependency-insights?serviceArn="+url.QueryEscape(f.service), "", rh2Opts, http.StatusNotFound); code != "ResourceNotFoundException" {
		t.Fatalf("insights before start: %s", code)
	}
	if st := rh2Post(t, ts, "start-dependency-insights", map[string]any{"serviceArn": f.service}); st["status"] != "IN_PROGRESS" {
		t.Fatalf("StartDependencyInsights: %v", st)
	}
	if code := rh2PostFail(t, ts, "start-dependency-insights", map[string]any{"serviceArn": f.service}, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("second insights run: %s", code)
	}
	rh2Age(srv, time.Minute)
	ins := rh2Get(t, ts, "get-dependency-insights", map[string]string{"serviceArn": f.service})
	if ins["status"] != "COMPLETED" || !strings.Contains(rh2S(ins, "overview"), "2 endpoints") {
		t.Fatalf("insights: %v", ins)
	}
	rh2Post(t, ts, "update-service", map[string]any{"serviceArn": f.service, "dependencyDiscovery": "DISABLED"})
	if code := rh2PostFail(t, ts, "start-dependency-insights", map[string]any{"serviceArn": f.service}, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("insights with discovery off: %s", code)
	}
}

func TestResilienceHubV2Stage1TestRuns(t *testing.T) {
	srv, ts := newAaccTestServer(t)
	rsv, err := srv.ec2.RunInstances("ami-12345678", "t3.micro", "", "", "", nil, 1, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	f := rh2Setup(t, ts, "runs", []string{"arn:aws:ec2:us-east-1:123456789012:instance/" + rsv.Instances[0].ID})
	tmpl := rh2TemplatePrefix + "ec2-stop-instances"
	if n := len(rh2Get(t, ts, "list-test-templates", nil)["testTemplates"].([]any)); n != len(rh2Templates) {
		t.Fatalf("templates: %d", n)
	}
	for body, want := range map[string]string{
		`{"durationMinutes":["soon"]}`: "INTEGER", `{"nope":["1"]}`: "unknown",
	} {
		var params map[string]any
		_ = json.Unmarshal([]byte(body), &params)
		if code := rh2PostFail(t, ts, "create-test", map[string]any{"serviceArn": f.service, "testTemplateArn": tmpl, "parameters": params}, http.StatusBadRequest); code != "ValidationException" {
			t.Fatalf("%s parameter: %s", want, code)
		}
	}
	if code := rh2PostFail(t, ts, "create-test", map[string]any{"serviceArn": f.service, "testTemplateArn": rh2TemplatePrefix + "az-power-interruption"}, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("missing required parameter: %s", code)
	}
	test := rh2S(rh2Post(t, ts, "create-test", map[string]any{"serviceArn": f.service, "testTemplateArn": tmpl, "parameters": map[string]any{"durationMinutes": []any{"1"}}}), "test", "testId")
	rh2Post(t, ts, "put-test-sources", map[string]any{"serviceArn": f.service, "testId": test, "testSources": []any{
		map[string]any{"successCriteriaAlarm": map[string]any{"alarmArn": "arn:aws:cloudwatch:us-east-1:123456789012:alarm:stackyard-alarm"}},
		map[string]any{"observabilityAlarm": map[string]any{"alarmArn": "arn:aws:cloudwatch:us-east-1:123456789012:alarm:latency"}},
	}})

	run := rh2Post(t, ts, "start-test-run", map[string]any{"serviceArn": f.service, "testId": test})
	runID := run["testRunId"].(string)
	if run["status"] != "INITIALIZING" || len(run["experimentArns"].([]any)) != 1 {
		t.Fatalf("StartTestRun: %v", run)
	}
	if code := rh2PostFail(t, ts, "start-test-run", map[string]any{"serviceArn": f.service, "testId": test}, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("concurrent run: %s", code)
	}
	targets := aaccOK(t, ts, http.MethodGet, "/v2/test-runs/"+runID+"/resolved-target-resources?serviceArn="+url.QueryEscape(f.service), "", rh2Opts)["resolvedTargetResources"].([]any)
	if len(targets) != 1 || targets[0].(map[string]any)["targetName"] != rsv.Instances[0].ID {
		t.Fatalf("targets: %v", targets)
	}
	rh2Age(srv, time.Minute)
	got := rh2Get(t, ts, "get-test-run", map[string]string{"serviceArn": f.service, "testRunId": runID})
	if rh2S(got, "testRun", "status") != "PASSED" || rh2Path(got, "testRun", "eventCount") != float64(4) {
		t.Fatalf("finished run: %v", got)
	}
	if rh2Path(rh2Get(t, ts, "get-test", map[string]string{"serviceArn": f.service, "testId": test}), "test", "successfulTestRuns") != float64(1) {
		t.Fatal("successfulTestRuns not counted")
	}
	srcs := aaccOK(t, ts, http.MethodGet, "/v2/test-runs/"+runID+"/sources?serviceArn="+url.QueryEscape(f.service), "", rh2Opts)["testRunSources"].([]any)
	if len(srcs) != 2 || rh2S(srcs[0].(map[string]any), "successCriteriaAlarm", "outcome") != "PASSED" {
		t.Fatalf("run sources: %v", srcs)
	}
	ev := aaccOK(t, ts, http.MethodGet, "/v2/test-runs/"+runID+"/source-events?serviceArn="+url.QueryEscape(f.service)+"&sourceArn="+
		url.QueryEscape("arn:aws:cloudwatch:us-east-1:123456789012:alarm:latency"), "", rh2Opts)["testRunSourceEvents"].([]any)
	if len(ev) != 1 || rh2S(ev[0].(map[string]any), "detail", "error", "errorCode") != "INTERNAL_ERROR" {
		t.Fatalf("missing observability alarm event: %v", ev)
	}

	// A success criterion on a missing alarm fails the run.
	rh2Post(t, ts, "put-test-sources", map[string]any{"serviceArn": f.service, "testId": test, "testSources": []any{
		map[string]any{"successCriteriaAlarm": map[string]any{"alarmArn": "arn:aws:cloudwatch:us-east-1:123456789012:alarm:missing"}}}})
	failed := rh2Post(t, ts, "start-test-run", map[string]any{"serviceArn": f.service, "testId": test})["testRunId"].(string)
	rh2Age(srv, time.Minute)
	if got := rh2Get(t, ts, "get-test-run", map[string]string{"serviceArn": f.service, "testRunId": failed}); rh2S(got, "testRun", "status") != "FAILED" {
		t.Fatalf("missing success alarm: %v", got)
	}

	// Nothing to target: the run errors out after initializing.
	lambdaTest := rh2S(rh2Post(t, ts, "create-test", map[string]any{"serviceArn": f.service, "testTemplateArn": rh2TemplatePrefix + "lambda-invocation-error"}), "test", "testId")
	errRun := rh2Post(t, ts, "start-test-run", map[string]any{"serviceArn": f.service, "testId": lambdaTest})["testRunId"].(string)
	rh2Age(srv, time.Minute)
	if got := rh2Get(t, ts, "get-test-run", map[string]string{"serviceArn": f.service, "testRunId": errRun}); rh2S(got, "testRun", "status") != "ERROR" ||
		!strings.Contains(rh2S(got, "testRun", "errorMessage"), "aws:lambda:function") {
		t.Fatalf("untargetable run: %v", got)
	}

	// Stopping: STOPPING, then STOPPED; a finished run can't be stopped.
	rh2Post(t, ts, "delete-test-sources", map[string]any{"serviceArn": f.service, "testId": test, "testSources": []any{
		map[string]any{"successCriteriaAlarm": map[string]any{"alarmArn": "arn:aws:cloudwatch:us-east-1:123456789012:alarm:missing"}}}})
	stopID := rh2Post(t, ts, "start-test-run", map[string]any{"serviceArn": f.service, "testId": test})["testRunId"].(string)
	if st := rh2Post(t, ts, "stop-test-run", map[string]any{"serviceArn": f.service, "testRunId": stopID}); st["status"] != "STOPPING" {
		t.Fatalf("StopTestRun: %v", st)
	}
	if code := rh2PostFail(t, ts, "delete-test", map[string]any{"serviceArn": f.service, "testId": test}, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("delete test with a live run: %s", code)
	}
	rh2Age(srv, time.Minute)
	if got := rh2Get(t, ts, "get-test-run", map[string]string{"serviceArn": f.service, "testRunId": stopID}); rh2S(got, "testRun", "status") != "STOPPED" {
		t.Fatalf("stopped run: %v", got)
	}
	if code := rh2PostFail(t, ts, "stop-test-run", map[string]any{"serviceArn": f.service, "testRunId": stopID}, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("stop a finished run: %s", code)
	}
	if n := len(rh2Get(t, ts, "list-test-runs", map[string]string{"serviceArn": f.service, "testId": test})["testRuns"].([]any)); n != 3 {
		t.Fatalf("runs of the test: %d", n)
	}

	// A TESTING report covers the latest finished run.
	if _, err := srv.s3.CreateBucket("rh2-reports"); err != nil {
		t.Fatal(err)
	}
	rep := rh2Post(t, ts, "create-report", map[string]any{"serviceArn": f.service, "reportType": "TESTING"})
	if rh2S(rep, "reportGenerationResult", "testRunId") != stopID || rh2S(rep, "reportGenerationResult", "status") != "PENDING" {
		t.Fatalf("CreateReport TESTING: %v", rep)
	}
}

func TestResilienceHubV2Stage1Reports(t *testing.T) {
	srv, ts := newAaccTestServer(t)
	f := rh2Setup(t, ts, "reports", []string{"arn:aws:dynamodb:us-east-1:123456789012:table/none"})
	if code := rh2PostFail(t, ts, "create-report", map[string]any{"serviceArn": f.service, "reportType": "FAILURE_MODE"}, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("report before any assessment: %s", code)
	}
	rh2Post(t, ts, "start-failure-mode-assessment", map[string]any{"serviceArn": f.service})
	rh2Age(srv, time.Minute)

	report := func() map[string]any {
		rh2Post(t, ts, "create-report", map[string]any{"serviceArn": f.service, "reportType": "FAILURE_MODE"})
		rh2Age(srv, time.Minute)
		return rh2Get(t, ts, "list-reports", map[string]string{"serviceArn": f.service})["reportGenerationResults"].([]any)[0].(map[string]any)
	}
	// No bucket yet.
	if got := report(); got["status"] != "FAILED" || rh2S(got, "reportOutput", "failedReportOutput", "errorCode") != "CONFIGURATION_ERROR" {
		t.Fatalf("missing bucket: %v", got)
	}
	if _, err := srv.s3.CreateBucket("rh2-reports"); err != nil {
		t.Fatal(err)
	}
	got := report()
	key := rh2S(got, "reportOutput", "s3ReportOutput", "s3ObjectKey")
	if got["status"] != "SUCCEEDED" || !strings.HasPrefix(key, "out/resiliencehub/") {
		t.Fatalf("report: %v", got)
	}
	obj, err := srv.s3.GetObject("rh2-reports", key)
	if err != nil || !strings.Contains(string(obj.Body), "Resource not found") {
		t.Fatalf("report object: %v %.200s", err, obj.Body)
	}
	// A bucket policy denying Resilience Hub is honoured.
	deny := `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":{"Service":"resiliencehub.amazonaws.com"},"Action":"s3:PutObject","Resource":"arn:aws:s3:::rh2-reports/*"}]}`
	if err := srv.s3.SetBucketPolicy("rh2-reports", deny); err != nil {
		t.Fatal(err)
	}
	if got := report(); rh2S(got, "reportOutput", "failedReportOutput", "errorCode") != "INSUFFICIENT_PERMISSIONS" {
		t.Fatalf("denied bucket: %v", got)
	}
	// Generation is throttled per service.
	for i := 0; i < rh2MaxPendingReports; i++ {
		rh2Post(t, ts, "create-report", map[string]any{"serviceArn": f.service, "reportType": "FAILURE_MODE"})
	}
	if code := rh2PostFail(t, ts, "create-report", map[string]any{"serviceArn": f.service, "reportType": "FAILURE_MODE"}, http.StatusTooManyRequests); code != "ThrottlingException" {
		t.Fatalf("throttle: %s", code)
	}
}

func TestResilienceHubV2Stage1ImportFromV1(t *testing.T) {
	_, ts := newAaccTestServer(t)
	// Give the v1 policy targets through the v1 API, then import both.
	aaccOK(t, ts, http.MethodPost, "/create-resiliency-policy",
		`{"policyName":"stackyard-policy","tier":"Critical","policy":{"AZ":{"rtoInSecs":1800,"rpoInSecs":300},"Region":{"rtoInSecs":3600,"rpoInSecs":900}}}`, rh2Opts)
	p := rh2Post(t, ts, "import-policy", map[string]any{"v1PolicyArn": "arn:aws:resiliencehub:us-east-1:123456789012:resiliency-policy/stackyard-policy",
		"multiAzDisasterRecoveryApproach": "WARM_STANDBY"})
	if rh2S(p, "policy", "name") != "stackyard-policy" || rh2Path(p, "policy", "multiAz", "rtoInMinutes") != float64(30) ||
		rh2S(p, "policy", "multiAz", "disasterRecoveryApproach") != "WARM_STANDBY" || rh2Path(p, "policy", "multiRegion", "rpoInMinutes") != float64(15) {
		t.Fatalf("ImportPolicy: %v", p)
	}
	svc := rh2Post(t, ts, "import-app", map[string]any{"v1AppArn": "arn:aws:resiliencehub:us-east-1:123456789012:app/stackyard-app", "policyArn": rh2S(p, "policy", "policyArn")})
	if rh2S(svc, "service", "name") != "stackyard-app" || rh2S(svc, "service", "permissionModel", "invokerRoleName") != rh2DefaultInvokerRole {
		t.Fatalf("ImportApp: %v", svc)
	}
	if code := rh2PostFail(t, ts, "import-app", map[string]any{"v1AppArn": "arn:aws:resiliencehub:us-east-1:123456789012:app/stackyard-app"}, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("second import: %s", code)
	}
	if code := rh2PostFail(t, ts, "import-app", map[string]any{"v1AppArn": "arn:aws:resiliencehub:us-east-1:123456789012:app/other-app"}, http.StatusNotFound); code != "ResourceNotFoundException" {
		t.Fatalf("unknown v1 app: %s", code)
	}
}

// The Lambda rules, on resources resolved by hand.
func TestResilienceHubV2Stage1LambdaFindings(t *testing.T) {
	arn := "arn:aws:lambda:us-east-1:123456789012:function:slow"
	r := rh2ParseArn(arn)
	r.supported, r.found, r.attrs["timeout"] = true, true, "300"
	got := rh2Findings("svc", []string{"us-east-1", "us-west-2"}, map[string]bool{"fn": true},
		map[string][]string{"fn": {arn}}, map[string]rh2Res{arn: r}, nil)
	cats := map[string]string{}
	for _, f := range got {
		cats[f.category] = f.severity
	}
	if len(got) != 2 || cats["EXCESSIVE_LOAD"] != "MEDIUM" || cats["EXCESSIVE_LATENCY"] != "LOW" {
		t.Fatalf("findings: %+v", cats)
	}
	r.attrs["reservedConcurrency"], r.attrs["timeout"] = "10", "30"
	if got := rh2Findings("svc", []string{"us-east-1"}, nil, map[string][]string{"fn": {arn}}, map[string]rh2Res{arn: r}, nil); len(got) != 0 {
		t.Fatalf("healthy function flagged: %v", got)
	}
	if r := rh2ParseArn("arn:aws:lambda:us-east-1:123456789012:function:api:live"); r.name != "api" || r.cfnType != "AWS::Lambda::Function" {
		t.Fatalf("qualified ARN: %+v", r)
	}
}
