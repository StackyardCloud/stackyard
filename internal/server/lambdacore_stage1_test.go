package server

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

const lcoreTestDelay = 40 * time.Millisecond

func lcoreSettle() { time.Sleep(2 * lcoreTestDelay) }

// lcorePushImage stores an image in the server's ECR store and returns its URI.
func lcorePushImage(t *testing.T, srv *Server, repo, tag string) string {
	t.Helper()
	if _, err := srv.ecr.CreateRepository(repo, "", nil, "", "", nil); err != nil {
		t.Fatal(err)
	}
	manifest := `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[` +
		`{"digest":"sha256:` + strings.Repeat("a", 64) + `","platform":{"architecture":"arm64","os":"linux"}},` +
		`{"digest":"sha256:` + strings.Repeat("b", 64) + `","platform":{"architecture":"amd64","os":"linux"}}]}`
	if _, err := srv.ecr.PutImage(repo, manifest, "application/vnd.oci.image.index.v1+json", tag, ""); err != nil {
		t.Fatal(err)
	}
	return "123456789012.dkr.ecr.us-east-1.amazonaws.com/" + repo + ":" + tag
}

func TestLambdaCoreStage1NetworkConnectorVersions(t *testing.T) {
	_, ts := newLcoreTestServer(t, lcoreTestDelay)
	base := "/2026-04-04/network-connectors"

	if code := lcoreFail(t, ts, http.MethodPost, base, `{"Name":"nc","Configuration":{}}`, http.StatusBadRequest); code != "InvalidParameterValueException" {
		t.Fatalf("missing egress config: %s", code)
	}
	body := strings.Replace(lcoreConnectorBody("nc", ""), `{"Name"`, `{"ClientToken":"tok-1","Name"`, 1)
	created := lcoreOK(t, ts, http.MethodPost, base, body, http.StatusAccepted)
	if created["State"] != "PENDING" || created["Version"] != float64(1) {
		t.Fatalf("create: %v", created)
	}
	// The same client token returns the same connector; a new one conflicts.
	if again := lcoreOK(t, ts, http.MethodPost, base, body, http.StatusAccepted); again["Id"] != created["Id"] {
		t.Fatalf("idempotent create: %v vs %v", again, created)
	}
	if code := lcoreFail(t, ts, http.MethodPost, base, lcoreConnectorBody("nc", ""), http.StatusConflict); code != "ResourceConflictException" {
		t.Fatalf("duplicate: %s", code)
	}
	lcoreSettle()
	if got := lcoreOK(t, ts, http.MethodGet, base+"/nc", "", http.StatusOK); got["State"] != "ACTIVE" {
		t.Fatalf("not active: %v", got)
	}

	upd := lcoreOK(t, ts, http.MethodPut, base+"/nc", `{"Configuration":{"VpcEgressConfiguration":{"SubnetIds":["subnet-0def"]}}}`, http.StatusAccepted)
	if upd["Version"] != float64(2) || upd["LastUpdateStatus"] != "InProgress" || upd["State"] != "ACTIVE" {
		t.Fatalf("update: %v", upd)
	}
	if code := lcoreFail(t, ts, http.MethodPut, base+"/nc", `{"OperatorRole":"arn:aws:iam::123456789012:role/op"}`, http.StatusConflict); code != "ResourceConflictException" {
		t.Fatalf("update while updating: %s", code)
	}
	lcoreSettle()
	versions := lcoreOK(t, ts, http.MethodGet, base+"/nc/versions", "", http.StatusOK)["NetworkConnectorVersions"].([]any)
	if len(versions) != 2 || versions[0].(map[string]any)["State"] != "ACTIVE" || versions[1].(map[string]any)["State"] != "INACTIVE" {
		t.Fatalf("versions: %v", versions)
	}
	// Lookups by ID and by versioned ARN.
	byID := lcoreOK(t, ts, http.MethodGet, base+"/"+created["Id"].(string), "", http.StatusOK)
	if byID["Version"] != float64(2) || byID["LastUpdateStatus"] != "Successful" {
		t.Fatalf("by id: %v", byID)
	}
	pinned := lcoreOK(t, ts, http.MethodGet, base+"/"+url.PathEscape(lcoreConnectorArn("nc")+":1"), "", http.StatusOK)
	if pinned["Version"] != float64(1) {
		t.Fatalf("pinned: %v", pinned)
	}
	lcoreFail(t, ts, http.MethodGet, base+"/"+url.PathEscape(lcoreConnectorArn("nc")+":9"), "", http.StatusNotFound)
	if out := lcoreOK(t, ts, http.MethodGet, base+"?State=ACTIVE&MaxItems=1", "", http.StatusOK); len(out["NetworkConnectors"].([]any)) != 1 {
		t.Fatalf("list: %v", out)
	}
	lcoreFail(t, ts, http.MethodGet, base+"?Marker=zzz", "", http.StatusBadRequest)

	if del := lcoreOK(t, ts, http.MethodDelete, base+"/nc", "", http.StatusAccepted); del["State"] != "DELETING" {
		t.Fatalf("delete: %v", del)
	}
	lcoreSettle()
	lcoreFail(t, ts, http.MethodGet, base+"/nc", "", http.StatusNotFound)
}

