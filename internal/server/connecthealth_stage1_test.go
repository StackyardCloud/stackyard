package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	"github.com/stackyard/stackyard/internal/awsmodels"
)

func chlthDo(t *testing.T, ts *httptest.Server, method, path, body string) (int, map[string]any) {
	t.Helper()
	return cnxDo(t, ts, "health-agent", method, path, body, nil)
}

func chlthOK(t *testing.T, ts *httptest.Server, want int, method, path, body string) map[string]any {
	t.Helper()
	status, out := chlthDo(t, ts, method, path, body)
	if status != want {
		t.Fatalf("%s %s: want %d, got %d %v", method, path, want, status, out)
	}
	return out
}

func chlthFail(t *testing.T, ts *httptest.Server, method, path, body string, want int) {
	t.Helper()
	status, out := chlthDo(t, ts, method, path, body)
	if status != want || out["message"] == nil {
		t.Fatalf("%s %s: want %d, got %d %v", method, path, want, status, out)
	}
}

// Connect Health signs health-agent; AWS Health (signed health) keeps its
// traffic, and so do services sharing /domains and /tags paths.
func TestConnectHealthStage0CatalogAndRouting(t *testing.T) {
	ccmpCatalogCheck(t, "connecthealth", connectHealthOperations, awsmodels.ConnectHealthModel(), func(n string) bool {
		return chlthHandlers[n] != nil || n == chlthScribeOp
	})
	_, ts := newConnectTestServer(t)
	chlthOK(t, ts, http.StatusOK, http.MethodGet, "/domain", "")
	chlthFail(t, ts, http.MethodGet, "/domain?maxResults=x", "", http.StatusBadRequest)
	chlthFail(t, ts, http.MethodPost, "/domain", `{}`, http.StatusBadRequest)
	chlthFail(t, ts, http.MethodGet, "/nope", "", http.StatusNotFound)

	resp := healthRequest(t, ts, "DescribeEvents", `{}`)
	data := mustBody(t, resp)
	out := map[string]any{}
	if err := json.Unmarshal(data, &out); err != nil || resp.StatusCode != http.StatusOK || out["events"] == nil {
		t.Fatalf("AWS Health DescribeEvents: %d %s", resp.StatusCode, data)
	}
	if status, out := cnxDo(t, ts, "cases", http.MethodPost, "/domains-list", "", nil); status != http.StatusOK || out["domains"] == nil {
		t.Fatalf("cases: %d %v", status, out)
	}
}

func chlthFrame(t *testing.T, eventType string, payload []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	msg := eventstream.Message{Payload: payload}
	msg.Headers.Set(":message-type", eventstream.StringValue("event"))
	msg.Headers.Set(":event-type", eventstream.StringValue(eventType))
	if err := eventstream.NewEncoder().Encode(&buf, msg); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func chlthScribeCall(t *testing.T, ts *httptest.Server, domain, sub, session string, body []byte) (*http.Response, []eventstream.Message) {
	t.Helper()
	resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/medical-scribe-stream/", body, map[string]string{
		"Content-Type":                     "application/vnd.amazon.eventstream",
		"x-amzn-medscribe-session-id":      session,
		"x-amzn-medscribe-domain-id":       domain,
		"x-amzn-medscribe-subscription-id": sub,
		"x-amzn-medscribe-language-code":   "en-US",
		"x-amzn-medscribe-sample-rate":     "16000",
		"x-amzn-medscribe-media-encoding":  "pcm",
	}, "health-agent")
	data := mustBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		return resp, nil
	}
	events, err := brtReadEvents(data)
	if err != nil {
		t.Fatal(err)
	}
	return resp, events
}

