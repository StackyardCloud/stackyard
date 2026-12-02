// Command sagemaker-job-runtime runs SageMaker Job Runtime against
// Stackyard: it creates an AgentRFT job with the SageMaker control plane,
// samples completions for two rollout trajectories (one streamed), records
// their rewards and completes them, then stops the job.
//
// The SDK has no SageMaker Job Runtime module in this repository's go.mod, so
// requests are signed by hand (service "sagemaker").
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
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials"
)

func main() {
	c := newClient()
	fmt.Printf("Stackyard SageMaker Job Runtime client using %s\n", c.endpoint)
	name := fmt.Sprintf("rft-%d", time.Now().UnixNano()%1_000_000_000)
	job := c.sagemaker("CreateJob", map[string]any{"JobName": name, "RoleArn": "arn:aws:iam::123456789012:role/rft",
		"JobCategory": "AgentRFT", "JobConfigSchemaVersion": "1.0.0", "JobConfigDocument": `{"baseModel":"llama-3-8b","epochs":1}`})["JobArn"].(string)
	desc := c.sagemaker("DescribeJob", map[string]any{"JobName": name, "JobCategory": "AgentRFT"})
	fmt.Printf("job %s is %v (%v)\n", job, desc["JobStatus"], desc["SecondaryStatus"])

	prompt := mustJSON(map[string]any{"messages": []any{map[string]any{"role": "user", "content": "Plan the next step."}}})
	for i, traj := range []string{"trajectory-1", "trajectory-2"} {
		headers := map[string]string{"Content-Type": "application/json", "X-Amzn-SageMaker-Job-Arn": job, "X-Amzn-SageMaker-Trajectory-Id": traj}
		if i == 0 {
			out := decode(c.send(http.MethodPost, "/sample", "sagemaker", headers, prompt))
			fmt.Printf("%s sampled: %v\n", traj, out["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"])
		} else {
			stream := c.send(http.MethodPost, "/sample-with-response-stream", "sagemaker", headers, prompt)
			fmt.Printf("%s streamed %d events\n", traj, strings.Count(string(stream), "data: "))
		}
		c.runtime("/update-reward", job, map[string]any{"TrajectoryId": traj, "Rewards": []float64{0.5 + float64(i)/4}})
		c.runtime("/complete-rollout", job, map[string]any{"TrajectoryId": traj, "Status": "ready"})
		fmt.Printf("%s rewarded and completed\n", traj)
	}
	c.sagemaker("StopJob", map[string]any{"JobName": name, "JobCategory": "AgentRFT"})
	fmt.Printf("job is %v\n", c.sagemaker("DescribeJob", map[string]any{"JobName": name, "JobCategory": "AgentRFT"})["JobStatus"])
}

func (c client) runtime(path, job string, payload any) map[string]any {
	return decode(c.send(http.MethodPost, path, "sagemaker", map[string]string{"Content-Type": "application/json", "X-Amzn-SageMaker-Job-Arn": job}, mustJSON(payload)))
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
