package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stackyard/stackyard/internal/services/acm"
)

const mcvTestRole = "arn:aws:iam::123456789012:role/mediaconvert"

func mcvOK(t *testing.T, ts *httptest.Server, method, path, body string, want int) map[string]any {
	t.Helper()
	status, out := bdaCall(t, ts, method, "/2017-08-29"+path, body, mcvSigningName)
	if status != want {
		t.Fatalf("%s %s: %d %v", method, path, status, out)
	}
	return out
}

func mcvStatus(t *testing.T, ts *httptest.Server, method, path, body string) (int, map[string]any) {
	t.Helper()
	return bdaCall(t, ts, method, "/2017-08-29"+path, body, mcvSigningName)
}

func mcvTestServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	srv, ts := bdaTestServer(t)
	srv.iam.mu.Lock()
	srv.iam.roles["mediaconvert"] = map[string]any{"RoleName": "mediaconvert", "Arn": mcvTestRole}
	srv.iam.mu.Unlock()
	return srv, ts
}

func mcvJobBody(t *testing.T, extra map[string]any, input, dest string) string {
	t.Helper()
	body := map[string]any{"role": mcvTestRole, "settings": map[string]any{
		"inputs": []any{map[string]any{"fileInput": input}},
		"outputGroups": []any{
			map[string]any{"outputGroupSettings": map[string]any{"type": "FILE_GROUP_SETTINGS", "fileGroupSettings": map[string]any{"destination": dest}},
				"outputs": []any{map[string]any{"nameModifier": "_hd", "containerSettings": map[string]any{"container": "MP4"},
					"videoDescription": map[string]any{"width": 1280, "height": 720, "codecSettings": map[string]any{"codec": "H_264"}}}}},
			map[string]any{"outputGroupSettings": map[string]any{"type": "HLS_GROUP_SETTINGS", "hlsGroupSettings": map[string]any{"destination": dest + "hls/"}},
				"outputs": []any{map[string]any{"preset": "System-Ott_Hls_Ts_Avc_Aac_16x9_1280x720p_30Hz_5.0Mbps", "nameModifier": "_720"}}},
		}}}
	for k, v := range extra {
		body[k] = v
	}
	raw, _ := json.Marshal(body)
	return string(raw)
}

// mcvRunJob reads a job until it settles and returns the last view.
func mcvRunJob(t *testing.T, ts *httptest.Server, id string) map[string]any {
	t.Helper()
	var job map[string]any
	for i := 0; i < 6; i++ {
		job = fcObj(mcvOK(t, ts, http.MethodGet, "/jobs/"+id, "", http.StatusOK), "job")
		if s := fcStr(job, "status"); s != "SUBMITTED" && s != "PROGRESSING" {
			break
		}
	}
	return job
}

func TestMediaConvertJobsReadAndWriteS3(t *testing.T) {
	for _, tc := range svcAuthzCases(mcvServicePrincipal) {
		t.Run(tc.name, func(t *testing.T) {
			srv, ts := mcvTestServer(t)
			svcAuthzBucket(t, srv, "mcv", tc.principal, "in/movie.mov")
			created := fcObj(mcvOK(t, ts, http.MethodPost, "/jobs", mcvJobBody(t, map[string]any{"userMetadata": map[string]any{"k": "v"}}, "s3://mcv/in/movie.mov", "s3://mcv/out/"), http.StatusCreated), "job")
			if created["status"] != "SUBMITTED" || !strings.HasSuffix(fcStr(created, "queue"), ":queues/Default") {
				t.Fatalf("create: %v", created)
			}
			id := fcStr(created, "id")
			first := fcObj(mcvOK(t, ts, http.MethodGet, "/jobs/"+id, "", http.StatusOK), "job")
			if first["status"] != "PROGRESSING" || first["currentPhase"] != "PROBING" {
				t.Fatalf("first read: %v", first)
			}
			job := mcvRunJob(t, ts, id)
			objs, _ := srv.s3.ListObjects("mcv", "out/")
			if tc.principal != "" {
				if job["status"] != "ERROR" || !strings.Contains(fcStr(job, "errorMessage"), "access denied or the object does not exist") {
					t.Fatalf("denied job: %v", job)
				}
				if len(objs) != 0 {
					t.Fatalf("outputs written for a denied job: %d", len(objs))
				}
				return
			}
			if job["status"] != "COMPLETE" || len(job["outputGroupDetails"].([]any)) != 2 {
				t.Fatalf("job: %v", job)
			}
			for _, key := range []string{"out/movie_hd.mp4", "out/hls/movie.m3u8", "out/hls/movie_720.m3u8", "out/hls/movie_720_00001.ts"} {
				if _, err := srv.s3.GetObject("mcv", key); err != nil {
					t.Errorf("missing output %s", key)
				}
			}
			details := fcObjList(fcObjList(job["outputGroupDetails"])[0]["outputDetails"])
			if w, _ := fcNum(fcObj(details[0], "videoDetails"), "widthInPx"); w != 1280 {
				t.Fatalf("details: %v", details)
			}
		})
	}
}

