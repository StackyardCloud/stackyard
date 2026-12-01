package server

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func lmvmImageBody(name, uri, extra string) string {
	return `{"name":"` + name + `","baseImageArn":"arn:aws:lambda:us-east-1:aws:microvm-image:amazonlinux-2023",` +
		`"buildRoleArn":"arn:aws:iam::123456789012:role/build","codeArtifact":{"uri":"` + uri + `"},` +
		`"cpuConfigurations":[{"architecture":"ARM_64"},{"architecture":"X86_64"}]` + extra + `}`
}

func TestLambdaMicrovmsStage1ImagesAndBuilds(t *testing.T) {
	srv, ts := newLcoreTestServer(t, lcoreTestDelay)
	imgs := "/2025-09-09/microvm-images"
	lcoreFail(t, ts, http.MethodPost, imgs, lmvmImageBody("app", "123456789012.dkr.ecr.us-east-1.amazonaws.com/nope:1", ""), http.StatusBadRequest)
	uri := lcorePushImage(t, srv, "vm-code", "1")
	lcoreFail(t, ts, http.MethodPost, imgs, strings.Replace(lmvmImageBody("app", uri, ""), "amazonlinux-2023", "nope", 1), http.StatusNotFound)
	lcoreFail(t, ts, http.MethodPost, imgs, lmvmImageBody("app", uri, `,"resources":[{"minimumMemoryInMiB":64}]`), http.StatusBadRequest)

	created := lcoreOK(t, ts, http.MethodPost, imgs, lmvmImageBody("app", uri, `,"clientToken":"c1","tags":{"k":"v"}`), http.StatusCreated)
	if created["state"] != "CREATING" || created["imageVersion"] != "1" || created["baseImageVersion"] != "2.0" {
		t.Fatalf("create: %v", created)
	}
	if again := lcoreOK(t, ts, http.MethodPost, imgs, lmvmImageBody("app", uri, `,"clientToken":"c1"`), http.StatusCreated); again["imageArn"] != created["imageArn"] {
		t.Fatalf("idempotent create: %v", again)
	}
	lcoreFail(t, ts, http.MethodPost, imgs, lmvmImageBody("app", uri, ""), http.StatusConflict)
	builds := lcoreOK(t, ts, http.MethodGet, imgs+"/app/versions/1/builds", "", http.StatusOK)["items"].([]any)
	if len(builds) != 2 || builds[0].(map[string]any)["buildState"] != "IN_PROGRESS" {
		t.Fatalf("builds: %v", builds)
	}
	buildID := builds[0].(map[string]any)["buildId"].(string)
	lcoreSettle()
	build := lcoreOK(t, ts, http.MethodGet, imgs+"/app/versions/1/builds/"+buildID, "", http.StatusOK)
	if build["buildState"] != "SUCCESSFUL" || build["snapshotBuild"] == nil || build["chipset"] != "GRAVITON" {
		t.Fatalf("build: %v", build)
	}
	if got := lcoreOK(t, ts, http.MethodGet, imgs+"/app", "", http.StatusOK); got["state"] != "CREATED" || got["latestActiveImageVersion"] != "1" {
		t.Fatalf("image: %v", got)
	}
	if out := lcoreOK(t, ts, http.MethodGet, imgs+"/app/versions/1/builds?architecture=X86_64", "", http.StatusOK); len(out["items"].([]any)) != 1 {
		t.Fatalf("filtered builds: %v", out)
	}

	// Updates add a version; a custom image can be another image's base.
	upd := lcoreOK(t, ts, http.MethodPut, imgs+"/app", strings.Replace(lmvmImageBody("", uri, `,"description":"v2"`), `"name":"",`, "", 1), http.StatusOK)
	if upd["imageVersion"] != "2" || upd["state"] != "UPDATING" {
		t.Fatalf("update: %v", upd)
	}
	derived := strings.Replace(lmvmImageBody("derived", uri, ""), "arn:aws:lambda:us-east-1:aws:microvm-image:amazonlinux-2023", lmvmImageArn("app"), 1)
	lcoreOK(t, ts, http.MethodPost, imgs, derived, http.StatusCreated)
	lcoreOK(t, ts, http.MethodPatch, imgs+"/app/versions/1", `{"status":"INACTIVE"}`, http.StatusOK)
	lcoreSettle()
	if got := lcoreOK(t, ts, http.MethodGet, imgs+"/app", "", http.StatusOK); got["state"] != "UPDATED" || got["latestActiveImageVersion"] != "2" {
		t.Fatalf("after update: %v", got)
	}
	if out := lcoreOK(t, ts, http.MethodGet, imgs+"?nameFilter=der", "", http.StatusOK); len(out["items"].([]any)) != 1 {
		t.Fatalf("name filter: %v", out)
	}
	managed := lcoreOK(t, ts, http.MethodGet, "/2025-09-09/managed-microvm-images/amazonlinux-2023/versions", "", http.StatusOK)
	if len(managed["items"].([]any)) != 2 {
		t.Fatalf("managed versions: %v", managed)
	}
	lcoreOK(t, ts, http.MethodDelete, imgs+"/app/versions/1", "", http.StatusOK)
	lcoreSettle()
	lcoreFail(t, ts, http.MethodGet, imgs+"/app/versions/1", "", http.StatusNotFound)
}

