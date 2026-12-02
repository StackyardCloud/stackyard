// Command medialive runs a live channel on Stackyard's MediaLive emulation:
// an input security group and RTMP push input, a STANDARD channel writing to
// an archive destination, then start, thumbnails, stop and delete, waiting on
// each state transition the way the SDK waiters do.
//
// The SDK has no MediaLive module in this repository's go.mod, so requests
// are signed by hand.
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
	fmt.Printf("Stackyard MediaLive client using %s\n", c.endpoint)
	isg := c.rest("medialive", "POST", "/prod/inputSecurityGroups", map[string]any{"whitelistRules": []any{map[string]any{"cidr": "10.0.0.0/16"}}})
	isgID := isg["securityGroup"].(map[string]any)["id"].(string)
	input := c.rest("medialive", "POST", "/prod/inputs", map[string]any{
		"name": "studio-feed", "type": "RTMP_PUSH", "inputSecurityGroups": []string{isgID},
		"destinations": []any{map[string]any{"streamName": "live/a"}, map[string]any{"streamName": "live/b"}},
	})["input"].(map[string]any)
	inputID := input["id"].(string)
	for _, d := range input["destinations"].([]any) {
		fmt.Printf("push to %s\n", d.(map[string]any)["url"])
	}
	c.wait("/prod/inputs/"+inputID, "DETACHED")

	channel := map[string]any{
		"name": "evening-news", "channelClass": "STANDARD",
		"inputAttachments": []any{map[string]any{"inputId": inputID, "inputAttachmentName": "main"}},
		"destinations":     []any{map[string]any{"id": "archive", "settings": []any{map[string]any{"url": "s3://news-archive/a"}, map[string]any{"url": "s3://news-archive/b"}}}},
		"encoderSettings": map[string]any{
			"audioDescriptions": []any{}, "videoDescriptions": []any{map[string]any{"name": "video"}},
			"timecodeConfig": map[string]any{"source": "EMBEDDED"},
			"outputGroups": []any{map[string]any{
				"outputGroupSettings": map[string]any{"archiveGroupSettings": map[string]any{"destination": map[string]any{"destinationRefId": "archive"}}},
				"outputs":             []any{map[string]any{"outputSettings": map[string]any{"archiveOutputSettings": map[string]any{"containerSettings": map[string]any{"m2tsSettings": map[string]any{}}}}}},
			}},
		},
	}
	bad, _ := json.Marshal(map[string]any{"name": "broken", "inputAttachments": []any{map[string]any{"inputId": "0000000"}}})
	if status, raw := c.do("medialive", "POST", "/prod/channels", map[string]string{"Content-Type": "application/json"}, bad); status != http.StatusUnprocessableEntity {
		exitf("a channel with a missing input was accepted: %d %s", status, raw)
	}
	fmt.Println("a channel with a missing input is refused (422)")
	id := c.rest("medialive", "POST", "/prod/channels", channel)["channel"].(map[string]any)["id"].(string)
	c.wait("/prod/channels/"+id, "IDLE")
	c.rest("medialive", "POST", "/prod/channels/"+id+"/start", nil)
	running := c.wait("/prod/channels/"+id, "RUNNING")
	fmt.Printf("channel %s running %v pipelines\n", id, running["pipelinesRunningCount"])
	thumbs := c.rest("medialive", "GET", "/prod/channels/"+id+"/thumbnails?pipelineId=PIPELINE_0&thumbnailType=CURRENT_ACTIVE", nil)
	fmt.Printf("thumbnail details: %d\n", len(thumbs["thumbnailDetails"].([]any)))
	c.rest("medialive", "POST", "/prod/channels/"+id+"/stop", nil)
	c.wait("/prod/channels/"+id, "IDLE")
	c.rest("medialive", "DELETE", "/prod/channels/"+id, nil)
	c.wait("/prod/channels/"+id, "DELETED")
	c.wait("/prod/inputs/"+inputID, "DETACHED")
	c.rest("medialive", "DELETE", "/prod/inputs/"+inputID, nil)
	fmt.Println("channel and input deleted")
}

// wait polls a Describe path until its state is want.
func (c client) wait(path, want string) map[string]any {
	for i := 0; i < 60; i++ {
		out := c.rest("medialive", "GET", path, nil)
		if out["state"] == want {
			return out
		}
		time.Sleep(250 * time.Millisecond)
	}
	exitf("%s never reached %s", path, want)
	return nil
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

// do sends a SigV4-signed request for service and returns the status and body.
func (c client) do(service, method, path string, headers map[string]string, body []byte) (int, []byte) {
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
	return resp.StatusCode, raw
}

// rest sends a REST JSON request and decodes a 2xx reply.
func (c client) rest(service, method, path string, payload any) map[string]any {
	var body []byte
	if payload != nil {
		var err error
		if body, err = json.Marshal(payload); err != nil {
			exitf("%s %s: %v", method, path, err)
		}
	}
	status, raw := c.do(service, method, path, map[string]string{"Content-Type": "application/json"}, body)
	if status/100 != 2 {
		exitf("%s %s: HTTP %d: %s", method, path, status, raw)
	}
	out := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			exitf("%s %s: decode: %v", method, path, err)
		}
	}
	return out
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
