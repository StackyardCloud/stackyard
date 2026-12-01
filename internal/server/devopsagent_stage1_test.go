package server

import (
	"archive/zip"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
)

var dvoaApprovalRe = regexp.MustCompile(`"approvalId":"([0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12})"`)

func dvoaAdvance(srv *Server, d time.Duration) {
	srv.devOpsAgent.mu.Lock()
	srv.devOpsAgent.skew += d
	srv.devOpsAgent.mu.Unlock()
}

func dvoaNewSpace(t *testing.T, ts *httptest.Server) string {
	t.Helper()
	out := dvoaOK(t, ts, http.MethodPost, "/v1/agentspaces", `{"name":"payments","description":"Payments on-call","tags":{"team":"payments"}}`)
	return out["agentSpace"].(map[string]any)["agentSpaceId"].(string)
}

func dvoaJSON(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func dvoaTestCert(t *testing.T, notAfter time.Time) string {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "internal.example.com"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: notAfter}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestDevOpsAgentStage1AgentSpacesAndTags(t *testing.T) {
	_, ts := newDvoaTestServer(t)
	id := dvoaNewSpace(t, ts)
	got := dvoaOK(t, ts, http.MethodGet, "/v1/agentspaces/"+id+"?includedData=METADATA_ONLY", "")
	if sp := got["agentSpace"].(map[string]any); sp["description"] != nil || sp["name"] != "payments" {
		t.Fatalf("metadata only: %v", sp)
	}
	dvoaOK(t, ts, http.MethodPatch, "/v1/agentspaces/"+id, `{"description":"updated","preferences":{"elevatedActionsEnabled":true}}`)
	list := dvoaOK(t, ts, http.MethodPost, "/v1/agentspaces/list?includedData=ALL_DATA", "")
	if sp := list["agentSpaces"].([]any)[0].(map[string]any); sp["description"] != "updated" {
		t.Fatalf("list: %v", sp)
	}
	arn := url.PathEscape(dvoaSpaceArn(id))
	dvoaOK(t, ts, http.MethodPost, "/tags/"+arn, `{"tags":{"env":"prod"}}`)
	dvoaOK(t, ts, http.MethodDelete, "/tags/"+arn+"?tagKeys=team", "")
	if tags := dvoaOK(t, ts, http.MethodGet, "/tags/"+arn, "")["tags"].(map[string]any); len(tags) != 1 || tags["env"] != "prod" {
		t.Fatalf("tags: %v", tags)
	}
	if code := dvoaFail(t, ts, http.MethodPost, "/tags/"+url.PathEscape(dvoaSpaceArn("nope")), `{"tags":{"a":"b"}}`, http.StatusNotFound); code != "ResourceNotFoundException" {
		t.Fatal(code)
	}
	goals := dvoaOK(t, ts, http.MethodPost, "/backlog/agent-space/"+id+"/goals/list", `{}`)["goals"].([]any)
	if len(goals) != 1 || goals[0].(map[string]any)["goalType"] != "ONCALL_REPORT" {
		t.Fatalf("goals: %v", goals)
	}
	dvoaOK(t, ts, http.MethodDelete, "/v1/agentspaces/"+id, "")
	dvoaFail(t, ts, http.MethodGet, "/v1/agentspaces/"+id, "", http.StatusNotFound)
}

func TestDevOpsAgentStage1ServicesNeverReturnSecrets(t *testing.T) {
	_, ts := newDvoaTestServer(t)
	space := dvoaNewSpace(t, ts)
	reg := dvoaOK(t, ts, http.MethodPost, "/v1/register/mcpserver", `{"serviceDetails":{"mcpserver":{"name":"ops-mcp","endpoint":"https://mcp.example.com",
		"authorizationConfig":{"oAuth3LO":{"clientId":"client-1","clientSecret":"very-secret-value","returnToEndpoint":"https://space1.aidevops.global.app.aws",
		"authorizationUrl":"https://idp.example.com/authorize","exchangeUrl":"https://idp.example.com/token"}}}}}`)
	svc := reg["serviceId"].(string)
	if step := reg["additionalStep"].(map[string]any)["oauth"].(map[string]any); !strings.HasPrefix(step["authorizationUrl"].(string), "https://idp.example.com/authorize?state=") {
		t.Fatalf("additional step: %v", step)
	}
	key := dvoaOK(t, ts, http.MethodPost, "/v1/register/remoteagent", `{"serviceDetails":{"remoteagent":{"name":"helper","endpoint":"https://agent.example.com",
		"authorizationConfig":{"apiKey":{"apiKeyName":"k","apiKeyValue":"api-key-secret-value","apiKeyHeader":"X-Api-Key"}}}}}`)
	for _, path := range []string{"/v1/services/" + svc, "/v1/services/" + key["serviceId"].(string)} {
		out := dvoaOK(t, ts, http.MethodGet, path, "")
		if s := dvoaJSON(out); strings.Contains(s, "secret-value") || strings.Contains(s, "client-1") {
			t.Fatalf("secret returned: %s", s)
		}
	}
	if s := dvoaJSON(dvoaOK(t, ts, http.MethodPost, "/v1/services/list", "")); strings.Contains(s, "secret-value") || !strings.Contains(s, `"apiKeyHeader":"X-Api-Key"`) {
		t.Fatalf("list: %s", s)
	}
	if code := dvoaFail(t, ts, http.MethodPost, "/v1/register/gitlab", `{"serviceDetails":{"mcpserver":{"name":"x","endpoint":"https://x","authorizationConfig":{"authorizationDiscovery":{"returnToEndpoint":"https://x"}}}}}`, http.StatusBadRequest); code != "ValidationException" {
		t.Fatal(code)
	}

	// An association pins the service; a wrong configuration kind is refused.
	dvoaFail(t, ts, http.MethodPost, "/v1/agentspaces/"+space+"/associations", `{"serviceId":"`+svc+`","configuration":{"gitlab":{"projectId":"1","projectPath":"a/b"}}}`, http.StatusBadRequest)
	assoc := dvoaOK(t, ts, http.MethodPost, "/v1/agentspaces/"+space+"/associations", `{"serviceId":"`+svc+`","configuration":{"mcpserver":{"tools":["query_logs"]}}}`)
	if code := dvoaFail(t, ts, http.MethodDelete, "/v1/services/"+svc, "", http.StatusConflict); code != "ConflictException" {
		t.Fatal(code)
	}
	assocID := assoc["association"].(map[string]any)["associationId"].(string)
	dvoaOK(t, ts, http.MethodDelete, "/v1/agentspaces/"+space+"/associations/"+assocID, "")
	dvoaOK(t, ts, http.MethodDelete, "/v1/services/"+svc, "")
	dvoaFail(t, ts, http.MethodGet, "/v1/services/"+svc, "", http.StatusNotFound)
}

func TestDevOpsAgentStage1WebhookSecretOnlyOnCreate(t *testing.T) {
	_, ts := newDvoaTestServer(t)
	space := dvoaNewSpace(t, ts)
	reg := dvoaOK(t, ts, http.MethodPost, "/v1/register/eventChannel", `{"serviceDetails":{"eventChannel":{"type":"webhook"}}}`)
	path := "/v1/agentspaces/" + space + "/associations"
	created := dvoaOK(t, ts, http.MethodPost, path, `{"serviceId":"`+reg["serviceId"].(string)+`","configuration":{"eventChannel":{}}}`)
	hook := created["webhook"].(map[string]any)
	secret, _ := hook["webhookSecret"].(string)
	if len(secret) != 64 || hook["webhookType"] != "hmac" || !strings.HasPrefix(hook["webhookUrl"].(string), "https://") {
		t.Fatalf("webhook: %v", hook)
	}
	id := created["association"].(map[string]any)["associationId"].(string)
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, path + "/" + id, ""},
		{http.MethodPost, path + "/list", ""},
		{http.MethodPost, path + "/" + id + "/webhooks/list", ""},
		{http.MethodPatch, path + "/" + id, `{"configuration":{"eventChannel":{}}}`},
	} {
		out := dvoaOK(t, ts, c.method, c.path, c.body)
		if s := dvoaJSON(out); strings.Contains(s, secret) || strings.Contains(s, "webhookSecret") {
			t.Fatalf("%s %s returned the secret: %s", c.method, c.path, s)
		}
	}
	hooks := dvoaOK(t, ts, http.MethodPost, path+"/"+id+"/webhooks/list", "")["webhooks"].([]any)
	if len(hooks) != 1 || hooks[0].(map[string]any)["webhookId"] != hook["webhookId"] {
		t.Fatalf("webhooks: %v", hooks)
	}
	// A second association gets a different secret.
	other := dvoaOK(t, ts, http.MethodPost, "/v1/register/eventChannel", `{"serviceDetails":{"eventChannel":{}}}`)
	again := dvoaOK(t, ts, http.MethodPost, path, `{"serviceId":"`+other["serviceId"].(string)+`","configuration":{"eventChannel":{}}}`)
	if again["webhook"].(map[string]any)["webhookSecret"] == secret {
		t.Fatal("webhook secrets repeat")
	}
}

