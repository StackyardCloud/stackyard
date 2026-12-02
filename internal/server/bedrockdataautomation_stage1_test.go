package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const bdaTestSchema = `{"class":"invoice","properties":{"vendor_name":{"type":"string","instruction":"The vendor"},"total":{"type":"number"},"due":{"type":"string"}}}`

func bdaTestServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	srv := New(Config{Addr: "127.0.0.1:0", AccessKey: testAccessKey, SecretKey: testSecretKey, LogLevel: "error"})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts
}

func bdaTestBlueprint(t *testing.T, ts *httptest.Server, name string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"blueprintName": name, "type": "DOCUMENT", "schema": bdaTestSchema})
	out := bdaOK(t, ts, http.MethodPut, "/blueprints/", string(body), http.StatusCreated)
	return fcStr(fcObj(out, "blueprint"), "blueprintArn")
}

func bdaTestProject(t *testing.T, ts *httptest.Server, name, ptype string, blueprints ...string) string {
	t.Helper()
	items := []any{}
	for _, bp := range blueprints {
		items = append(items, map[string]any{"blueprintArn": bp})
	}
	body, _ := json.Marshal(map[string]any{"projectName": name, "projectType": ptype,
		"standardOutputConfiguration": map[string]any{"document": map[string]any{"extraction": map[string]any{
			"granularity": map[string]any{"types": []any{"PAGE"}}, "boundingBox": map[string]any{"state": "DISABLED"}}}},
		"customOutputConfiguration": map[string]any{"blueprints": items}})
	out := bdaOK(t, ts, http.MethodPut, "/data-automation-projects/", string(body), http.StatusCreated)
	if out["status"] != "IN_PROGRESS" {
		t.Fatalf("create project: %v", out)
	}
	return fcStr(out, "projectArn")
}

