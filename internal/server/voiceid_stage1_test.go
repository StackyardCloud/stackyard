package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

func vidCall(t *testing.T, ts *httptest.Server, op, body string) (int, map[string]any) {
	t.Helper()
	resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte(body),
		map[string]string{"X-Amz-Target": "VoiceID." + op, "Content-Type": "application/x-amz-json-1.0"}, "voiceid")
	out := map[string]any{}
	if err := json.Unmarshal(mustBody(t, resp), &out); err != nil {
		t.Fatalf("%s: %v", op, err)
	}
	return resp.StatusCode, out
}

func vidOK(t *testing.T, ts *httptest.Server, op, body string) map[string]any {
	t.Helper()
	status, out := vidCall(t, ts, op, body)
	if status != http.StatusOK {
		t.Fatalf("%s: %d %v", op, status, out)
	}
	return out
}

func vidFail(t *testing.T, ts *httptest.Server, op, body string, want int) map[string]any {
	t.Helper()
	status, out := vidCall(t, ts, op, body)
	if status != want || out["__type"] == nil {
		t.Fatalf("%s: want %d, got %d %v", op, want, status, out)
	}
	return out
}

func TestVoiceIDStage0CatalogAndRouting(t *testing.T) {
	model := awsmodels.VoiceIDModel()
	if len(vidOperations) != len(model.Operations) || len(vidHandlers) != len(vidOperations) {
		t.Fatalf("catalog %d, model %d, handlers %d", len(vidOperations), len(model.Operations), len(vidHandlers))
	}
	for _, op := range vidOperations {
		if vidHandlers[op.Name] == nil {
			t.Errorf("%s has no handler", op.Name)
		}
	}
	_, ts := newLexm1TestServer(t)
	// Another service's JSON target is not claimed; a VoiceID target signed for another service is not either.
	resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte(`{}`), map[string]string{"X-Amz-Target": "VoiceID.ListDomains", "Content-Type": "application/x-amz-json-1.0"}, "kms")
	if body := string(mustBody(t, resp)); strings.Contains(body, "DomainSummaries") {
		t.Fatalf("kms-signed VoiceID target was served: %s", body)
	}
	vidFail(t, ts, "Nope", `{}`, http.StatusBadRequest)
	vidFail(t, ts, "ListDomains", `{"MaxResults":1000}`, http.StatusBadRequest)
	vidFail(t, ts, "DescribeDomain", `{"DomainId":"short"}`, http.StatusBadRequest)
}

