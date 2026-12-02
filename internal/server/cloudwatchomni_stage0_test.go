package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// newOmniTestServer is a CBOR test server whose Omni and EventBridge V2
// transitions complete on the next read.
func newOmniTestServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	srv, ts := newCBORTestServer(t)
	srv.cloudWatchOmni.mu.Lock()
	srv.cloudWatchOmni.step = 0
	srv.cloudWatchOmni.mu.Unlock()
	srv.eventBridgeV2.mu.Lock()
	srv.eventBridgeV2.step = 0
	srv.eventBridgeV2.mu.Unlock()
	return srv, ts
}

func TestCloudWatchOmniStage0CatalogMatchesModel(t *testing.T) {
	for _, c := range []struct {
		ops   []cborOperation
		model *awsmodels.Model
		api   *cborAPI
		want  int
	}{
		{cwoOperations, awsmodels.CloudWatchOmniModel(), cwoAPI, 62},
		{ebv2Operations, awsmodels.EventBridgeV2Model(), ebv2API, 26},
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

func cwoQueryCall(t *testing.T, ts *httptest.Server, signing, body string) (int, string) {
	t.Helper()
	resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte(body), map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
	}, signing)
	return resp.StatusCode, string(mustBody(t, resp))
}

// CloudWatch shares Omni's signing name: its query traffic, signed either
// way, its JSON target and its own rpc-v2-cbor path all stay with it.
func TestCloudWatchOmniStage0CloudWatchKeepsItsTraffic(t *testing.T) {
	_, ts := newOmniTestServer(t)
	// Signed cloudwatch (Omni's signing name) a query request is still
	// CloudWatch's: it answers it, here refusing the credential scope.
	if status, body := cwoQueryCall(t, ts, "cloudwatch", "Action=DescribeAlarms&Version=2010-08-01"); status != http.StatusForbidden ||
		!strings.Contains(body, "<ErrorResponse xmlns=\"http://monitoring.amazonaws.com/doc/2010-08-01/\">") {
		t.Fatalf("cloudwatch-signed query: %d %s", status, body)
	}
	for _, signing := range []string{"monitoring"} {
		if status, body := cwoQueryCall(t, ts, signing, "Action=PutMetricAlarm&Version=2010-08-01&AlarmName=omni-"+signing); status != http.StatusOK || !strings.Contains(body, "PutMetricAlarmResponse") {
			t.Fatalf("%s PutMetricAlarm: %d %s", signing, status, body)
		}
		if status, body := cwoQueryCall(t, ts, signing, "Action=DescribeAlarms&Version=2010-08-01"); status != http.StatusOK || !strings.Contains(body, "omni-"+signing) {
			t.Fatalf("%s DescribeAlarms: %d %s", signing, status, body)
		}
		if status, body := cwoQueryCall(t, ts, signing, "Action=PutDashboard&Version=2010-08-01&DashboardName=omni-board&DashboardBody=%7B%7D"); status != http.StatusOK || !strings.Contains(body, "PutDashboardResponse") {
			t.Fatalf("%s PutDashboard: %d %s", signing, status, body)
		}
		if status, body := cwoQueryCall(t, ts, signing, "Action=ListDashboards&Version=2010-08-01"); status != http.StatusOK || !strings.Contains(body, "omni-board") {
			t.Fatalf("%s ListDashboards: %d %s", signing, status, body)
		}
		if status, body := cwoQueryCall(t, ts, signing, "Action=PutMetricData&Version=2010-08-01&Namespace=App&MetricData.member.1.MetricName=Latency&MetricData.member.1.Value=1"); status != http.StatusOK || !strings.Contains(body, "PutMetricDataResponse") {
			t.Fatalf("%s PutMetricData: %d %s", signing, status, body)
		}
	}
	// Query with Action in the URL.
	resp := signedRequestWithService(t, http.MethodGet, ts.URL+"/?Action=ListMetrics&Version=2010-08-01", nil, nil, "monitoring")
	if body := mustBody(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "ListMetricsResponse") {
		t.Fatalf("GET ListMetrics: %d %s", resp.StatusCode, body)
	}
	// CloudWatch's JSON target and its own rpc-v2-cbor path are never Omni's.
	resp = signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte(`{}`), map[string]string{
		"Content-Type": "application/x-amz-json-1.0", "X-Amz-Target": "GraniteServiceVersion20100801.ListDashboards",
	}, "cloudwatch")
	if body := mustBody(t, resp); resp.Header.Get("Smithy-Protocol") != "" || strings.Contains(string(body), "cloudwatchomni") {
		t.Fatalf("CloudWatch JSON target served by Omni: %d %s", resp.StatusCode, body)
	}
	resp = signedRequestWithService(t, http.MethodPost, ts.URL+"/service/GraniteServiceVersion20100801/operation/ListDashboards", nil,
		map[string]string{"Smithy-Protocol": "rpc-v2-cbor"}, "cloudwatch")
	if body := mustBody(t, resp); strings.Contains(string(body), "cloudwatchomni") {
		t.Fatalf("CloudWatch CBOR path served by Omni: %d %x", resp.StatusCode, body)
	}
	// Omni requests signed for another service are refused, not served.
	resp = signedRequestWithService(t, http.MethodPost, ts.URL+"/service/CloudWatchOmniFrontend/operation/ListDomains", nil,
		map[string]string{"Smithy-Protocol": "rpc-v2-cbor"}, "logs")
	if body := mustBody(t, resp); resp.StatusCode == http.StatusOK {
		t.Fatalf("logs-signed Omni request was served: %x", body)
	}
	// CloudWatch Logs keeps its JSON traffic.
	resp = signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte(`{}`), map[string]string{
		"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "Logs_20140328.DescribeLogGroups",
	}, "logs")
	if body := mustBody(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "logGroups") {
		t.Fatalf("logs DescribeLogGroups: %d %s", resp.StatusCode, body)
	}
	// Omni itself answers on both wire formats.
	if out := cborOK(t, ts, cwoAPI, "ListDomains", map[string]any{}); out["items"] == nil {
		t.Fatalf("cbor ListDomains: %v", out)
	}
	out := cborJSONOK(t, ts, cwoAPI, "GetIntelligenceConfiguration", `{}`)
	if raw, _ := json.Marshal(out); out["accountId"] != cwoAccount {
		t.Fatalf("json GetIntelligenceConfiguration: %s", raw)
	}
}