func TestBedrockDataAutomationBlueprintsAndProjects(t *testing.T) {
	_, ts := bdaTestServer(t)
	bp := bdaTestBlueprint(t, ts, "invoice")
	if status, out := bdaCall(t, ts, http.MethodPut, "/blueprints/", `{"blueprintName":"invoice","type":"DOCUMENT","schema":"{}"}`, "bedrock"); status != http.StatusConflict {
		t.Fatalf("duplicate name: %d %v", status, out)
	}
	if status, out := bdaCall(t, ts, http.MethodPut, "/blueprints/", `{"blueprintName":"bad","type":"DOCUMENT","schema":"not json"}`, "bedrock"); status != http.StatusBadRequest || out["__type"] != "ValidationException" {
		t.Fatalf("bad schema: %d %v", status, out)
	}
	// Versions snapshot the schema; updates don't change them.
	v := bdaOK(t, ts, http.MethodPost, bdaPath("/blueprints/", bp, "/versions/"), `{}`, http.StatusCreated)
	if fcObj(v, "blueprint")["blueprintVersion"] != "1" {
		t.Fatalf("version: %v", v)
	}
	bdaOK(t, ts, http.MethodPut, bdaPath("/blueprints/", bp, "/"), `{"schema":"{\"class\":\"v2\"}"}`, http.StatusOK)
	got := bdaOK(t, ts, http.MethodPost, bdaPath("/blueprints/", bp, "/"), `{"blueprintVersion":"1"}`, http.StatusOK)
	if !strings.Contains(fcStr(fcObj(got, "blueprint"), "schema"), "invoice") {
		t.Fatalf("version 1 schema changed: %v", got)
	}
	if status, _ := bdaCall(t, ts, http.MethodPost, bdaPath("/blueprints/", bp, "/"), `{"blueprintStage":"DEVELOPMENT"}`, "bedrock"); status != http.StatusNotFound {
		t.Fatalf("missing stage: %d", status)
	}
	bdaOK(t, ts, http.MethodPut, bdaPath("/blueprints/", bp, "/copy-stage"), `{"sourceStage":"LIVE","targetStage":"DEVELOPMENT"}`, http.StatusOK)
	dev := bdaOK(t, ts, http.MethodPost, bdaPath("/blueprints/", bp, "/"), `{"blueprintStage":"DEVELOPMENT"}`, http.StatusOK)
	if fcStr(fcObj(dev, "blueprint"), "schema") != `{"class":"v2"}` {
		t.Fatalf("copied stage: %v", dev)
	}
	if list := bdaOK(t, ts, http.MethodPost, "/blueprints/", `{"blueprintStageFilter":"DEVELOPMENT"}`, http.StatusOK); len(list["blueprints"].([]any)) != 1 {
		t.Fatalf("stage filter: %v", list)
	}

	// Projects must reference stored blueprints; status settles on read.
	missing := strings.Replace(bp, bp[len(bp)-12:], "000000000000", 1)
	if status, out := bdaCall(t, ts, http.MethodPut, "/data-automation-projects/", `{"projectName":"p","standardOutputConfiguration":{},"customOutputConfiguration":{"blueprints":[{"blueprintArn":"`+missing+`"}]}}`, "bedrock"); status != http.StatusBadRequest {
		t.Fatalf("missing blueprint: %d %v", status, out)
	}
	p := bdaTestProject(t, ts, "invoices", "ASYNC", bp)
	got = bdaOK(t, ts, http.MethodPost, bdaPath("/data-automation-projects/", p, "/"), `{}`, http.StatusOK)
	if fcObj(got, "project")["status"] != "COMPLETED" || fcObj(got, "project")["projectType"] != "ASYNC" {
		t.Fatalf("get project: %v", got)
	}
	if list := bdaOK(t, ts, http.MethodPost, "/blueprints/", `{"projectFilter":{"projectArn":"`+p+`"}}`, http.StatusOK); len(list["blueprints"].([]any)) != 2 {
		t.Fatalf("project filter: %v", list)
	}
	if list := bdaOK(t, ts, http.MethodPost, "/data-automation-projects/", `{"blueprintFilter":{"blueprintArn":"`+bp+`"}}`, http.StatusOK); len(list["projects"].([]any)) != 1 {
		t.Fatalf("blueprint filter: %v", list)
	}
	upd := bdaOK(t, ts, http.MethodPut, bdaPath("/data-automation-projects/", p, "/"), `{"projectStage":"DEVELOPMENT","standardOutputConfiguration":{}}`, http.StatusOK)
	if upd["projectStage"] != "DEVELOPMENT" {
		t.Fatalf("update: %v", upd)
	}

	// Tags, paging and deletes.
	bdaOK(t, ts, http.MethodPost, "/tagResource", `{"resourceARN":"`+p+`","tags":[{"key":"env","value":"dev"}]}`, http.StatusOK)
	if tags := bdaOK(t, ts, http.MethodPost, "/listTagsForResource", `{"resourceARN":"`+p+`"}`, http.StatusOK); len(tags["tags"].([]any)) != 1 {
		t.Fatalf("tags: %v", tags)
	}
	bdaOK(t, ts, http.MethodPost, "/untagResource", `{"resourceARN":"`+p+`","tagKeys":["env"]}`, http.StatusOK)
	page := bdaOK(t, ts, http.MethodPost, "/data-automation-projects/", `{"maxResults":1}`, http.StatusOK)
	if len(page["projects"].([]any)) != 1 || page["nextToken"] == nil {
		t.Fatalf("paging: %v", page)
	}
	if status, _ := bdaCall(t, ts, http.MethodPost, "/data-automation-projects/", `{"nextToken":"99"}`, "bedrock"); status != http.StatusBadRequest {
		t.Fatalf("bad token: %d", status)
	}
	bdaOK(t, ts, http.MethodDelete, bdaPath("/blueprints/", bp, "/")+"?blueprintVersion=1", "", http.StatusOK)
	if status, _ := bdaCall(t, ts, http.MethodPost, bdaPath("/blueprints/", bp, "/"), `{"blueprintVersion":"1"}`, "bedrock"); status != http.StatusNotFound {
		t.Fatalf("deleted version: %d", status)
	}
	bdaOK(t, ts, http.MethodDelete, bdaPath("/data-automation-projects/", p, "/"), "", http.StatusOK)
	if status, _ := bdaCall(t, ts, http.MethodPost, bdaPath("/data-automation-projects/", p, "/"), `{}`, "bedrock"); status != http.StatusNotFound {
		t.Fatalf("deleted project: %d", status)
	}
}