// A missing input fails the job with the same error a refused one gets.
func TestMediaConvertMissingInputMatchesDenied(t *testing.T) {
	srv, ts := mcvTestServer(t)
	svcAuthzBucket(t, srv, "mcv", "")
	id := fcStr(fcObj(mcvOK(t, ts, http.MethodPost, "/jobs", mcvJobBody(t, nil, "s3://mcv/none.mp4", "s3://mcv/out/"), http.StatusCreated), "job"), "id")
	job := mcvRunJob(t, ts, id)
	if job["status"] != "ERROR" || fcStr(job, "errorMessage") != "Unable to open input file [s3://mcv/none.mp4]: access denied or the object does not exist" {
		t.Fatalf("missing input: %v", job)
	}
	if code, _ := fcNum(job, "errorCode"); code != mcvErrInput {
		t.Fatalf("error code: %v", job)
	}
	// An unwritable destination bucket fails the upload step.
	svcAuthzBucket(t, srv, "mcv2", "", "in.mp4")
	id = fcStr(fcObj(mcvOK(t, ts, http.MethodPost, "/jobs", mcvJobBody(t, nil, "s3://mcv2/in.mp4", "s3://nobucket/out/"), http.StatusCreated), "job"), "id")
	if job := mcvRunJob(t, ts, id); job["status"] != "ERROR" || !strings.Contains(fcStr(job, "errorMessage"), "Unable to write") {
		t.Fatalf("missing bucket: %v", job)
	}
}

func TestMediaConvertJobValidation(t *testing.T) {
	_, ts := mcvTestServer(t)
	for name, body := range map[string]string{
		"unknown role":   mcvJobBody(t, map[string]any{"role": "arn:aws:iam::123456789012:role/none"}, "s3://b/in.mp4", "s3://b/out/"),
		"bad role":       mcvJobBody(t, map[string]any{"role": "mediaconvert"}, "s3://b/in.mp4", "s3://b/out/"),
		"missing queue":  mcvJobBody(t, map[string]any{"queue": "nope"}, "s3://b/in.mp4", "s3://b/out/"),
		"bad version":    mcvJobBody(t, map[string]any{"jobEngineVersion": "1999-01-01"}, "s3://b/in.mp4", "s3://b/out/"),
		"no destination": mcvJobBody(t, nil, "s3://b/in.mp4", ""),
		"bad priority":   mcvJobBody(t, map[string]any{"priority": 99}, "s3://b/in.mp4", "s3://b/out/"),
		"no settings":    `{"role":"` + mcvTestRole + `"}`,
	} {
		if status, out := mcvStatus(t, ts, http.MethodPost, "/jobs", body); status != http.StatusBadRequest || out["__type"] != "BadRequestException" {
			t.Errorf("%s: %d %v", name, status, out)
		}
	}
	// Two outputs writing the same file are refused.
	dup := `{"role":"` + mcvTestRole + `","settings":{"inputs":[{"fileInput":"s3://b/a.mp4"}],"outputGroups":[{"outputGroupSettings":{"type":"FILE_GROUP_SETTINGS","fileGroupSettings":{"destination":"s3://b/o/"}},"outputs":[{"extension":"mp4"},{"extension":"mp4"}]}]}}`
	if status, out := mcvStatus(t, ts, http.MethodPost, "/jobs", dup); status != http.StatusBadRequest || !strings.Contains(fcStr(out, "message"), "nameModifier") {
		t.Fatalf("duplicate outputs: %d %v", status, out)
	}
	if status, _ := mcvStatus(t, ts, http.MethodGet, "/jobs/0000-none", ""); status != http.StatusNotFound {
		t.Fatalf("missing job: %d", status)
	}
}