func TestDevOpsAgentStage1ValidateAwsAssociationsChecksIAM(t *testing.T) {
	srv, ts := newDvoaTestServer(t)
	space := dvoaNewSpace(t, ts)
	path := "/v1/agentspaces/" + space + "/associations"
	role := "arn:aws:iam::123456789012:role/devops-agent-monitor"
	created := dvoaOK(t, ts, http.MethodPost, path, `{"serviceId":"aws","configuration":{"aws":{"accountId":"123456789012","accountType":"monitor","assumableRoleArn":"`+role+`"}}}`)
	id := created["association"].(map[string]any)["associationId"].(string)
	if s := created["association"].(map[string]any)["status"]; s != "pending-confirmation" {
		t.Fatalf("status %v", s)
	}
	dvoaFail(t, ts, http.MethodPost, path, `{"serviceId":"aws","configuration":{"sourceAws":{"accountId":"123456789012","accountType":"source","assumableRoleArn":"`+role+`"}}}`, http.StatusConflict)
	dvoaFail(t, ts, http.MethodPost, path, `{"serviceId":"github","configuration":{"aws":{"accountId":"210987654321","accountType":"monitor","assumableRoleArn":"`+role+`"}}}`, http.StatusBadRequest)
	status := func() string {
		return dvoaOK(t, ts, http.MethodGet, path+"/"+id, "")["association"].(map[string]any)["status"].(string)
	}
	dvoaOK(t, ts, http.MethodPost, path+"/validate", "")
	if s := status(); s != "invalid" {
		t.Fatalf("missing role: %s", s)
	}
	srv.iam.mu.Lock()
	srv.iam.roles["devops-agent-monitor"] = map[string]any{"RoleName": "devops-agent-monitor", "Arn": role}
	srv.iam.mu.Unlock()
	dvoaOK(t, ts, http.MethodPost, path+"/validate", "")
	if s := status(); s != "valid" {
		t.Fatalf("existing role: %s", s)
	}
	if usage := dvoaOK(t, ts, http.MethodGet, "/usage/account", ""); usage["monthlyAccountSystemLearningHours"].(map[string]any)["limit"] != float64(30) {
		t.Fatalf("usage: %v", usage)
	}
}

