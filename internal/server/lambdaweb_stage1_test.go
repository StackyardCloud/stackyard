package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func lwebRevisionBody(key, connector string) string {
	extra := ""
	if connector != "" {
		extra = `,"egressNetworkConnectorArn":"` + connector + `"`
	}
	return `{"buildConfig":{"codeConfig":{"s3Object":{"bucket":"web-code","key":"` + key + `"}},"runtimeConfig":{"runtime":"nodejs22.x"}},` +
		`"serviceConfig":{"executionRoleArn":"arn:aws:iam::123456789012:role/web"` + extra + `}}`
}

func lwebSeedCode(t *testing.T, srv *Server) {
	t.Helper()
	if _, err := srv.s3.CreateBucket("web-code"); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.s3.PutObject("web-code", "app.zip", "application/zip", []byte("PK"), nil, "", ""); err != nil {
		t.Fatal(err)
	}
}

func TestLambdaWebStage1FunctionsRevisionsEndpoints(t *testing.T) {
	srv, ts := newLcoreTestServer(t, lcoreTestDelay)
	lwebSeedCode(t, srv)
	fns := "/2025-03-07/web-functions"

	// Web functions share the function namespace with Lambda.
	lcoreOK(t, ts, http.MethodPost, "/2015-03-31/functions", `{"FunctionName":"taken","Role":"arn:aws:iam::123456789012:role/r","Runtime":"provided.al2","Handler":"h","Code":{"ZipFile":"c3RhY2t5YXJk"}}`, http.StatusCreated)
	if code := lcoreFail(t, ts, http.MethodPut, fns, `{"functionName":"taken"}`, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("name used by Lambda: %s", code)
	}
	// Code must exist in S3.
	if code := lcoreFail(t, ts, http.MethodPut, fns, `{"functionName":"web","revisionConfig":`+lwebRevisionBody("missing.zip", "")+`}`, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("missing code: %s", code)
	}

	created := lcoreOK(t, ts, http.MethodPut, fns, `{"functionName":"web","tags":{"team":"web"},"revisionConfig":`+lwebRevisionBody("app.zip", "")+
		`,"endpointConfig":{"endpointName":"public","endpointType":"HomeRegion","authType":"IamAuth"}}`, http.StatusAccepted)
	if created["state"] != "Pending" || created["revision"] == nil || created["endpoint"] == nil {
		t.Fatalf("create: %v", created)
	}
	rev1 := created["revision"].(map[string]any)["revisionId"].(string)
	ep := created["endpoint"].(map[string]any)
	if w := ep["revisionWeights"].([]any); len(w) != 1 || w[0].(map[string]any)["revisionId"] != rev1 || ep["autoDeploymentMode"] != "LatestRevision" {
		t.Fatalf("endpoint weights: %v", ep)
	}
	lcoreSettle()
	if got := lcoreOK(t, ts, http.MethodGet, fns+"/web", "", http.StatusOK); got["state"] != "Active" {
		t.Fatalf("function: %v", got)
	}

	// A new revision moves LatestRevision endpoints to it.
	rev2 := lcoreOK(t, ts, http.MethodPost, fns+"/web/revisions", lwebRevisionBody("app.zip", ""), http.StatusAccepted)["revisionId"].(string)
	got := lcoreOK(t, ts, http.MethodGet, fns+"/web/endpoints/public", "", http.StatusOK)
	if got["updateStatus"] != "InProgress" || got["revisionWeights"].([]any)[0].(map[string]any)["revisionId"] != rev2 {
		t.Fatalf("endpoint after new revision: %v", got)
	}
	if got["regionalEndpoints"].(map[string]any)["us-east-1"] == nil {
		t.Fatalf("regional endpoints: %v", got)
	}
	if code := lcoreFail(t, ts, http.MethodPatch, fns+"/web/endpoints/public", `{"description":"x"}`, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("update during update: %s", code)
	}
	lcoreSettle()
	if code := lcoreFail(t, ts, http.MethodDelete, fns+"/web/revisions/"+rev2, "", http.StatusConflict); code != "ConflictException" {
		t.Fatalf("delete serving revision: %s", code)
	}
	lcoreOK(t, ts, http.MethodDelete, fns+"/web/revisions/"+rev1, "", http.StatusNoContent)
	lcoreFail(t, ts, http.MethodGet, fns+"/web/revisions/"+rev1, "", http.StatusNotFound)

	// Split traffic needs Disabled auto-deployment and weights adding to 100.
	rev3 := lcoreOK(t, ts, http.MethodPost, fns+"/web/revisions", lwebRevisionBody("app.zip", ""), http.StatusAccepted)["revisionId"].(string)
	split := `{"endpointName":"canary","endpointType":"PerRegion","authType":"ApplicationManaged","regions":["us-east-1","eu-west-1"],` +
		`"autoDeploymentMode":"Disabled","revisionWeights":[{"revisionId":"` + rev2 + `","weight":90},{"revisionId":"` + rev3 + `","weight":%d}]}`
	if code := lcoreFail(t, ts, http.MethodPut, fns+"/web/endpoints", strings.Replace(split, "%d", "20", 1), http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("weights over 100: %s", code)
	}
	canary := lcoreOK(t, ts, http.MethodPut, fns+"/web/endpoints", strings.Replace(split, "%d", "10", 1), http.StatusAccepted)
	if len(canary["regionalEndpoints"].(map[string]any)) != 2 {
		t.Fatalf("per-region endpoint: %v", canary)
	}
	lcoreFail(t, ts, http.MethodPut, fns+"/web/endpoints", `{"endpointName":"home","endpointType":"HomeRegion","authType":"IamAuth","regions":["eu-west-1"]}`, http.StatusBadRequest)
	lcoreFail(t, ts, http.MethodPut, fns+"/web/endpoints", `{"endpointName":"hot","endpointType":"HomeRegion","authType":"IamAuth","throttleConfig":{"rateLimit":20000}}`, http.StatusPaymentRequired)
	list := lcoreOK(t, ts, http.MethodPost, fns+"/web/list-endpoints", `{"filters":[{"name":"endpointType","values":["PerRegion"]}]}`, http.StatusOK)
	if eps := list["endpoints"].([]any); len(eps) != 1 || eps[0].(map[string]any)["endpointName"] != "canary" {
		t.Fatalf("filtered endpoints: %v", list)
	}
	lcoreFail(t, ts, http.MethodPost, fns+"/web/list-endpoints", `{"filters":[{"name":"color","values":["red"]}]}`, http.StatusBadRequest)
	page := lcoreOK(t, ts, http.MethodPost, fns+"/web/list-revisions", `{"maxResults":1}`, http.StatusOK)
	next, _ := page["nextToken"].(string)
	if len(page["revisions"].([]any)) != 1 || len(next) != 36 {
		t.Fatalf("revision page: %v", page)
	}
	if more := lcoreOK(t, ts, http.MethodPost, fns+"/web/list-revisions", `{"nextToken":"`+next+`"}`, http.StatusOK); len(more["revisions"].([]any)) != 1 {
		t.Fatalf("second page: %v", more)
	}

	lcoreOK(t, ts, http.MethodDelete, fns+"/web/endpoints/canary", "", http.StatusNoContent)
	if got := lcoreOK(t, ts, http.MethodGet, fns+"/web/endpoints/canary", "", http.StatusOK); got["state"] != "Deleting" {
		t.Fatalf("deleting endpoint: %v", got)
	}
	lcoreOK(t, ts, http.MethodDelete, fns+"/web", "", http.StatusNoContent)
	if got := lcoreOK(t, ts, http.MethodGet, fns+"/web", "", http.StatusOK); got["state"] != "Deleting" {
		t.Fatalf("deleting function: %v", got)
	}
	lcoreSettle()
	lcoreFail(t, ts, http.MethodGet, fns+"/web", "", http.StatusNotFound)
}

