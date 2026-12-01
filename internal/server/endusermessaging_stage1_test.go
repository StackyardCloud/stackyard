package server

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

func eumCall(t *testing.T, ts *httptest.Server, method, path, body string) (int, map[string]any) {
	t.Helper()
	return msgREST(t, ts, "end-user-messaging", method, path, body)
}

func eumOK(t *testing.T, ts *httptest.Server, method, path, body string) map[string]any {
	t.Helper()
	status, out := eumCall(t, ts, method, path, body)
	if status != http.StatusOK {
		t.Fatalf("%s %s: %d %v", method, path, status, out)
	}
	return out
}

func eumFail(t *testing.T, ts *httptest.Server, want int, method, path, body string) map[string]any {
	t.Helper()
	status, out := eumCall(t, ts, method, path, body)
	if status != want {
		t.Fatalf("%s %s: want %d, got %d %v", method, path, want, status, out)
	}
	return out
}

var eumTestPNG = base64.StdEncoding.EncodeToString(append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 32)...))

func TestEndUserMessagingStage0Routing(t *testing.T) {
	_, ts := newMessagingTestServer(t)
	model := awsmodels.EndUserMessagingModel()
	if len(eumOperations) != len(model.Operations) || len(eumHandlers) != len(eumOperations) {
		t.Fatalf("catalog %d, model %d, handlers %d", len(eumOperations), len(model.Operations), len(eumHandlers))
	}
	for _, op := range eumOperations {
		if _, ok := model.Operations[op.Name]; !ok || eumHandlers[op.Name] == nil {
			t.Errorf("%s is not in the model or has no handler", op.Name)
		}
	}
	eumOK(t, ts, http.MethodGet, "/v1/brand-profiles", "")
	// SMS Voice v2, Pinpoint SMS Voice, Social Messaging and Pinpoint keep their traffic.
	resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte(`{}`), map[string]string{
		"Content-Type": "application/x-amz-json-1.0", "X-Amz-Target": "PinpointSMSVoiceV2.DescribeRegistrations",
	}, "sms-voice")
	if out := msgDecode(t, resp); resp.StatusCode != http.StatusOK || out["Registrations"] == nil {
		t.Fatalf("SMS Voice v2 DescribeRegistrations: %d %v", resp.StatusCode, out)
	}
	if status, out := msgREST(t, ts, "sms-voice", http.MethodGet, "/v1/sms-voice/configuration-sets", ""); status != http.StatusOK || out["ConfigurationSets"] == nil {
		t.Fatalf("Pinpoint SMS Voice: %d %v", status, out)
	}
	if status, out := msgREST(t, ts, "social-messaging", http.MethodGet, "/v1/whatsapp/waba/list", ""); status != http.StatusOK || out["linkedAccounts"] == nil {
		t.Fatalf("Social Messaging: %d %v", status, out)
	}
	if status, out := msgREST(t, ts, "mobiletargeting", http.MethodGet, "/v1/apps", ""); status != http.StatusOK || out["Item"] == nil {
		t.Fatalf("Pinpoint GetApps: %d %v", status, out)
	}
	if status, _ := msgREST(t, ts, "sms-voice", http.MethodGet, "/v1/brand-profiles", ""); status == http.StatusOK {
		t.Fatalf("sms-voice signed /v1/brand-profiles was served")
	}
	eumFail(t, ts, http.StatusBadRequest, http.MethodGet, "/v1/jobs?maxResults=0", "")
	// Errors carry X-Amzn-ErrorType and a JSON message.
	resp = signedRequestWithService(t, http.MethodGet, ts.URL+"/v1/jobs/job-missing", nil, nil, "end-user-messaging")
	var errBody map[string]any
	if err := json.Unmarshal(mustBody(t, resp), &errBody); err != nil || resp.StatusCode != http.StatusNotFound ||
		resp.Header.Get("X-Amzn-ErrorType") != "ResourceNotFoundException" || errBody["resourceId"] != "job-missing" || errBody["message"] == nil {
		t.Fatalf("missing job: %d %v %v", resp.StatusCode, errBody, err)
	}
}

