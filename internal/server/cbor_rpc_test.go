package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	smithycbor "github.com/aws/smithy-go/encoding/cbor"
	"github.com/stackyard/stackyard/internal/awsmodels"
)

func newCBORTestServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	srv := New(Config{Addr: "127.0.0.1:0", AccessKey: testAccessKey, SecretKey: testSecretKey, LogLevel: "error"})
	// Transitional states complete on the next read.
	srv.interconnect.step, srv.workspacesInstances.step, srv.computeOptimizerAutomation.step = 0, 0, 0
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts
}

// cborRawCall sends body over rpc-v2-cbor for api and decodes the CBOR reply.
func cborRawCall(t *testing.T, ts *httptest.Server, api *cborAPI, op string, body []byte, headers map[string]string) (int, http.Header, map[string]any) {
	t.Helper()
	h := map[string]string{"Smithy-Protocol": "rpc-v2-cbor", "Accept": "application/cbor"}
	if len(body) > 0 {
		h["Content-Type"] = "application/cbor"
	}
	for k, v := range headers {
		h[k] = v
	}
	resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/service/"+api.service+"/operation/"+op, body, h, api.signing)
	raw := mustBody(t, resp)
	out := map[string]any{}
	if len(raw) > 0 {
		v, err := cborDecode(raw)
		if err != nil {
			t.Fatalf("%s: reply is not CBOR (%d %q): %v", op, resp.StatusCode, raw, err)
		}
		out, _ = v.(map[string]any)
	}
	return resp.StatusCode, resp.Header, out
}

func cborCall(t *testing.T, ts *httptest.Server, api *cborAPI, op string, in map[string]any) (int, map[string]any) {
	t.Helper()
	body, err := cborAppend(nil, in)
	if err != nil {
		t.Fatal(err)
	}
	status, hdr, out := cborRawCall(t, ts, api, op, body, nil)
	if hdr.Get("Smithy-Protocol") != "rpc-v2-cbor" || hdr.Get("Content-Type") != "application/cbor" {
		t.Fatalf("%s: reply headers %v", op, hdr)
	}
	return status, out
}

func cborOK(t *testing.T, ts *httptest.Server, api *cborAPI, op string, in map[string]any) map[string]any {
	t.Helper()
	status, out := cborCall(t, ts, api, op, in)
	if status != http.StatusOK {
		t.Fatalf("%s: %d %v", op, status, out)
	}
	return out
}

// cborFail expects wantStatus and returns the error's shape name.
func cborFail(t *testing.T, ts *httptest.Server, api *cborAPI, op string, in map[string]any, wantStatus int) (string, map[string]any) {
	t.Helper()
	status, out := cborCall(t, ts, api, op, in)
	if status != wantStatus {
		t.Fatalf("%s: want %d, got %d %v", op, wantStatus, status, out)
	}
	typ, _ := out["__type"].(string)
	ns, name, ok := strings.Cut(typ, "#")
	if !ok || ns != api.namespace {
		t.Fatalf("%s: __type %q is not an absolute shape ID in %s", op, typ, api.namespace)
	}
	return name, out
}

// jsonCall sends an awsJson1_0 request (as the AWS CLI does) and decodes it.
func cborJSONCall(t *testing.T, ts *httptest.Server, api *cborAPI, op, body string) (int, map[string]any) {
	t.Helper()
	resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte(body), map[string]string{
		"Content-Type": "application/x-amz-json-1.0", "X-Amz-Target": api.service + "." + op,
	}, api.signing)
	raw := mustBody(t, resp)
	if ct := resp.Header.Get("Content-Type"); ct != "application/x-amz-json-1.0" {
		t.Fatalf("%s: content type %q (%s)", op, ct, raw)
	}
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%s: decode %q: %v", op, raw, err)
	}
	return resp.StatusCode, out
}

func cborJSONOK(t *testing.T, ts *httptest.Server, api *cborAPI, op, body string) map[string]any {
	t.Helper()
	status, out := cborJSONCall(t, ts, api, op, body)
	if status != http.StatusOK {
		t.Fatalf("%s: %d %v", op, status, out)
	}
	return out
}

func TestCBORStage0CatalogsMatchModels(t *testing.T) {
	for _, c := range []struct {
		ops   []cborOperation
		model *awsmodels.Model
		api   *cborAPI
		want  int
	}{
		{icxOperations, awsmodels.InterconnectModel(), icxAPI, 13},
		{wsiOperations, awsmodels.WorkspacesInstancesModel(), wsiAPI, 14},
		{coaOperations, awsmodels.ComputeOptimizerAutomationModel(), coaAPI, 27},
	} {
		if len(c.ops) != c.want || len(c.model.Operations) != c.want || len(c.api.handlers) != c.want {
			t.Fatalf("%s: catalog %d, model %d, handlers %d, want %d", c.api.service, len(c.ops), len(c.model.Operations), len(c.api.handlers), c.want)
		}
		for _, op := range c.ops {
			if _, ok := c.model.Operations[op.Name]; !ok || c.api.handlers[op.Name] == nil {
				t.Errorf("%s: %s is not in the model or has no handler", c.api.service, op.Name)
			}
		}
	}
}

