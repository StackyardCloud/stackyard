package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

func smtsrCall(t *testing.T, ts *httptest.Server, method, path, body string) (int, map[string]any) {
	t.Helper()
	var raw []byte
	if body != "" {
		raw = []byte(body)
	}
	resp := signedRequestWithService(t, method, ts.URL+path, raw, map[string]string{"Content-Type": "application/json"}, "sagemaker")
	data := mustBody(t, resp)
	out := map[string]any{}
	if err := json.Unmarshal(data, &out); err != nil && len(data) > 0 && !strings.HasPrefix(string(data), "data:") {
		t.Fatalf("%s %s: %q", method, path, data)
	}
	if code := resp.Header.Get("X-Amzn-ErrorType"); code != "" {
		out["__type"] = code
	}
	return resp.StatusCode, out
}

func smtsrTestSession(t *testing.T, ts *httptest.Server, name string) {
	t.Helper()
	status, out := jsonCall(t, ts, "SageMaker.CreateTrainingSession", "sagemaker", `{"TrainingSessionName":"`+name+`","LoraConfig":{"Rank":8,"Alpha":16},"RoleArn":"arn:aws:iam::123456789012:role/r",`+
		`"ModelPackageGroupArn":"arn:aws:sagemaker:us-east-1:123456789012:model-package-group/tuned",`+
		`"ModelConfig":{"BaseModelArn":"arn:aws:sagemaker:us-east-1:aws:hub-content/SageMakerPublicHub/Model/llama-3"},"OutputConfig":{"S3Location":{"Path":"s3://out/ts/"}}}`)
	if status != http.StatusOK {
		t.Fatalf("create session: %d %v", status, out)
	}
}

// smtsrResult fetches an operation until it settles.
func smtsrResult(t *testing.T, ts *httptest.Server, kind, session, id string) map[string]any {
	t.Helper()
	var out map[string]any
	for i := 0; i < 2; i++ {
		_, out = smtsrCall(t, ts, http.MethodGet, "/v1/training-sessions/"+session+"/"+kind+"/"+id, "")
	}
	return out
}

func TestSageMakerTrainingSessionRuntimeStage0Catalog(t *testing.T) {
	m := awsmodels.SageMakerTrainingSessionRuntimeModel()
	if len(smtsrOperations) != len(m.Operations) || len(smtsrOperations) != 6 {
		t.Fatalf("catalog has %d operations, model %d", len(smtsrOperations), len(m.Operations))
	}
}

