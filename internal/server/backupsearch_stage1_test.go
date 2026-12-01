package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

func bksCall(t *testing.T, ts *httptest.Server, method, path, body string) (int, map[string]any) {
	t.Helper()
	return msgREST(t, ts, "backup-search", method, path, body)
}

func bksOK(t *testing.T, ts *httptest.Server, method, path, body string) map[string]any {
	t.Helper()
	status, out := bksCall(t, ts, method, path, body)
	if status != http.StatusOK {
		t.Fatalf("%s %s: %d %v", method, path, status, out)
	}
	return out
}

// bksFinish makes every search and export job due.
func bksFinish(srv *Server) {
	st := srv.backupSearch
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, j := range st.jobs {
		j.due = j.due.Add(-time.Hour)
		j.created = j.created.Add(-time.Hour)
	}
	for _, e := range st.exports {
		e.due = e.due.Add(-time.Hour)
	}
}

// bksBackup backs up bucket with AWS Backup (indexed) and completes the job.
func bksBackup(t *testing.T, ts *httptest.Server, bucket string) {
	t.Helper()
	if status, out := msgREST(t, ts, "backup", http.MethodPut, "/backup-vaults/v-"+bucket, `{}`); status != http.StatusOK {
		t.Fatalf("CreateBackupVault: %d %v", status, out)
	}
	status, out := msgREST(t, ts, "backup", http.MethodPut, "/backup-jobs", `{"BackupVaultName":"v-`+bucket+`","ResourceArn":"arn:aws:s3:::`+bucket+`","IamRoleArn":"arn:aws:iam::123456789012:role/b","Index":"ENABLED"}`)
	if status != http.StatusOK {
		t.Fatalf("StartBackupJob: %d %v", status, out)
	}
	for i := 0; i < 3; i++ {
		msgREST(t, ts, "backup", http.MethodGet, "/backup-jobs/"+out["BackupJobId"].(string), "")
	}
}

func TestBackupSearchStage0Routing(t *testing.T) {
	_, ts := newBudTestServer(t)
	model := awsmodels.BackupSearchModel()
	if len(bksOperations) != len(model.Operations) || len(bksHandlers) != len(bksOperations) {
		t.Fatalf("catalog %d, model %d, handlers %d", len(bksOperations), len(model.Operations), len(bksHandlers))
	}
	for _, op := range bksOperations {
		if _, ok := model.Operations[op.Name]; !ok || bksHandlers[op.Name] == nil {
			t.Errorf("%s is not in the model or has no handler", op.Name)
		}
	}
	bksOK(t, ts, http.MethodGet, "/search-jobs", "")
	// AWS Backup keeps /tags, /backup-vaults; Backup gateway keeps its JSON API.
	if status, out := msgREST(t, ts, "backup", http.MethodGet, "/backup-vaults/", ""); status != http.StatusOK || out["BackupVaultList"] == nil {
		t.Fatalf("backup ListBackupVaults: %d %v", status, out)
	}
	if _, out := msgREST(t, ts, "backup", http.MethodGet, "/tags/arn%3Aaws%3Abackup%3Aus-east-1%3A123456789012%3Abackup-vault%3Anope", ""); strings.Contains(fmt.Sprint(out), "Backup Search") {
		t.Fatalf("backup tags served by Backup Search: %v", out)
	}
	if out := budOKAPI(t, ts, bgwAPI, "ListGateways", `{}`); out["Gateways"] == nil {
		t.Fatalf("backup gateway ListGateways: %v", out)
	}
	if status, _ := bksCall(t, ts, http.MethodGet, "/nope", ""); status != http.StatusNotFound {
		t.Fatalf("unknown path: %d", status)
	}
	if status, out := bksCall(t, ts, http.MethodGet, "/search-jobs?MaxResults=0", ""); status != http.StatusBadRequest {
		t.Fatalf("MaxResults 0: %d %v", status, out)
	}
}

