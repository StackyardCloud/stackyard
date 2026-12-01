package server

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const ctmTestSource = "import hashlib, os\npassword = \"hunter22\"\ndef run(cmd):\n    os.system(cmd)\n    return hashlib.md5(cmd.encode()).hexdigest()\n"

// ctmTestRepo creates a CodeCommit repository with one Python file.
func ctmTestRepo(t *testing.T, ts *httptest.Server, name, content string) {
	t.Helper()
	for _, c := range []struct{ op, body string }{
		{"CreateRepository", `{"repositoryName":"` + name + `"}`},
		{"PutFile", `{"repositoryName":"` + name + `","branchName":"main","filePath":"app/main.py","fileContent":"` +
			base64.StdEncoding.EncodeToString([]byte(content)) + `"}`},
	} {
		resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte(c.body), map[string]string{
			"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "CodeCommit_20150413." + c.op,
		}, "codecommit")
		if body := mustBody(t, resp); resp.StatusCode != http.StatusOK {
			t.Fatalf("codecommit %s: %d %s", c.op, resp.StatusCode, body)
		}
	}
}

// ctmGitHub creates a GitHub integration through the OAuth state flow.
func ctmGitHub(t *testing.T, ts *httptest.Server, name string) string {
	t.Helper()
	auth := ctmOK(t, ts, http.MethodPost, "/integration-authorizations", map[string]any{"providerType": "GITHUB"}, http.StatusCreated)
	if len(auth["codeChallenge"].(string)) != 43 || auth["codeChallengeMethod"] != "S256" {
		t.Fatalf("authorization: %v", auth)
	}
	out := ctmOK(t, ts, http.MethodPost, "/integrations", map[string]any{"name": name, "providerConfiguration": map[string]any{
		"github": map[string]any{"authorization": map[string]any{"authorizationCode": "c", "state": auth["state"]}}}}, http.StatusCreated)
	// The state is single-use.
	code := ctmFail(t, ts, http.MethodPost, "/integrations", map[string]any{"name": name + "-again", "providerConfiguration": map[string]any{
		"github": map[string]any{"authorization": map[string]any{"authorizationCode": "c", "state": auth["state"]}}}}, http.StatusBadRequest)
	if code != "ValidationException" {
		t.Fatalf("reused state: %s", code)
	}
	return out["integrationId"].(string)
}

func ctmRepoEnv(t *testing.T, ts *httptest.Server, name, integration, repo, patch string) string {
	t.Helper()
	out := ctmOK(t, ts, http.MethodPost, "/environments", map[string]any{"name": name, "configuration": map[string]any{
		"codeConfiguration": map[string]any{
			"sourceConfiguration":      map[string]any{"repositorySources": []any{map[string]any{"integrationId": integration, "repository": "acme/" + repo}}},
			"environmentConfiguration": map[string]any{"patchCreationPolicy": patch},
		}}}, http.StatusCreated)
	return out["environmentId"].(string)
}

