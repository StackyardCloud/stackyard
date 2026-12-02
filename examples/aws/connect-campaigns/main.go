// Command connect-campaigns runs Amazon Connect Outbound Campaigns against
// Stackyard: onboard the seeded Connect instance, create a progressive campaign
// on its contact flow and queue, start it, send dial requests, pause, resume
// and stop it, then clean up.
//
// Requests are signed by hand (service connect-campaigns, REST JSON).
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

const instance = "instance-000001"

func main() {
	c := newClient()
	fmt.Printf("Stackyard Connect Outbound Campaigns client using %s\n", c.endpoint)
	call := func(method, path string, body any) map[string]any {
		return c.call("connect-campaigns", method, path, body, "")
	}

	onboarding := "/connect-instance/" + instance + "/onboarding"
	call(http.MethodPut, onboarding, map[string]any{"encryptionConfig": map[string]any{"enabled": false}})
	for status := ""; status != "SUCCEEDED"; time.Sleep(200 * time.Millisecond) {
		status, _ = call(http.MethodGet, onboarding, nil)["connectInstanceOnboardingJobStatus"].(map[string]any)["status"].(string)
		fmt.Println("onboarding:", status)
	}

	id := call(http.MethodPut, "/campaigns", map[string]any{
		"name": fmt.Sprintf("renewals-%d", time.Now().UnixNano()), "connectInstanceId": instance,
		"dialerConfig":       map[string]any{"progressiveDialerConfig": map[string]any{"bandwidthAllocation": 0.5}},
		"outboundCallConfig": map[string]any{"connectContactFlowId": "contact-flow-000001", "connectQueueId": "queue-000001"},
	})["id"].(string)
	state := func() any { return call(http.MethodGet, "/campaigns/"+id+"/state", nil)["state"] }
	fmt.Println("campaign:", id, state())

	call(http.MethodPost, "/campaigns/"+id+"/start", nil)
	fmt.Println("started:", state())
	dial := call(http.MethodPut, "/campaigns/"+id+"/dial-requests", map[string]any{"dialRequests": []any{
		map[string]any{"clientToken": "call-1", "phoneNumber": "+15550100", "expirationTime": time.Now().Add(time.Hour).Unix(), "attributes": map[string]any{"plan": "gold"}},
		map[string]any{"clientToken": "call-2", "phoneNumber": "+15550101", "expirationTime": time.Now().Add(-time.Hour).Unix(), "attributes": map[string]any{}},
	}})
	fmt.Println("dial requests accepted:", len(dial["successfulRequests"].([]any)), "failed:", len(dial["failedRequests"].([]any)))
	for _, step := range []string{"pause", "resume", "stop"} {
		call(http.MethodPost, "/campaigns/"+id+"/"+step, nil)
		fmt.Println(step+":", state())
	}
	call(http.MethodDelete, "/campaigns/"+id, nil)
	fmt.Println("deleted campaign", id)
}

// call sends a JSON request signed for service (or unsigned with a bearer
// token) and exits unless it returns 2xx.
func (c client) call(service, method, path string, payload any, bearer string) map[string]any {
	var body []byte
	if payload != nil {
		var err error
		if body, err = json.Marshal(payload); err != nil {
			exitf("%s %s: %v", method, path, err)
		}
	}
	ctx := context.Background()
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint+path, bytes.NewReader(body))
	if err != nil {
		exitf("%s %s: %v", method, path, err)
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("X-Amz-Bearer", bearer)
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
	out := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			exitf("%s %s: decode: %v", method, path, err)
		}
	}
	return out
}

func newClient() client {
	return client{
		endpoint: strings.TrimRight(getenv("STACKYARD_ENDPOINT", "http://localhost:4566"), "/"),
		region:   getenv("AWS_REGION", "us-east-1"),
		creds: credentials.NewStaticCredentialsProvider(
			getenv("AWS_ACCESS_KEY_ID", "stackyard"), getenv("AWS_SECRET_ACCESS_KEY", "stackyard"), ""),
	}
}

type client struct {
	endpoint, region string
	creds            aws.CredentialsProvider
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