func TestCBORStage0RoutingAndFraming(t *testing.T) {
	_, ts := newCBORTestServer(t)
	// Both wire formats reach the same handler.
	if out := cborOK(t, ts, icxAPI, "ListEnvironments", map[string]any{}); len(out["environments"].([]any)) != 4 {
		t.Fatalf("cbor ListEnvironments: %v", out)
	}
	if out := cborJSONOK(t, ts, icxAPI, "ListEnvironments", `{}`); len(out["environments"].([]any)) != 4 {
		t.Fatalf("json ListEnvironments: %v", out)
	}
	// No input: no body and no Content-Type.
	if status, _, out := cborRawCall(t, ts, wsiAPI, "ListRegions", nil, nil); status != http.StatusOK || len(out["Regions"].([]any)) == 0 {
		t.Fatalf("empty-body ListRegions: %d %v", status, out)
	}
	// The absolute service shape ID is accepted in the path.
	resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/service/com.amazonaws.interconnect%23Interconnect/operation/ListEnvironments", nil,
		map[string]string{"Smithy-Protocol": "rpc-v2-cbor"}, "interconnect")
	if body := mustBody(t, resp); resp.StatusCode != http.StatusOK {
		t.Fatalf("absolute service ID: %d %x", resp.StatusCode, body)
	}

	for name, c := range map[string]struct {
		body    []byte
		headers map[string]string
		status  int
		code    string
	}{
		"missing Smithy-Protocol": {nil, map[string]string{"Smithy-Protocol": ""}, http.StatusBadRequest, "InterconnectValidationException"},
		"X-Amz-Target present":    {nil, map[string]string{"X-Amz-Target": "Interconnect.ListEnvironments"}, http.StatusBadRequest, "InterconnectValidationException"},
		"not CBOR":                {[]byte("{}"), nil, http.StatusBadRequest, "SerializationException"},
		"CBOR but not a map":      {[]byte{0x01}, nil, http.StatusBadRequest, "SerializationException"},
		"wrong content type":      {[]byte{0xa0}, map[string]string{"Content-Type": "application/json"}, http.StatusUnsupportedMediaType, "UnsupportedMediaTypeException"},
		"unknown member":          {[]byte{0xa1, 0x64, 'n', 'o', 'p', 'e', 0x01}, nil, http.StatusBadRequest, "InterconnectValidationException"},
	} {
		status, hdr, out := cborRawCall(t, ts, icxAPI, "ListEnvironments", c.body, c.headers)
		if status != c.status || out["__type"] != "com.amazonaws.interconnect#"+c.code || hdr.Get("Smithy-Protocol") != "rpc-v2-cbor" {
			t.Errorf("%s: %d %v %v", name, status, out, hdr)
		}
	}
	if name, _ := cborFail(t, ts, icxAPI, "NoSuchOperation", map[string]any{}, http.StatusBadRequest); name != "UnknownOperationException" {
		t.Fatalf("unknown operation: %s", name)
	}

	// A chunked body of unknown length is refused.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/service/Interconnect/operation/ListEnvironments", io.MultiReader(strings.NewReader("\xa0")))
	req.Header.Set("Smithy-Protocol", "rpc-v2-cbor")
	req.Header.Set("Content-Type", "application/cbor")
	req.Host = "interconnect.us-east-1.amazonaws.com"
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("chunked body: %d", r.StatusCode)
	}
	// Oversized bodies are refused before they're read.
	big, _ := cborAppend(nil, map[string]any{"nextToken": strings.Repeat("x", cborMaxBody)})
	if status, _, _ := cborRawCall(t, ts, icxAPI, "ListEnvironments", big, nil); status != http.StatusBadRequest {
		t.Fatalf("oversized body: %d", status)
	}
}