func TestDevOpsAgentStage1OperatorAppNeverReturnsClientSecret(t *testing.T) {
	_, ts := newDvoaTestServer(t)
	space := dvoaNewSpace(t, ts)
	path := "/v1/agentspaces/" + space + "/operator"
	dvoaFail(t, ts, http.MethodGet, "/v2/agentspaces/"+space+"/operator", "", http.StatusNotFound)
	dvoaFail(t, ts, http.MethodPost, path, `{"authFlow":"idp","operatorAppRoleArn":"arn:aws:iam::123456789012:role/op"}`, http.StatusBadRequest)
	enabled := dvoaOK(t, ts, http.MethodPost, path, `{"authFlow":"idp","operatorAppRoleArn":"arn:aws:iam::123456789012:role/op",
		"issuerUrl":"https://login.example.com","idpClientId":"op-app","idpClientSecret":"idp-secret-value","provider":"okta"}`)
	dvoaFail(t, ts, http.MethodPost, path, `{"authFlow":"idp","operatorAppRoleArn":"arn:aws:iam::123456789012:role/op",
		"issuerUrl":"https://login.example.com","idpClientId":"op-app","idpClientSecret":"x","provider":"okta"}`, http.StatusConflict)
	dvoaOK(t, ts, http.MethodPost, path, `{"authFlow":"iam","operatorAppRoleArn":"arn:aws:iam::123456789012:role/op"}`)
	updated := dvoaOK(t, ts, http.MethodPatch, path+"/idp", `{"idpClientSecret":"rotated-secret-value"}`)
	got := dvoaOK(t, ts, http.MethodGet, "/v2/agentspaces/"+space+"/operator", "")
	for _, out := range []map[string]any{enabled, updated, got} {
		if s := dvoaJSON(out); strings.Contains(s, "secret-value") || !strings.Contains(s, `"clientId":"op-app"`) {
			t.Fatalf("operator app: %s", s)
		}
	}
	if got["iam"] == nil {
		t.Fatalf("iam flow: %v", got)
	}
	dvoaOK(t, ts, http.MethodDelete, path, "")
	dvoaFail(t, ts, http.MethodPatch, path+"/idp", `{"idpClientSecret":"x"}`, http.StatusNotFound)
}

