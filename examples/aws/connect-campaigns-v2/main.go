// Command connect-campaigns-v2 runs Amazon Connect Outbound Campaigns V2
// against Stackyard: onboard the seeded Connect instance, create a campaign
// with telephony and SMS channels, drop the SMS channel, start it, send an
// outbound request, add an instance integration and offboard the instance.
//
// Requests are signed by hand (service connect-campaigns, REST JSON under /v2).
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
	fmt.Printf("Stackyard Connect Outbound Campaigns V2 client using %s\n", c.endpoint)
	call := func(method, path string, body any) map[string]any {
		return c.call("connect-campaigns", method, "/v2"+path, body, "")
	}

	onboarding := "/connect-instance/" + instance + "/onboarding"
	call(http.MethodPut, onboarding, map[string]any{"encryptionConfig": map[string]any{"enabled": false}})
	for status := ""; status != "SUCCEEDED"; time.Sleep(200 * time.Millisecond) {
		status, _ = call(http.MethodGet, onboarding, nil)["connectInstanceOnboardingJobStatus"].(map[string]any)["status"].(string)
		fmt.Println("onboarding:", status)
	}

	id := call(http.MethodPut, "/campaigns", map[string]any{
		"name": fmt.Sprintf("reminders-%d", time.Now().UnixNano()), "connectInstanceId": instance,
		"channelSubtypeConfig": map[string]any{
			"telephony": map[string]any{"connectQueueId": "queue-000001", "outboundMode": map[string]any{"progressive": map[string]any{"bandwidthAllocation": 1}},
				"defaultOutboundConfig": map[string]any{"connectContactFlowId": "contact-flow-000001"}},
			"sms": map[string]any{"outboundMode": map[string]any{"agentless": map[string]any{}}, "defaultOutboundConfig": map[string]any{
				"connectSourcePhoneNumberArn": "arn:aws:connect:us-east-1:123456789012:phone-number/p1",
				"wisdomTemplateArn":           "arn:aws:wisdom:us-east-1:123456789012:template/t1"}},
		},
		"schedule": map[string]any{"startTime": time.Now().Unix(), "endTime": time.Now().Add(30 * 24 * time.Hour).Unix()},
	})["id"].(string)
	fmt.Println("campaign:", id)
	call(http.MethodDelete, "/campaigns/"+id+"/channel-subtype-config?channelSubtype=SMS", nil)
	channels := call(http.MethodGet, "/campaigns/"+id, nil)["campaign"].(map[string]any)["channelSubtypeConfig"]
	fmt.Println("channels:", channels)

	call(http.MethodPost, "/campaigns/"+id+"/start", nil)
	sent := call(http.MethodPut, "/campaigns/"+id+"/outbound-requests", map[string]any{"outboundRequests": []any{map[string]any{
		"clientToken": "req-1", "expirationTime": time.Now().Add(time.Hour).Unix(),
		"channelSubtypeParameters": map[string]any{"telephony": map[string]any{"destinationPhoneNumber": "+15550100", "attributes": map[string]any{}}},
	}}})
	fmt.Println("outbound requests accepted:", len(sent["successfulRequests"].([]any)))

	inst := "/connect-instance/" + instance
	call(http.MethodPut, inst+"/integrations", map[string]any{"integrationConfig": map[string]any{
		"lambda": map[string]any{"functionArn": "arn:aws:lambda:us-east-1:123456789012:function:enrich"}}})
	fmt.Println("integrations:", call(http.MethodGet, inst+"/integrations", nil)["integrationSummaryList"])
	call(http.MethodPost, "/campaigns/"+id+"/stop", nil)
	call(http.MethodDelete, inst+"/config?campaignDeletionPolicy=DELETE_ALL", nil)
	fmt.Println("offboarded", instance, "and deleted its campaigns")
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
