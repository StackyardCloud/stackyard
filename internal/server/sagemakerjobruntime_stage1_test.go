package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// smjrCall sends a signed Job Runtime request carrying the job ARN header.
func smjrCall(t *testing.T, ts *httptest.Server, path, job string, headers map[string]string, body string) (int, map[string]any, string) {
	t.Helper()
	h := map[string]string{"Content-Type": "application/json", "X-Amzn-SageMaker-Job-Arn": job}
	for k, v := range headers {
		h[k] = v
	}
	resp := signedRequestWithService(t, http.MethodPost, ts.URL+path, []byte(body), h, "sagemaker")
	raw := mustBody(t, resp)
	out := map[string]any{}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		_ = json.Unmarshal(raw, &out)
	}
	if code := resp.Header.Get("X-Amzn-ErrorType"); code != "" {
		out["__type"] = code
	}
	return resp.StatusCode, out, string(raw)
}

func smjrTestJob(t *testing.T, ts *httptest.Server, name, category string) string {
	t.Helper()
	status, out := jsonCall(t, ts, "SageMaker.CreateJob", "sagemaker", `{"JobName":"`+name+`","RoleArn":"arn:aws:iam::123456789012:role/r","JobCategory":"`+category+`","JobConfigSchemaVersion":"1.0.0","JobConfigDocument":"{\"epochs\":1}"}`)
	if status != http.StatusOK {
		t.Fatalf("create job: %d %v", status, out)
	}
	return fcStr(out, "JobArn")
}

func TestSageMakerJobRuntimeStage0Catalog(t *testing.T) {
	m := awsmodels.SageMakerJobRuntimeModel()
	if len(smjrOperations) != len(m.Operations) || len(smjrOperations) != 4 {
		t.Fatalf("catalog has %d operations, model %d", len(smjrOperations), len(m.Operations))
	}
	for _, op := range smjrOperations {
		if _, ok := m.Operations[op.Name]; !ok {
			t.Errorf("%s is not in the model", op.Name)
		}
	}
}

