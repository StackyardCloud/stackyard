// Command migrationhub-config sets the account's Migration Hub home Region
// on Stackyard, reads it back and removes the control again.
//
// The SDK has no Migration Hub Config module in this repository's go.mod,
// so requests are signed by hand.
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
	fmt.Printf("Stackyard Migration Hub Config client using %s\n", c.endpoint)
	call := func(op string, payload map[string]any) map[string]any {
		body, _ := json.Marshal(payload)
		status, raw := c.do("mgh", "POST", "/", map[string]string{
			"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "AWSMigrationHubMultiAccountService." + op,
		}, body)
		out := map[string]any{}
		if status != http.StatusOK || json.Unmarshal(raw, &out) != nil {
			exitf("%s: HTTP %d: %s", op, status, raw)
		}
		return out
	}
	control := call("CreateHomeRegionControl", map[string]any{"HomeRegion": c.region, "Target": map[string]any{"Type": "ACCOUNT"}})["HomeRegionControl"].(map[string]any)
	fmt.Printf("home region control %s -> %s\n", control["ControlId"], control["HomeRegion"])
	fmt.Printf("home region: %v\n", call("GetHomeRegion", map[string]any{})["HomeRegion"])
	controls := call("DescribeHomeRegionControls", map[string]any{"HomeRegion": c.region})["HomeRegionControls"].([]any)
	fmt.Printf("%d control(s) for %s\n", len(controls), c.region)
	call("DeleteHomeRegionControl", map[string]any{"ControlId": control["ControlId"]})
	fmt.Println("control deleted")
	_ = url.PathEscape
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
