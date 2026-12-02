package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

func newAgrTestServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	srv, ts := newRjdTestServer(t)
	srv.agentRegistry.settle = 300 * time.Millisecond
	return srv, ts
}

func agrcDo(t *testing.T, ts *httptest.Server, method, path, body string, want int) map[string]any {
	t.Helper()
	status, out := rjdCall(t, ts, "agent-registry", method, path, body)
	if status != want {
		t.Fatalf("%s %s: want %d, got %d %v", method, path, want, status, out)
	}
	return out
}

func agrcSettle() { time.Sleep(350 * time.Millisecond) }

func TestAgentRegistryCatalogsMatchModels(t *testing.T) {
	for _, c := range []struct {
		ops    []rjdOp
		status map[string]int
		model  *awsmodels.Model
	}{
		{agrcOperations, agrcOperationsStatus, awsmodels.AgentRegistryControlModel()},
		{agrOperations, agrOperationsStatus, awsmodels.AgentRegistryModel()},
	} {
		if len(c.ops) != len(c.model.Operations) || len(c.status) != len(c.ops) {
			t.Fatalf("catalog %d, status %d, model %d", len(c.ops), len(c.status), len(c.model.Operations))
		}
		for _, op := range c.ops {
			if _, ok := c.model.Operations[op.Name]; !ok || agrcHandlers[op.Name] == nil {
				t.Errorf("%s is not in the model or has no handler", op.Name)
			}
		}
	}
}

// agrcRegistry creates a registry and waits for it to be READY.
func agrcNewRegistry(t *testing.T, ts *httptest.Server, body string) string {
	t.Helper()
	arn := agrcDo(t, ts, "POST", "/registries", body, http.StatusAccepted)["registryArn"].(string)
	if got := agrcDo(t, ts, "GET", "/registries/"+url.PathEscape(arn), "", http.StatusOK); got["status"] != "CREATING" {
		t.Fatalf("new registry: %v", got)
	}
	agrcSettle()
	return arn
}

func agrcNewRecord(t *testing.T, ts *httptest.Server, reg, name string) string {
	t.Helper()
	body := `{"name":"` + name + `","recordType":"MCP","description":"Forecasts for ` + name + `","descriptors":{"mcpServer":{"data":"{\"tools\":[\"forecast\"]}"}},"customMetadata":{"env":"prod"}}`
	out := agrcDo(t, ts, "POST", "/registries/"+agrcRegistryID(reg)+"/records", body, http.StatusAccepted)
	if out["status"] != "CREATING" {
		t.Fatalf("new record: %v", out)
	}
	agrcSettle()
	return out["recordArn"].(string)
}