func TestLambdaCoreStage1RuntimesVersionsAliases(t *testing.T) {
	srv, ts := newLcoreTestServer(t, lcoreTestDelay)
	rt := "/2026-10-01/runtimes"
	lcoreOK(t, ts, http.MethodPost, rt, `{"Name":"my-rt","Description":"custom","ReleaseLifecycle":{"ReleaseState":"PREVIEW"}}`, http.StatusAccepted)
	lcoreFail(t, ts, http.MethodPost, rt, `{"Name":"my-rt"}`, http.StatusConflict)
	lcoreFail(t, ts, http.MethodPost, rt, `{"Name":"Bad_Name"}`, http.StatusBadRequest)

	// Versions resolve their image through ECR.
	missing := `{"Name":"v1","ImageUri":"123456789012.dkr.ecr.us-east-1.amazonaws.com/none:latest"}`
	if code := lcoreFail(t, ts, http.MethodPost, rt+"/my-rt/versions", missing, http.StatusBadRequest); code != "InvalidParameterValueException" {
		t.Fatalf("missing image: %s", code)
	}
	uri := lcorePushImage(t, srv, "rt-images", "v1")
	dry := lcoreOK(t, ts, http.MethodPost, rt+"/my-rt/versions", `{"Name":"v1","DryRun":true,"ImageUri":"`+uri+`"}`, http.StatusCreated)
	if !strings.Contains(dry["ResolvedUri"].(string), "/rt-images@sha256:") {
		t.Fatalf("dry run: %v", dry)
	}
	lcoreFail(t, ts, http.MethodGet, rt+"/my-rt/versions/v1", "", http.StatusNotFound)
	ver := lcoreOK(t, ts, http.MethodPost, rt+"/my-rt/versions", `{"Name":"v1","ImageUri":"`+uri+`"}`, http.StatusCreated)
	if ver["State"] != "CREATING" || len(ver["Platforms"].([]any)) != 2 {
		t.Fatalf("version: %v", ver)
	}
	archs := ver["Compatibility"].(map[string]any)["Architectures"].([]any)
	if len(archs) != 2 {
		t.Fatalf("architectures: %v", archs)
	}
	lcoreSettle()
	if got := lcoreOK(t, ts, http.MethodGet, rt+"/my-rt/versions/v1", "", http.StatusOK); got["State"] != "ACTIVE" {
		t.Fatalf("version state: %v", got)
	}
	lcoreOK(t, ts, http.MethodPatch, rt+"/my-rt/versions/v1", `{"ReleaseNotes":"first"}`, http.StatusOK)

	alias := lcoreOK(t, ts, http.MethodPost, rt+"/my-rt/aliases", `{"Name":"stable","RuntimeVersion":"v1"}`, http.StatusCreated)
	if !strings.HasSuffix(alias["Arn"].(string), "runtime/my-rt/alias/stable") {
		t.Fatalf("alias: %v", alias)
	}
	lcoreFail(t, ts, http.MethodPost, rt+"/my-rt/aliases", `{"Name":"bad","RuntimeVersion":"v9"}`, http.StatusNotFound)
	if code := lcoreFail(t, ts, http.MethodDelete, rt+"/my-rt/versions/v1", "", http.StatusConflict); code != "ResourceConflictException" {
		t.Fatalf("delete aliased version: %s", code)
	}
	if code := lcoreFail(t, ts, http.MethodDelete, rt+"/my-rt", "", http.StatusConflict); code != "ResourceConflictException" {
		t.Fatalf("delete runtime with aliases: %s", code)
	}

	// Recovery windows park items in PENDING_DELETION until restored.
	resp := signedRequestWithService(t, http.MethodDelete, ts.URL+rt+"/my-rt/aliases/stable", nil, map[string]string{"x-amzn-runtime-recovery-window-in-days": "7"}, "lambda")
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("delete alias: %d %s", resp.StatusCode, mustBody(t, resp))
	}
	if got := lcoreOK(t, ts, http.MethodGet, rt+"/my-rt/aliases/stable", "", http.StatusOK); got["State"] != "PENDING_DELETION" || got["PendingDeletionAt"] == nil {
		t.Fatalf("pending alias: %v", got)
	}
	resp = signedRequestWithService(t, http.MethodDelete, ts.URL+rt+"/my-rt/aliases/stable", nil, map[string]string{"x-amzn-runtime-recovery-window-in-days": "99"}, "lambda")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("out-of-range window: %d", resp.StatusCode)
	}
	restored := lcoreOK(t, ts, http.MethodPost, rt+"/my-rt/restore?RuntimeAlias=stable", "", http.StatusOK)
	if restored["RuntimeAlias"] != "stable" || restored["State"] != "ACTIVE" {
		t.Fatalf("restore alias: %v", restored)
	}
	lcoreFail(t, ts, http.MethodPost, rt+"/my-rt/restore", "", http.StatusConflict)
	lcoreFail(t, ts, http.MethodPost, rt+"/my-rt/restore?RuntimeAlias=a&RuntimeVersion=b", "", http.StatusBadRequest)
	lcoreOK(t, ts, http.MethodDelete, rt+"/my-rt/aliases/stable", "", http.StatusAccepted)
	lcoreOK(t, ts, http.MethodDelete, rt+"/my-rt/versions/v1", "", http.StatusAccepted)
	resp = signedRequestWithService(t, http.MethodDelete, ts.URL+rt+"/my-rt", nil, map[string]string{"x-amzn-runtime-recovery-window-in-days": "30"}, "lambda")
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("delete runtime: %d", resp.StatusCode)
	}
	if code := lcoreFail(t, ts, http.MethodPost, rt+"/my-rt/versions", `{"Name":"v2","ImageUri":"`+uri+`"}`, http.StatusConflict); code != "ResourceConflictException" {
		t.Fatalf("version on a pending runtime: %s", code)
	}
	lcoreOK(t, ts, http.MethodPost, rt+"/my-rt/restore", "", http.StatusOK)
	if got := lcoreOK(t, ts, http.MethodGet, rt+"/my-rt", "", http.StatusOK); got["State"] != "ACTIVE" {
		t.Fatalf("restored runtime: %v", got)
	}
	if out := lcoreOK(t, ts, http.MethodGet, rt+"?maxResults=1", "", http.StatusOK); len(out["Items"].([]any)) != 1 {
		t.Fatalf("list runtimes: %v", out)
	}
}

func TestLambdaCoreStage1QuotaAndTokens(t *testing.T) {
	srv, ts := newLcoreTestServer(t, 0)
	srv.lcore.mu.Lock()
	for i := 0; i < lcoreMaxRuntimes; i++ {
		srv.lcore.runtimes[strings.Repeat("r", 2)+string(rune('a'+i%26))+strings.Repeat("x", i/26)] = &lcoreRuntime{name: "x", versions: map[string]*lcoreRtVersion{}, aliases: map[string]*lcoreRtAlias{}}
	}
	srv.lcore.mu.Unlock()
	if code := lcoreFail(t, ts, http.MethodPost, "/2026-10-01/runtimes", `{"Name":"one-more"}`, http.StatusBadRequest); code != "ServiceQuotaExceededException" {
		t.Fatalf("runtime quota: %s", code)
	}
	for _, tok := range []string{"-1", "999", "abc"} {
		if _, _, _, ok := lcorePage(tok, 5, 1, 1); ok {
			t.Fatalf("token %q accepted", tok)
		}
	}
	if start, end, next, ok := lcorePage("3", 5, 10, 1); !ok || start != 3 || end != 5 || next != "" {
		t.Fatalf("page: %d %d %q", start, end, next)
	}
}