// vidSetup creates a domain plus S3 audio and manifests; it returns the domain ID.
func vidSetup(t *testing.T, srv *Server, ts *httptest.Server) string {
	t.Helper()
	key, err := srv.kms.CreateKey("voiceid", "ENCRYPT_DECRYPT", "SYMMETRIC_DEFAULT")
	if err != nil {
		t.Fatal(err)
	}
	vidFail(t, ts, "CreateDomain", `{"Name":"d","ServerSideEncryptionConfiguration":{"KmsKeyId":"missing-key"}}`, http.StatusBadRequest)
	out := vidOK(t, ts, "CreateDomain", `{"Name":"d","ClientToken":"tok-1","ServerSideEncryptionConfiguration":{"KmsKeyId":"`+key.KeyID+`"},"Tags":[{"Key":"a","Value":"b"}]}`)
	again := vidOK(t, ts, "CreateDomain", `{"Name":"d","ClientToken":"tok-1","ServerSideEncryptionConfiguration":{"KmsKeyId":"`+key.KeyID+`"}}`)
	id := lexm1Map(out, "Domain")["DomainId"].(string)
	if lexm1Map(again, "Domain")["DomainId"] != id {
		t.Fatal("client token did not make CreateDomain idempotent")
	}
	if _, err := srv.s3.CreateBucket("vid"); err != nil {
		t.Fatal(err)
	}
	put := func(key, data string) {
		if _, err := srv.s3.PutObject("vid", key, "application/octet-stream", []byte(data), nil, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	for _, k := range []string{"alice.wav", "bob.wav", "fraud.wav"} {
		put(k, "audio "+k)
	}
	put("enroll.json", `{"Version":"2021-09-17","SpeakerEnrollmentRequests":[{"RequestId":"1","SpeakerId":"alice","AudioSourceUri":"s3://vid/alice.wav"},
		{"RequestId":"2","SpeakerId":"bob","AudioSourceUri":"s3://vid/fraud.wav"},{"RequestId":"3","SpeakerId":"carol","AudioSourceUri":"s3://vid/none.wav"}]}`)
	put("register.json", `{"Version":"2021-09-17","FraudsterRegistrationRequests":[{"RequestId":"1","AudioSourceUri":"s3://vid/fraud.wav"}]}`)
	return id
}

func vidJobBody(domain, manifest, extra string) string {
	return `{"DomainId":"` + domain + `","DataAccessRoleArn":"arn:aws:iam::123456789012:role/vid","InputDataConfig":{"S3Uri":"s3://vid/` + manifest +
		`"},"OutputDataConfig":{"S3Uri":"s3://vid/out/"}` + extra + `}`
}

func TestVoiceIDStage1JobsAndEvaluation(t *testing.T) {
	srv, ts := newLexm1TestServer(t)
	domain := vidSetup(t, srv, ts)
	d := `{"DomainId":"` + domain + `"`

	// Register a fraudster first, so enrolling bob from the same audio fails.
	reg := vidOK(t, ts, "StartFraudsterRegistrationJob", vidJobBody(domain, "register.json", ""))
	job := lexm1Map(reg, "Job")
	if job["JobStatus"] != "COMPLETED" || lexm1Map(job, "RegistrationConfig")["DuplicateRegistrationAction"] != "SKIP" {
		t.Fatalf("registration: %v", job)
	}
	fraudsters := lexm1List(vidOK(t, ts, "ListFraudsters", d+`}`), "FraudsterSummaries")
	if len(fraudsters) != 1 {
		t.Fatalf("fraudsters: %v", fraudsters)
	}
	vidOK(t, ts, "StartFraudsterRegistrationJob", vidJobBody(domain, "register.json", ""))
	if n := len(lexm1List(vidOK(t, ts, "ListFraudsters", d+`}`), "FraudsterSummaries")); n != 1 {
		t.Fatalf("SKIP registered a duplicate: %d", n)
	}
	enroll := lexm1Map(vidOK(t, ts, "StartSpeakerEnrollmentJob", vidJobBody(domain, "enroll.json", "")), "Job")
	if enroll["JobStatus"] != "COMPLETED_WITH_ERRORS" || !strings.Contains(lexm1Map(enroll, "FailureDetails")["Message"].(string), "fraudster") {
		t.Fatalf("enrollment: %v", enroll)
	}
	speakers := lexm1List(vidOK(t, ts, "ListSpeakers", d+`}`), "SpeakerSummaries")
	if len(speakers) != 1 || speakers[0].(map[string]any)["CustomerSpeakerId"] != "alice" || speakers[0].(map[string]any)["Status"] != "ENROLLED" {
		t.Fatalf("speakers: %v", speakers)
	}
	failed := lexm1Map(vidOK(t, ts, "StartSpeakerEnrollmentJob", vidJobBody(domain, "missing.json", "")), "Job")
	if failed["JobStatus"] != "FAILED" {
		t.Fatalf("missing manifest: %v", failed)
	}
	if jobs := lexm1List(vidOK(t, ts, "ListSpeakerEnrollmentJobs", d+`,"JobStatus":"FAILED"}`), "JobSummaries"); len(jobs) != 1 {
		t.Fatalf("ListSpeakerEnrollmentJobs: %v", jobs)
	}

	// Jobs move SUBMITTED -> IN_PROGRESS -> done with the store delay.
	srv.voiceID.mu.Lock()
	srv.voiceID.delay = time.Hour
	srv.voiceID.mu.Unlock()
	slow := lexm1Map(vidOK(t, ts, "StartSpeakerEnrollmentJob", vidJobBody(domain, "enroll.json", "")), "Job")
	if slow["JobStatus"] != "SUBMITTED" || lexm1Map(slow, "JobProgress")["PercentComplete"] != float64(0) {
		t.Fatalf("slow job: %v", slow)
	}
	srv.voiceID.mu.Lock()
	srv.voiceID.delay = 0
	srv.voiceID.mu.Unlock()

	// Evaluate Connect chat contacts.
	contact := func(name, message string) string {
		id, _, _, e := srv.connectParticipant.startChat(cnpChatStart{instanceID: "instance-000001", flowID: "f", displayName: name, initialType: "text/plain", initialContent: message})
		if e != nil {
			t.Fatal(e.msg)
		}
		return id
	}
	eval := vidOK(t, ts, "EvaluateSession", d+`,"SessionNameOrId":"`+contact("alice", "I would like my balance please")+`"}`)
	auth := lexm1Map(eval, "AuthenticationResult")
	if decision := auth["Decision"]; (decision != "ACCEPT" && decision != "REJECT") || auth["CustomerSpeakerId"] != "alice" || eval["StreamingStatus"] != "ONGOING" {
		t.Fatalf("alice: %v", eval)
	}
	again := vidOK(t, ts, "EvaluateSession", d+`,"SessionNameOrId":"`+eval["SessionId"].(string)+`"}`)
	if lexm1Map(again, "AuthenticationResult")["Score"] != auth["Score"] {
		t.Fatalf("evaluation is not deterministic: %v vs %v", again, eval)
	}
	if out := vidOK(t, ts, "EvaluateSession", d+`,"SessionNameOrId":"`+contact("dave", "hello there, it's me")+`"}`); lexm1Map(out, "AuthenticationResult")["Decision"] != "SPEAKER_NOT_ENROLLED" {
		t.Fatalf("dave: %v", out)
	}
	if out := vidOK(t, ts, "EvaluateSession", d+`,"SessionNameOrId":"`+contact("alice", "hi")+`"}`); lexm1Map(out, "FraudDetectionResult")["Decision"] != "NOT_ENOUGH_SPEECH" {
		t.Fatalf("short: %v", out)
	}
	if out := vidFail(t, ts, "EvaluateSession", d+`,"SessionNameOrId":"no-such-contact"}`, http.StatusNotFound); out["ResourceType"] != "SESSION" {
		t.Fatalf("unknown session: %v", out)
	}

	// A speaker enrolled from a fraudster's audio is flagged.
	vidOK(t, ts, "StartSpeakerEnrollmentJob", vidJobBody(domain, "enroll.json", `,"EnrollmentConfig":{"FraudDetectionConfig":{"FraudDetectionAction":"IGNORE"}}`))
	out := vidOK(t, ts, "EvaluateSession", d+`,"SessionNameOrId":"`+contact("bob", "I would like my balance please")+`"}`)
	if fraud := lexm1Map(out, "FraudDetectionResult"); fraud["Decision"] != "HIGH_RISK" || lexm1Map(lexm1Map(fraud, "RiskDetails"), "KnownFraudsterRisk")["GeneratedFraudsterId"] == nil {
		t.Fatalf("bob: %v", out)
	}

	// Opting out drops the enrollment.
	vidOK(t, ts, "OptOutSpeaker", d+`,"SpeakerId":"alice"}`)
	if out := vidOK(t, ts, "EvaluateSession", d+`,"SessionNameOrId":"`+contact("alice", "I would like my balance please")+`"}`); lexm1Map(out, "AuthenticationResult")["Decision"] != "SPEAKER_OPTED_OUT" {
		t.Fatalf("opted out: %v", out)
	}
}

func TestVoiceIDStage1WatchlistsFraudstersAndDomains(t *testing.T) {
	srv, ts := newLexm1TestServer(t)
	domain := vidSetup(t, srv, ts)
	d := `{"DomainId":"` + domain + `"`
	vidOK(t, ts, "StartFraudsterRegistrationJob", vidJobBody(domain, "register.json", ""))
	fid := lexm1List(vidOK(t, ts, "ListFraudsters", d+`}`), "FraudsterSummaries")[0].(map[string]any)["GeneratedFraudsterId"].(string)
	f := d + `,"FraudsterId":"` + fid + `"`

	wl := lexm1Map(vidOK(t, ts, "CreateWatchlist", d+`,"Name":"vip"}`), "Watchlist")["WatchlistId"].(string)
	if out := vidFail(t, ts, "CreateWatchlist", d+`,"Name":"vip"}`, http.StatusConflict); out["__type"] != "ConflictException" {
		t.Fatalf("duplicate watchlist: %v", out)
	}
	vidFail(t, ts, "DisassociateFraudster", f+`,"WatchlistId":"`+lexm1Map(lexm1Map(vidOK(t, ts, "DescribeDomain", d+`}`), "Domain"), "WatchlistDetails")["DefaultWatchlistId"].(string)+`"}`, http.StatusConflict)
	if out := vidOK(t, ts, "AssociateFraudster", f+`,"WatchlistId":"`+wl+`"}`); len(lexm1List(lexm1Map(out, "Fraudster"), "WatchlistIds")) != 2 {
		t.Fatalf("associate: %v", out)
	}
	if out := vidFail(t, ts, "DeleteWatchlist", d+`,"WatchlistId":"`+wl+`"}`, http.StatusConflict); out["ConflictType"] != "CANNOT_DELETE_NON_EMPTY_WATCHLIST" {
		t.Fatalf("delete non-empty watchlist: %v", out)
	}
	vidOK(t, ts, "DisassociateFraudster", f+`,"WatchlistId":"`+wl+`"}`)
	vidOK(t, ts, "UpdateWatchlist", d+`,"WatchlistId":"`+wl+`","Name":"gold","Description":"top"}`)
	if out := vidOK(t, ts, "DescribeWatchlist", d+`,"WatchlistId":"`+wl+`"}`); lexm1Map(out, "Watchlist")["Name"] != "gold" {
		t.Fatalf("UpdateWatchlist: %v", out)
	}
	vidOK(t, ts, "DeleteWatchlist", d+`,"WatchlistId":"`+wl+`"}`)
	if n := len(lexm1List(vidOK(t, ts, "ListWatchlists", d+`}`), "WatchlistSummaries")); n != 1 {
		t.Fatalf("watchlists: %d", n)
	}
	vidOK(t, ts, "DeleteFraudster", f+`}`)
	vidFail(t, ts, "DescribeFraudster", f+`}`, http.StatusNotFound)

	// Speakers: opt-out registers an unseen speaker; delete removes it.
	vidOK(t, ts, "OptOutSpeaker", d+`,"SpeakerId":"newbie"}`)
	sp := lexm1Map(vidOK(t, ts, "DescribeSpeaker", d+`,"SpeakerId":"newbie"}`), "Speaker")
	if sp["Status"] != "OPTED_OUT" {
		t.Fatalf("opt out: %v", sp)
	}
	vidOK(t, ts, "DeleteSpeaker", d+`,"SpeakerId":"`+sp["GeneratedSpeakerId"].(string)+`"}`)
	vidFail(t, ts, "DescribeSpeaker", d+`,"SpeakerId":"newbie"}`, http.StatusNotFound)

	// Key rotation runs, and blocks a second rotation until it completes.
	srv.voiceID.mu.Lock()
	srv.voiceID.delay = time.Hour
	srv.voiceID.mu.Unlock()
	k1, _ := srv.kms.CreateKey("voiceid-2", "ENCRYPT_DECRYPT", "SYMMETRIC_DEFAULT")
	k2, _ := srv.kms.CreateKey("voiceid-3", "ENCRYPT_DECRYPT", "SYMMETRIC_DEFAULT")
	out := vidOK(t, ts, "UpdateDomain", d+`,"Name":"renamed","ServerSideEncryptionConfiguration":{"KmsKeyId":"`+k1.KeyID+`"}}`)
	if lexm1Map(lexm1Map(out, "Domain"), "ServerSideEncryptionUpdateDetails")["UpdateStatus"] != "IN_PROGRESS" {
		t.Fatalf("rotation: %v", out)
	}
	if out := vidFail(t, ts, "UpdateDomain", d+`,"Name":"renamed","ServerSideEncryptionConfiguration":{"KmsKeyId":"`+k2.KeyID+`"}}`, http.StatusConflict); out["ConflictType"] != "DOMAIN_LOCKED_FROM_ENCRYPTION_UPDATES" {
		t.Fatalf("second rotation: %v", out)
	}

	// Tags and deletion.
	arn := `{"ResourceArn":"` + vidDomainArn(domain) + `"`
	vidOK(t, ts, "TagResource", arn+`,"Tags":[{"Key":"x","Value":"1"}]}`)
	vidOK(t, ts, "UntagResource", arn+`,"TagKeys":["a"]}`)
	if tags := lexm1List(vidOK(t, ts, "ListTagsForResource", arn+`}`), "Tags"); len(tags) != 1 {
		t.Fatalf("tags: %v", tags)
	}
	vidFail(t, ts, "TagResource", arn+`,"Tags":[{"Key":"aws:x","Value":"1"}]}`, http.StatusBadRequest)
	vidOK(t, ts, "DeleteDomain", d+`}`)
	vidFail(t, ts, "DescribeDomain", d+`}`, http.StatusNotFound)
	if n := len(lexm1List(vidOK(t, ts, "ListDomains", `{}`), "DomainSummaries")); n != 0 {
		t.Fatalf("domains after delete: %d", n)
	}
}

// TestVoiceIDStage1S3Authorization: Voice ID reads manifests and audio as
// voiceid.amazonaws.com for the caller, so a bucket policy denying either
// refuses the read, exactly as if the object were missing.
func TestVoiceIDStage1S3Authorization(t *testing.T) {
	srv, ts := newLexm1TestServer(t)
	domain := vidSetup(t, srv, ts)
	deny := func(resource string) {
		policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":{"Service":"` + vidServicePrincipal +
			`"},"Action":"s3:GetObject","Resource":"arn:aws:s3:::vid/` + resource + `"}]}`
		if err := srv.s3.SetBucketPolicy("vid", policy); err != nil {
			t.Fatal(err)
		}
	}
	deny("enroll.json")
	job := lexm1Map(vidOK(t, ts, "StartSpeakerEnrollmentJob", vidJobBody(domain, "enroll.json", "")), "Job")
	missing := lexm1Map(vidOK(t, ts, "StartSpeakerEnrollmentJob", vidJobBody(domain, "nope.json", "")), "Job")
	if job["JobStatus"] != "FAILED" || lexm1Map(job, "FailureDetails")["Message"] != "the manifest s3://vid/enroll.json cannot be read" {
		t.Fatalf("denied manifest: %v", job)
	}
	if strings.Replace(lexm1Map(missing, "FailureDetails")["Message"].(string), "nope.json", "enroll.json", 1) != lexm1Map(job, "FailureDetails")["Message"] {
		t.Fatalf("denied and missing manifests differ: %v vs %v", job, missing)
	}

	deny("alice.wav")
	job = lexm1Map(vidOK(t, ts, "StartSpeakerEnrollmentJob", vidJobBody(domain, "enroll.json", "")), "Job")
	msg, _ := lexm1Map(job, "FailureDetails")["Message"].(string)
	if job["JobStatus"] != "COMPLETED_WITH_ERRORS" || !strings.Contains(msg, "1: audio s3://vid/alice.wav cannot be read") ||
		!strings.Contains(msg, "3: audio s3://vid/none.wav cannot be read") {
		t.Fatalf("denied audio: %v", job)
	}
	for _, item := range lexm1List(vidOK(t, ts, "ListSpeakers", `{"DomainId":"`+domain+`"}`), "SpeakerSummaries") {
		if item.(map[string]any)["CustomerSpeakerId"] == "alice" {
			t.Fatal("alice was enrolled from audio Voice ID may not read")
		}
	}
}