func TestSageMakerTrainingSessionRuntimeTraining(t *testing.T) {
	ts := newForecastTestServer(t)
	if status, out := smtsrCall(t, ts, http.MethodPost, "/v1/training-sessions/none/operations", `{"sequenceNumber":1,"operationConfig":{"saveWeights":{}}}`); status != http.StatusNotFound {
		t.Fatalf("missing session: %d %v", status, out)
	}
	smtsrTestSession(t, ts, "sess")
	fb := `{"sequenceNumber":%d,"operationConfig":{"forwardBackward":{"lossFnName":"cross_entropy","datumList":[{"modelInput":{"chunks":[{"tokens":[1,2,3,4],"type":"encoded_text"}]}}]}}}`
	seq := func(n string) string { return strings.Replace(fb, "%d", n, 1) }
	if status, out := smtsrCall(t, ts, http.MethodPost, "/v1/training-sessions/sess/operations", seq("2")); status != http.StatusConflict {
		t.Fatalf("out of order: %d %v", status, out)
	}
	if status, out := smtsrCall(t, ts, http.MethodPost, "/v1/training-sessions/sess/operations", `{"sequenceNumber":1,"operationConfig":{"saveWeights":{},"saveState":{}}}`); status != http.StatusBadRequest {
		t.Fatalf("two configs: %d %v", status, out)
	}
	_, first := smtsrCall(t, ts, http.MethodPost, "/v1/training-sessions/sess/operations", seq("1"))
	if _, out := smtsrCall(t, ts, http.MethodGet, "/v1/training-sessions/sess/operations/"+fcStr(first, "operationId"), ""); out["status"] != "InProgress" {
		t.Fatalf("first read: %v", out)
	}
	res := smtsrResult(t, ts, "operations", "sess", fcStr(first, "operationId"))
	loss1, _ := fcNum(fcObj(fcObj(fcObj(res, "operationResult"), "forwardBackward"), "metrics"), "loss")
	if res["status"] != "Completed" || loss1 <= 0 {
		t.Fatalf("forwardBackward: %v", res)
	}
	smtsrCall(t, ts, http.MethodPost, "/v1/training-sessions/sess/operations", `{"sequenceNumber":2,"clientToken":"step-2","operationConfig":{"optimizerStep":{"adamParamsConfig":{"learningRate":0.001}}}}`)
	// A retried client token returns the same operation without a new sequence number.
	_, a := smtsrCall(t, ts, http.MethodPost, "/v1/training-sessions/sess/operations", `{"sequenceNumber":2,"clientToken":"step-2","operationConfig":{"optimizerStep":{"adamParamsConfig":{"learningRate":0.001}}}}`)
	if a["operationId"] == nil {
		t.Fatalf("retry: %v", a)
	}
	_, second := smtsrCall(t, ts, http.MethodPost, "/v1/training-sessions/sess/operations", seq("3"))
	res = smtsrResult(t, ts, "operations", "sess", fcStr(second, "operationId"))
	loss2, _ := fcNum(fcObj(fcObj(fcObj(res, "operationResult"), "forwardBackward"), "metrics"), "loss")
	if loss2 >= loss1 {
		t.Fatalf("loss did not fall after a step: %v -> %v", loss1, loss2)
	}
	_, save := smtsrCall(t, ts, http.MethodPost, "/v1/training-sessions/sess/operations", `{"sequenceNumber":4,"operationConfig":{"saveWeights":{}}}`)
	pkg := fcStr(fcObj(fcObj(smtsrResult(t, ts, "operations", "sess", fcStr(save, "operationId")), "operationResult"), "saveWeights"), "modelPackageArn")
	if !strings.HasSuffix(pkg, ":model-package/tuned/1") {
		t.Fatalf("saved weights: %s", pkg)
	}
	_, load := smtsrCall(t, ts, http.MethodPost, "/v1/training-sessions/sess/operations", `{"sequenceNumber":5,"operationConfig":{"loadState":{"modelPackageArn":"`+pkg+`","loadOptimizer":true}}}`)
	if res := smtsrResult(t, ts, "operations", "sess", fcStr(load, "operationId")); res["status"] != "Failed" {
		t.Fatalf("loading weights as state: %v", res)
	}

	// Sampling from saved weights is deterministic and differs from the base model.
	sample := `{"operationConfig":{"sample":{"prompt":{"chunks":[{"tokens":[7,8],"type":"encoded_text"}]},"numSamples":2,"samplingParams":{"maxTokens":512,"seed":1,"temperature":0}%s}}}`
	_, s1 := smtsrCall(t, ts, http.MethodPost, "/v1/training-sessions/sess/sampling-operations", strings.Replace(sample, "%s", "", 1))
	_, s2 := smtsrCall(t, ts, http.MethodPost, "/v1/training-sessions/sess/sampling-operations", strings.Replace(sample, "%s", `,"modelPackageArn":"`+pkg+`"`, 1))
	seqs1 := fcObjList(fcObj(fcObj(smtsrResult(t, ts, "sampling-operations", "sess", fcStr(s1, "operationId")), "operationResult"), "sample")["sequences"])
	seqs2 := fcObjList(fcObj(fcObj(smtsrResult(t, ts, "sampling-operations", "sess", fcStr(s2, "operationId")), "operationResult"), "sample")["sequences"])
	if len(seqs1) != 2 || len(seqs2) != 2 {
		t.Fatalf("samples: %v %v", seqs1, seqs2)
	}
	j1, _ := json.Marshal(seqs1[0]["tokens"])
	j1b, _ := json.Marshal(seqs1[1]["tokens"])
	j2, _ := json.Marshal(seqs2[0]["tokens"])
	if string(j1) != string(j1b) || string(j1) == string(j2) {
		t.Fatalf("greedy samples should match each other and differ by weights: %s %s %s", j1, j1b, j2)
	}
	if status, out := smtsrCall(t, ts, http.MethodPost, "/training-sessions/sess/sample", `{"prompt":"hello"}`); status != http.StatusOK || fcObjList(out["choices"]) == nil {
		t.Fatalf("sample blob: %d %v", status, out)
	}
	_, desc := jsonCall(t, ts, "SageMaker.DescribeTrainingSession", "sagemaker", `{"TrainingSessionName":"sess"}`)
	d := fcObj(desc, "TrainingSessionDetail")
	usage := fcObj(d, "BillableTokenUsage")
	if d["LastReceivedSequenceNumber"] != float64(5) || usage["TrainingTokenCount"] != float64(8) || usage["SampleTokenCount"] == float64(0) {
		t.Fatalf("session: %v", d)
	}
	// A stopped session takes no more operations.
	jsonCall(t, ts, "SageMaker.StopTrainingSession", "sagemaker", `{"TrainingSessionName":"sess"}`)
	if status, _ := smtsrCall(t, ts, http.MethodPost, "/v1/training-sessions/sess/operations", seq("6")); status != http.StatusConflict {
		t.Fatalf("stopped session: %d", status)
	}
	if _, out := jsonCall(t, ts, "SageMaker.DescribeTrainingSession", "sagemaker", `{"TrainingSessionName":"sess"}`); fcObj(out, "TrainingSessionDetail")["TrainingSessionStatus"] != "Stopped" {
		t.Fatalf("stopped: %v", out)
	}
	if _, out := jsonCall(t, ts, "SageMaker.ListTrainingSessions", "sagemaker", `{"StatusEquals":"Stopped"}`); len(out["TrainingSessionSummaries"].([]any)) != 1 {
		t.Fatalf("list: %v", out)
	}
	jsonCall(t, ts, "SageMaker.DeleteTrainingSession", "sagemaker", `{"TrainingSessionName":"sess"}`)
	if status, _ := smtsrCall(t, ts, http.MethodGet, "/v1/training-sessions/sess/operations/"+fcStr(first, "operationId"), ""); status != http.StatusNotFound {
		t.Fatalf("deleted session: %d", status)
	}
}

// Stored results are bounded: the oldest operations are forgotten.
func TestSageMakerTrainingSessionRuntimeEviction(t *testing.T) {
	st := newSageMakerTrainingSessionRuntimeStore()
	first := st.add("s|g", &smtsrOp{result: map[string]any{"x": strings.Repeat("a", 1000)}})
	for i := 0; i < smtsrMaxOps; i++ {
		st.add("s|g", &smtsrOp{result: map[string]any{}})
	}
	if _, err := st.result("s|g", first); err == nil || err.status != http.StatusNotFound {
		t.Fatalf("oldest operation kept: %v", err)
	}
	if len(st.fifo) != smtsrMaxOps || st.bytes > smtsrMaxOps*4 {
		t.Fatalf("fifo %d bytes %d", len(st.fifo), st.bytes)
	}
}