func TestBedrockDataAutomationLibraries(t *testing.T) {
	srv, ts := bdaTestServer(t)
	svcAuthzBucket(t, srv, "bda-lib", "")
	lib := fcStr(bdaOK(t, ts, http.MethodPut, "/data-automation-libraries/", `{"libraryName":"vocab"}`, http.StatusCreated), "libraryArn")
	jobs := bdaPath("/data-automation-libraries/", lib, "/library-ingestion-jobs/")
	upsert := `{"entityType":"VOCABULARY","operationType":"UPSERT","outputConfiguration":{"s3Uri":"s3://bda-lib/reports/"},"inputConfiguration":{"inlinePayload":{"upsertEntitiesInfo":[{"vocabulary":{"entityId":"brands","language":"EN","phrases":[{"text":"Stackyard"},{"text":"Acme"}]}}]}}}`
	if status, out := bdaCall(t, ts, http.MethodPut, jobs, strings.Replace(upsert, `"UPSERT"`, `"DELETE"`, 1), "bedrock"); status != http.StatusBadRequest {
		t.Fatalf("payload mismatch: %d %v", status, out)
	}
	job := fcStr(bdaOK(t, ts, http.MethodPut, jobs, upsert, http.StatusCreated), "jobArn")
	if list := bdaOK(t, ts, http.MethodPost, jobs, `{}`, http.StatusOK); fcObjList(list["jobs"])[0]["jobStatus"] != "IN_PROGRESS" {
		t.Fatalf("job list: %v", list)
	}
	got := bdaOK(t, ts, http.MethodPost, bdaPath(jobs, job, ""), `{}`, http.StatusOK)
	if fcObj(got, "job")["jobStatus"] != "COMPLETED" {
		t.Fatalf("job: %v", got)
	}
	id := strings.TrimPrefix(job[strings.LastIndex(job, "/")+1:], "")
	if obj, err := srv.s3.GetObject("bda-lib", "reports/"+id+"/ingestion_report.json"); err != nil || !strings.Contains(string(obj.Body), "brands") {
		t.Fatalf("report: %v %s", err, obj.Body)
	}
	entity := bdaOK(t, ts, http.MethodPost, bdaPath("/data-automation-libraries/", lib, "/entityType/VOCABULARY/entities/brands"), `{}`, http.StatusOK)
	if len(fcObj(fcObj(entity, "entity"), "vocabulary")["phrases"].([]any)) != 2 {
		t.Fatalf("entity: %v", entity)
	}
	// An S3 payload that can't be read fails the job without changes.
	bad := `{"entityType":"VOCABULARY","operationType":"DELETE","outputConfiguration":{"s3Uri":"s3://bda-lib/reports/"},"inputConfiguration":{"s3Object":{"s3Uri":"s3://bda-lib/missing.json"}}}`
	failed := fcStr(bdaOK(t, ts, http.MethodPut, jobs, bad, http.StatusCreated), "jobArn")
	if got := bdaOK(t, ts, http.MethodPost, bdaPath(jobs, failed, ""), `{}`, http.StatusOK); fcObj(got, "job")["jobStatus"] != "FAILED" {
		t.Fatalf("failed job: %v", got)
	}
	if list := bdaOK(t, ts, http.MethodPost, bdaPath("/data-automation-libraries/", lib, "/entityType/VOCABULARY/entities/"), `{}`, http.StatusOK); len(list["entities"].([]any)) != 1 {
		t.Fatalf("entities: %v", list)
	}
	// A library a project uses can't be deleted.
	body, _ := json.Marshal(map[string]any{"projectName": "uses-lib", "standardOutputConfiguration": map[string]any{},
		"dataAutomationLibraryConfiguration": map[string]any{"libraries": []any{map[string]any{"libraryArn": lib}}}})
	p := fcStr(bdaOK(t, ts, http.MethodPut, "/data-automation-projects/", string(body), http.StatusCreated), "projectArn")
	if status, _ := bdaCall(t, ts, http.MethodDelete, bdaPath("/data-automation-libraries/", lib, "/"), "", "bedrock"); status != http.StatusConflict {
		t.Fatalf("delete used library: %d", status)
	}
	if list := bdaOK(t, ts, http.MethodPost, "/data-automation-libraries/", `{"projectFilter":{"projectArn":"`+p+`"}}`, http.StatusOK); len(list["libraries"].([]any)) != 1 {
		t.Fatalf("library filter: %v", list)
	}
	bdaOK(t, ts, http.MethodDelete, bdaPath("/data-automation-projects/", p, "/"), "", http.StatusOK)
	if out := bdaOK(t, ts, http.MethodDelete, bdaPath("/data-automation-libraries/", lib, "/"), "", http.StatusOK); out["status"] != "DELETING" {
		t.Fatalf("delete library: %v", out)
	}
}