func TestSageMakerJobRuntimeRollouts(t *testing.T) {
	ts := newForecastTestServer(t)
	job := smjrTestJob(t, ts, "rft", "AgentRFT")
	if status, out := jsonCall(t, ts, "SageMaker.CreateJob", "sagemaker", `{"JobName":"rft","RoleArn":"arn:aws:iam::123456789012:role/r","JobCategory":"AgentRFT","JobConfigSchemaVersion":"1.0.0","JobConfigDocument":"{}"}`); status != http.StatusBadRequest || out["__type"] != "ResourceInUse" {
		t.Fatalf("duplicate job: %d %v", status, out)
	}
	if _, out := jsonCall(t, ts, "SageMaker.DescribeJob", "sagemaker", `{"JobName":"rft","JobCategory":"AgentRFT"}`); out["SecondaryStatus"] != "Training" || out["JobStatus"] != "InProgress" {
		t.Fatalf("describe: %v", out)
	}
	traj := map[string]string{"X-Amzn-SageMaker-Trajectory-Id": "t1"}
	status, out, _ := smjrCall(t, ts, "/sample", job, traj, `{"messages":[{"role":"user","content":"hi"}]}`)
	content := fcStr(fcObj(fcObjList(out["choices"])[0], "message"), "content")
	if status != http.StatusOK || content == "" {
		t.Fatalf("sample: %d %v", status, out)
	}
	if _, again, _ := smjrCall(t, ts, "/sample", job, map[string]string{"X-Amzn-SageMaker-Trajectory-Id": "t2"}, `{"messages":[{"role":"user","content":"hi"}]}`); fcStr(fcObj(fcObjList(again["choices"])[0], "message"), "content") == content {
		t.Fatal("different trajectories sampled the same completion")
	}
	if _, _, stream := smjrCall(t, ts, "/sample-with-response-stream", job, traj, `{}`); !strings.HasPrefix(stream, "data: ") || !strings.HasSuffix(stream, "data: [DONE]\n\n") {
		t.Fatalf("stream: %q", stream)
	}
	if status, out, _ := smjrCall(t, ts, "/update-reward", job, nil, `{"TrajectoryId":"none","Rewards":[1]}`); status != http.StatusNotFound {
		t.Fatalf("reward unknown trajectory: %d %v", status, out)
	}
	if status, out, _ := smjrCall(t, ts, "/update-reward", job, nil, `{"TrajectoryId":"t1","Rewards":[1,0.5],"ClientToken":"c1"}`); status != http.StatusOK {
		t.Fatalf("reward: %d %v", status, out)
	}
	if status, _, _ := smjrCall(t, ts, "/complete-rollout", job, nil, `{"TrajectoryId":"t1","Status":"ready"}`); status != http.StatusOK {
		t.Fatalf("complete: %d", status)
	}
	// A retried update is accepted; new rewards and samples are not.
	if status, _, _ := smjrCall(t, ts, "/update-reward", job, nil, `{"TrajectoryId":"t1","Rewards":[1,0.5],"ClientToken":"c1"}`); status != http.StatusOK {
		t.Fatalf("retried reward: %d", status)
	}
	if status, out, _ := smjrCall(t, ts, "/update-reward", job, nil, `{"TrajectoryId":"t1","Rewards":[2]}`); status != http.StatusConflict {
		t.Fatalf("reward after completion: %d %v", status, out)
	}
	if status, out, _ := smjrCall(t, ts, "/complete-rollout", job, nil, `{"TrajectoryId":"t1","Status":"failed"}`); status != http.StatusConflict {
		t.Fatalf("recomplete: %d %v", status, out)
	}
	if status, _, _ := smjrCall(t, ts, "/sample", job, traj, `{}`); status != http.StatusBadRequest {
		t.Fatalf("sample after completion: %d", status)
	}
	// Unknown jobs, malformed ARNs, other categories and stopped jobs.
	if status, out, _ := smjrCall(t, ts, "/sample", strings.Replace(job, "/rft", "/nope", 1), traj, `{}`); status != http.StatusNotFound || out["__type"] != "ResourceNotFoundException" {
		t.Fatalf("unknown job: %d %v", status, out)
	}
	if status, out, _ := smjrCall(t, ts, "/sample", "not-an-arn", traj, `{}`); status != http.StatusBadRequest || out["__type"] != "ValidationException" {
		t.Fatalf("bad arn: %d %v", status, out)
	}
	gen := smjrTestJob(t, ts, "gen", "SyntheticDataGeneration")
	if status, _, _ := smjrCall(t, ts, "/sample", gen, traj, `{}`); status != http.StatusBadRequest {
		t.Fatalf("non-RFT job: %d", status)
	}
	jsonCall(t, ts, "SageMaker.StopJob", "sagemaker", `{"JobName":"rft","JobCategory":"AgentRFT"}`)
	if status, _, _ := smjrCall(t, ts, "/sample", job, map[string]string{"X-Amzn-SageMaker-Trajectory-Id": "t3"}, `{}`); status != http.StatusBadRequest {
		t.Fatalf("stopped job: %d", status)
	}
	if status, out := jsonCall(t, ts, "SageMaker.DeleteJob", "sagemaker", `{"JobName":"rft","JobCategory":"AgentRFT"}`); status != http.StatusBadRequest || out["__type"] != "ResourceInUse" {
		t.Fatalf("delete stopping job: %d %v", status, out)
	}
	jsonCall(t, ts, "SageMaker.DescribeJob", "sagemaker", `{"JobName":"rft","JobCategory":"AgentRFT"}`)
	if status, _ := jsonCall(t, ts, "SageMaker.DeleteJob", "sagemaker", `{"JobName":"rft","JobCategory":"AgentRFT"}`); status != http.StatusOK {
		t.Fatalf("delete stopped job: %d", status)
	}
	if _, out := jsonCall(t, ts, "SageMaker.ListJobs", "sagemaker", `{"JobCategory":"SyntheticDataGeneration","SortBy":"Name"}`); len(out["JobSummaries"].([]any)) != 1 {
		t.Fatalf("list jobs: %v", out)
	}
}

// SageMaker, SageMaker Runtime and Feature Store Runtime keep their traffic.
func TestSageMakerJobRuntimeRouting(t *testing.T) {
	ts := newForecastTestServer(t)
	if status, out := jsonCall(t, ts, "SageMaker.ListModels", "sagemaker", `{}`); status != http.StatusOK || out["Models"] == nil {
		t.Fatalf("SageMaker ListModels: %d %v", status, out)
	}
	resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/endpoints/stackyard-endpoint/invocations", []byte(`{}`), map[string]string{"Content-Type": "application/json"}, "sagemaker")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SageMaker Runtime InvokeEndpoint: %d %s", resp.StatusCode, mustBody(t, resp))
	}
	resp = signedRequestWithService(t, http.MethodGet, ts.URL+"/FeatureGroup/none?RecordIdentifierValueAsString=1", nil, nil, "sagemaker")
	if body := string(mustBody(t, resp)); strings.Contains(body, "job") || resp.StatusCode == http.StatusOK {
		t.Fatalf("Feature Store Runtime GetRecord: %d %s", resp.StatusCode, body)
	}
	// Job Runtime paths signed for another service are not claimed.
	resp = signedRequestWithService(t, http.MethodPost, ts.URL+"/sample", []byte(`{}`), map[string]string{"X-Amzn-SageMaker-Job-Arn": "x"}, "bedrock")
	if resp.Header.Get("X-Amzn-ErrorType") == "ValidationException" && strings.Contains(string(mustBody(t, resp)), "JobArn") {
		t.Fatal("a bedrock-signed /sample reached Job Runtime")
	}
}