func TestContinuumStage1ScanFindingsAndIssues(t *testing.T) {
	_, ts := newCtmTestServer(t)
	ctmTestRepo(t, ts, "app", ctmTestSource)
	gh := ctmGitHub(t, ts, "gh")
	env := ctmRepoEnv(t, ts, "prod", gh, "app", "ENABLED")

	scan := ctmOK(t, ts, http.MethodPost, "/environments/"+env+"/code-scans", map[string]any{}, http.StatusCreated)["scan"].(map[string]any)
	run := scan["scanRunId"].(string)
	got := ctmOK(t, ts, http.MethodGet, "/environments/"+env+"/code-scans/"+run, nil, http.StatusOK)["scan"].(map[string]any)
	if got["status"] != "SUCCEEDED" || got["completedAt"] == nil {
		t.Fatalf("scan: %v", got)
	}

	findings := ctmOK(t, ts, http.MethodGet, "/environments/"+env+"/code-findings", nil, http.StatusOK)["items"].([]any)
	titles := map[string]string{}
	for _, raw := range findings {
		f := raw.(map[string]any)
		titles[f["title"].(string)] = f["status"].(string)
		if f["scanRunId"] != run || f["type"] != "CONTINUUM_CODE_VULN" || !strings.HasPrefix(f["filePath"].(string), "acme/app/app/main.py") {
			t.Fatalf("finding: %v", f)
		}
	}
	for _, want := range []string{"Password or secret assigned a literal", "Shell command built from program data", "Weak hash algorithm (MD5 or SHA-1)"} {
		if titles[want] != "CONFIRMED" {
			t.Fatalf("finding %q: %v", want, titles)
		}
	}
	first := findings[0].(map[string]any)
	full := ctmOK(t, ts, http.MethodGet, "/environments/"+env+"/code-findings/"+first["findingId"].(string), nil, http.StatusOK)
	if full["vulnerableCode"] == nil || full["mitigation"] == nil || full["validation"].(map[string]any)["verdict"] != "TRUE_POSITIVE" {
		t.Fatalf("finding detail: %v", full)
	}

	issues := ctmOK(t, ts, http.MethodGet, "/environments/"+env+"/code-issues", nil, http.StatusOK)["items"].([]any)
	if len(issues) != 3 {
		t.Fatalf("issues: %v", issues)
	}
	issueID := issues[0].(map[string]any)["issueId"].(string)
	issue := ctmOK(t, ts, http.MethodGet, "/environments/"+env+"/code-issues/"+issueID, nil, http.StatusOK)
	if issue["status"] != "COMPLETED" || issue["patchDelivery"].(map[string]any)["patchCount"] != float64(1) {
		t.Fatalf("issue: %v", issue)
	}
	arts := ctmOK(t, ts, http.MethodGet, "/environments/"+env+"/code-issues/"+issueID+"/artifacts?artifactType=PATCH", nil, http.StatusOK)["items"].([]any)
	if len(arts) != 1 {
		t.Fatalf("patch artifacts: %v", arts)
	}
	art := ctmOK(t, ts, http.MethodGet, "/environments/"+env+"/code-issues/"+issueID+"/artifacts/"+arts[0].(map[string]any)["artifactId"].(string), nil, http.StatusOK)
	patch := art["body"].(map[string]any)["patch"].(map[string]any)
	if !strings.Contains(patch["patch"].(string), "+# continuum:") || len(patch["patchSha256"].(string)) != 64 {
		t.Fatalf("patch: %v", patch)
	}

	// A second run finds the same code: every finding is a duplicate.
	ctmOK(t, ts, http.MethodPost, "/environments/"+env+"/code-scans", map[string]any{}, http.StatusCreated)
	all := ctmOK(t, ts, http.MethodGet, "/environments/"+env+"/code-findings", nil, http.StatusOK)["items"].([]any)
	for _, raw := range all[len(findings):] {
		if f := raw.(map[string]any); f["status"] != "DISCARDED" || !strings.HasPrefix(f["discardReason"].(string), "DUPLICATE_OF_") {
			t.Fatalf("rescan finding: %v", f)
		}
	}

	// Scans are listed newest first.
	scans := ctmOK(t, ts, http.MethodGet, "/environments/"+env+"/code-scans?maxResults=1", nil, http.StatusOK)
	if len(scans["scans"].([]any)) != 1 || scans["nextToken"] != "1" {
		t.Fatalf("scan page: %v", scans)
	}
}