func TestLambdaMicrovmsStage1LifecycleAndTokens(t *testing.T) {
	srv, ts := newLcoreTestServer(t, lcoreTestDelay)
	uri := lcorePushImage(t, srv, "vm-run", "1")
	lcoreOK(t, ts, http.MethodPost, "/2025-09-09/microvm-images", lmvmImageBody("svc", uri, ""), http.StatusCreated)
	vms := "/2025-09-09/microvms"
	if code := lcoreFail(t, ts, http.MethodPost, vms, `{"imageIdentifier":"svc"}`, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("run before build: %s", code)
	}
	lcoreSettle()
	vm := lcoreOK(t, ts, http.MethodPost, vms, `{"imageIdentifier":"svc","clientToken":"r1","idlePolicy":{"maxIdleDurationSeconds":60,"suspendedDurationSeconds":0,"autoResumeEnabled":true}}`, http.StatusOK)
	id, _ := vm["microvmId"].(string)
	if vm["state"] != "PENDING" || vm["imageVersion"] != "1" || !strings.HasPrefix(id, "mvm-") {
		t.Fatalf("run: %v", vm)
	}
	if again := lcoreOK(t, ts, http.MethodPost, vms, `{"imageIdentifier":"svc","clientToken":"r1"}`, http.StatusOK); again["microvmId"] != id {
		t.Fatalf("idempotent run: %v", again)
	}
	lcoreSettle()

	// Tokens: random, short-lived, bounded, and never echoed by Get or List.
	ports := `"allowedPorts":[{"port":8080},{"range":{"startPort":9000,"endPort":9010}}]`
	tok1 := lcoreOK(t, ts, http.MethodPost, vms+"/"+id+"/auth-token", `{"expirationInMinutes":15,`+ports+`}`, http.StatusOK)["authToken"].(map[string]any)
	tok2 := lcoreOK(t, ts, http.MethodPost, vms+"/"+id+"/auth-token", `{"expirationInMinutes":15,`+ports+`}`, http.StatusOK)["authToken"].(map[string]any)
	secret, _ := tok1["token"].(string)
	if len(secret) < 40 || secret == tok2["token"] || tok1["allowedPorts"] != "8080,9000-9010" {
		t.Fatalf("tokens: %v %v", tok1, tok2)
	}
	exp, err := time.Parse(time.RFC3339, tok1["expiresAt"].(string))
	if err != nil || time.Until(exp) > 16*time.Minute {
		t.Fatalf("expiry: %v %v", tok1["expiresAt"], err)
	}
	shell := lcoreOK(t, ts, http.MethodPost, vms+"/"+id+"/shell-auth-token", `{"expirationInMinutes":5}`, http.StatusOK)["authToken"].(map[string]any)
	for _, path := range []string{vms + "/" + id, vms} {
		resp := lambdaRequest(t, ts, http.MethodGet, path, nil)
		if body := string(mustBody(t, resp)); strings.Contains(body, secret) || strings.Contains(body, shell["token"].(string)) {
			t.Fatalf("%s leaks a token: %s", path, body)
		}
	}
	lcoreFail(t, ts, http.MethodPost, vms+"/"+id+"/auth-token", `{"expirationInMinutes":61,`+ports+`}`, http.StatusBadRequest)
	lcoreFail(t, ts, http.MethodPost, vms+"/"+id+"/auth-token", `{"expirationInMinutes":5,"allowedPorts":[{"port":80,"allPorts":{}}]}`, http.StatusBadRequest)
	lcoreFail(t, ts, http.MethodPost, vms+"/"+id+"/auth-token", `{"expirationInMinutes":5,"allowedPorts":[{"range":{"startPort":90,"endPort":80}}]}`, http.StatusBadRequest)
	lcoreFail(t, ts, http.MethodPost, vms+"/"+id+"/auth-token", `{"expirationInMinutes":5,"allowedPorts":[]}`, http.StatusBadRequest)

	// Suspend, then the idle policy's auto-resume brings it back for a token.
	lcoreOK(t, ts, http.MethodPost, vms+"/"+id+"/suspend", "", http.StatusOK)
	lcoreFail(t, ts, http.MethodPost, vms+"/"+id+"/suspend", "", http.StatusConflict)
	lcoreSettle()
	if got := lcoreOK(t, ts, http.MethodGet, vms+"/"+id, "", http.StatusOK); got["state"] != "SUSPENDED" {
		t.Fatalf("suspended: %v", got)
	}
	lcoreOK(t, ts, http.MethodPost, vms+"/"+id+"/shell-auth-token", `{"expirationInMinutes":5}`, http.StatusOK)
	if got := lcoreOK(t, ts, http.MethodGet, vms+"/"+id, "", http.StatusOK); got["state"] != "PENDING" {
		t.Fatalf("auto-resume: %v", got)
	}
	lcoreSettle()

	// Idle for longer than maxIdleDurationSeconds: suspended by the policy.
	if got := lcoreOK(t, ts, http.MethodGet, vms+"/"+id, "", http.StatusOK); got["state"] != "RUNNING" {
		t.Fatalf("resumed: %v", got)
	}
	srv.lmvm.mu.Lock()
	srv.lmvm.microvms[id].active = time.Now().Add(-2 * time.Minute)
	srv.lmvm.mu.Unlock()
	if got := lcoreOK(t, ts, http.MethodGet, vms+"/"+id, "", http.StatusOK); got["state"] != "SUSPENDED" || got["stateReason"] != "IdleTimeout" {
		t.Fatalf("idle: %v", got)
	}
	lcoreOK(t, ts, http.MethodPost, vms+"/"+id+"/resume", "", http.StatusOK)
	if code := lcoreFail(t, ts, http.MethodDelete, "/2025-09-09/microvm-images/svc/versions/1", "", http.StatusConflict); code != "ConflictException" {
		t.Fatalf("delete version in use: %s", code)
	}
	lcoreOK(t, ts, http.MethodDelete, vms+"/"+id, "", http.StatusOK)
	lcoreSettle()
	if got := lcoreOK(t, ts, http.MethodGet, vms+"/"+id, "", http.StatusOK); got["state"] != "TERMINATED" || got["terminatedAt"] == nil {
		t.Fatalf("terminated: %v", got)
	}
	lcoreFail(t, ts, http.MethodPost, vms+"/"+id+"/auth-token", `{"expirationInMinutes":5,`+ports+`}`, http.StatusConflict)
	lcoreFail(t, ts, http.MethodDelete, vms+"/"+id, "", http.StatusConflict)

	// Maximum duration ends a microVM on its own; managed images run too.
	short := lcoreOK(t, ts, http.MethodPost, vms, `{"imageIdentifier":"arn:aws:lambda:us-east-1:aws:microvm-image:ubuntu-24-04","maximumDurationInSeconds":1}`, http.StatusOK)
	time.Sleep(1100 * time.Millisecond)
	if got := lcoreOK(t, ts, http.MethodGet, vms+"/"+short["microvmId"].(string), "", http.StatusOK); got["state"] != "TERMINATED" || got["stateReason"] != "MaximumDurationReached" {
		t.Fatalf("max duration: %v", got)
	}
	if out := lcoreOK(t, ts, http.MethodGet, vms+"?imageIdentifier=svc", "", http.StatusOK); len(out["items"].([]any)) != 1 {
		t.Fatalf("list by image: %v", out)
	}
	lcoreOK(t, ts, http.MethodDelete, "/2025-09-09/microvm-images/svc", "", http.StatusOK)
}

func TestLambdaMicrovmsStage1Quotas(t *testing.T) {
	srv, ts := newLcoreTestServer(t, 0)
	srv.lmvm.mu.Lock()
	for i := 0; i < lmvmMaxLiveMicrovms; i++ {
		id := "mvm-seed" + string(rune('a'+i))
		srv.lmvm.microvms[id] = &lmvmMicrovm{id: id, state: "RUNNING", started: time.Now(), active: time.Now(), maxDuration: 3600}
		srv.lmvm.order = append(srv.lmvm.order, id)
	}
	srv.lmvm.mu.Unlock()
	if code := lcoreFail(t, ts, http.MethodPost, "/2025-09-09/microvms", `{"imageIdentifier":"ubuntu-24-04"}`, http.StatusPaymentRequired); code != "ServiceQuotaExceededException" {
		t.Fatalf("microVM quota: %s", code)
	}
	if code := lcoreFail(t, ts, http.MethodPost, "/2025-09-09/microvms", `{"imageIdentifier":"ubuntu-24-04","maximumDurationInSeconds":99999}`, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("duration bound: %s", code)
	}
}
