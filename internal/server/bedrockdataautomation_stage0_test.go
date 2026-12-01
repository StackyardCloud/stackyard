package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// bdaCall sends a signed REST request to ts, signed for service.
func bdaCall(t *testing.T, ts *httptest.Server, method, path, body, service string) (int, map[string]any) {
	t.Helper()
	var raw []byte
	if body != "" {
		raw = []byte(body)
	}
	resp := signedRequestWithService(t, method, ts.URL+path, raw, map[string]string{"Content-Type": "application/json"}, service)
	data := mustBody(t, resp)
	out := map[string]any{}
	if len(data) > 0 && strings.Contains(resp.Header.Get("Content-Type"), "json") {
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatalf("%s %s: decode %q: %v", method, path, data, err)
		}
	}
	if code := resp.Header.Get("X-Amzn-ErrorType"); code != "" {
		out["__type"] = code
	}
	return resp.StatusCode, out
}

func bdaOK(t *testing.T, ts *httptest.Server, method, path, body string, want int) map[string]any {
	t.Helper()
	status, out := bdaCall(t, ts, method, path, body, "bedrock")
	if status != want {
		t.Fatalf("%s %s: %d %v", method, path, status, out)
	}
	return out
}

func bdaPath(prefix, arn, suffix string) string { return prefix + url.PathEscape(arn) + suffix }

func TestBedrockDataAutomationStage0CatalogMatchesModel(t *testing.T) {
	m := awsmodels.BedrockDataAutomationModel()
	if len(bdaOperations) != len(m.Operations) || len(bdaOperations) != 27 {
		t.Fatalf("catalog has %d operations, model %d", len(bdaOperations), len(m.Operations))
	}
	for _, op := range bdaOperations {
		if _, ok := m.Operations[op.Name]; !ok {
			t.Errorf("%s is not in the model", op.Name)
		}
		if bdaHandlers[op.Name] == nil && op.Name != "InvokeDataAutomationLibraryIngestionJob" && op.Name != "InvokeBlueprintOptimizationAsync" {
			t.Errorf("%s has no handler", op.Name)
		}
	}
	rm := awsmodels.BedrockDataAutomationRuntimeModel()
	if len(bdarOperations) != len(rm.Operations) || len(bdarOperations) != 6 {
		t.Fatalf("runtime catalog has %d operations, model %d", len(bdarOperations), len(rm.Operations))
	}
}

// Bedrock, Bedrock Agents and the Bedrock tagging paths keep their traffic;
// Data Automation claims only its own paths, target and ARNs.
func TestBedrockDataAutomationStage0Routing(t *testing.T) {
	ts := newForecastTestServer(t)
	if out := bdaOK(t, ts, http.MethodPost, "/blueprints/", `{}`, http.StatusOK); out["blueprints"] == nil {
		t.Fatalf("list blueprints: %v", out)
	}
	if status, out := bdaCall(t, ts, http.MethodPost, "/blueprints/", `{"maxResults":0}`, "bedrock"); status != http.StatusBadRequest || out["__type"] != "ValidationException" {
		t.Fatalf("bad maxResults: %d %v", status, out)
	}
	// Bedrock's JSON control plane keeps its target.
	if status, out := jsonCall(t, ts, "Bedrock_20230420.ListFoundationModels", "bedrock", `{}`); status != http.StatusOK || out["modelSummaries"] == nil {
		t.Fatalf("Bedrock ListFoundationModels: %d %v", status, out)
	}
	// Bedrock Agents keeps its paths.
	if status, out := bdaCall(t, ts, http.MethodPost, "/agents/", `{}`, "bedrock"); status == http.StatusNotFound && out["__type"] == "UnknownOperationException" {
		t.Fatalf("bedrock-agent ListAgents was claimed: %d %v", status, out)
	}
	// A Bedrock tagging request for a non-Data-Automation ARN is not claimed.
	// (Data Automation would refuse the ARN as not matching its pattern.)
	_, out := bdaCall(t, ts, http.MethodPost, "/listTagsForResource", `{"resourceARN":"arn:aws:bedrock:us-east-1:123456789012:custom-model/abc"}`, "bedrock")
	if strings.Contains(fcStr(out, "message"), "validation error(s) detected") {
		t.Fatalf("Bedrock tagging was claimed: %v", out)
	}
	// Ours is.
	status, out := bdaCall(t, ts, http.MethodPost, "/listTagsForResource", `{"resourceARN":"arn:aws:bedrock:us-east-1:123456789012:blueprint/000000000000"}`, "bedrock")
	if status != http.StatusNotFound || out["__type"] != "ResourceNotFoundException" {
		t.Fatalf("Data Automation tagging: %d %v", status, out)
	}
	// Other signers don't reach the router.
	if status, _ := bdaCall(t, ts, http.MethodPost, "/blueprints/", `{}`, "sagemaker"); status == http.StatusOK {
		t.Fatal("a sagemaker-signed request reached Data Automation")
	}
	// The runtime target is taken ahead of the Bedrock router.
	status, out = jsonCall(t, ts, "AmazonBedrockKeystoneRuntimeService.GetDataAutomationStatus", "bedrock",
		`{"invocationArn":"arn:aws:bedrock:us-east-1:123456789012:data-automation-invocation/none"}`)
	if status != http.StatusBadRequest || out["__type"] != "ResourceNotFoundException" {
		t.Fatalf("runtime status: %d %v", status, out)
	}
	if status, out := jsonCall(t, ts, "AmazonBedrockKeystoneRuntimeService.InvokeDataAutomation", "bedrock", `{}`); status != http.StatusBadRequest || out["__type"] != "ValidationException" {
		t.Fatalf("runtime validation: %d %v", status, out)
	}
}