func TestDevOpsAgentStage1PrivateConnectionLifecycle(t *testing.T) {
	srv, ts := newDvoaTestServer(t)
	body := func(cert string) string {
		return `{"name":"corp-net","mode":{"serviceManaged":{"hostAddress":"10.0.0.5","vpcId":"vpc-0123456789abcdef0",
			"subnetIds":["subnet-0123456789abcdef0"],"certificate":` + dvoaJSON(cert) + `}},"tags":{"team":"net"}}`
	}
	if code := dvoaFail(t, ts, http.MethodPost, "/v1/private-connections", body("not a certificate"), http.StatusBadRequest); code != "ValidationException" {
		t.Fatal(code)
	}
	expiry := time.Now().Add(90 * 24 * time.Hour).UTC().Truncate(time.Second)
	created := dvoaOK(t, ts, http.MethodPost, "/v1/private-connections", body(dvoaTestCert(t, expiry)))
	if created["status"] != "CREATE_IN_PROGRESS" || created["certificateExpiryTime"] != expiry.Format(time.RFC3339) {
		t.Fatalf("created: %v", created)
	}
	dvoaFail(t, ts, http.MethodPost, "/v1/private-connections", body(dvoaTestCert(t, expiry)), http.StatusConflict)
	dvoaAdvance(srv, dvoaConnDelay)
	if got := dvoaOK(t, ts, http.MethodGet, "/v1/private-connections/corp-net", ""); got["status"] != "ACTIVE" || !strings.Contains(got["resourceGatewayId"].(string), ":resourcegateway/rgw-") {
		t.Fatalf("describe: %v", got)
	}
	later := expiry.Add(365 * 24 * time.Hour)
	if got := dvoaOK(t, ts, http.MethodPost, "/v1/private-connections/corp-net/certificate", `{"certificate":`+dvoaJSON(dvoaTestCert(t, later))+`}`); got["certificateExpiryTime"] != later.Format(time.RFC3339) {
		t.Fatalf("certificate: %v", got)
	}
	// A registered service using the connection keeps it alive.
	svc := dvoaOK(t, ts, http.MethodPost, "/v1/register/servicenow", `{"privateConnectionName":"corp-net","serviceDetails":{"servicenow":{"instanceUrl":"https://corp.service-now.com"}}}`)
	dvoaFail(t, ts, http.MethodDelete, "/v1/private-connections/corp-net", "", http.StatusConflict)
	dvoaOK(t, ts, http.MethodDelete, "/v1/services/"+svc["serviceId"].(string), "")
	if del := dvoaOK(t, ts, http.MethodDelete, "/v1/private-connections/corp-net", ""); del["status"] != "DELETE_IN_PROGRESS" {
		t.Fatalf("delete: %v", del)
	}
	dvoaAdvance(srv, dvoaConnDelay)
	dvoaFail(t, ts, http.MethodGet, "/v1/private-connections/corp-net", "", http.StatusNotFound)
}