func TestCBORStage0NeighboursKeepTheirTraffic(t *testing.T) {
	_, ts := newCBORTestServer(t)
	// Signed for another service: never served as ours, on either protocol.
	resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte(`{}`), map[string]string{
		"Content-Type": "application/x-amz-json-1.0", "X-Amz-Target": "Interconnect.ListEnvironments",
	}, "s3")
	if body := mustBody(t, resp); resp.StatusCode == http.StatusOK && strings.Contains(string(body), "environments") {
		t.Fatalf("s3-signed request served as Interconnect: %s", body)
	}
	resp = signedRequestWithService(t, http.MethodPost, ts.URL+"/service/Interconnect/operation/ListEnvironments", nil,
		map[string]string{"Smithy-Protocol": "rpc-v2-cbor"}, "directconnect")
	if body := mustBody(t, resp); resp.StatusCode == http.StatusOK {
		t.Fatalf("directconnect-signed CBOR request served as Interconnect: %x", body)
	}

	checks := []struct {
		name, signing, target, contentType, body, want string
	}{
		{"directconnect", "directconnect", "OvertureService.DescribeConnections", "application/x-amz-json-1.1", `{}`, "connections"},
		{"computeoptimizer", "compute-optimizer", "ComputeOptimizerService.GetEnrollmentStatus", "application/x-amz-json-1.0", `{}`, "{"},
		{"workspaces", "workspaces", "WorkspacesService.DescribeWorkspaces", "application/x-amz-json-1.1", `{}`, "Workspaces"},
	}
	for _, c := range checks {
		resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte(c.body), map[string]string{
			"Content-Type": c.contentType, "X-Amz-Target": c.target,
		}, c.signing)
		if body := mustBody(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(string(body), c.want) {
			t.Errorf("%s: %d %s", c.name, resp.StatusCode, body)
		}
	}
	// EC2 keeps its query traffic.
	resp = signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte("Action=DescribeVolumes&Version=2016-11-15"), map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
	}, "ec2")
	if body := mustBody(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "DescribeVolumesResponse") {
		t.Fatalf("ec2 DescribeVolumes: %d %s", resp.StatusCode, body)
	}
}

// smithy-go's CBOR codec (the one AWS SDK rpc-v2-cbor clients use) and ours
// agree on the wire: its request decodes here and our reply decodes there.
func TestCBORStage0InteropWithSmithyGo(t *testing.T) {
	_, ts := newCBORTestServer(t)
	in := smithycbor.Map{
		"ManagedInstance": smithycbor.Map{
			"ImageId": smithycbor.String("ami-0123456789abcdef0"),
			"InstanceMarketOptions": smithycbor.Map{"MarketType": smithycbor.String("spot"), "SpotOptions": smithycbor.Map{
				"ValidUntilUtc": &smithycbor.Tag{ID: 1, Value: smithycbor.Float64(1893456000.5)},
			}},
			"CpuOptions": smithycbor.Map{"CoreCount": smithycbor.Uint(2), "ThreadsPerCore": smithycbor.Uint(1)},
		},
		"Tags": smithycbor.List{smithycbor.Map{"Key": smithycbor.String("k"), "Value": smithycbor.String("v")}},
	}
	status, _, out := cborRawCall(t, ts, wsiAPI, "CreateWorkspaceInstance", smithycbor.Encode(in), nil)
	if status != http.StatusOK {
		t.Fatalf("create: %d %v", status, out)
	}
	id, _ := out["WorkspaceInstanceId"].(string)
	body := smithycbor.Encode(smithycbor.Map{"WorkspaceInstanceId": smithycbor.String(id)})
	resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/service/EUCMIFrontendAPIService/operation/GetWorkspaceInstance", body,
		map[string]string{"Smithy-Protocol": "rpc-v2-cbor", "Content-Type": "application/cbor"}, "workspaces-instances")
	v, err := smithycbor.Decode(mustBody(t, resp))
	got, _ := v.(smithycbor.Map)
	if err != nil || resp.StatusCode != http.StatusOK || got["WorkspaceInstanceId"] != smithycbor.String(id) {
		t.Fatalf("smithy-go decode: %d %v %v", resp.StatusCode, got, err)
	}

	// Timestamps go out as tag 1, integers as major type 0.
	cborOK(t, ts, coaAPI, "UpdateEnrollmentConfiguration", map[string]any{"status": "Active"})
	rule := smithycbor.Encode(smithycbor.Map{
		"name": smithycbor.String("r"), "ruleType": smithycbor.String("AccountRule"), "status": smithycbor.String("Active"),
		"recommendedActionTypes": smithycbor.List{smithycbor.String("UpgradeEbsVolumeType")},
		"schedule":               smithycbor.Map{"executionWindowInMinutes": smithycbor.Uint(60)},
	})
	resp = signedRequestWithService(t, http.MethodPost, ts.URL+"/service/ComputeOptimizerAutomationService/operation/CreateAutomationRule", rule,
		map[string]string{"Smithy-Protocol": "rpc-v2-cbor", "Content-Type": "application/cbor"}, "aco-automation")
	v, err = smithycbor.Decode(mustBody(t, resp))
	got, _ = v.(smithycbor.Map)
	tag, _ := got["createdTimestamp"].(*smithycbor.Tag)
	if err != nil || resp.StatusCode != http.StatusOK || tag == nil || tag.ID != 1 || got["ruleRevision"] != smithycbor.Uint(1) {
		t.Fatalf("typed reply: %d %#v %v", resp.StatusCode, got, err)
	}
	if sched := got["schedule"].(smithycbor.Map); sched["executionWindowInMinutes"] != smithycbor.Uint(60) {
		t.Fatalf("integer member: %#v", sched)
	}
}
