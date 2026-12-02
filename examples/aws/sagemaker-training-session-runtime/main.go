// Command sagemaker-training-session-runtime runs SageMaker Training Session
// Runtime against Stackyard: it creates a training session with the
// SageMaker control plane, runs forward-backward passes and optimizer steps
// (the loss falls), saves the weights, samples from them, and reads the
// session's billable token usage.
//
// The SDK has no SageMaker Training Session Runtime module in this
// repository's go.mod, so requests are signed by hand (service "sagemaker").
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials"
)

func main() {
	c := newClient()
	fmt.Printf("Stackyard SageMaker Training Session Runtime client using %s\n", c.endpoint)
	name := fmt.Sprintf("session-%d", time.Now().UnixNano()%1_000_000_000)
	c.sagemaker("CreateTrainingSession", map[string]any{"TrainingSessionName": name, "RoleArn": "arn:aws:iam::123456789012:role/train",
		"LoraConfig":   map[string]any{"Rank": 8, "Alpha": 16},
		"ModelConfig":  map[string]any{"BaseModelArn": "arn:aws:sagemaker:us-east-1:aws:hub-content/SageMakerPublicHub/Model/meta-textgeneration-llama-3-8b"},
		"OutputConfig": map[string]any{"S3Location": map[string]any{"Path": "s3://training-output/sessions/"}}})
	base := "/v1/training-sessions/" + url.PathEscape(name)
	prompt := map[string]any{"chunks": []any{map[string]any{"tokens": []int{101, 2023, 2003, 1037}, "type": "encoded_text"}}}

	seq := 0
	train := func(config map[string]any) map[string]any {
		seq++
		id := c.call(http.MethodPost, base+"/operations", map[string]any{"sequenceNumber": seq, "operationConfig": config})["operationId"].(string)
		return c.result(base + "/operations/" + id)
	}
	for step := 1; step <= 3; step++ {
		res := train(map[string]any{"forwardBackward": map[string]any{"lossFnName": "cross_entropy", "datumList": []any{map[string]any{"modelInput": prompt}}}})
		loss := res["operationResult"].(map[string]any)["forwardBackward"].(map[string]any)["metrics"].(map[string]any)["loss"]
		train(map[string]any{"optimizerStep": map[string]any{"adamParamsConfig": map[string]any{"learningRate": 0.0001}}})
		fmt.Printf("step %d: loss %.4f\n", step, loss)
	}
	saved := train(map[string]any{"saveWeights": map[string]any{"description": "after 3 steps"}})
	weights := saved["operationResult"].(map[string]any)["saveWeights"].(map[string]any)["modelPackageArn"].(string)
	fmt.Printf("saved weights to %s\n", weights)

	id := c.call(http.MethodPost, base+"/sampling-operations", map[string]any{"operationConfig": map[string]any{"sample": map[string]any{
		"prompt": prompt, "numSamples": 2, "modelPackageArn": weights, "samplingParams": map[string]any{"maxTokens": 512, "seed": 42}}}})["operationId"].(string)
	sample := c.result(base + "/sampling-operations/" + id)
	for i, s := range sample["operationResult"].(map[string]any)["sample"].(map[string]any)["sequences"].([]any) {
		fmt.Printf("sample %d: %v\n", i, s.(map[string]any)["tokens"])
	}
	detail := c.sagemaker("DescribeTrainingSession", map[string]any{"TrainingSessionName": name})["TrainingSessionDetail"].(map[string]any)
	fmt.Printf("session %v, last sequence %v, usage %v\n", detail["TrainingSessionStatus"], detail["LastReceivedSequenceNumber"], detail["BillableTokenUsage"])
	c.sagemaker("StopTrainingSession", map[string]any{"TrainingSessionName": name})
	c.sagemaker("DeleteTrainingSession", map[string]any{"TrainingSessionName": name})
	fmt.Println("stopped and deleted the session")
}

// result fetches an operation until it settles.
func (c client) result(path string) map[string]any {
	for i := 0; i < 5; i++ {
		out := decode(c.send(http.MethodGet, path, "sagemaker", nil, nil))
		switch out["status"] {
		case "Completed":
			return out
		case "Failed":
			exitf("%s failed: %v", path, out["errorDetails"])
		}
	}
	exitf("%s did not complete", path)
	return nil
}

func (c client) call(method, path string, payload any) map[string]any {
	return decode(c.send(method, path, "sagemaker", map[string]string{"Content-Type": "application/json"}, mustJSON(payload)))
}

func (c client) sagemaker(op string, payload any) map[string]any {
	return decode(c.send(http.MethodPost, "/", "sagemaker", map[string]string{
		"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "SageMaker." + op}, mustJSON(payload)))
}

type client struct {
	endpoint, region string
	creds            aws.CredentialsProvider
}

func newClient() client {
	return client{
		endpoint: strings.TrimRight(getenv("STACKYARD_ENDPOINT", "http://localhost:4566"), "/"),
		region:   getenv("AWS_REGION", "us-east-1"),
		creds: credentials.NewStaticCredentialsProvider(
			getenv("AWS_ACCESS_KEY_ID", "stackyard"), getenv("AWS_SECRET_ACCESS_KEY", "stackyard"), ""),
	}
}

// send signs a request for service and exits unless it returns 2xx.
func (c client) send(method, path, service string, headers map[string]string, body []byte) []byte {
	ctx := context.Background()
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint+path, bytes.NewReader(body))
	if err != nil {
		exitf("%s %s: %v", method, path, err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	creds, err := c.creds.Retrieve(ctx)
	if err != nil {
		exitf("credentials: %v", err)
	}
	sum := sha256.Sum256(body)
	payloadHash := hex.EncodeToString(sum[:])
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if err := v4.NewSigner().SignHTTP(ctx, creds, req, payloadHash, service, c.region, time.Now()); err != nil {
		exitf("sign: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		exitf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		exitf("%s %s: HTTP %d: %s", method, path, resp.StatusCode, raw)
	}
	return raw
}

func decode(raw []byte) map[string]any {
	out := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			exitf("decode %q: %v", raw, err)
		}
	}
	return out
}

func mustJSON(v any) []byte {
	raw, err := json.Marshal(v)
	if err != nil {
		exitf("encode: %v", err)
	}
	return raw
}

func getenv(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func exitf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}