func TestCloudWatchOmniStage0Framing(t *testing.T) {
	_, ts := newOmniTestServer(t)
	for name, c := range map[string]struct {
		body    []byte
		headers map[string]string
		status  int
		code    string
	}{
		"missing Smithy-Protocol": {nil, map[string]string{"Smithy-Protocol": ""}, http.StatusBadRequest, "ValidationException"},
		"not CBOR":                {[]byte("{}"), nil, http.StatusBadRequest, "SerializationException"},
		"unknown member":          {[]byte{0xa1, 0x64, 'n', 'o', 'p', 'e', 0x01}, nil, http.StatusBadRequest, "ValidationException"},
	} {
		status, _, out := cborRawCall(t, ts, cwoAPI, "ListDomains", c.body, c.headers)
		if status != c.status || out["__type"] != "com.amazonaws.cloudwatchomni#"+c.code {
			t.Errorf("%s: %d %v", name, status, out)
		}
	}
	// Missing required members are refused by the model check.
	if name, _ := cborFail(t, ts, cwoAPI, "GetDomain", map[string]any{}, http.StatusBadRequest); name != "ValidationException" {
		t.Fatalf("missing domainId: %s", name)
	}
	name, out := cborFail(t, ts, cwoAPI, "GetDomain", map[string]any{"domainId": "d-missing"}, http.StatusNotFound)
	if name != "ResourceNotFoundException" || out["resourceId"] != "d-missing" || out["resourceType"] != "Domain" || out["message"] == nil {
		t.Fatalf("not found: %s %v", name, out)
	}
}
