// Command sustainability creates an S3 bucket on Stackyard and reads the
// carbon and water estimates AWS Sustainability derives from the resources
// Stackyard is running.
//
// The SDK has no Sustainability module in this repository's go.mod, so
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
	fmt.Printf("Stackyard Sustainability client using %s\n", c.endpoint)
	bucket := fmt.Sprintf("sust-example-%d", time.Now().UnixNano()%1_000_000_000)
	if status, raw := c.do("s3", "PUT", "/"+url.PathEscape(bucket), nil, nil); status != http.StatusOK {
		exitf("create bucket: %d %s", status, raw)
	}
	time.Sleep(time.Second) // let the bucket accrue a footprint
	now := time.Now().UTC()
	period := map[string]any{"Start": now.AddDate(0, -2, 0).Unix(), "End": now.Add(time.Hour).Unix()}
	out := c.rest("sustainability", "POST", "/v1/estimated-carbon-emissions", map[string]any{
		"TimePeriod": period, "GroupBy": []string{"SERVICE"}, "Granularity": "MONTHLY",
		"EmissionsTypes": []string{"TOTAL_LBM_CARBON_EMISSIONS", "TOTAL_MBM_CARBON_EMISSIONS"},
	})
	for _, r := range out["Results"].([]any) {
		item := r.(map[string]any)
		values := item["EmissionsValues"].(map[string]any)
		fmt.Printf("%v %v: LBM %v MTCO2e\n", item["DimensionsValues"], item["TimePeriod"].(map[string]any)["Start"],
			values["TOTAL_LBM_CARBON_EMISSIONS"].(map[string]any)["Value"])
	}
	dims := c.rest("sustainability", "POST", "/v1/estimated-water-allocation-dimension-values", map[string]any{"TimePeriod": period, "Dimensions": []string{"SERVICE", "REGION"}})
	fmt.Printf("dimension values: %v\n", dims["Results"])
	if status, _ := c.do("s3", "DELETE", "/"+url.PathEscape(bucket), nil, nil); status/100 != 2 {
		exitf("delete bucket: %d", status)
	}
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
