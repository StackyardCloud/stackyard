// Command pricing-plan-manager subscribes two CloudFront distributions on
// Stackyard to a Business flat-rate plan that needs approval, approves it,
// waits for it to sync, schedules a downgrade and takes it back. Every change
// sends the subscription's current ETag in If-Match.
//
// The SDK has no Pricing Plan Manager module in this repository's go.mod, so
// requests are signed by hand.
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
	fmt.Printf("Stackyard Pricing Plan Manager client using %s\n", c.endpoint)
	n := time.Now().UnixNano()
	sub, etag := c.call("CreateSubscription", "", map[string]any{
		"planFamily": "CloudFront", "planTier": "BUSINESS", "approvalMode": "MANUAL",
		"resourceArns": []any{fmt.Sprintf("arn:aws:cloudfront::123456789012:distribution/E%dA", n), fmt.Sprintf("arn:aws:cloudfront::123456789012:distribution/E%dB", n)},
	})
	arn := sub["arn"].(string)
	fmt.Printf("subscription %s: %v\n", arn, sub["status"])
	sub, etag = c.call("ApprovePaidSubscription", etag, map[string]any{"arn": arn})
	for i := 0; i < 20 && sub["status"] != "ACTIVE"; i++ {
		time.Sleep(250 * time.Millisecond)
		sub, etag = c.call("GetSubscription", "", map[string]any{"arn": arn})
	}
	fmt.Printf("approved: %v on %v\n", sub["status"], sub["planTier"])
	sub, etag = c.call("UpdateSubscription", etag, map[string]any{"arn": arn, "planTier": "PRO"})
	change := sub["scheduledChange"].(map[string]any)
	fmt.Printf("scheduled %v to %v on %v\n", change["changeType"], change["planTier"], change["effectiveDate"])
	sub, etag = c.call("CancelSubscriptionChange", etag, map[string]any{"arn": arn})
	fmt.Printf("change withdrawn; still %v (ETag %s)\n", sub["planTier"], etag)
	sub, _ = c.call("CancelSubscription", etag, map[string]any{"arn": arn})
	fmt.Printf("cancellation scheduled for %v\n", sub["scheduledChange"].(map[string]any)["effectiveDate"])
}

// call sends one REST operation and returns the subscription and its ETag.
func (c client) call(op, etag string, payload any) (map[string]any, string) {
	headers := map[string]string{"Content-Type": "application/json"}
	if etag != "" {
		headers["If-Match"] = etag
	}
	out, h := c.send(op, http.MethodPost, "/v1/"+op, headers, payload, "pricingplanmanager")
	return out, h.Get("ETag")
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

// send signs and sends one request and decodes the JSON reply.
func (c client) send(op, method, path string, headers map[string]string, payload any, signing string) (map[string]any, http.Header) {
	body, err := json.Marshal(payload)
	if err != nil {
		exitf("%s: %v", op, err)
	}
	ctx := context.Background()
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint+path, bytes.NewReader(body))
	if err != nil {
		exitf("%s: %v", op, err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	creds, err := c.creds.Retrieve(ctx)
	if err != nil {
		exitf("%s: %v", op, err)
	}
	sum := sha256.Sum256(body)
	payloadHash := hex.EncodeToString(sum[:])
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if err := v4.NewSigner().SignHTTP(ctx, creds, req, payloadHash, signing, c.region, time.Now()); err != nil {
		exitf("%s: %v", op, err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		exitf("%s: %v", op, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		exitf("%s: HTTP %d: %s", op, resp.StatusCode, raw)
	}
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		exitf("%s: decode: %v", op, err)
	}
	return out, resp.Header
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