func TestConnectHealthStage1Domains(t *testing.T) {
	_, ts := newConnectTestServer(t)
	dom := chlthOK(t, ts, http.StatusCreated, http.MethodPost, "/domain", `{"name":"clinic","kmsKeyArn":"arn:aws:kms:us-east-1:123456789012:key/abc-1","tags":{"env":"test"}}`)
	d := dom["domainId"].(string)
	if dom["encryptionContext"].(map[string]any)["encryptionType"] != "CUSTOMER_MANAGED_KEY" || dom["status"] != "ACTIVE" {
		t.Fatalf("create domain: %v", dom)
	}
	if g := chlthOK(t, ts, http.StatusOK, http.MethodGet, "/domain/"+d, ""); g["tags"].(map[string]any)["env"] != "test" {
		t.Fatalf("get domain: %v", g)
	}

	// Subscriptions toggle; same-state transitions conflict.
	sub := chlthOK(t, ts, http.StatusCreated, http.MethodPost, "/domains/"+d+"/subscriptions", "")
	s := sub["subscriptionId"].(string)
	subPath := "/domains/" + d + "/subscriptions/" + s
	chlthFail(t, ts, http.MethodPost, subPath+"/activate", "", http.StatusConflict)
	if o := chlthOK(t, ts, http.StatusOK, http.MethodPost, subPath+"/deactivate", "")["subscription"].(map[string]any); o["status"] != "INACTIVE" || o["deactivatedAt"] == nil {
		t.Fatalf("deactivate: %v", o)
	}

	// The scribe stream needs an active subscription.
	session := "11111111-2222-4333-8444-555555555555"
	cfg, _ := json.Marshal(map[string]any{"postStreamActionSettings": map[string]any{
		"outputS3Uri": "s3://clinic-notes/out", "clinicalNoteGenerationSettings": map[string]any{"noteTemplateSettings": map[string]any{"managedTemplate": map[string]any{"templateType": "GIRPP"}}},
		"medicalCodeGenerationSettings": map[string]any{"enabled": true}},
		"encounterContext": map[string]any{"unstructuredContext": "follow-up"}})
	audio, _ := json.Marshal(map[string]any{"audioChunk": base64.StdEncoding.EncodeToString(make([]byte, 32000))})
	stream := append(append(append(chlthFrame(t, "configurationEvent", cfg), chlthFrame(t, "audioEvent", audio)...),
		chlthFrame(t, "binaryAudioEvent", make([]byte, 16000))...), chlthFrame(t, "sessionControlEvent", []byte(`{"type":"END_OF_SESSION"}`))...)
	if resp, _ := chlthScribeCall(t, ts, d, s, session, stream); resp.StatusCode != http.StatusConflict {
		t.Fatalf("inactive subscription: %d", resp.StatusCode)
	}
	chlthOK(t, ts, http.StatusOK, http.MethodPost, subPath+"/activate", "")
	if resp, _ := chlthScribeCall(t, ts, d, s, session, chlthFrame(t, "audioEvent", audio)); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("stream without configuration: %d", resp.StatusCode)
	}
	resp, events := chlthScribeCall(t, ts, d, s, session, stream)
	if resp.StatusCode != http.StatusOK || len(events) != 2 || resp.Header.Get("x-amzn-medscribe-session-id") != session {
		t.Fatalf("stream: %d %d", resp.StatusCode, len(events))
	}
	seg := map[string]any{}
	_ = json.Unmarshal(events[1].Payload, &seg)
	if ts := seg["transcriptSegment"].(map[string]any); ts["audioBeginOffset"] != 1.0 || ts["audioEndOffset"] != 1.5 {
		t.Fatalf("segment timing: %v", seg)
	}
	if again, _ := chlthScribeCall(t, ts, d, s, session, stream); again.StatusCode != http.StatusConflict {
		t.Fatalf("reused session id: %d", again.StatusCode)
	}
	sesPath := fmt.Sprintf("/medical-scribe-stream/domain/%s/subscription/%s/session/%s", d, s, session)
	time.Sleep(chlthStep)
	det := chlthOK(t, ts, http.StatusOK, http.MethodGet, sesPath, "")["medicalScribeListeningSessionDetails"].(map[string]any)
	res := det["postStreamActionResult"].(map[string]any)
	if det["streamStatus"] != "COMPLETED" || det["encounterContextProvided"] != true ||
		res["clinicalNoteGenerationResult"].(map[string]any)["noteResult"].(map[string]any)["outputLocation"] != "s3://clinic-notes/out/"+session+"/clinical-note.json" ||
		res["medicalCodeGenerationResult"] == nil {
		t.Fatalf("session: %v", det)
	}

	// Feedback refers to a real artifact.
	chlthOK(t, ts, http.StatusAccepted, http.MethodPost, "/domain/"+d+"/feedback", fmt.Sprintf(`{"artifactSourceId":%q,"artifactType":"CLINICAL_DOC","signedArtifactS3Uri":"s3://clinic-notes/signed.json"}`, session))
	chlthFail(t, ts, http.MethodPost, "/domain/"+d+"/feedback", `{"artifactSourceId":"99999999-2222-4333-8444-555555555555","artifactType":"CLINICAL_DOC","signedArtifactS3Uri":"s3://clinic-notes/signed.json"}`, http.StatusNotFound)

	// Datasets and jobs move through their states.
	ds := chlthOK(t, ts, http.StatusCreated, http.MethodPost, "/domains/"+d+"/datasets", `{"name":"codes","config":{"medicalCoding":{"s3InputPath":"s3://clinic-in/x","s3OutputPath":"s3://clinic-out/x"}}}`)
	dsID := ds["datasetId"].(string)
	if ds["status"] != "CREATING" {
		t.Fatalf("new dataset: %v", ds)
	}
	job := fmt.Sprintf(`{"text":"Patient has a cough.","outputDataConfig":{"s3OutputPath":"s3://clinic-out/jobs"},"datasetId":%q}`, dsID)
	chlthFail(t, ts, http.MethodPost, "/domain/"+d+"/medical-coding-job", job, http.StatusConflict)
	time.Sleep(chlthStep)
	if g := chlthOK(t, ts, http.StatusOK, http.MethodGet, "/domains/"+d+"/datasets/"+dsID, ""); g["status"] != "ACTIVE" || g["artifacts"] == nil {
		t.Fatalf("dataset: %v", g)
	}
	jobID := chlthOK(t, ts, http.StatusOK, http.MethodPost, "/domain/"+d+"/medical-coding-job", job)["jobId"].(string)
	insights := chlthOK(t, ts, http.StatusOK, http.MethodPost, "/domain/"+d+"/patient-insights-job", `{"patientContext":{"patientId":"p1"},"insightsContext":{"insightsType":"PRE_VISIT"},
		"encounterContext":{"encounterReason":"checkup"},"userContext":{"role":"CLINICIAN","userId":"u1"},
		"inputDataConfig":{"fhirServer":{"fhirEndpoint":"https://fhir.example.com","oauthToken":"secret"}},"outputDataConfig":{"s3OutputPath":"s3://clinic-out/insights"}}`)["jobId"].(string)
	chlthFail(t, ts, http.MethodPost, "/domain/"+d+"/patient-insights-job", `{"patientContext":{"patientId":"p1"},"insightsContext":{"insightsType":"PRE_VISIT"},
		"encounterContext":{"encounterReason":"checkup"},"userContext":{"role":"CLINICIAN","userId":"u1"},"inputDataConfig":{},"outputDataConfig":{"s3OutputPath":"s3://clinic-out/insights"}}`, http.StatusBadRequest)
	if g := chlthOK(t, ts, http.StatusOK, http.MethodGet, "/domain/"+d+"/medical-coding-job/"+jobID, ""); g["jobStatus"] != "SUBMITTED" {
		t.Fatalf("new job: %v", g)
	}
	time.Sleep(2 * chlthStep)
	if g := chlthOK(t, ts, http.StatusOK, http.MethodGet, "/domain/"+d+"/medical-coding-job/"+jobID, ""); g["jobStatus"] != "SUCCEEDED" || g["medicalCodingOutput"] == nil {
		t.Fatalf("finished job: %v", g)
	}
	pi := chlthOK(t, ts, http.StatusOK, http.MethodGet, "/domain/"+d+"/patient-insights-job/"+insights, "")
	if pi["inputDataConfig"].(map[string]any)["fhirServer"].(map[string]any)["oauthToken"] != nil {
		t.Fatalf("OAuth token returned: %v", pi)
	}
	chlthFail(t, ts, http.MethodGet, "/domain/"+d+"/medical-coding-job/"+insights, "", http.StatusNotFound)

	// Tags on domains and subscriptions.
	tagPath := "/tags/" + url.PathEscape(sub["arn"].(string))
	chlthOK(t, ts, http.StatusNoContent, http.MethodPost, tagPath, `{"tags":{"a":"1"}}`)
	chlthOK(t, ts, http.StatusNoContent, http.MethodDelete, tagPath+"?tagKeys=a", "")
	if tags := chlthOK(t, ts, http.StatusOK, http.MethodGet, tagPath, "")["tags"].(map[string]any); len(tags) != 0 {
		t.Fatalf("tags: %v", tags)
	}

	// Deletes are asynchronous.
	if o := chlthOK(t, ts, http.StatusAccepted, http.MethodDelete, "/domains/"+d+"/datasets/"+dsID, ""); o["status"] != "DELETING" {
		t.Fatalf("delete dataset: %v", o)
	}
	if l := chlthOK(t, ts, http.StatusOK, http.MethodGet, "/domains/"+d+"/datasets?maxResults=5", "")["items"].([]any); len(l) != 1 {
		t.Fatalf("deleting dataset listed: %v", l)
	}
	if o := chlthOK(t, ts, http.StatusOK, http.MethodDelete, "/domain/"+d, ""); o["status"] != "DELETING" {
		t.Fatalf("delete domain: %v", o)
	}
	chlthFail(t, ts, http.MethodPost, "/domains/"+d+"/subscriptions", "", http.StatusConflict)
	time.Sleep(chlthStep)
	chlthFail(t, ts, http.MethodGet, "/domain/"+d, "", http.StatusNotFound)
	if l := chlthOK(t, ts, http.StatusOK, http.MethodGet, "/domain", "")["domains"].([]any); len(l) != 0 {
		t.Fatalf("domains: %v", l)
	}
}