func TestMediaConvertQueuesGateJobs(t *testing.T) {
	srv, ts := mcvTestServer(t)
	svcAuthzBucket(t, srv, "mcv", "", "in.mp4")
	mcvOK(t, ts, http.MethodPost, "/queues", `{"name":"slow","status":"PAUSED","tags":{"team":"video"}}`, http.StatusCreated)
	mcvOK(t, ts, http.MethodPost, "/queues", `{"name":"fast"}`, http.StatusCreated)
	if status, _ := mcvStatus(t, ts, http.MethodPost, "/queues", `{"name":"slow"}`); status != http.StatusConflict {
		t.Fatalf("duplicate queue: %d", status)
	}
	body := mcvJobBody(t, map[string]any{"queue": "slow"}, "s3://mcv/in.mp4", "s3://mcv/out/")
	id := fcStr(fcObj(mcvOK(t, ts, http.MethodPost, "/jobs", body, http.StatusCreated), "job"), "id")
	for i := 0; i < 3; i++ {
		if job := fcObj(mcvOK(t, ts, http.MethodGet, "/jobs/"+id, "", http.StatusOK), "job"); job["status"] != "SUBMITTED" {
			t.Fatalf("job ran on a paused queue: %v", job)
		}
	}
	q := fcObj(mcvOK(t, ts, http.MethodGet, "/queues/slow", "", http.StatusOK), "queue")
	if n, _ := fcNum(q, "submittedJobsCount"); n != 1 {
		t.Fatalf("queue counts: %v", q)
	}
	if status, _ := mcvStatus(t, ts, http.MethodDelete, "/queues/slow", ""); status != http.StatusConflict {
		t.Fatalf("delete busy queue: %d", status)
	}
	mcvOK(t, ts, http.MethodPut, "/queues/slow", `{"status":"ACTIVE"}`, http.StatusOK)
	if job := mcvRunJob(t, ts, id); job["status"] != "COMPLETE" {
		t.Fatalf("job after resume: %v", job)
	}

	// A blocked job hops to its next queue after waitMinutes.
	mcvOK(t, ts, http.MethodPut, "/queues/slow", `{"status":"PAUSED"}`, http.StatusOK)
	hop := mcvJobBody(t, map[string]any{"queue": "slow", "hopDestinations": []any{map[string]any{"queue": "fast", "waitMinutes": 0, "priority": 5}}}, "s3://mcv/in.mp4", "s3://mcv/hop/")
	id = fcStr(fcObj(mcvOK(t, ts, http.MethodPost, "/jobs", hop, http.StatusCreated), "job"), "id")
	job := mcvRunJob(t, ts, id)
	if job["status"] != "COMPLETE" || !strings.HasSuffix(fcStr(job, "queue"), "queues/fast") || len(job["queueTransitions"].([]any)) != 1 {
		t.Fatalf("hop: %v", job)
	}

	// Cancel works only on unfinished jobs.
	id = fcStr(fcObj(mcvOK(t, ts, http.MethodPost, "/jobs", body, http.StatusCreated), "job"), "id")
	mcvOK(t, ts, http.MethodDelete, "/jobs/"+id, "", http.StatusAccepted)
	if status, _ := mcvStatus(t, ts, http.MethodDelete, "/jobs/"+id, ""); status != http.StatusConflict {
		t.Fatalf("cancel twice: %d", status)
	}
	list := mcvOK(t, ts, http.MethodGet, "/jobs?status=CANCELED", "", http.StatusOK)
	if jobs := list["jobs"].([]any); len(jobs) != 1 {
		t.Fatalf("list canceled: %v", list)
	}
	search := mcvOK(t, ts, http.MethodGet, "/search?inputFile=in.mp4&maxResults=1", "", http.StatusOK)
	if len(search["jobs"].([]any)) != 1 || search["nextToken"] == nil {
		t.Fatalf("search paging: %v", search)
	}

	// Concurrency allocation, reserved queues and the Default queue.
	if status, _ := mcvStatus(t, ts, http.MethodPost, "/queues", `{"name":"big","concurrentJobs":1000}`); status != http.StatusBadRequest {
		t.Fatalf("over-allocation: %d", status)
	}
	if status, _ := mcvStatus(t, ts, http.MethodPost, "/queues", `{"name":"r","pricingPlan":"RESERVED"}`); status != http.StatusBadRequest {
		t.Fatalf("reserved without plan: %d", status)
	}
	r := fcObj(mcvOK(t, ts, http.MethodPost, "/queues", `{"name":"r","pricingPlan":"RESERVED","reservationPlanSettings":{"commitment":"ONE_YEAR","renewalType":"EXPIRE","reservedSlots":2}}`, http.StatusCreated), "queue")
	if slots, _ := fcNum(fcObj(r, "reservationPlan"), "reservedSlots"); slots != 2 {
		t.Fatalf("reserved: %v", r)
	}
	if status, _ := mcvStatus(t, ts, http.MethodPut, "/queues/r", `{"reservationPlanSettings":{"commitment":"ONE_YEAR","renewalType":"EXPIRE","reservedSlots":1}}`); status != http.StatusBadRequest {
		t.Fatalf("reserved slots decrease: %d", status)
	}
	for _, name := range []string{"r", mcvDefaultQueue} {
		if status, _ := mcvStatus(t, ts, http.MethodDelete, "/queues/"+name, ""); status != http.StatusBadRequest {
			t.Fatalf("delete %s: %d", name, status)
		}
	}
	mcvOK(t, ts, http.MethodDelete, "/queues/fast", "", http.StatusAccepted)
	queues := mcvOK(t, ts, http.MethodGet, "/queues?listBy=CREATION_DATE&order=DESCENDING", "", http.StatusOK)
	if got := len(queues["queues"].([]any)); got != 3 || queues["totalConcurrentJobs"] == nil {
		t.Fatalf("list queues: %v", queues)
	}
}