func TestContinuumStage1ScanStatusAndFailures(t *testing.T) {
	srv, ts := newCtmTestServer(t)
	srv.continuum.delay = 40 * time.Millisecond
	gh := ctmGitHub(t, ts, "gh")
	env := ctmRepoEnv(t, ts, "missing-repo", gh, "nope", "DISABLED")
	scan := ctmOK(t, ts, http.MethodPost, "/environments/"+env+"/code-scans", map[string]any{"clientToken": "t1"}, http.StatusCreated)["scan"].(map[string]any)
	if scan["status"] != "SUBMITTED" {
		t.Fatalf("new scan: %v", scan)
	}
	// Same client token: the same run. Another run while it is going: conflict.
	again := ctmOK(t, ts, http.MethodPost, "/environments/"+env+"/code-scans", map[string]any{"clientToken": "t1"}, http.StatusCreated)["scan"].(map[string]any)
	if again["scanRunId"] != scan["scanRunId"] {
		t.Fatalf("idempotent scan: %v vs %v", again, scan)
	}
	if code := ctmFail(t, ts, http.MethodPost, "/environments/"+env+"/code-scans", map[string]any{}, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("concurrent scan: %s", code)
	}
	time.Sleep(200 * time.Millisecond)
	got := ctmOK(t, ts, http.MethodGet, "/environments/"+env+"/code-scans/"+scan["scanRunId"].(string), nil, http.StatusOK)["scan"].(map[string]any)
	if got["status"] != "FAILED" || got["failureStage"] != "BUILDING" || !strings.Contains(got["failureMessage"].(string), "nope") {
		t.Fatalf("failed scan: %v", got)
	}

	// An environment without sources can't be scanned.
	bare := ctmOK(t, ts, http.MethodPost, "/environments", map[string]any{"name": "bare"}, http.StatusCreated)["environmentId"].(string)
	if code := ctmFail(t, ts, http.MethodPost, "/environments/"+bare+"/code-scans", map[string]any{}, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("no sources: %s", code)
	}
	if code := ctmFail(t, ts, http.MethodGet, "/environments/"+bare+"/code-scans/zzz", nil, http.StatusNotFound); code != "ResourceNotFoundException" {
		t.Fatalf("missing scan: %s", code)
	}
}

func TestContinuumStage1S3SourceAndCustomerFindings(t *testing.T) {
	srv, ts := newCtmTestServer(t)
	if code := ctmFail(t, ts, http.MethodPost, "/integrations", map[string]any{"name": "s3", "providerConfiguration": map[string]any{
		"s3": map[string]any{"bucket": "no-such-bucket", "roleArn": "arn:aws:iam::123456789012:role/r", "externalId": "ext-hidden-value"}}}, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("missing bucket: %s", code)
	}
	if _, err := srv.s3.CreateBucket("ctm-code"); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.s3.PutObject("ctm-code", "src/app.js", "text/plain", []byte("const x = eval(input);\n"), nil, "", ""); err != nil {
		t.Fatal(err)
	}
	s3i := ctmOK(t, ts, http.MethodPost, "/integrations", map[string]any{"name": "s3", "providerConfiguration": map[string]any{
		"s3": map[string]any{"bucket": "ctm-code", "roleArn": "arn:aws:iam::123456789012:role/r", "externalId": "ext-hidden-value"}}}, http.StatusCreated)["integrationId"].(string)
	got := ctmOK(t, ts, http.MethodGet, "/integrations/"+s3i, nil, http.StatusOK)
	if strings.Contains(string(mustJSON(t, got)), "ext-hidden-value") {
		t.Fatalf("externalId leaked: %v", got)
	}
	env := ctmOK(t, ts, http.MethodPost, "/environments", map[string]any{"name": "s3env", "configuration": map[string]any{"codeConfiguration": map[string]any{
		"sourceConfiguration": map[string]any{"s3Sources": []any{map[string]any{"integrationId": s3i, "codePrefix": "src/"}}}}}}, http.StatusCreated)["environmentId"].(string)
	ctmOK(t, ts, http.MethodPost, "/environments/"+env+"/code-scans", map[string]any{}, http.StatusCreated)
	items := ctmOK(t, ts, http.MethodGet, "/environments/"+env+"/code-findings", nil, http.StatusOK)["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["filePath"] != "s3://ctm-code/src/app.js" {
		t.Fatalf("s3 findings: %v", items)
	}
	// The integration is in use; GitHub integrations can't take S3 updates.
	if code := ctmFail(t, ts, http.MethodDelete, "/integrations/"+s3i, nil, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("delete used integration: %s", code)
	}
	gh := ctmGitHub(t, ts, "gh")
	if code := ctmFail(t, ts, http.MethodPatch, "/integrations/"+gh, map[string]any{"providerConfiguration": map[string]any{
		"s3": map[string]any{"roleArn": "arn:aws:iam::123456789012:role/r2"}}}, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("update github: %s", code)
	}

	doc := map[string]any{"class_uid": 2002, "severity_id": 5, "metadata": map[string]any{"version": "1.1.0", "product": map[string]any{"name": "scanner"}},
		"finding_info":    map[string]any{"uid": "ext-1", "title": "SQL injection"},
		"vulnerabilities": []any{map[string]any{"cwe": map[string]any{"uid": "CWE-89"}, "affected_code": []any{map[string]any{"file": map[string]any{"path": "login.py"}, "start_line": 3}}}}}
	made := ctmOK(t, ts, http.MethodPost, "/environments/"+env+"/code-findings", map[string]any{"ocsfDocument": doc, "clientToken": "c1"}, http.StatusCreated)
	full := ctmOK(t, ts, http.MethodGet, "/environments/"+env+"/code-findings/"+made["findingId"].(string), nil, http.StatusOK)
	if full["type"] != "CUSTOMER_CODE_VULN" || full["severity"] != "CRITICAL" || full["ocsfClass"] != "VULNERABILITY_FINDING" ||
		full["filePath"] != "login.py" || full["status"] != "CONFIRMED" || full["createdIssueId"] == nil {
		t.Fatalf("customer finding: %v", full)
	}
	if code := ctmFail(t, ts, http.MethodPost, "/environments/"+env+"/code-findings", map[string]any{"ocsfDocument": map[string]any{}}, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("untitled finding: %s", code)
	}
}

