// Command bedrock-data-automation-runtime runs Amazon Bedrock Data
// Automation Runtime against Stackyard: it uploads an invoice to Stackyard's
// S3, creates a blueprint and an ASYNC project, invokes the project on the
// invoice, polls the invocation (Created -> InProgress -> Success) and reads
// the custom output Stackyard wrote back to S3. It then processes the same
// document synchronously with a SYNC project.
//
// The SDK has no Bedrock Data Automation modules in this repository's
// go.mod, so requests are signed by hand (service "bedrock").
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

const (
	profile = "arn:aws:bedrock:us-east-1:123456789012:data-automation-profile/us.data-automation-v1"
	target  = "AmazonBedrockKeystoneRuntimeService."
)

func main() {
	c := newClient()
	fmt.Printf("Stackyard Bedrock Data Automation Runtime client using %s\n", c.endpoint)
	run := fmt.Sprint(time.Now().UnixNano() % 1_000_000_000)
	bucket := "bdar-example-" + run
	doc := []byte("INVOICE 1042\nvendor_name: Acme Corp\ntotal: 1,250.00\npaid: false\n")
	c.send(http.MethodPut, "/"+bucket, "s3", nil, nil)
	c.send(http.MethodPut, "/"+bucket+"/in/invoice.txt", "s3", nil, doc)

	schema := `{"class":"invoice","properties":{"vendor_name":{"type":"string"},"total":{"type":"number"},"paid":{"type":"boolean"}}}`
	bp := c.rest(http.MethodPut, "/blueprints/", map[string]any{"blueprintName": "invoice-" + run, "type": "DOCUMENT", "schema": schema})
	bpArn := bp["blueprint"].(map[string]any)["blueprintArn"].(string)
	project := func(kind string) string {
		return c.rest(http.MethodPut, "/data-automation-projects/", map[string]any{"projectName": kind + "-" + run, "projectType": kind,
			"standardOutputConfiguration": map[string]any{},
			"customOutputConfiguration":   map[string]any{"blueprints": []any{map[string]any{"blueprintArn": bpArn}}}})["projectArn"].(string)
	}

	inv := c.json("InvokeDataAutomationAsync", map[string]any{"dataAutomationProfileArn": profile,
		"inputConfiguration":          map[string]any{"s3Uri": "s3://" + bucket + "/in/invoice.txt"},
		"outputConfiguration":         map[string]any{"s3Uri": "s3://" + bucket + "/out/"},
		"dataAutomationConfiguration": map[string]any{"dataAutomationProjectArn": project("ASYNC")}})["invocationArn"].(string)
	var status map[string]any
	for i := 0; i < 5; i++ {
		status = c.json("GetDataAutomationStatus", map[string]any{"invocationArn": inv})
		fmt.Printf("invocation %v\n", status["status"])
		if status["status"] == "Success" {
			break
		}
	}
	if status["status"] != "Success" {
		exitf("invocation did not succeed: %v", status)
	}
	id := inv[strings.LastIndex(inv, "/")+1:]
	custom := c.send(http.MethodGet, "/"+bucket+"/out/"+id+"/0/custom_output/0/result.json", "s3", nil, nil)
	fmt.Printf("custom output: %s\n", custom)

	sync := c.json("InvokeDataAutomation", map[string]any{"dataAutomationProfileArn": profile,
		"inputConfiguration":          map[string]any{"s3Uri": "s3://" + bucket + "/in/invoice.txt"},
		"dataAutomationConfiguration": map[string]any{"dataAutomationProjectArn": project("SYNC")}})
	seg := sync["outputSegments"].([]any)[0].(map[string]any)
	fmt.Printf("sync %v: %v %v\n", sync["semanticModality"], seg["customOutputStatus"], seg["customOutput"])
}

func (c client) rest(method, path string, payload any) map[string]any {
	return decode(c.send(method, path, "bedrock", map[string]string{"Content-Type": "application/json"}, mustJSON(payload)))
}

func (c client) json(op string, payload any) map[string]any {
	return decode(c.send(http.MethodPost, "/", "bedrock", map[string]string{
		"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": target + op}, mustJSON(payload)))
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
