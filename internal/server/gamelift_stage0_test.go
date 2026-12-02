package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// glftTestServer starts a server whose GameLift clock only moves when tick is
// called; each transitional state lasts one minute.
func glftTestServer(t *testing.T) (*Server, *httptest.Server, func()) {
	t.Helper()
	srv, ts := newCBORTestServer(t)
	var now atomic.Int64
	now.Store(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Unix())
	srv.gamelift.mu.Lock()
	srv.gamelift.now = func() time.Time { return time.Unix(now.Load(), 0) }
	srv.gamelift.step = time.Minute
	srv.gamelift.mu.Unlock()
	return srv, ts, func() { now.Add(60) }
}

func glftOK(t *testing.T, ts *httptest.Server, op string, in map[string]any) map[string]any {
	t.Helper()
	return cborOK(t, ts, glftAPI, op, in)
}

// glftFail expects a 400 and returns the error shape name.
func glftFail(t *testing.T, ts *httptest.Server, op string, in map[string]any) string {
	t.Helper()
	name, out := cborFail(t, ts, glftAPI, op, in, http.StatusBadRequest)
	if msg, _ := out["Message"].(string); msg == "" {
		t.Fatalf("%s: error without Message: %v", op, out)
	}
	return name
}

func glftObj(out map[string]any, key string) map[string]any {
	v, _ := out[key].(map[string]any)
	return v
}

func glftItems(out map[string]any, key string) []any {
	v, _ := out[key].([]any)
	return v
}

func TestGameLiftStage0CatalogMatchesModel(t *testing.T) {
	model := awsmodels.GameLiftModel()
	if len(glftOperations) != 120 || len(model.Operations) != 120 || len(glftAPI.handlers) != 120 {
		t.Fatalf("catalog %d, model %d, handlers %d, want 120", len(glftOperations), len(model.Operations), len(glftAPI.handlers))
	}
	for _, op := range glftOperations {
		if _, ok := model.Operations[op.Name]; !ok || glftAPI.handlers[op.Name] == nil {
			t.Errorf("%s is not in the model or has no handler", op.Name)
		}
	}
}

func TestGameLiftStage0BothProtocols(t *testing.T) {
	_, ts, _ := glftTestServer(t)
	// JSON 1.1, as the AWS CLI sends it.
	resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte(`{"Name":"a","RoutingStrategy":{"Type":"TERMINAL","Message":"m"}}`),
		map[string]string{"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "GameLift.CreateAlias"}, "gamelift")
	body := string(mustBody(t, resp))
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"AliasId":"alias-`) {
		t.Fatalf("json CreateAlias: %d %s", resp.StatusCode, body)
	}
	// rpc-v2-cbor reaches the same store.
	if aliases := glftItems(glftOK(t, ts, "ListAliases", map[string]any{}), "Aliases"); len(aliases) != 1 {
		t.Fatalf("cbor ListAliases: %v", aliases)
	}
	// Model validation: enum and required members.
	if name := glftFail(t, ts, "CreateAlias", map[string]any{"Name": "b", "RoutingStrategy": map[string]any{"Type": "BOGUS"}}); name != "InvalidRequestException" {
		t.Fatalf("bad enum: %s", name)
	}
	if name := glftFail(t, ts, "DescribeBuild", map[string]any{}); name != "InvalidRequestException" {
		t.Fatalf("missing BuildId: %s", name)
	}
	if name := glftFail(t, ts, "DescribeBuild", map[string]any{"BuildId": "build-missing"}); name != "NotFoundException" {
		t.Fatalf("unknown build: %s", name)
	}
}

func TestGameLiftStage0NeighboursKeepTheirTraffic(t *testing.T) {
	_, ts, _ := glftTestServer(t)
	// GameLift Streams keeps its REST traffic.
	resp := gameliftStreamsRequest(t, ts, http.MethodGet, "/applications?MaxResults=10", nil)
	if body := mustBody(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "\"items\"") {
		t.Fatalf("gameliftstreams ListApplications: %d %s", resp.StatusCode, body)
	}
	resp = gameliftStreamsRequest(t, ts, http.MethodPost, "/applications", []byte(`{"description":"neighbour"}`))
	if body := mustBody(t, resp); resp.StatusCode >= 500 || strings.Contains(string(body), "com.amazonaws.gamelift#") {
		t.Fatalf("gameliftstreams CreateApplication reached GameLift: %d %s", resp.StatusCode, body)
	}
	// A GameLift target signed for GameLift Streams is not GameLift traffic.
	resp = signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte(`{}`),
		map[string]string{"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "GameLift.ListAliases"}, "gameliftstreams")
	if body := mustBody(t, resp); resp.StatusCode == http.StatusOK && strings.Contains(string(body), "Aliases") {
		t.Fatalf("gameliftstreams-signed request served as GameLift: %s", body)
	}
	// Nor is a CBOR path signed for another service.
	resp = signedRequestWithService(t, http.MethodPost, ts.URL+"/service/GameLift/operation/ListAliases", nil,
		map[string]string{"Smithy-Protocol": "rpc-v2-cbor"}, "s3")
	if body := mustBody(t, resp); resp.StatusCode == http.StatusOK {
		t.Fatalf("s3-signed CBOR request served as GameLift: %x", body)
	}
	// The other rpc-v2-cbor services keep theirs.
	if out := cborOK(t, ts, icxAPI, "ListEnvironments", map[string]any{}); len(glftItems(out, "environments")) == 0 {
		t.Fatalf("interconnect ListEnvironments: %v", out)
	}
	// EC2 keeps its query traffic.
	resp = signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte("Action=DescribeVpcs&Version=2016-11-15"),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, "ec2")
	if body := mustBody(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "DescribeVpcsResponse") {
		t.Fatalf("ec2 DescribeVpcs: %d %s", resp.StatusCode, body)
	}
}