func TestContinuumStage1CollectorsAndPolicies(t *testing.T) {
	_, ts := newCtmTestServer(t)
	col := ctmOK(t, ts, http.MethodPost, "/collectors", map[string]any{"clientToken": "c"}, http.StatusCreated)
	if same := ctmOK(t, ts, http.MethodPost, "/collectors", map[string]any{"clientToken": "c"}, http.StatusCreated); same["collectorId"] != col["collectorId"] {
		t.Fatalf("idempotent collector: %v", same)
	}
	if code := ctmFail(t, ts, http.MethodPost, "/collectors", map[string]any{}, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("second collector: %s", code)
	}
	id, arn := col["collectorId"].(string), col["collectorArn"].(string)
	env := ctmOK(t, ts, http.MethodPost, "/environments", map[string]any{"name": "e"}, http.StatusCreated)["environmentId"].(string)
	if code := ctmFail(t, ts, http.MethodPost, "/environments", map[string]any{"name": "E"}, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("duplicate environment name: %s", code)
	}
	role := "arn:aws:iam::123456789012:role/data"
	ctmOK(t, ts, http.MethodPost, "/environments/"+env+"/collectors", map[string]any{"collectorArn": arn, "collectorDataAccessRoleArn": role}, http.StatusCreated)
	if code := ctmFail(t, ts, http.MethodDelete, "/collectors/"+id, nil, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("delete associated collector: %s", code)
	}
	envArn := "arn:aws:continuum:us-east-1:123456789012:environments/" + env
	ctmOK(t, ts, http.MethodGet, "/collectors/"+id+"/data-access-authorization?accountId=123456789012&environmentArn="+envArn, nil, http.StatusOK)
	if code := ctmFail(t, ts, http.MethodGet, "/collectors/"+id+"/data-access-authorization?accountId=999999999999", nil, http.StatusForbidden); code != "AccessDeniedException" {
		t.Fatalf("other account: %s", code)
	}
	cfg := ctmOK(t, ts, http.MethodGet, "/environments/"+env, nil, http.StatusOK)["configuration"].(map[string]any)["codeConfiguration"].(map[string]any)
	if cfg["collectorDetails"].(map[string]any)["collectorDataAccessRoleArn"] != role {
		t.Fatalf("collector details: %v", cfg)
	}
	upd := ctmOK(t, ts, http.MethodPatch, "/collectors/"+id, map[string]any{"k8ClusterRole": map[string]any{"set": map[string]any{"roleArn": role}}}, http.StatusOK)
	if upd["k8ClusterRole"] != role {
		t.Fatalf("update collector: %v", upd)
	}
	ctmOK(t, ts, http.MethodPost, "/environments/"+env+"/collectors/disassociate", map[string]any{"collectorArn": arn}, http.StatusNoContent)
	ctmOK(t, ts, http.MethodDelete, "/collectors/"+id, nil, http.StatusNoContent)
	if code := ctmFail(t, ts, http.MethodGet, "/collectors/"+id, nil, http.StatusNotFound); code != "ResourceNotFoundException" {
		t.Fatalf("deleted collector: %s", code)
	}

	// Resource policies: revisions guard concurrent writers.
	if code := ctmFail(t, ts, http.MethodGet, "/resourcepolicy?arn="+envArn, nil, http.StatusNotFound); code != "ResourceNotFoundException" {
		t.Fatalf("no policy: %s", code)
	}
	p := ctmOK(t, ts, http.MethodPut, "/resourcepolicy", map[string]any{"arn": envArn, "policy": `{"Version":"2012-10-17"}`}, http.StatusOK)
	if code := ctmFail(t, ts, http.MethodPut, "/resourcepolicy", map[string]any{"arn": envArn, "policy": `{}`, "expectedRevisionId": "99"}, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("stale revision: %s", code)
	}
	ctmOK(t, ts, http.MethodPut, "/resourcepolicy", map[string]any{"arn": envArn, "policy": `{}`, "expectedRevisionId": p["revisionId"]}, http.StatusOK)
	if code := ctmFail(t, ts, http.MethodPut, "/resourcepolicy", map[string]any{"arn": envArn, "policy": `not json`}, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("bad policy: %s", code)
	}
	ctmOK(t, ts, http.MethodDelete, "/environments/"+env, nil, http.StatusNoContent)
	if code := ctmFail(t, ts, http.MethodGet, "/resourcepolicy?arn="+envArn, nil, http.StatusNotFound); code != "ResourceNotFoundException" {
		t.Fatalf("policy outlived its environment: %s", code)
	}
}