func TestBedrockDataAutomationOptimization(t *testing.T) {
	for _, tc := range svcAuthzCases(bdaServicePrincipal) {
		t.Run(tc.name, func(t *testing.T) {
			srv, ts := bdaTestServer(t)
			svcAuthzBucket(t, srv, "bda-opt", tc.principal, "doc.txt")
			if _, err := srv.s3.PutObject("bda-opt", "truth.json", "application/json", []byte(`{"vendor_name":"Acme","total":12}`), nil, "", ""); err != nil {
				t.Fatal(err)
			}
			bp := bdaTestBlueprint(t, ts, "opt")
			body := `{"blueprint":{"blueprintArn":"` + bp + `"},"dataAutomationProfileArn":"arn:aws:bedrock:us-east-1:123456789012:data-automation-profile/us.data-automation-v1",` +
				`"samples":[{"assetS3Object":{"s3Uri":"s3://bda-opt/doc.txt"},"groundTruthS3Object":{"s3Uri":"s3://bda-opt/truth.json"}}],` +
				`"outputConfiguration":{"s3Object":{"s3Uri":"s3://bda-opt/out/optimized.json"}}}`
			inv := fcStr(bdaOK(t, ts, http.MethodPost, "/invokeBlueprintOptimizationAsync", body, http.StatusOK), "invocationArn")
			statuses := []string{}
			var last map[string]any
			for i := 0; i < 3; i++ {
				last = bdaOK(t, ts, http.MethodPost, bdaPath("/getBlueprintOptimizationStatus/", inv, ""), "", http.StatusOK)
				statuses = append(statuses, fcStr(last, "status"))
			}
			_, err := srv.s3.GetObject("bda-opt", "out/optimized.json")
			if tc.principal != "" {
				if statuses[2] != "ClientError" || err == nil {
					t.Fatalf("denied optimization: %v %v", statuses, last)
				}
				return
			}
			if strings.Join(statuses, ",") != "InProgress,Success,Success" || err != nil {
				t.Fatalf("statuses %v, output %v", statuses, err)
			}
			got := fcObj(bdaOK(t, ts, http.MethodPost, bdaPath("/blueprints/", bp, "/"), `{}`, http.StatusOK), "blueprint")
			if !strings.Contains(fcStr(got, "schema"), "Examples: Acme") || len(got["optimizationSamples"].([]any)) != 1 {
				t.Fatalf("optimized blueprint: %v", got)
			}
		})
	}
}

// Stored documents share one byte budget; deletes give bytes back.
func TestBedrockDataAutomationByteBudget(t *testing.T) {
	srv, ts := bdaTestServer(t)
	bp := bdaTestBlueprint(t, ts, "budget")
	st := srv.bedrockDataAutomation
	st.mu.Lock()
	used := st.bytes
	st.bytes = bdaMaxBytes - 10
	st.mu.Unlock()
	body, _ := json.Marshal(map[string]any{"blueprintName": "over", "type": "DOCUMENT", "schema": bdaTestSchema})
	if status, out := bdaCall(t, ts, http.MethodPut, "/blueprints/", string(body), "bedrock"); status != http.StatusPaymentRequired || out["__type"] != "ServiceQuotaExceededException" {
		t.Fatalf("over budget: %d %v", status, out)
	}
	st.mu.Lock()
	st.bytes = used
	st.mu.Unlock()
	bdaOK(t, ts, http.MethodDelete, bdaPath("/blueprints/", bp, "/"), "", http.StatusOK)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.bytes != 0 {
		t.Fatalf("bytes after delete: %d", st.bytes)
	}
}