func TestDevOpsAgentStage1AssetVersionsAndContent(t *testing.T) {
	_, ts := newDvoaTestServer(t)
	space := dvoaNewSpace(t, ts)
	base := "/asset/agent-space/" + space + "/assets"
	dvoaFail(t, ts, http.MethodPost, base, `{"assetType":"nope","content":{"file":{"path":"a.md","body":{"text":"x"}}}}`, http.StatusBadRequest)
	created := dvoaOK(t, ts, http.MethodPost, base, `{"assetType":"runbook","metadata":{"owner":"sre"},"content":{"file":{"path":"steps/restart.md","body":{"text":"1. drain\n"}}}}`)
	asset := created["asset"].(map[string]any)["assetId"].(string)
	files := base + "/" + asset + "/files/"
	dvoaOK(t, ts, http.MethodPost, files+"scripts/check.sh", `{"content":{"bytes":"`+base64.StdEncoding.EncodeToString([]byte("#!/bin/sh\n"))+`"}}`)
	dvoaFail(t, ts, http.MethodPost, files+"scripts/check.sh", `{"content":{"text":"again"}}`, http.StatusConflict)
	dvoaOK(t, ts, http.MethodPatch, files+"steps/restart.md", `{"content":{"text":"1. drain\n2. restart\n"}}`)
	if f := dvoaOK(t, ts, http.MethodGet, files+"steps/restart.md?assetVersion=1", "")["file"].(map[string]any); f["content"].(map[string]any)["text"] != "1. drain\n" {
		t.Fatalf("version 1: %v", f)
	}
	if f := dvoaOK(t, ts, http.MethodGet, files+"scripts/check.sh", "")["file"].(map[string]any); f["content"].(map[string]any)["bytes"] == nil || f["version"] != float64(2) {
		t.Fatalf("bytes file: %v", f)
	}
	big := base64.StdEncoding.EncodeToString(make([]byte, dvoaMaxFileBytes+1))
	if code := dvoaFail(t, ts, http.MethodPost, files+"big.bin", `{"content":{"bytes":"`+big+`"}}`, http.StatusRequestEntityTooLarge); code != "ContentSizeExceededException" {
		t.Fatal(code)
	}

	// Content downloads are a zip in JSON, with a constant content type.
	resp := signedRequestWithService(t, http.MethodGet, ts.URL+base+"/"+asset+"/content", nil, nil, "aidevops")
	raw := mustBody(t, resp)
	if resp.Header.Get("Content-Type") != "application/json" || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("headers: %v", resp.Header)
	}
	var content map[string]any
	_ = json.Unmarshal(raw, &content)
	zipped, _ := base64.StdEncoding.DecodeString(content["content"].(map[string]any)["zipFile"].(string))
	zr, err := zip.NewReader(bytes.NewReader(zipped), int64(len(zipped)))
	if err != nil || len(zr.File) != 2 || zr.File[1].Name != "steps/restart.md" || content["version"] != float64(3) {
		t.Fatalf("zip: %v %v", err, content["version"])
	}

	// Only the newest versions are kept.
	for i := 0; i < dvoaMaxAssetVersions; i++ {
		dvoaOK(t, ts, http.MethodPatch, base+"/"+asset, fmt.Sprintf(`{"metadata":{"rev":%d}}`, i))
	}
	versions := dvoaOK(t, ts, http.MethodGet, base+"/"+asset+"/versions", "")["items"].([]any)
	if len(versions) != dvoaMaxAssetVersions || versions[0].(map[string]any)["version"] != float64(3+dvoaMaxAssetVersions) {
		t.Fatalf("versions: %v", versions)
	}
	dvoaFail(t, ts, http.MethodGet, base+"/"+asset+"?assetVersion=1", "", http.StatusNotFound)
	dvoaOK(t, ts, http.MethodDelete, files+"scripts/check.sh", "")
	if items := dvoaOK(t, ts, http.MethodGet, base+"/"+asset+"/files", "")["items"].([]any); len(items) != 1 {
		t.Fatalf("files: %v", items)
	}

	// A zip bundle replaces the content; entries can't escape the asset.
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("../../etc/passwd")
	_, _ = w.Write([]byte("x"))
	_ = zw.Close()
	dvoaFail(t, ts, http.MethodPatch, base+"/"+asset, `{"content":{"zip":{"zipFile":"`+base64.StdEncoding.EncodeToString(buf.Bytes())+`"}}}`, http.StatusBadRequest)
	dvoaOK(t, ts, http.MethodDelete, base+"/"+asset, "")
	dvoaFail(t, ts, http.MethodGet, base+"/"+asset, "", http.StatusNotFound)
}