func TestBackupSearchStage1SearchAndExport(t *testing.T) {
	srv, ts := newBudTestServer(t)
	if _, err := srv.s3.CreateBucket("bks-src"); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"docs/a.txt", "docs/b.txt", "logs/x.log"} {
		if _, err := srv.s3.PutObject("bks-src", k, "text/plain", []byte("hello "+k), nil, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(10 * time.Millisecond)
	bksBackup(t, ts, "bks-src")

	if status, out := bksCall(t, ts, http.MethodPut, "/search-jobs", `{"SearchScope":{"BackupResourceTypes":["S3"]},"ItemFilters":{"EBSItemFilters":[{"FilePaths":[{"Value":"/etc"}]}]}}`); status != http.StatusBadRequest {
		t.Fatalf("EBS filters on an S3 scope: %d %v", status, out)
	}
	started := bksOK(t, ts, http.MethodPut, "/search-jobs", `{"Name":"s1","ClientToken":"tok1","Tags":{"team":"a"},"SearchScope":{"BackupResourceTypes":["S3"],"SourceResourceArns":["arn:aws:s3:::bks-src"]},"ItemFilters":{"S3ItemFilters":[{"ObjectKeys":[{"Value":"docs/","Operator":"BEGINS_WITH"}]}]}}`)
	id := started["SearchJobIdentifier"].(string)
	if again := bksOK(t, ts, http.MethodPut, "/search-jobs", `{"ClientToken":"tok1","SearchScope":{"BackupResourceTypes":["S3"]}}`); again["SearchJobIdentifier"] != id {
		t.Fatalf("client token not idempotent: %v", again)
	}
	if got := bksOK(t, ts, http.MethodGet, "/search-jobs/"+id, ""); got["Status"] != "RUNNING" {
		t.Fatalf("new job: %v", got)
	}
	// Exports need a completed search.
	exportBody := `{"SearchJobIdentifier":"` + id + `","ExportSpecification":{"s3ExportSpecification":{"DestinationBucket":"bks-src","DestinationPrefix":"out"}}}`
	if status, out := bksCall(t, ts, http.MethodPut, "/export-search-jobs", exportBody); status != http.StatusConflict || out["resourceId"] != id {
		t.Fatalf("export of a running job: %d %v", status, out)
	}
	bksFinish(srv)
	got := bksOK(t, ts, http.MethodGet, "/search-jobs/"+id, "")
	progress := got["CurrentSearchProgress"].(map[string]any)
	if got["Status"] != "COMPLETED" || progress["ItemsMatchedCount"] != float64(2) || progress["ItemsScannedCount"] != float64(3) || progress["RecoveryPointsScannedCount"] != float64(1) {
		t.Fatalf("completed job: %v", got)
	}
	results := bksOK(t, ts, http.MethodGet, "/search-jobs/"+id+"/search-results", "")["Results"].([]any)
	if len(results) != 2 || results[0].(map[string]any)["S3ResultItem"].(map[string]any)["ObjectKey"] != "docs/a.txt" {
		t.Fatalf("results: %v", results)
	}
	page := bksOK(t, ts, http.MethodGet, "/search-jobs/"+id+"/search-results?maxResults=1", "")
	if len(page["Results"].([]any)) != 1 || page["NextToken"] != "1" {
		t.Fatalf("paged results: %v", page)
	}
	backups := bksOK(t, ts, http.MethodGet, "/search-jobs/"+id+"/backups", "")["Results"].([]any)
	if len(backups) != 1 || backups[0].(map[string]any)["SourceResourceArn"] != "arn:aws:s3:::bks-src" {
		t.Fatalf("backups: %v", backups)
	}
	if status, _ := bksCall(t, ts, http.MethodPut, "/search-jobs/"+id+"/actions/cancel", ""); status != http.StatusConflict {
		t.Fatalf("stop of a completed job: %d", status)
	}

	// The export writes a CSV of the results to S3.
	exp := bksOK(t, ts, http.MethodPut, "/export-search-jobs", exportBody)
	bksFinish(srv)
	ej := bksOK(t, ts, http.MethodGet, "/export-search-jobs/"+exp["ExportJobIdentifier"].(string), "")
	if ej["Status"] != "COMPLETED" {
		t.Fatalf("export: %v", ej)
	}
	obj, err := srv.s3.GetObject("bks-src", "out/"+id+"/"+exp["ExportJobIdentifier"].(string)+"/results.csv")
	if err != nil || !strings.Contains(string(obj.Body), "docs/b.txt") || strings.Contains(string(obj.Body), "logs/x.log") {
		t.Fatalf("export object: %v %q", err, obj.Body)
	}
	// A bucket policy denying the service principal fails the export.
	policy := `{"Statement":[{"Effect":"Deny","Principal":{"Service":"backup-search.amazonaws.com"},"Action":"s3:PutObject","Resource":"arn:aws:s3:::bks-src/*"}]}`
	if err := srv.s3.SetBucketPolicy("bks-src", policy); err != nil {
		t.Fatal(err)
	}
	denied := bksOK(t, ts, http.MethodPut, "/export-search-jobs", exportBody)
	bksFinish(srv)
	if ej := bksOK(t, ts, http.MethodGet, "/export-search-jobs/"+denied["ExportJobIdentifier"].(string), ""); ej["Status"] != "FAILED" {
		t.Fatalf("denied export: %v", ej)
	}
	if list := bksOK(t, ts, http.MethodGet, "/export-search-jobs?SearchJobIdentifier="+id+"&Status=FAILED", "")["ExportJobs"].([]any); len(list) != 1 {
		t.Fatalf("failed exports: %v", list)
	}

	// Stop a running search; tags round-trip.
	running := bksOK(t, ts, http.MethodPut, "/search-jobs", `{"SearchScope":{"BackupResourceTypes":["EBS"]}}`)["SearchJobIdentifier"].(string)
	bksOK(t, ts, http.MethodPut, "/search-jobs/"+running+"/actions/cancel", "")
	if got := bksOK(t, ts, http.MethodGet, "/search-jobs/"+running, ""); got["Status"] != "STOPPED" {
		t.Fatalf("stopped job: %v", got)
	}
	arn := strings.ReplaceAll(started["SearchJobArn"].(string), "/", "%2F")
	bksOK(t, ts, http.MethodPost, "/tags/"+arn, `{"Tags":{"env":"dev"}}`)
	bksOK(t, ts, http.MethodDelete, "/tags/"+arn+"?tagKeys=team", "")
	tags := bksOK(t, ts, http.MethodGet, "/tags/"+arn, "")["Tags"].(map[string]any)
	if raw, _ := json.Marshal(tags); string(raw) != `{"env":"dev"}` {
		t.Fatalf("tags: %s", raw)
	}
	if status, _ := bksCall(t, ts, http.MethodGet, "/tags/arn%3Aaws%3Abackup-search%3Aus-east-1%3A123456789012%3Asearch-job%2Fnope", ""); status != http.StatusNotFound {
		t.Fatalf("tags of an unknown job: %d", status)
	}
	if status, _ := bksCall(t, ts, http.MethodGet, "/search-jobs/nope", ""); status != http.StatusNotFound {
		t.Fatalf("unknown job: %d", status)
	}
}
