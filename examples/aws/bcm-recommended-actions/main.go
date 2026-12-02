// Command bcm-recommended-actions lists the Billing and Cost Management
// recommended actions Stackyard derives from the account's billing state,
// then just the critical ones.
//
// The SDK has no Recommended Actions module in this repository's go.mod, so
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
	fmt.Printf("Stackyard Recommended Actions client using %s\n", c.endpoint)
	actions := c.call("ListRecommendedActions", map[string]any{})["recommendedActions"].([]any)
	for _, a := range actions {
		am := a.(map[string]any)
		fmt.Printf("  [%s] %s (%s): %v\n", am["severity"], am["type"], am["feature"], am["nextSteps"])
	}
	critical := c.call("ListRecommendedActions", map[string]any{"filter": map[string]any{"actions": []any{
		map[string]any{"key": "SEVERITY", "matchOption": "EQUALS", "values": []any{"CRITICAL"}},
	}}})["recommendedActions"].([]any)
	fmt.Printf("%d actions, %d critical\n", len(actions), len(critical))
}

// call sends one awsJson operation.
func (c client) call(op string, payload any) map[string]any {
	out, _ := c.send(op, http.MethodPost, "/", map[string]string{
		"Content-Type": "application/x-amz-json-1.0", "X-Amz-Target": "AWSBillingAndCostManagementRecommendedActions." + op,
	}, payload, "bcm-recommended-actions")
	return out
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