func TestLambdaWebStage1PolicyTagsConnectors(t *testing.T) {
	srv, ts := newLcoreTestServer(t, 0)
	lwebSeedCode(t, srv)
	lcoreOK(t, ts, http.MethodPut, "/2025-03-07/web-functions", `{"functionName":"pol"}`, http.StatusAccepted)
	arn := url.PathEscape(lwebFunctionArn("pol"))

	lcoreFail(t, ts, http.MethodGet, "/2025-03-07/resource-policy/"+arn, "", http.StatusNotFound)
	lcoreFail(t, ts, http.MethodPut, "/2025-03-07/resource-policy/"+arn, `{"Policy":"not json"}`, http.StatusBadRequest)
	doc := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":"lambda:InvokeWebFunction"}]}`
	quoted, _ := json.Marshal(doc)
	put := lcoreOK(t, ts, http.MethodPut, "/2025-03-07/resource-policy/"+arn, `{"Policy":`+string(quoted)+`}`, http.StatusOK)
	revID, _ := put["RevisionId"].(string)
	if put["Policy"] != doc || len(revID) != 36 {
		t.Fatalf("put policy: %v", put)
	}
	got := lcoreOK(t, ts, http.MethodGet, "/2025-03-07/resource-policy/"+arn, "", http.StatusOK)
	var stored struct {
		Statement []struct{ Action string }
	}
	if err := json.Unmarshal([]byte(got["Policy"].(string)), &stored); err != nil || len(stored.Statement) != 1 || stored.Statement[0].Action != "lambda:InvokeWebFunction" || got["RevisionId"] != revID {
		t.Fatalf("get policy: %v %v", got, err)
	}
	stale := `{"Policy":` + string(quoted) + `,"RevisionId":"00000000-0000-4000-8000-000000000000"}`
	if code := lcoreFail(t, ts, http.MethodPut, "/2025-03-07/resource-policy/"+arn, stale, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("stale revision: %s", code)
	}
	lcoreFail(t, ts, http.MethodDelete, "/2025-03-07/resource-policy/"+arn+"?RevisionId=00000000-0000-4000-8000-000000000000", "", http.StatusConflict)
	lcoreOK(t, ts, http.MethodDelete, "/2025-03-07/resource-policy/"+arn+"?RevisionId="+revID, "", http.StatusNoContent)

	lcoreOK(t, ts, http.MethodPost, "/2025-03-07/tags/"+arn, `{"Tags":{"a":"1","b":"2"}}`, http.StatusNoContent)
	lcoreOK(t, ts, http.MethodDelete, "/2025-03-07/tags/"+arn+"?tagKeys=a", "", http.StatusNoContent)
	if tags := lcoreOK(t, ts, http.MethodGet, "/2025-03-07/tags/"+arn, "", http.StatusOK)["Tags"].(map[string]any); len(tags) != 1 || tags["b"] != "2" {
		t.Fatalf("tags: %v", tags)
	}
	lcoreFail(t, ts, http.MethodPost, "/2025-03-07/tags/"+arn, `{"Tags":{"aws:x":"1"}}`, http.StatusPaymentRequired)

	// Egress connectors come from Lambda Core and must allow web functions.
	lcoreOK(t, ts, http.MethodPost, "/2026-04-04/network-connectors", lcoreConnectorBody("vm-only", "MicroVm"), http.StatusAccepted)
	lcoreOK(t, ts, http.MethodPost, "/2026-04-04/network-connectors", lcoreConnectorBody("web-ok", "WebFunction"), http.StatusAccepted)
	if code := lcoreFail(t, ts, http.MethodPost, "/2025-03-07/web-functions/pol/revisions", lwebRevisionBody("app.zip", lcoreConnectorArn("vm-only")+":1"), http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("microVM-only connector: %s", code)
	}
	lcoreFail(t, ts, http.MethodPost, "/2025-03-07/web-functions/pol/revisions", lwebRevisionBody("app.zip", lcoreConnectorArn("gone")+":1"), http.StatusNotFound)
	rev := lcoreOK(t, ts, http.MethodPost, "/2025-03-07/web-functions/pol/revisions", lwebRevisionBody("app.zip", lcoreConnectorArn("web-ok")+":1"), http.StatusAccepted)
	if rev["serviceConfig"].(map[string]any)["egressNetworkConnectorArn"] == nil {
		t.Fatalf("revision: %v", rev)
	}
	settings := lcoreOK(t, ts, http.MethodGet, "/2025-03-07/web-account-settings", "", http.StatusOK)
	if settings["accountUsage"].(map[string]any)["functionCount"] != float64(1) {
		t.Fatalf("settings: %v", settings)
	}
	if _, _, _, e := lwebPage("not-a-token", 3, 1); e == nil {
		t.Fatal("bad token accepted")
	}
}