func TestEndUserMessagingStage1BrandProfiles(t *testing.T) {
	srv, ts := newMessagingTestServer(t)
	eumJobTime = 0
	t.Cleanup(func() { eumJobTime = time.Second })
	bp := eumOK(t, ts, http.MethodPost, "/v1/brand-profiles", `{"brandProfileName":"acme","deletionProtectionEnabled":true,"tags":[{"key":"team","value":"a"}]}`)
	id := bp["brandProfileId"].(string)
	if bp["status"] != "ACTIVE" || bp["attributesCreated"] != float64(0) {
		t.Fatalf("CreateBrandProfile: %v", bp)
	}
	if out := eumFail(t, ts, http.StatusConflict, http.MethodPost, "/v1/brand-profiles", `{"brandProfileName":"acme"}`); out["resourceType"] != "BrandProfile" {
		t.Fatalf("duplicate name: %v", out)
	}
	// Greedy ARN path.
	if got := eumOK(t, ts, http.MethodGet, "/v1/brand-profiles/"+bp["brandProfileArn"].(string), ""); got["brandProfileId"] != id {
		t.Fatalf("get by ARN: %v", got)
	}

	// Attributes: TEXT takes a value; IMAGE a PNG/JPEG/GIF attachment.
	eumFail(t, ts, http.StatusBadRequest, http.MethodPost, "/v1/brand-profiles/"+id+"/attributes", `{"attributes":[{"attributeName":"logo","attributeType":"IMAGE","attachmentBody":"`+base64.StdEncoding.EncodeToString([]byte("<html>"))+`"}]}`)
	eumFail(t, ts, http.StatusBadRequest, http.MethodPost, "/v1/brand-profiles/"+id+"/attributes", `{"attributes":[{"attributeName":"name","attributeType":"TEXT"}]}`)
	created := eumOK(t, ts, http.MethodPost, "/v1/brand-profiles/"+id+"/attributes", `{"attributes":[{"attributeName":"name","attributeType":"TEXT","attributeValue":"Acme"},{"attributeName":"logo","attributeType":"IMAGE","attachmentBody":"`+eumTestPNG+`"}]}`)
	logoURL := created["attributes"].([]any)[1].(map[string]any)["mediaDownloadUrl"].(string)
	resp, err := http.Get(logoURL)
	if err != nil {
		t.Fatal(err)
	}
	media, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.Header.Get("Content-Type") != "image/png" || resp.Header.Get("X-Content-Type-Options") != "nosniff" || !strings.HasPrefix(string(media), "\x89PNG") {
		t.Fatalf("media download: %s %q", resp.Header.Get("Content-Type"), media)
	}
	eumFail(t, ts, http.StatusConflict, http.MethodPost, "/v1/brand-profiles/"+id+"/attributes", `{"attributes":[{"attributeName":"name","attributeType":"TEXT","attributeValue":"x"}]}`)
	eumFail(t, ts, http.StatusBadRequest, http.MethodPut, "/v1/brand-profiles/"+id+"/attributes/name", `{"attachmentBody":"`+eumTestPNG+`"}`)
	if got := eumOK(t, ts, http.MethodPut, "/v1/brand-profiles/"+id+"/attributes/name", `{"attributeValue":"Acme Inc"}`); got["attributeValue"] != "Acme Inc" {
		t.Fatalf("UpdateBrandProfileAttribute: %v", got)
	}
	if list := eumOK(t, ts, http.MethodGet, "/v1/brand-profiles/"+id+"/attributes", "")["brandProfileAttributes"].([]any); len(list) != 2 {
		t.Fatalf("attributes: %v", list)
	}

	// Registrations are created in SMS Voice v2.
	res := eumOK(t, ts, http.MethodPost, "/v1/brand-profiles/"+id+"/create-registrations", `{"registrationTypes":["US_TEN_DLC_BRAND_REGISTRATION"]}`)["results"].([]any)[0].(map[string]any)
	regID := res["resourceIdentifier"].(string)
	if _, typ, _, ok := srv.eumSMSRegistration(regID); !ok || typ != "US_TEN_DLC_BRAND_REGISTRATION" {
		t.Fatalf("registration not in SMS Voice v2: %s", regID)
	}
	job := eumOK(t, ts, http.MethodGet, "/v1/jobs/"+res["jobId"].(string), "")
	if job["status"] != "SUCCESS" || job["brandProfileId"] != id {
		t.Fatalf("job: %v", job)
	}
	eumFail(t, ts, http.StatusNotFound, http.MethodPost, "/v1/brand-profiles/"+id+"/update-registrations", `{"registrationIds":["reg-missing"]}`)
	eumOK(t, ts, http.MethodPost, "/v1/brand-profiles/"+id+"/update-registrations", `{"registrationIds":["reg-000001"]}`)
	if regs := eumOK(t, ts, http.MethodGet, "/v1/brand-profiles/"+id+"/registrations", "")["registrationAssociations"].([]any); len(regs) != 2 {
		t.Fatalf("registrations: %v", regs)
	}
	if jobs := eumOK(t, ts, http.MethodGet, "/v1/jobs?brandProfileId="+id+"&operationType=CreateRegistrationsFromBrandProfile", "")["jobs"].([]any); len(jobs) != 1 {
		t.Fatalf("jobs filter: %v", jobs)
	}

	// Brand profiles from registrations import its attributes.
	from := eumOK(t, ts, http.MethodPost, "/v1/brand-profiles/create-from-registration", `{"registrationId":"reg-000001","brandProfileName":"imported"}`)["results"].([]any)[0].(map[string]any)
	imported := from["resourceIdentifier"].(string)
	if got := eumOK(t, ts, http.MethodGet, "/v1/brand-profiles/"+imported+"/attributes/iso-country-code", ""); got["attributeValue"] != "US" {
		t.Fatalf("imported attribute: %v", got)
	}
	eumFail(t, ts, http.StatusNotFound, http.MethodPost, "/v1/brand-profiles/create-from-registration", `{"registrationId":"reg-none","brandProfileName":"x"}`)

	// Deletion protection, then delete.
	eumFail(t, ts, http.StatusConflict, http.MethodDelete, "/v1/brand-profiles/"+id, "")
	eumOK(t, ts, http.MethodPut, "/v1/brand-profiles/"+id, `{"deletionProtectionEnabled":false}`)
	eumOK(t, ts, http.MethodDelete, "/v1/brand-profiles/"+id, "")
	eumFail(t, ts, http.StatusNotFound, http.MethodGet, "/v1/brand-profiles/"+id, "")
	if status, _ := http.Get(logoURL); status.StatusCode != http.StatusNotFound {
		t.Fatalf("media of a deleted profile: %d", status.StatusCode)
	}
}

