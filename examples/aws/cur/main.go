// Command cur creates an S3 bucket on Stackyard, defines a daily AWS Cost
// and Usage Report delivered to it, switches the report to hourly and reads
// back its delivery status.
//
// The SDK has no Cost and Usage Report module in this repository's go.mod,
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
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials"
)

func main() {
	c := newClient()
	fmt.Printf("Stackyard Cost and Usage Report client using %s\n", c.endpoint)
	bucket := fmt.Sprintf("cur-example-%d", time.Now().UnixNano())
	req, err := http.NewRequest(http.MethodPut, c.endpoint+"/"+bucket, nil)
	if err != nil {
		exitf("bucket: %v", err)
	}
	creds, _ := c.creds.Retrieve(context.Background())
	empty := sha256.Sum256(nil)
	req.Header.Set("X-Amz-Content-Sha256", hex.EncodeToString(empty[:]))
	if err := v4.NewSigner().SignHTTP(context.Background(), creds, req, hex.EncodeToString(empty[:]), "s3", c.region, time.Now()); err != nil {
		exitf("bucket: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		exitf("bucket: %v", err)
	}
	resp.Body.Close()
	fmt.Printf("bucket %s: HTTP %d\n", bucket, resp.StatusCode)

	name := fmt.Sprintf("daily-%d", time.Now().UnixNano()%1_000_000)
	def := map[string]any{
		"ReportName": name, "TimeUnit": "DAILY", "Format": "textORcsv", "Compression": "GZIP",
		"AdditionalSchemaElements": []any{"RESOURCES"}, "S3Bucket": bucket, "S3Prefix": "cur", "S3Region": "us-east-1",
		"ReportVersioning": "CREATE_NEW_REPORT",
	}
	c.call("PutReportDefinition", map[string]any{"ReportDefinition": def, "Tags": []any{map[string]any{"Key": "team", "Value": "finance"}}})
	def["TimeUnit"] = "HOURLY"
	c.call("ModifyReportDefinition", map[string]any{"ReportName": name, "ReportDefinition": def})
	for _, d := range c.call("DescribeReportDefinitions", map[string]any{})["ReportDefinitions"].([]any) {
		dm := d.(map[string]any)
		if dm["ReportName"] == name {
			fmt.Printf("report %s: %v to s3://%v/%v, status %v\n", name, dm["TimeUnit"], dm["S3Bucket"], dm["S3Prefix"], dm["ReportStatus"].(map[string]any)["lastStatus"])
		}
	}
	fmt.Println(c.call("DeleteReportDefinition", map[string]any{"ReportName": name})["ResponseMessage"])
}

// call sends one awsJson operation.
func (c client) call(op string, payload any) map[string]any {
	out, _ := c.send(op, http.MethodPost, "/", map[string]string{
		"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "AWSOrigamiServiceGatewayService." + op,
	}, payload, "cur")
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