func TestMediaConvertPresetsTemplatesAndTags(t *testing.T) {
	srv, ts := mcvTestServer(t)
	svcAuthzBucket(t, srv, "mcv", "", "in/clip.mp4")
	mcvOK(t, ts, http.MethodPost, "/presets", `{"name":"p1","category":"web","settings":{"containerSettings":{"container":"WEBM"}}}`, http.StatusCreated)
	if status, _ := mcvStatus(t, ts, http.MethodPost, "/presets", `{"name":"System-x","settings":{}}`); status != http.StatusBadRequest {
		t.Fatalf("reserved name: %d", status)
	}
	if list := mcvOK(t, ts, http.MethodGet, "/presets?listBy=SYSTEM", "", http.StatusOK); len(list["presets"].([]any)) != len(mcvSystemPresets()) {
		t.Fatalf("system presets: %v", list)
	}
	if list := mcvOK(t, ts, http.MethodGet, "/presets?category=web", "", http.StatusOK); len(list["presets"].([]any)) != 1 {
		t.Fatalf("custom presets: %v", list)
	}
	if status, _ := mcvStatus(t, ts, http.MethodDelete, "/presets/System-Generic_Hd_Mp4_Avc_Aac_16x9_1920x1080p_24Hz_6Mbps", ""); status != http.StatusBadRequest {
		t.Fatalf("delete system preset: %d", status)
	}
	bad := `{"name":"t0","settings":{"outputGroups":[{"outputs":[{"preset":"missing"}]}]}}`
	if status, _ := mcvStatus(t, ts, http.MethodPost, "/jobTemplates", bad); status != http.StatusBadRequest {
		t.Fatalf("template with missing preset: %d", status)
	}
	tmpl := fcObj(mcvOK(t, ts, http.MethodPost, "/jobTemplates", `{"name":"t1","queue":"Default","settings":{"outputGroups":[{"outputGroupSettings":{"type":"FILE_GROUP_SETTINGS","fileGroupSettings":{"destination":"s3://mcv/tmpl/"}},"outputs":[{"preset":"p1","nameModifier":"_web"}]}]}}`, http.StatusCreated), "jobTemplate")
	mcvOK(t, ts, http.MethodPut, "/jobTemplates/t1", `{"description":"updated"}`, http.StatusOK)

	// A job from a template adds only its input; one from a system template
	// adds the destination too.
	job := `{"role":"` + mcvTestRole + `","jobTemplate":"t1","settings":{"inputs":[{"fileInput":"s3://mcv/in/clip.mp4"}]}}`
	id := fcStr(fcObj(mcvOK(t, ts, http.MethodPost, "/jobs", job, http.StatusCreated), "job"), "id")
	if j := mcvRunJob(t, ts, id); j["status"] != "COMPLETE" {
		t.Fatalf("template job: %v", j)
	}
	if _, err := srv.s3.GetObject("mcv", "tmpl/clip_web.webm"); err != nil {
		t.Fatalf("template output: %v", err)
	}
	sys := `{"role":"` + mcvTestRole + `","jobTemplate":"System-Generic_Mp4_Hd","settings":{"inputs":[{"fileInput":"s3://mcv/in/clip.mp4"}],"outputGroups":[{"outputGroupSettings":{"fileGroupSettings":{"destination":"s3://mcv/sys/"}}}]}}`
	id = fcStr(fcObj(mcvOK(t, ts, http.MethodPost, "/jobs", sys, http.StatusCreated), "job"), "id")
	if j := mcvRunJob(t, ts, id); j["status"] != "COMPLETE" {
		t.Fatalf("system template job: %v", j)
	}
	if objs, _ := srv.s3.ListObjects("mcv", "sys/"); len(objs) != 2 {
		t.Fatalf("system template outputs: %d", len(objs))
	}

	// Tags.
	arn := fcStr(tmpl, "arn")
	mcvOK(t, ts, http.MethodPost, "/tags", `{"arn":"`+arn+`","tags":{"env":"dev","team":"av"}}`, http.StatusOK)
	mcvOK(t, ts, http.MethodPut, "/tags/"+url.PathEscape(arn), `{"tagKeys":["team"]}`, http.StatusOK)
	tags := fcObj(mcvOK(t, ts, http.MethodGet, "/tags/"+url.PathEscape(arn), "", http.StatusOK), "resourceTags")
	if got := fcObj(tags, "tags"); len(got) != 1 || got["env"] != "dev" {
		t.Fatalf("tags: %v", tags)
	}
	if status, _ := mcvStatus(t, ts, http.MethodGet, "/tags/"+url.PathEscape(mcvARN("queues", "none")), ""); status != http.StatusNotFound {
		t.Fatalf("tags of missing resource: %d", status)
	}
	mcvOK(t, ts, http.MethodDelete, "/jobTemplates/t1", "", http.StatusAccepted)
	if status, _ := mcvStatus(t, ts, http.MethodGet, "/jobTemplates/t1", ""); status != http.StatusNotFound {
		t.Fatalf("deleted template: %d", status)
	}
}