func TestAgentRegistryRecordLifecycle(t *testing.T) {
	_, ts := newAgrTestServer(t)
	reg := agrcNewRegistry(t, ts, `{"name":"tools","customMetadataSchemaConfiguration":{"defaultSchema":"{\"required\":[\"env\",\"team\"]}"}}`)
	id := agrcRegistryID(reg)
	if got := agrcDo(t, ts, "GET", "/registries/"+id, "", http.StatusOK); got["status"] != "READY" || got["discoveryConfiguration"].(map[string]any)["authorizerType"] != "AWS_IAM" {
		t.Fatalf("registry: %v", got)
	}
	agrcDo(t, ts, "POST", "/registries", `{"name":"tools"}`, http.StatusConflict)
	rec := agrcNewRecord(t, ts, reg, "weather")
	_, recID := agrcRecordRef(rec)
	path := "/registries/" + id + "/records/" + recID
	got := agrcDo(t, ts, "GET", path, "", http.StatusOK)
	if got["status"] != "DRAFT" || got["customMetadataSchemaComplianceStatus"] != "NON_COMPLIANT" {
		t.Fatalf("record: %v", got)
	}
	agrcDo(t, ts, "POST", "/registries/"+id+"/records", `{"name":"weather","recordType":"MCP","descriptors":{"mcpServer":{"data":"{}"}}}`, http.StatusConflict)
	for _, bad := range []string{
		`{"name":"a","recordType":"AGENT","descriptors":{"mcpServer":{"data":"{}"}}}`,
		`{"name":"b","recordType":"MCP","descriptors":{"mcpServer":{"data":"not json"}}}`,
		`{"name":"c","recordType":"MCP","descriptors":{"mcpServer":{"data":"{}"}},"artifact":{"content":"aGk="}}`,
		`{"name":"d","recordType":"SKILL","descriptors":{"agentSkillsDefinition":{"data":"{}"}},"artifact":{"content":"aGk=","sha256":"` + strings.Repeat("0", 64) + `"}}`,
		`{"name":"e","recordType":"MCP","descriptors":{"mcpServer":{"data":"{}"}},"customMetadata":{"n":1}}`,
	} {
		agrcDo(t, ts, "POST", "/registries/"+id+"/records", bad, http.StatusBadRequest)
	}
	// Curation: submit, approve, update (a new draft), deprecate.
	agrcDo(t, ts, "PATCH", path+"/status", `{"status":"APPROVED","statusReason":"x"}`, http.StatusConflict)
	if out := agrcDo(t, ts, "POST", path+"/submit-for-approval", "", http.StatusAccepted); out["status"] != "PENDING_APPROVAL" {
		t.Fatalf("submit: %v", out)
	}
	agrcDo(t, ts, "PATCH", path+"/status", `{"status":"CREATING","statusReason":"x"}`, http.StatusBadRequest)
	agrcDo(t, ts, "PATCH", path+"/status", `{"status":"APPROVED","statusReason":"ok"}`, http.StatusAccepted)
	upd := agrcDo(t, ts, "PATCH", path, `{"description":{"optionalValue":"v2"},"displayName":{},"customMetadata":{"optionalValue":{"env":"prod","team":"wx"}}}`, http.StatusAccepted)
	if upd["status"] != "UPDATING" || upd["description"] != "v2" {
		t.Fatalf("update: %v", upd)
	}
	agrcSettle()
	got = agrcDo(t, ts, "GET", path, "", http.StatusOK)
	if got["status"] != "DRAFT" || got["customMetadataSchemaComplianceStatus"] != "COMPLIANT" {
		t.Fatalf("after update: %v", got)
	}
	// The approved revision is still the one discovery serves.
	list := agrcDo(t, ts, "POST", "/registries/"+id+"/discoverable-records-list", `{}`, http.StatusOK)["registryRecords"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["description"] != "Forecasts for weather" {
		t.Fatalf("discoverable: %v", list)
	}
	agrcDo(t, ts, "PATCH", path+"/status", `{"status":"DEPRECATED","statusReason":"old"}`, http.StatusAccepted)
	if list := agrcDo(t, ts, "POST", "/registries/"+id+"/discoverable-records-list", `{}`, http.StatusOK)["registryRecords"].([]any); len(list) != 0 {
		t.Fatalf("deprecated still discoverable: %v", list)
	}
	filtered := agrcDo(t, ts, "POST", "/registries/"+id+"/records-list", `{"filters":[{"name":"status","values":["DEPRECATED"]}]}`, http.StatusOK)
	if len(filtered["registryRecords"].([]any)) != 1 {
		t.Fatalf("filter: %v", filtered)
	}
	agrcDo(t, ts, "DELETE", path, "", http.StatusOK)
	agrcDo(t, ts, "GET", path, "", http.StatusNotFound)
	// Deletion is asynchronous.
	if out := agrcDo(t, ts, "DELETE", "/registries/"+id, "", http.StatusAccepted); out["status"] != "DELETING" {
		t.Fatalf("delete: %v", out)
	}
	agrcDo(t, ts, "DELETE", "/registries/"+id, "", http.StatusConflict)
	agrcSettle()
	agrcDo(t, ts, "GET", "/registries/"+id, "", http.StatusNotFound)
}

func TestAgentRegistryUpdateRegistryPatch(t *testing.T) {
	_, ts := newAgrTestServer(t)
	reg := agrcNewRegistry(t, ts, `{"name":"r1","description":"first","discoveryConfiguration":{"authorizerConfiguration":{"customJWTAuthorizer":{"discoveryUrl":"https://idp.example.com/.well-known/openid-configuration"}}}}`)
	id := agrcRegistryID(reg)
	got := agrcDo(t, ts, "GET", "/registries/"+id, "", http.StatusOK)
	if got["discoveryConfiguration"].(map[string]any)["authorizerType"] != "CUSTOM_JWT" {
		t.Fatalf("jwt: %v", got)
	}
	out := agrcDo(t, ts, "PATCH", "/registries/"+id, `{"description":{},"discoveryConfiguration":{"authorizerConfiguration":{}},"approvalConfiguration":{"optionalValue":{"autoApprovalRules":["APPROVE_ALL"]}}}`, http.StatusAccepted)
	if out["status"] != "UPDATING" || out["description"] != nil || out["discoveryConfiguration"].(map[string]any)["authorizerType"] != "AWS_IAM" {
		t.Fatalf("patch: %v", out)
	}
	agrcDo(t, ts, "PATCH", "/registries/"+id, `{"name":"r2"}`, http.StatusConflict) // still UPDATING
	agrcSettle()
	// APPROVE_ALL approves on submission.
	rec := agrcNewRecord(t, ts, reg, "auto")
	_, recID := agrcRecordRef(rec)
	if out := agrcDo(t, ts, "POST", "/registries/"+id+"/records/"+recID+"/submit-for-approval", "", http.StatusAccepted); out["status"] != "APPROVED" {
		t.Fatalf("auto approve: %v", out)
	}
	agrcDo(t, ts, "POST", "/registries", `{"name":"k","encryptionConfiguration":{"kmsKeyArn":"arn:aws:kms:us-east-1:123456789012:key/00000000-0000-0000-0000-000000000000"}}`, http.StatusBadRequest)
	agrcDo(t, ts, "POST", "/registries-list", `{"filters":[{"name":"status","values":["READY"]}],"nextToken":"x"}`, http.StatusBadRequest)
	if regs := agrcDo(t, ts, "POST", "/registries-list", `{"filters":[{"name":"status","values":["READY"]}]}`, http.StatusOK)["registries"].([]any); len(regs) != 1 {
		t.Fatalf("list: %v", regs)
	}
}

func TestAgentRegistryPublishers(t *testing.T) {
	_, ts := newAgrTestServer(t)
	reg := agrcNewRegistry(t, ts, `{"name":"pubs","approvalConfiguration":{"autoApprovalRules":["APPROVE_ALL"]}}`)
	rec := agrcNewRecord(t, ts, reg, "weather")
	_, recID := agrcRecordRef(rec)
	pub := agrcDo(t, ts, "POST", "/publishers", `{"value":{"domain":"Acme.com"},"tags":{"team":"a"}}`, http.StatusCreated)
	pubArn := pub["publisherArn"].(string)
	if pub["status"] != "ACTION_REQUIRED" || pub["domainChallenge"].(map[string]any)["recordName"] != "_agent-registry-challenge.acme.com" {
		t.Fatalf("publisher: %v", pub)
	}
	agrcDo(t, ts, "POST", "/publishers", `{"value":{"domain":"acme.com"}}`, http.StatusConflict)
	pubPath := "/publishers/" + url.PathEscape(pubArn)
	assoc := `{"recordArn":"` + rec + `","publisherArn":"` + pubArn + `","subdomain":"agents","categories":["weather"]}`
	agrcDo(t, ts, "POST", "/associations", assoc, http.StatusConflict) // not ACTIVE yet
	agrcSettle()
	agrcDo(t, ts, "POST", "/publishers/"+url.PathEscape(pubArn)+"/verification", "", http.StatusConflict)
	agrcDo(t, ts, "POST", "/associations", assoc, http.StatusConflict) // record not approved
	agrcDo(t, ts, "POST", "/registries/"+agrcRegistryID(reg)+"/records/"+recID+"/submit-for-approval", "", http.StatusAccepted)
	out := agrcDo(t, ts, "POST", "/associations", assoc, http.StatusCreated)
	if out["publicIdentifier"] != "urn:air:agents.acme.com:weather:weather" || out["status"] != "PENDING_APPROVAL" {
		t.Fatalf("associate: %v", out)
	}
	agrcDo(t, ts, "POST", "/associations", assoc, http.StatusConflict)
	pubs := agrcDo(t, ts, "GET", "/publishers", "", http.StatusOK)["items"].([]any)
	if p := pubs[0].(map[string]any); p["associationCount"] != float64(1) || p["pendingAssociationApprovalCount"] != float64(1) {
		t.Fatalf("counts: %v", p)
	}
	agrcDo(t, ts, "PATCH", "/associations/"+rec, `{"approvalStatus":"APPROVED","approvalStatusReason":"ok"}`, http.StatusOK)
	items := agrcDo(t, ts, "GET", "/associations?publisherArn="+url.QueryEscape(pubArn), "", http.StatusOK)["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["status"] != "APPROVED" {
		t.Fatalf("associations: %v", items)
	}
	agrcDo(t, ts, "DELETE", pubPath, "", http.StatusConflict)
	agrcDo(t, ts, "DELETE", "/associations/"+rec, "", http.StatusNoContent)
	agrcDo(t, ts, "DELETE", "/associations/"+rec, "", http.StatusNoContent)
	agrcDo(t, ts, "PATCH", "/associations/"+rec, `{"approvalStatus":"APPROVED","approvalStatusReason":"ok"}`, http.StatusForbidden)
	agrcDo(t, ts, "DELETE", pubPath, "", http.StatusNoContent)
	agrcDo(t, ts, "GET", pubPath, "", http.StatusNotFound)
	// .invalid domains can never verify; ValidatePublisher restarts the round.
	bad := agrcDo(t, ts, "POST", "/publishers", `{"value":{"domain":"never.invalid"}}`, http.StatusCreated)["publisherArn"].(string)
	agrcSettle()
	badPath := "/publishers/" + url.PathEscape(bad)
	if got := agrcDo(t, ts, "GET", badPath, "", http.StatusOK); got["status"] != "FAILED" || got["statusReason"] == nil {
		t.Fatalf("invalid domain: %v", got)
	}
	before := agrcDo(t, ts, "GET", badPath, "", http.StatusOK)["domainChallenge"].(map[string]any)["recordValue"]
	again := agrcDo(t, ts, "POST", badPath+"/verification", "", http.StatusOK)
	if again["status"] != "ACTION_REQUIRED" || again["domainChallenge"].(map[string]any)["recordValue"] == before {
		t.Fatalf("validate: %v", again)
	}
}

func TestAgentRegistryTags(t *testing.T) {
	_, ts := newAgrTestServer(t)
	reg := agrcNewRegistry(t, ts, `{"name":"tagged","tags":{"a":"1"}}`)
	rec := agrcNewRecord(t, ts, reg, "x")
	for _, arn := range []string{reg, rec} {
		agrcDo(t, ts, "POST", "/tags/"+arn, `{"tags":{"b":"2"}}`, http.StatusNoContent)
		agrcDo(t, ts, "DELETE", "/tags/"+arn+"?tagKeys=a", "", http.StatusNoContent)
		if tags := agrcDo(t, ts, "GET", "/tags/"+arn, "", http.StatusOK)["tags"].(map[string]any); tags["b"] != "2" || tags["a"] != nil {
			t.Fatalf("%s tags: %v", arn, tags)
		}
	}
	agrcDo(t, ts, "POST", "/tags/"+reg, `{"tags":{"aws:x":"1"}}`, http.StatusBadRequest)
	agrcDo(t, ts, "GET", "/tags/"+reg+"X", "", http.StatusNotFound)
}

func TestAgentRegistryRouting(t *testing.T) {
	_, ts := newAgrTestServer(t)
	agrcDo(t, ts, "GET", "/publishers", "", http.StatusOK)
	agrcDo(t, ts, "GET", "/nowhere", "", http.StatusNotFound)
	// Requests signed for other services are not Agent Registry's.
	if status, out := rjdCall(t, ts, "codeguru-security", "GET", "/tags/arn:aws:codeguru-security:us-east-1:123456789012:scans/x", ""); status == http.StatusOK && out["tags"] != nil {
		t.Logf("codeguru-security served its own tags route")
	} else if out["__code"] == "ResourceNotFoundException" && strings.Contains(out["message"].(string), "resource") {
		t.Fatalf("codeguru-security request was served by Agent Registry: %v", out)
	}
	if status, out := rjdCall(t, ts, "s3", "GET", "/publishers", ""); status == http.StatusOK && out["items"] != nil {
		t.Fatal("s3-signed request was served as Agent Registry")
	}
	// A chunked body of unknown length is refused.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/registries", strings.NewReader(`{}`))
	req.ContentLength = -1
	req.Host = "agent-registry-control.us-east-1.amazonaws.com"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("chunked: %d", resp.StatusCode)
	}
}
