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

// Stage 0: the catalog matches the model, every operation has a handler, and
// routing leaves neighbouring media services their traffic.

func newMlvTestServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	srv, ts := newRjdTestServer(t)
	srv.mediaLive.settle = 50 * time.Millisecond
	return srv, ts
}

func mlvSettle() { time.Sleep(90 * time.Millisecond) }

func mlvDo(t *testing.T, ts *httptest.Server, method, path, body string, want int) map[string]any {
	t.Helper()
	status, out := rjdCall(t, ts, "medialive", method, path, body)
	if status != want {
		t.Fatalf("%s %s: want %d, got %d %v", method, path, want, status, out)
	}
	return out
}

func TestMediaLiveCatalogMatchesModel(t *testing.T) {
	model := awsmodels.MediaLiveModel()
	if len(mlvOperations) != 123 || len(model.Operations) != len(mlvOperations) || len(mlvOperationsStatus) != len(mlvOperations) {
		t.Fatalf("catalog %d, status %d, model %d", len(mlvOperations), len(mlvOperationsStatus), len(model.Operations))
	}
	for _, op := range mlvOperations {
		if _, ok := model.Operations[op.Name]; !ok {
			t.Errorf("%s is not in the model", op.Name)
		}
		if mlvHandlers[op.Name] == nil && op.Name != "DescribeInputDeviceThumbnail" {
			t.Errorf("%s has no handler", op.Name)
		}
	}
}

func TestMediaLiveRoutingKeepsNeighbours(t *testing.T) {
	_, ts := newMlvTestServer(t)
	if out := mlvDo(t, ts, "GET", "/prod/channels", "", http.StatusOK); out["channels"] == nil {
		t.Fatalf("ListChannels: %v", out)
	}
	// Neighbouring media services keep their own paths.
	for _, c := range []struct{ service, method, path, want string }{
		{"mediaconnect", "GET", "/v1/flows", "Flows"},
		{"mediapackagev2", "GET", "/channelGroup", "Items"},
		{"ivs", "POST", "/ListChannels", "channels"},
		{"mediatailor", "GET", "/playbackConfigurations", "Items"},
		{"mediapackage-vod", "GET", "/packaging_groups", "packagingGroups"},
	} {
		resp := signedRequestWithService(t, c.method, ts.URL+c.path, []byte(`{}`), map[string]string{"Content-Type": "application/json"}, c.service)
		body := string(mustBody(t, resp))
		if resp.StatusCode != http.StatusOK || !strings.Contains(body, c.want) {
			t.Fatalf("%s %s %s: %d %s", c.service, c.method, c.path, resp.StatusCode, body)
		}
	}
	resp := signedRequestWithService(t, "POST", ts.URL+"/", []byte(`{}`), map[string]string{
		"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "MediaStore_20170901.ListContainers"}, "mediastore")
	if body := string(mustBody(t, resp)); resp.StatusCode != http.StatusOK || !strings.Contains(body, "Containers") {
		t.Fatalf("MediaStore ListContainers: %d %s", resp.StatusCode, body)
	}
	// MediaLive paths signed for another service aren't claimed.
	resp = signedRequestWithService(t, "GET", ts.URL+"/prod/channels", nil, nil, "mediaconnect")
	var out map[string]any
	_ = json.Unmarshal(mustBody(t, resp), &out)
	if out["channels"] != nil {
		t.Fatalf("a mediaconnect-signed request was served by MediaLive: %v", out)
	}
	// Unknown MediaLive paths are refused, not passed on.
	status, body := rjdCall(t, ts, "medialive", "GET", "/prod/nothing-here", "")
	if status != http.StatusNotFound || body["__code"] != "NotFoundException" {
		t.Fatalf("unknown path: %d %v", status, body)
	}
}
