// Command mediaconvert runs AWS Elemental MediaConvert against Stackyard:
// discover the endpoint, create a queue and an output preset, submit a job
// that reads a source file from Stackyard's S3 and writes an MP4 and an HLS
// rendition back to it, follow the job to COMPLETE, probe the source and
// clean up.
//
// The SDK has no MediaConvert module in this repository's go.mod, so
// requests are signed by hand (service "mediaconvert"). The job role is the
// role Stackyard's IAM seeds.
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

const role = "arn:aws:iam::123456789012:role/stackyard-role"

func main() {
	c := newClient()
	fmt.Printf("Stackyard MediaConvert client using %s\n", c.endpoint)
	run := fmt.Sprint(time.Now().UnixNano() % 1_000_000_000)
	bucket := "mediaconvert-example-" + run
	c.send(http.MethodPut, "/"+bucket, "s3", nil, nil)
	c.send(http.MethodPut, "/"+bucket+"/in/trailer.mov", "s3", nil, []byte("a source movie"))

	endpoints := c.call(http.MethodPost, "/endpoints", map[string]any{})["endpoints"].([]any)
	fmt.Printf("account endpoint: %v\n", endpoints[0].(map[string]any)["url"])

	queue := "example-" + run
	c.call(http.MethodPost, "/queues", map[string]any{"name": queue, "description": "example queue"})
	preset := "mp4-720p-" + run
	c.call(http.MethodPost, "/presets", map[string]any{"name": preset, "settings": map[string]any{
		"containerSettings": map[string]any{"container": "MP4"},
		"videoDescription": map[string]any{"width": 1280, "height": 720, "codecSettings": map[string]any{"codec": "H_264",
			"h264Settings": map[string]any{"rateControlMode": "QVBR", "maxBitrate": 5000000}}}}})

	job := c.call(http.MethodPost, "/jobs", map[string]any{"role": role, "queue": queue, "userMetadata": map[string]any{"run": run},
		"settings": map[string]any{
			"inputs": []any{map[string]any{"fileInput": "s3://" + bucket + "/in/trailer.mov"}},
			"outputGroups": []any{
				map[string]any{"outputGroupSettings": map[string]any{"type": "FILE_GROUP_SETTINGS",
					"fileGroupSettings": map[string]any{"destination": "s3://" + bucket + "/out/"}},
					"outputs": []any{map[string]any{"preset": preset, "nameModifier": "_720p"}}},
				map[string]any{"outputGroupSettings": map[string]any{"type": "HLS_GROUP_SETTINGS",
					"hlsGroupSettings": map[string]any{"destination": "s3://" + bucket + "/hls/"}},
					"outputs": []any{map[string]any{"preset": "System-Ott_Hls_Ts_Avc_Aac_16x9_1280x720p_30Hz_5.0Mbps", "nameModifier": "_720"}}},
			}}})["job"].(map[string]any)
	id := job["id"].(string)
	fmt.Printf("job %s %v on %v\n", id, job["status"], job["queue"])
	status := ""
	for i := 0; i < 10 && status != "COMPLETE"; i++ {
		got := c.call(http.MethodGet, "/jobs/"+id, nil)["job"].(map[string]any)
		status = fmt.Sprint(got["status"])
		if status == "PROGRESSING" {
			fmt.Printf("job %s %v %v%%\n", status, got["currentPhase"], got["jobPercentComplete"])
		} else {
			fmt.Printf("job %s\n", status)
		}
		if status == "ERROR" {
			exitf("job failed: %v", got["errorMessage"])
		}
	}
	if status != "COMPLETE" {
		exitf("job did not complete")
	}
	for _, key := range []string{"out/trailer_720p.mp4", "hls/trailer.m3u8", "hls/trailer_720.m3u8"} {
		c.send(http.MethodGet, "/"+bucket+"/"+key, "s3", nil, nil)
		fmt.Printf("output s3://%s/%s written\n", bucket, key)
	}

	probe := c.call(http.MethodPost, "/probe", map[string]any{"inputFiles": []any{map[string]any{"fileUrl": "s3://" + bucket + "/in/trailer.mov"}}})
	container := probe["probeResults"].([]any)[0].(map[string]any)["container"].(map[string]any)
	fmt.Printf("probe: %v, %v tracks\n", container["format"], len(container["tracks"].([]any)))

	c.call(http.MethodDelete, "/presets/"+preset, nil)
	c.call(http.MethodDelete, "/queues/"+queue, nil)
	fmt.Println("deleted the preset and queue")
}

func (c client) call(method, path string, payload any) map[string]any {
	var body []byte
	if payload != nil {
		body = mustJSON(payload)
	}
	return decode(c.send(method, "/2017-08-29"+path, "mediaconvert", map[string]string{"Content-Type": "application/json"}, body))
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