func TestDevOpsAgentStage1TasksRunAndRecommend(t *testing.T) {
	srv, ts := newDvoaTestServer(t)
	space := dvoaNewSpace(t, ts)
	tasks := "/backlog/agent-space/" + space + "/tasks"
	task := dvoaOK(t, ts, http.MethodPost, tasks, `{"taskType":"INVESTIGATION","title":"5xx spike on checkout","priority":"HIGH"}`)["task"].(map[string]any)
	id := task["taskId"].(string)
	if task["status"] != "PENDING_START" {
		t.Fatalf("task: %v", task)
	}
	dvoaAdvance(srv, dvoaStartDelay)
	running := dvoaOK(t, ts, http.MethodGet, tasks+"/"+id, "")["task"].(map[string]any)
	execs := dvoaOK(t, ts, http.MethodPost, "/journal/agent-space/"+space+"/executions", `{"taskId":"`+id+`"}`)["executions"].([]any)
	if running["status"] != "IN_PROGRESS" || len(execs) != 1 || execs[0].(map[string]any)["executionStatus"] != "RUNNING" {
		t.Fatalf("running: %v %v", running, execs)
	}
	dvoaAdvance(srv, dvoaRunTime)
	done := dvoaOK(t, ts, http.MethodGet, tasks+"/"+id, "")["task"].(map[string]any)
	if done["status"] != "COMPLETED" {
		t.Fatalf("done: %v", done)
	}
	if code := dvoaFail(t, ts, http.MethodPatch, tasks+"/"+id, `{"taskStatus":"CANCELED"}`, http.StatusConflict); code != "ConflictException" {
		t.Fatal(code)
	}
	records := dvoaOK(t, ts, http.MethodPost, "/journal/agent-space/"+space+"/journalRecords", `{"executionId":"`+done["executionId"].(string)+`"}`)["records"].([]any)
	if len(records) != 3 || records[2].(map[string]any)["recordType"] != "task_completed" {
		t.Fatalf("records: %v", records)
	}
	recs := dvoaOK(t, ts, http.MethodPost, "/backlog/agent-space/"+space+"/recommendations/list", `{"taskId":"`+id+`"}`)["recommendations"].([]any)
	if len(recs) != 1 || recs[0].(map[string]any)["priority"] != "HIGH" {
		t.Fatalf("recommendations: %v", recs)
	}
	rec := "/backlog/agent-space/" + space + "/recommendations/" + recs[0].(map[string]any)["recommendationId"].(string)
	if r := dvoaOK(t, ts, http.MethodPatch, rec, `{"additionalContext":"we use canary deploys"}`)["recommendation"].(map[string]any); r["status"] != "UPDATE_IN_PROGRESS" {
		t.Fatalf("update: %v", r)
	}
	dvoaFail(t, ts, http.MethodPatch, rec, `{"status":"ACCEPTED"}`, http.StatusConflict)
	dvoaAdvance(srv, dvoaRecDelay)
	r := dvoaOK(t, ts, http.MethodGet, rec, "")["recommendation"].(map[string]any)
	if r["status"] != "PROPOSED" || r["version"] != float64(3) || !strings.Contains(r["content"].(map[string]any)["spec"].(string), "canary") {
		t.Fatalf("revised: %v", r)
	}
	if old := dvoaOK(t, ts, http.MethodGet, rec+"?recommendationVersion=1", "")["recommendation"].(map[string]any); old["version"] != float64(1) {
		t.Fatalf("version 1: %v", old)
	}
	dvoaOK(t, ts, http.MethodPatch, rec, `{"status":"ACCEPTED"}`)
	dvoaFail(t, ts, http.MethodPatch, rec, `{"status":"REJECTED"}`, http.StatusConflict)
	if usage := dvoaOK(t, ts, http.MethodGet, "/usage/account", "")["monthlyAccountInvestigationHours"].(map[string]any); usage["usage"].(float64) <= 0 {
		t.Fatalf("usage: %v", usage)
	}

	// A second task about the same reference links to the first.
	assoc := dvoaOK(t, ts, http.MethodPost, "/v1/agentspaces/"+space+"/associations", `{"serviceId":"slack","configuration":{"slack":{"workspaceId":"T0123","workspaceName":"corp","transmissionTarget":{"opsOncallTarget":{"channelId":"C01234567"}}}}}`)
	ref := `"reference":{"system":"pagerduty","referenceId":"INC-1","referenceUrl":"https://x/INC-1","associationId":"` + assoc["association"].(map[string]any)["associationId"].(string) + `"}`
	first := dvoaOK(t, ts, http.MethodPost, tasks, `{"taskType":"INVESTIGATION","title":"INC-1","priority":"LOW",`+ref+`}`)["task"].(map[string]any)
	second := dvoaOK(t, ts, http.MethodPost, tasks, `{"taskType":"INVESTIGATION","title":"INC-1 again","priority":"LOW",`+ref+`}`)["task"].(map[string]any)
	if second["status"] != "LINKED" || second["primaryTaskId"] != first["taskId"] {
		t.Fatalf("linked: %v", second)
	}
	sorted := dvoaOK(t, ts, http.MethodPost, tasks+"/list", `{"sortField":"PRIORITY"}`)["tasks"].([]any)
	if sorted[0].(map[string]any)["priority"] != "HIGH" {
		t.Fatalf("sorted: %v", sorted)
	}
	if got := dvoaOK(t, ts, http.MethodPost, tasks+"/list", `{"filter":{"status":["LINKED"]}}`)["tasks"].([]any); len(got) != 1 {
		t.Fatalf("filter: %v", got)
	}

	// Enabling a goal's schedule queues an evaluation.
	goal := dvoaOK(t, ts, http.MethodPost, "/backlog/agent-space/"+space+"/goals/list", `{}`)["goals"].([]any)[0].(map[string]any)
	g := dvoaOK(t, ts, http.MethodPatch, "/backlog/agent-space/"+space+"/goals/"+goal["goalId"].(string), `{"evaluationSchedule":{"state":"ENABLED"}}`)["goal"].(map[string]any)
	if g["lastTaskId"] == nil || g["version"] != float64(2) {
		t.Fatalf("goal: %v", g)
	}
}

