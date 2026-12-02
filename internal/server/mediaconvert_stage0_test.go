package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

func TestMediaConvertStage0CatalogMatchesModel(t *testing.T) {
	m := awsmodels.MediaConvertModel()
	if len(mcvOperations) != len(m.Operations) || len(mcvOperations) != 34 {
		t.Fatalf("catalog has %d operations, model %d", len(mcvOperations), len(m.Operations))
	}
	for _, op := range mcvOperations {
		if _, ok := m.Operations[op.Name]; !ok {
			t.Errorf("%s is not in the model", op.Name)
		}
		if !strings.HasPrefix(op.URI, mcvPathPrefix) {
			t.Errorf("%s path %s is outside %s", op.Name, op.URI, mcvPathPrefix)
		}
	}
}

// MediaConvert claims only mediaconvert-signed requests under /2017-08-29/;
// its media neighbours keep their traffic.
func TestMediaConvertStage0Routing(t *testing.T) {
	_, ts := bdaTestServer(t)
	if status, out := bdaCall(t, ts, http.MethodGet, "/2017-08-29/queues", "", mcvSigningName); status != http.StatusOK || out["queues"] == nil {
		t.Fatalf("ListQueues: %d %v", status, out)
	}
	if status, out := bdaCall(t, ts, http.MethodGet, "/2017-08-29/nothing", "", mcvSigningName); status != http.StatusNotFound || out["__type"] != "NotFoundException" {
		t.Fatalf("unknown path: %d %v", status, out)
	}
	if status, out := bdaCall(t, ts, http.MethodGet, "/2017-08-29/queues?maxResults=0", "", mcvSigningName); status != http.StatusBadRequest || out["__type"] != "BadRequestException" {
		t.Fatalf("bad maxResults: %d %v", status, out)
	}
	for _, tc := range []struct{ method, path, service, body string }{
		{http.MethodGet, "/v1/bridges", "mediaconnect", ""},
		{http.MethodGet, "/channelGroup", "mediapackagev2", ""},
		{http.MethodGet, "/assets", "mediapackage-vod", ""},
		{http.MethodGet, "/channels", "mediatailor", ""},
		{http.MethodPost, "/ListChannels", "ivs", "{}"},
		{http.MethodGet, "/v1/feeds", "elemental-inference", ""},
	} {
		status, out := bdaCall(t, ts, tc.method, tc.path, tc.body, tc.service)
		if status != http.StatusOK {
			t.Errorf("%s %s (%s): %d %v", tc.method, tc.path, tc.service, status, out)
		}
	}
	if status, out := jsonCall(t, ts, "MediaStore_20170901.ListContainers", "mediastore", `{}`); status != http.StatusOK || out["Containers"] == nil {
		t.Errorf("MediaStore ListContainers: %d %v", status, out)
	}
	// MediaStore Data and other signers never reach MediaConvert, even on
	// its paths.
	for _, svc := range []string{"mediastore", "mediapackage-vod", "mediaconnect"} {
		_, out := bdaCall(t, ts, http.MethodGet, "/2017-08-29/queues", "", svc)
		if out["queues"] != nil || strings.Contains(fcStr(out, "message"), "MediaConvert") {
			t.Errorf("a %s-signed request reached MediaConvert: %v", svc, out)
		}
	}
}