func TestMediaConvertAccountOperations(t *testing.T) {
	srv, ts := mcvTestServer(t)
	svcAuthzBucket(t, srv, "mcv", "", "in/a.mp4", "in/b.wav", "in/c.txt")
	if eps := mcvOK(t, ts, http.MethodPost, "/endpoints", `{}`, http.StatusOK); fcStr(fcObjList(eps["endpoints"])[0], "url") != ts.URL {
		t.Fatalf("endpoints: %v", eps)
	}
	if v := mcvOK(t, ts, http.MethodGet, "/versions", "", http.StatusOK); len(v["versions"].([]any)) != len(mcvVersions) {
		t.Fatalf("versions: %v", v)
	}

	// The input policy gates job submission.
	if p := mcvOK(t, ts, http.MethodGet, "/policy", "", http.StatusOK); fcObj(p, "policy")["s3Inputs"] != "ALLOWED" {
		t.Fatalf("default policy: %v", p)
	}
	mcvOK(t, ts, http.MethodPut, "/policy", `{"policy":{"s3Inputs":"DISALLOWED"}}`, http.StatusOK)
	if status, _ := mcvStatus(t, ts, http.MethodPost, "/jobs", mcvJobBody(t, nil, "s3://mcv/in/a.mp4", "s3://mcv/out/")); status != http.StatusBadRequest {
		t.Fatalf("disallowed input: %d", status)
	}
	mcvOK(t, ts, http.MethodDelete, "/policy", "", http.StatusOK)
	id := fcStr(fcObj(mcvOK(t, ts, http.MethodPost, "/jobs", mcvJobBody(t, nil, "s3://mcv/in/a.mp4", "s3://mcv/out/"), http.StatusCreated), "job"), "id")

	// Probe.
	probe := mcvOK(t, ts, http.MethodPost, "/probe", `{"inputFiles":[{"fileUrl":"s3://mcv/in/a.mp4"},{"fileUrl":"s3://mcv/in/b.wav"}]}`, http.StatusOK)
	results := fcObjList(probe["probeResults"])
	if len(results) != 2 || fcObj(results[0], "container")["format"] != "mp4" || len(fcObj(results[1], "container")["tracks"].([]any)) != 1 {
		t.Fatalf("probe: %v", probe)
	}
	if status, _ := mcvStatus(t, ts, http.MethodPost, "/probe", `{"inputFiles":[{"fileUrl":"s3://mcv/in/c.txt"}]}`); status != 422 {
		t.Fatalf("probe text: %d", status)
	}
	if status, _ := mcvStatus(t, ts, http.MethodPost, "/probe", `{"inputFiles":[{"fileUrl":"s3://mcv/missing.mp4"}]}`); status != http.StatusBadRequest {
		t.Fatalf("probe missing: %d", status)
	}

	// Jobs queries settle over two reads.
	qid := fcStr(mcvOK(t, ts, http.MethodPost, "/jobsQueries", `{"filterList":[{"key":"fileInput","values":["s3://mcv/in/a.mp4"]}]}`, http.StatusCreated), "id")
	if r := mcvOK(t, ts, http.MethodGet, "/jobsQueries/"+qid, "", http.StatusOK); r["status"] != "PROGRESSING" {
		t.Fatalf("query: %v", r)
	}
	if r := mcvOK(t, ts, http.MethodGet, "/jobsQueries/"+qid, "", http.StatusOK); r["status"] != "COMPLETE" || len(r["jobs"].([]any)) != 1 {
		t.Fatalf("query results: %v", r)
	}

	// Resource shares.
	mcvOK(t, ts, http.MethodPost, "/resourceShares", `{"jobId":"`+id+`","supportCaseId":"case-1"}`, http.StatusAccepted)
	if status, _ := mcvStatus(t, ts, http.MethodPost, "/resourceShares", `{"jobId":"`+id+`","supportCaseId":"case-1"}`); status != http.StatusConflict {
		t.Fatalf("share twice: %d", status)
	}
	if j := fcObj(mcvOK(t, ts, http.MethodGet, "/jobs/"+id, "", http.StatusOK), "job"); j["shareStatus"] != "SHARED" || j["lastShareDetails"] == nil {
		t.Fatalf("share: %v", j)
	}

	// Certificates must exist in ACM.
	if status, _ := mcvStatus(t, ts, http.MethodPost, "/certificates", `{"arn":"arn:aws:acm:us-east-1:123456789012:certificate/none"}`); status != http.StatusNotFound {
		t.Fatalf("missing certificate: %d", status)
	}
	cert, err := srv.acm.RequestCertificate("video.example.com", nil, "", "DNS", acm.CertificateOptions{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	mcvOK(t, ts, http.MethodPost, "/certificates", `{"arn":"`+cert+`"}`, http.StatusCreated)
	mcvOK(t, ts, http.MethodDelete, "/certificates/"+url.PathEscape(cert), "", http.StatusAccepted)
	if status, _ := mcvStatus(t, ts, http.MethodDelete, "/certificates/"+url.PathEscape(cert), ""); status != http.StatusNotFound {
		t.Fatalf("disassociate twice: %d", status)
	}
}

// Object keys are bounded to S3's 1024 bytes before they are built.
func TestMediaConvertKeyLengthBounds(t *testing.T) {
	_, ts := mcvTestServer(t)
	long := "s3://mcv/" + strings.Repeat("d", 1020) + "/"
	mod := strings.Repeat("m", 200)
	for name, body := range map[string]string{
		"key over 1024":         mcvJobBody(t, nil, "s3://mcv/in.mp4", long),
		"destination over 2048": mcvJobBody(t, nil, "s3://mcv/in.mp4", "s3://mcv/"+strings.Repeat("d", 2100)+"/"),
		"modifier pushes key over": `{"role":"` + mcvTestRole + `","settings":{"inputs":[{"fileInput":"s3://mcv/in.mp4"}],"outputGroups":[{"outputGroupSettings":{"type":"FILE_GROUP_SETTINGS","fileGroupSettings":{"destination":"s3://mcv/` +
			strings.Repeat("d", 820) + `/"}},"outputs":[{"nameModifier":"` + mod + `"}]}]}}`,
	} {
		status, out := mcvStatus(t, ts, http.MethodPost, "/jobs", body)
		if status != http.StatusBadRequest || out["__type"] != "BadRequestException" {
			t.Errorf("%s: %d %v", name, status, out)
		}
	}
	// Just under the limit is accepted.
	ok := `{"role":"` + mcvTestRole + `","settings":{"inputs":[{"fileInput":"s3://mcv/in.mp4"}],"outputGroups":[{"outputGroupSettings":{"type":"FILE_GROUP_SETTINGS","fileGroupSettings":{"destination":"s3://mcv/` +
		strings.Repeat("d", 800) + `/"}},"outputs":[{"nameModifier":"` + mod + `"}]}]}}`
	mcvOK(t, ts, http.MethodPost, "/jobs", ok, http.StatusCreated)
}

// Planned output keys count toward the store's byte budget, so many large
// jobs hit ServiceQuotaExceededException instead of growing memory; a
// finished job gives its write list back.
func TestMediaConvertPlansCountTowardBudget(t *testing.T) {
	srv, ts := mcvTestServer(t)
	dest := "s3://mcv/" + strings.Repeat("d", 700) + "/"
	outputs := make([]any, mcvMaxOutputs)
	for i := range outputs {
		outputs[i] = map[string]any{"nameModifier": fmt.Sprintf("_%03d%s", i, strings.Repeat("m", 250))}
	}
	groups := make([]any, mcvMaxGroups)
	for i := range groups {
		groups[i] = map[string]any{"outputGroupSettings": map[string]any{"type": "FILE_GROUP_SETTINGS",
			"fileGroupSettings": map[string]any{"destination": fmt.Sprintf("%sg%02d/", dest, i)}}, "outputs": outputs}
	}
	raw, _ := json.Marshal(map[string]any{"role": mcvTestRole, "settings": map[string]any{
		"inputs": []any{map[string]any{"fileInput": "s3://mcv/in.mp4"}}, "outputGroups": groups}})
	var ids []string
	quota := false
	for i := 0; i < mcvMaxJobs && !quota; i++ {
		status, out := mcvStatus(t, ts, http.MethodPost, "/jobs", string(raw))
		switch {
		case status == http.StatusCreated:
			ids = append(ids, fcStr(fcObj(out, "job"), "id"))
		case status == http.StatusPaymentRequired && out["__type"] == "ServiceQuotaExceededException":
			quota = true
		default:
			t.Fatalf("job %d: %d %v", i, status, out)
		}
	}
	// Each job plans 400 keys of ~1 KiB, so the budget is reached long
	// before the job cap.
	if !quota || len(ids) >= mcvMaxJobs/2 {
		t.Fatalf("budget not enforced: %d jobs created, quota=%v", len(ids), quota)
	}
	srv.mediaConvert.mu.Lock()
	used := srv.mediaConvert.bytes
	srv.mediaConvert.mu.Unlock()
	if used > mcvMaxStoredBytes || used < mcvMaxStoredBytes/2 {
		t.Fatalf("store bytes %d against a budget of %d", used, mcvMaxStoredBytes)
	}
	// Canceling a job releases its write list, making room for another.
	mcvOK(t, ts, http.MethodDelete, "/jobs/"+ids[0], "", http.StatusAccepted)
	srv.mediaConvert.mu.Lock()
	freed := used - srv.mediaConvert.bytes
	srv.mediaConvert.mu.Unlock()
	if freed < 300<<10 {
		t.Fatalf("cancel freed only %d bytes", freed)
	}
	mcvOK(t, ts, http.MethodPost, "/jobs", string(raw), http.StatusCreated)
}