func dvoaEvents(t *testing.T, ts *httptest.Server, space, chat, content string) []eventstream.Message {
	t.Helper()
	body := `{"executionId":"` + chat + `","content":` + dvoaJSON(content) + `}`
	resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/agents/agent-space/"+space+"/chat/sendMessage", []byte(body), map[string]string{"Content-Type": "application/json"}, "aidevops")
	raw := mustBody(t, resp)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/vnd.amazon.eventstream" {
		t.Fatalf("send: %d %s", resp.StatusCode, raw)
	}
	dec := eventstream.NewDecoder()
	var out []eventstream.Message
	r := bytes.NewReader(raw)
	for {
		msg, err := dec.Decode(r, nil)
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, msg)
	}
}

func TestDevOpsAgentStage1ChatsAndApprovals(t *testing.T) {
	_, ts := newDvoaTestServer(t)
	space := dvoaNewSpace(t, ts)
	agents := "/agents/agent-space/" + space
	chat := dvoaOK(t, ts, http.MethodPost, agents+"/chat/create?userId=alice", "")["executionId"].(string)
	events := dvoaEvents(t, ts, space, chat, "Why is checkout slow?")
	if len(events) < 6 || events[len(events)-1].Headers.Get(":event-type").String() != "responseCompleted" {
		t.Fatalf("events: %d", len(events))
	}
	var stop map[string]any
	for _, ev := range events {
		if ev.Headers.Get(":event-type").String() == "contentBlockStop" {
			_ = json.Unmarshal(ev.Payload, &stop)
		}
	}
	text, _ := stop["text"].(string)
	if !strings.Contains(text, "Why is checkout slow?") || !strings.Contains(text, "EKS cluster(s)") {
		t.Fatalf("reply: %v", stop)
	}
	again := dvoaEvents(t, ts, space, chat, "Why is checkout slow?")
	var again2 map[string]any
	for _, ev := range again {
		if ev.Headers.Get(":event-type").String() == "contentBlockStop" {
			_ = json.Unmarshal(ev.Payload, &again2)
		}
	}
	if again2["text"] != text {
		t.Fatalf("replies differ: %v / %v", again2["text"], text)
	}

	// Asking for a change needs approval.
	dvoaEvents(t, ts, space, chat, "Please restart the checkout service")
	pending := dvoaOK(t, ts, http.MethodPost, agents+"/pendingMessages", `{"executionId":"`+chat+`"}`)["messages"].([]any)
	if len(pending) != 6 {
		t.Fatalf("messages: %d", len(pending))
	}
	approval := dvoaApprovalRe.FindStringSubmatch(dvoaJSON(pending[5]))[1]
	dvoaOK(t, ts, http.MethodPost, agents+"/approvals/"+approval+"/update-action", `{"action":"APPROVED","ttlSeconds":600}`)
	if code := dvoaFail(t, ts, http.MethodPost, agents+"/approvals/"+approval+"/update-action", `{"action":"REJECTED"}`, http.StatusConflict); code != "ConflictException" {
		t.Fatal(code)
	}
	records := dvoaOK(t, ts, http.MethodPost, "/journal/agent-space/"+space+"/journalRecords", `{"executionId":"`+chat+`","recordType":"approval_decision"}`)["records"].([]any)
	if len(records) != 1 || records[0].(map[string]any)["userReference"].(map[string]any)["userId"] != "alice" {
		t.Fatalf("journal: %v", records)
	}

	// History is bounded, oldest first out.
	for i := 0; i < dvoaMaxMessages; i++ {
		dvoaEvents(t, ts, space, chat, fmt.Sprintf("status %d", i))
	}
	pending = dvoaOK(t, ts, http.MethodPost, agents+"/pendingMessages", `{"executionId":"`+chat+`"}`)["messages"].([]any)
	if len(pending) != dvoaMaxMessages || strings.Contains(dvoaJSON(pending[0]), "checkout") {
		t.Fatalf("history: %d", len(pending))
	}

	// Archived chats refuse messages.
	dvoaOK(t, ts, http.MethodPatch, agents+"/chat/"+chat, `{"archiveStatus":"ARCHIVED"}`)
	status, out := dvoaCall(t, ts, http.MethodPost, agents+"/chat/sendMessage", `{"executionId":"`+chat+`","content":"hi"}`)
	if status != http.StatusConflict || out["reason"] != "CHAT_ARCHIVED" {
		t.Fatalf("archived: %d %v", status, out)
	}
	if list := dvoaOK(t, ts, http.MethodGet, agents+"/chat/list?archiveStatus=ARCHIVED", "")["executions"].([]any); len(list) != 1 {
		t.Fatalf("list: %v", list)
	}
	dvoaFail(t, ts, http.MethodPost, agents+"/chat/sendMessage", `{"executionId":"`+strings.Repeat("a", 36)+`","content":"hi"}`, http.StatusNotFound)
}

