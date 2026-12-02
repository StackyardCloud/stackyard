// Command simpledbv2 exports a SimpleDB domain to an S3 bucket on Stackyard
// with the SimpleDB v2 API, waits for the export and reads its manifest.
//
// The SDK has no SimpleDB module in this repository's go.mod, so requests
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
	fmt.Printf("Stackyard SimpleDB v2 client using %s\n", c.endpoint)
	bucket := fmt.Sprintf("sdb-exports-%d", time.Now().UnixNano()%1_000_000_000)
	if status, raw := c.do("s3", "PUT", "/"+url.PathEscape(bucket), nil, nil); status != http.StatusOK {
		exitf("create bucket: %d %s", status, raw)
	}
	start := c.rest("sdb", "POST", "/v2/StartDomainExport", map[string]any{"domainName": "orders", "s3Bucket": bucket, "s3KeyPrefix": "backups"})
	arn := start["exportArn"].(string)
	fmt.Printf("export %s started\n", arn)
	var export map[string]any
	for i := 0; i < 40; i++ {
		export = c.rest("sdb", "POST", "/v2/GetExport", map[string]any{"exportArn": arn})
		if export["exportStatus"] == "SUCCEEDED" || export["exportStatus"] == "FAILED" {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if export["exportStatus"] != "SUCCEEDED" {
		exitf("export: %v", export)
	}
	fmt.Printf("export succeeded: %v items, manifest s3://%s/%s\n", export["itemsCount"], bucket, export["exportManifest"])
	status, manifest := c.do("s3", "GET", "/"+url.PathEscape(bucket)+"/"+export["exportManifest"].(string), nil, nil)
	if status != http.StatusOK {
		exitf("manifest: %d", status)
	}
	fmt.Printf("manifest: %s\n", manifest)
	list := c.rest("sdb", "POST", "/v2/ListExports", map[string]any{"domainName": "orders"})
	fmt.Printf("%d exports of orders\n", len(list["exportSummaries"].([]any)))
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