func TestEndUserMessagingStage1NotifyCodes(t *testing.T) {
	_, ts := newMessagingTestServer(t)
	cfg := eumOK(t, ts, http.MethodPost, "/v1/notify-code-configurations", `{"notifyCodeConfigurationName":"otp","codeConfigurationParameters":{"codeType":"ALPHA","codeLength":5,"maxAttempts":2},"tags":[{"key":"a","value":"b"}]}`)["notifyCodeConfiguration"].(map[string]any)
	cfgID := cfg["notifyCodeConfigurationId"].(string)
	if params := cfg["codeConfigurationParameters"].(map[string]any); params["validityPeriodMinutes"] != float64(10) || params["codeType"] != "ALPHA" {
		t.Fatalf("defaults: %v", params)
	}
	eumOK(t, ts, http.MethodPut, "/v1/notify-code-configurations/"+cfgID, `{"channelParameters":{"whatsApp":{"whatsAppTemplateName":"stackyard-template","languageCode":"en"}}}`)

	send := func(body string) map[string]any {
		return eumOK(t, ts, http.MethodPost, "/v1/notify-code-verifications/send", body)
	}
	eumFail(t, ts, http.StatusNotFound, http.MethodPost, "/v1/notify-code-verifications/send", `{"channel":"TEXT","destinationIdentity":"+12065550111","originationIdentity":"pn-missing"}`)
	eumFail(t, ts, http.StatusBadRequest, http.MethodPost, "/v1/notify-code-verifications/send", `{"channel":"VOICE","destinationIdentity":"+12065550111","originationIdentity":"STACKYARD"}`)
	eumFail(t, ts, http.StatusNotFound, http.MethodPost, "/v1/notify-code-verifications/send", `{"channel":"TEXT","destinationIdentity":"+12065550111","originationIdentity":"pn-000001","configurationSetName":"nope"}`)
	eumFail(t, ts, http.StatusBadRequest, http.MethodPost, "/v1/notify-code-verifications/send", `{"channel":"TEXT","destinationIdentity":"2065550111","originationIdentity":"pn-000001"}`)
	v := send(`{"channel":"TEXT","destinationIdentity":"+12065550111","originationIdentity":"pn-000001","notifyCodeConfiguration":"` + cfgID + `","referenceId":"login"}`)
	code := eumCode(v["verificationId"].(string), "ALPHA", 5)
	validate := func(c string) string {
		return eumOK(t, ts, http.MethodPost, "/v1/notify-code-verifications/validate", `{"destinationIdentity":"+12065550111","referenceId":"login","code":"`+c+`"}`)["status"].(string)
	}
	if validate("ZZZZ9") != "INVALID" || validate(code) != "VALID" || validate(code) != "INVALID" {
		t.Fatalf("validation sequence for %s", code)
	}
	// maxAttempts 2: two wrong codes exhaust the verification.
	v = send(`{"channel":"TEXT","destinationIdentity":"+12065550111","originationIdentity":"STACKYARD","notifyCodeConfiguration":"` + cfg["notifyCodeConfigurationArn"].(string) + `","referenceId":"login"}`)
	code = eumCode(v["verificationId"].(string), "ALPHA", 5)
	if validate("AAAAA") != "INVALID" || validate("BBBBB") != "INVALID" || validate(code) != "INVALID" {
		t.Fatalf("attempts not enforced")
	}
	// WhatsApp goes through a Social Messaging phone number and template.
	send(`{"channel":"WHATSAPP","destinationIdentity":"+12065550111","originationIdentity":"phone-000001","notifyCodeConfiguration":"` + cfgID + `"}`)
	eumFail(t, ts, http.StatusNotFound, http.MethodPost, "/v1/notify-code-verifications/send", `{"channel":"WHATSAPP","destinationIdentity":"+12065550111","originationIdentity":"phone-000001","overrideChannelParameters":{"whatsApp":{"whatsAppTemplateName":"missing"}}}`)

	eumOK(t, ts, http.MethodPut, "/v1/notify-code-configurations/"+cfgID, `{"deletionProtectionEnabled":true}`)
	eumFail(t, ts, http.StatusConflict, http.MethodDelete, "/v1/notify-code-configurations/"+cfgID, "")
	arn := strings.ReplaceAll(cfg["notifyCodeConfigurationArn"].(string), "/", "%2F")
	eumOK(t, ts, http.MethodPost, "/v1/tags/"+arn, `{"tags":[{"key":"env","value":"dev"}]}`)
	eumOK(t, ts, http.MethodDelete, "/v1/tags/"+arn+"?tagKeys=a", "")
	if tags := eumOK(t, ts, http.MethodGet, "/v1/tags/"+arn, "")["tags"].([]any); len(tags) != 1 || tags[0].(map[string]any)["key"] != "env" {
		t.Fatalf("tags: %v", tags)
	}
	if list := eumOK(t, ts, http.MethodGet, "/v1/notify-code-configurations", "")["notifyCodeConfigurations"].([]any); len(list) != 1 {
		t.Fatalf("configs: %v", list)
	}
}