func TestDevOpsAgentStage1Triggers(t *testing.T) {
	_, ts := newDvoaTestServer(t)
	space := dvoaNewSpace(t, ts)
	base := "/trigger/agent-space/" + space + "/triggers"
	dvoaFail(t, ts, http.MethodPost, base, `{"type":"SCHEDULED","condition":{"schedule":{"expression":"every day"}},"action":{}}`, http.StatusBadRequest)
	dvoaFail(t, ts, http.MethodPost, base, `{"type":"SCHEDULED","condition":{"schedule":{"spec":{"timeRange":{"startAfter":"10:00","startBefore":"09:00","recurrence":{"daily":{}}}}}},"action":{}}`, http.StatusBadRequest)
	tr := dvoaOK(t, ts, http.MethodPost, base, `{"type":"SCHEDULED","condition":{"schedule":{"expression":"rate(1 day)"}},"action":{"taskType":"EVALUATION"}}`)["trigger"].(map[string]any)
	id := tr["triggerId"].(string)
	if tr["status"] != "ENABLED" || tr["action"].(map[string]any)["taskType"] != "EVALUATION" {
		t.Fatalf("trigger: %v", tr)
	}
	dvoaFail(t, ts, http.MethodPatch, base+"/"+id, `{"status":"PAUSED"}`, http.StatusBadRequest)
	dvoaOK(t, ts, http.MethodPatch, base+"/"+id, `{"status":"DISABLED"}`)
	if items := dvoaOK(t, ts, http.MethodGet, base+"?status=ENABLED", "")["items"].([]any); len(items) != 0 {
		t.Fatalf("filter: %v", items)
	}
	dvoaOK(t, ts, http.MethodDelete, base+"/"+id, "")
	dvoaFail(t, ts, http.MethodGet, base+"/"+id, "", http.StatusNotFound)
}
