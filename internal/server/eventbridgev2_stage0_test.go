package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// EventBridge, Pipes, Scheduler and Schemas keep their traffic; only the
// AWSEventsV2 path and target reach EventBridge V2.
func TestEventBridgeV2Stage0NeighboursKeepTheirTraffic(t *testing.T) {
	_, ts := newOmniTestServer(t)
	cborOK(t, ts, ebv2API, "CreateEventBus", map[string]any{"Name": "v2-only"})

	// EventBridge's JSON API, whose router matches any "AWSEvents" prefix.
	for _, target := range []string{"AWSEvents.ListEventBuses", "AWSEvents_2015-10-07.ListEventBuses"} {
		resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte(`{}`), map[string]string{
			"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": target,
		}, "events")
		body := string(mustBody(t, resp))
		if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"default"`) || strings.Contains(body, "v2-only") {
			t.Fatalf("%s: %d %s", target, resp.StatusCode, body)
		}
	}
	resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte(`{"Name":"v1-bus"}`), map[string]string{
		"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "AWSEvents.CreateEventBus",
	}, "events")
	if body := mustBody(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(string(body), ":event-bus/v1-bus") {
		t.Fatalf("v1 CreateEventBus: %d %s", resp.StatusCode, body)
	}
	// The V2 target prefix reaches V2 (JSON 1.0), and only V2 buses show.
	out := cborJSONOK(t, ts, ebv2API, "ListEventBuses", `{}`)
	if raw, _ := json.Marshal(out); len(out["EventBuses"].([]any)) != 1 || !strings.Contains(string(raw), "v2-only") {
		t.Fatalf("V2 JSON ListEventBuses: %s", raw)
	}

	for _, c := range []struct{ name, signing, path, want string }{
		{"pipes", "pipes", "/v1/pipes", "Pipes"},
		{"scheduler", "scheduler", "/schedules", "Schedules"},
		{"schemas", "schemas", "/v1/registries", "Registries"},
	} {
		resp := signedRequestWithService(t, http.MethodGet, ts.URL+c.path, nil, nil, c.signing)
		if body := mustBody(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(string(body), c.want) {
			t.Errorf("%s: %d %s", c.name, resp.StatusCode, body)
		}
	}
	// V2 requests signed for another service are never served as V2.
	resp = signedRequestWithService(t, http.MethodPost, ts.URL+"/service/AWSEventsV2/operation/ListEventBuses", nil,
		map[string]string{"Smithy-Protocol": "rpc-v2-cbor"}, "pipes")
	if body := mustBody(t, resp); resp.StatusCode == http.StatusOK {
		t.Fatalf("pipes-signed V2 request served: %x", body)
	}
	resp = signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte(`{}`), map[string]string{
		"Content-Type": "application/x-amz-json-1.0", "X-Amz-Target": "AWSEventsV2.ListEventBuses",
	}, "scheduler")
	if body := mustBody(t, resp); resp.StatusCode == http.StatusOK && strings.Contains(string(body), "v2-only") {
		t.Fatalf("scheduler-signed V2 target served: %s", body)
	}
}

func TestEventBridgeV2Stage0Framing(t *testing.T) {
	_, ts := newOmniTestServer(t)
	status, _, out := cborRawCall(t, ts, ebv2API, "ListEventBuses", []byte{0xa1, 0x64, 'n', 'o', 'p', 'e', 0x01}, nil)
	if status != http.StatusBadRequest || out["__type"] != "com.amazonaws.eventbridgev2#InvalidInputException" || out["Message"] == nil {
		t.Fatalf("unknown member: %d %v", status, out)
	}
	if name, _ := cborFail(t, ts, ebv2API, "DescribeEventBus", map[string]any{"EventBusArn": "arn:aws:events:us-east-1:123456789012:event-busv2/none/abcdefghijklmnopqrstuvwxy"}, http.StatusNotFound); name != "ResourceNotFoundException" {
		t.Fatalf("missing bus: %s", name)
	}
	// V1 bus ARNs don't fit the V2 shape.
	if name, _ := cborFail(t, ts, ebv2API, "DescribeEventBus", map[string]any{"EventBusArn": "arn:aws:events:us-east-1:123456789012:event-bus/default"}, http.StatusBadRequest); name != "InvalidInputException" {
		t.Fatalf("v1 ARN: %s", name)
	}
}