// ctmDeny is a bucket policy denying the Continuum service principal action.
func ctmDeny(bucket, action, resource string) string {
	return `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":{"Service":"continuum.amazonaws.com"},` +
		`"Action":"` + action + `","Resource":"arn:aws:s3:::` + bucket + resource + `"}]}`
}

func TestContinuumStage1S3Authorization(t *testing.T) {
	srv, ts := newCtmTestServer(t)
	s3cfg := func(bucket string) map[string]any {
		return map[string]any{"s3": map[string]any{"bucket": bucket, "roleArn": "arn:aws:iam::123456789012:role/r", "externalId": "ext-1"}}
	}
	for _, b := range []string{"ctm-listdeny", "ctm-getdeny"} {
		if _, err := srv.s3.CreateBucket(b); err != nil {
			t.Fatal(err)
		}
		if _, err := srv.s3.PutObject(b, "src/app.py", "text/plain", []byte(ctmTestSource), nil, "", ""); err != nil {
			t.Fatal(err)
		}
	}

	// Denying s3:ListBucket refuses the integration with exactly the error a
	// missing bucket gets, so existence doesn't leak.
	if err := srv.s3.SetBucketPolicy("ctm-listdeny", ctmDeny("ctm-listdeny", "s3:ListBucket", "")); err != nil {
		t.Fatal(err)
	}
	_, denied := ctmCall(t, ts, "continuum", http.MethodPost, "/integrations", map[string]any{"name": "d", "providerConfiguration": s3cfg("ctm-listdeny")})
	_, missing := ctmCall(t, ts, "continuum", http.MethodPost, "/integrations", map[string]any{"name": "m", "providerConfiguration": s3cfg("ctm-nobucket")})
	if denied["__code"] != "ValidationException" || missing["__code"] != "ValidationException" ||
		strings.ReplaceAll(denied["message"].(string), "ctm-listdeny", "B") != strings.ReplaceAll(missing["message"].(string), "ctm-nobucket", "B") {
		t.Fatalf("denied %v vs missing %v", denied, missing)
	}

	// Denying s3:GetObject after the integration exists fails the scan.
	s3i := ctmOK(t, ts, http.MethodPost, "/integrations", map[string]any{"name": "g", "providerConfiguration": s3cfg("ctm-getdeny")}, http.StatusCreated)["integrationId"]
	env := ctmOK(t, ts, http.MethodPost, "/environments", map[string]any{"name": "g", "configuration": map[string]any{"codeConfiguration": map[string]any{
		"sourceConfiguration": map[string]any{"s3Sources": []any{map[string]any{"integrationId": s3i, "codePrefix": "src/"}}}}}}, http.StatusCreated)["environmentId"].(string)
	if err := srv.s3.SetBucketPolicy("ctm-getdeny", ctmDeny("ctm-getdeny", "s3:GetObject", "/*")); err != nil {
		t.Fatal(err)
	}
	run := ctmOK(t, ts, http.MethodPost, "/environments/"+env+"/code-scans", map[string]any{}, http.StatusCreated)["scan"].(map[string]any)["scanRunId"].(string)
	scan := ctmOK(t, ts, http.MethodGet, "/environments/"+env+"/code-scans/"+run, nil, http.StatusOK)["scan"].(map[string]any)
	if scan["status"] != "FAILED" || scan["failureStage"] != "BUILDING" || !strings.Contains(scan["failureMessage"].(string), "access denied") {
		t.Fatalf("scan of a denied object: %v", scan)
	}
	if items := ctmOK(t, ts, http.MethodGet, "/environments/"+env+"/code-findings", nil, http.StatusOK)["items"].([]any); len(items) != 0 {
		t.Fatalf("denied scan reported findings: %v", items)
	}
	// Lifting the denial lets the next run read the code.
	if err := srv.s3.DeleteBucketPolicy("ctm-getdeny"); err != nil {
		t.Fatal(err)
	}
	run = ctmOK(t, ts, http.MethodPost, "/environments/"+env+"/code-scans", map[string]any{}, http.StatusCreated)["scan"].(map[string]any)["scanRunId"].(string)
	if scan := ctmOK(t, ts, http.MethodGet, "/environments/"+env+"/code-scans/"+run, nil, http.StatusOK)["scan"].(map[string]any); scan["status"] != "SUCCEEDED" {
		t.Fatalf("allowed scan: %v", scan)
	}
	// Denying the listing later fails the run too.
	if err := srv.s3.SetBucketPolicy("ctm-getdeny", ctmDeny("ctm-getdeny", "s3:ListBucket", "")); err != nil {
		t.Fatal(err)
	}
	run = ctmOK(t, ts, http.MethodPost, "/environments/"+env+"/code-scans", map[string]any{}, http.StatusCreated)["scan"].(map[string]any)["scanRunId"].(string)
	if scan := ctmOK(t, ts, http.MethodGet, "/environments/"+env+"/code-scans/"+run, nil, http.StatusOK)["scan"].(map[string]any); scan["status"] != "FAILED" ||
		!strings.Contains(scan["failureMessage"].(string), "may not list") {
		t.Fatalf("scan of a bucket it may not list: %v", scan)
	}
}
