// Command bedrock-data-automation runs Amazon Bedrock Data Automation
// against Stackyard: create a blueprint for invoices, version it and copy it
// to the DEVELOPMENT stage, create a project that uses it, ingest a custom
// vocabulary into a library, and optimize the blueprint from a sample whose
// ground truth lives in Stackyard's S3.
//
// The SDK has no Bedrock Data Automation module in this repository's go.mod,
// so requests are signed by hand (service "bedrock").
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

const profile = "arn:aws:bedrock:us-east-1:123456789012:data-automation-profile/us.data-automation-v1"

func main() {
	c := newClient()
	fmt.Printf("Stackyard Bedrock Data Automation client using %s\n", c.endpoint)
	run := fmt.Sprint(time.Now().UnixNano() % 1_000_000_000)
	bucket := "bda-example-" + run
	c.send(http.MethodPut, "/"+bucket, "s3", nil, nil)
	c.send(http.MethodPut, "/"+bucket+"/samples/invoice.txt", "s3", nil, []byte("INVOICE\nvendor_name: Acme Corp\ntotal: 120.50\n"))
	c.send(http.MethodPut, "/"+bucket+"/samples/truth.json", "s3", nil, []byte(`{"vendor_name":"Acme Corp","total":120.5}`))

	schema := `{"class":"invoice","description":"A vendor invoice","properties":{"vendor_name":{"type":"string","instruction":"The vendor"},"total":{"type":"number","instruction":"The amount due"}}}`
	bp := c.call(http.MethodPut, "/blueprints/", map[string]any{"blueprintName": "invoice-" + run, "type": "DOCUMENT", "schema": schema})
	bpArn := bp["blueprint"].(map[string]any)["blueprintArn"].(string)
	v := c.call(http.MethodPost, "/blueprints/"+url.PathEscape(bpArn)+"/versions/", map[string]any{})
	c.call(http.MethodPut, "/blueprints/"+url.PathEscape(bpArn)+"/copy-stage", map[string]any{"sourceStage": "LIVE", "targetStage": "DEVELOPMENT"})
	fmt.Printf("blueprint %s, version %v, copied to DEVELOPMENT\n", bpArn, v["blueprint"].(map[string]any)["blueprintVersion"])

	lib := c.call(http.MethodPut, "/data-automation-libraries/", map[string]any{"libraryName": "vocab-" + run})["libraryArn"].(string)
	jobs := "/data-automation-libraries/" + url.PathEscape(lib) + "/library-ingestion-jobs/"
	job := c.call(http.MethodPut, jobs, map[string]any{"entityType": "VOCABULARY", "operationType": "UPSERT",
		"outputConfiguration": map[string]any{"s3Uri": "s3://" + bucket + "/ingestion/"},
		"inputConfiguration": map[string]any{"inlinePayload": map[string]any{"upsertEntitiesInfo": []any{map[string]any{
			"vocabulary": map[string]any{"entityId": "brands", "language": "EN", "phrases": []any{map[string]any{"text": "Stackyard"}}}}}}}})["jobArn"].(string)
	fmt.Printf("ingestion job %v\n", c.call(http.MethodPost, jobs+url.PathEscape(job), map[string]any{})["job"].(map[string]any)["jobStatus"])

	project := c.call(http.MethodPut, "/data-automation-projects/", map[string]any{"projectName": "invoices-" + run,
		"standardOutputConfiguration": map[string]any{"document": map[string]any{"extraction": map[string]any{
			"granularity": map[string]any{"types": []any{"PAGE"}}, "boundingBox": map[string]any{"state": "DISABLED"}}}},
		"customOutputConfiguration":          map[string]any{"blueprints": []any{map[string]any{"blueprintArn": bpArn}}},
		"dataAutomationLibraryConfiguration": map[string]any{"libraries": []any{map[string]any{"libraryArn": lib}}}})["projectArn"].(string)
	got := c.call(http.MethodPost, "/data-automation-projects/"+url.PathEscape(project)+"/", map[string]any{})
	fmt.Printf("project %s is %v\n", project, got["project"].(map[string]any)["status"])

	inv := c.call(http.MethodPost, "/invokeBlueprintOptimizationAsync", map[string]any{"blueprint": map[string]any{"blueprintArn": bpArn},
		"dataAutomationProfileArn": profile,
		"samples": []any{map[string]any{"assetS3Object": map[string]any{"s3Uri": "s3://" + bucket + "/samples/invoice.txt"},
			"groundTruthS3Object": map[string]any{"s3Uri": "s3://" + bucket + "/samples/truth.json"}}},
		"outputConfiguration": map[string]any{"s3Object": map[string]any{"s3Uri": "s3://" + bucket + "/optimized.json"}}})["invocationArn"].(string)
	for i := 0; i < 5; i++ {
		st := c.call(http.MethodPost, "/getBlueprintOptimizationStatus/"+url.PathEscape(inv), nil)["status"]
		fmt.Printf("optimization %v\n", st)
		if st == "Success" {
			break
		}
	}
	optimized := c.call(http.MethodPost, "/blueprints/"+url.PathEscape(bpArn)+"/", map[string]any{})
	fmt.Printf("optimized schema: %v\n", optimized["blueprint"].(map[string]any)["schema"])

	c.call(http.MethodDelete, "/data-automation-projects/"+url.PathEscape(project)+"/", nil)
	c.call(http.MethodDelete, "/data-automation-libraries/"+url.PathEscape(lib)+"/", nil)
	c.call(http.MethodDelete, "/blueprints/"+url.PathEscape(bpArn)+"/", nil)
	fmt.Println("deleted the project, library and blueprint")
}

func (c client) call(method, path string, payload any) map[string]any {
	var body []byte
	if payload != nil {
		body = mustJSON(payload)
	}
	return decode(c.send(method, path, "bedrock", map[string]string{"Content-Type": "application/json"}, body))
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
