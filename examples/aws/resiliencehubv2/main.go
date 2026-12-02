// Command resiliencehubv2 models a checkout service in AWS Resilience Hub V2:
// a system with a user journey, a resilience policy, and a service whose
// function owns a DynamoDB table. It runs a failure-mode assessment, prints
// the findings derived from the table, then runs a fault-injection test
// against it and prints the outcome.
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

const account = "123456789012"

func main() {
	c := newClient()
	fmt.Printf("Stackyard Resilience Hub V2 client using %s\n", c.endpoint)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano()%1_000_000)
	post := func(op string, payload any) map[string]any {
		return must(c.do(http.MethodPost, "/v2/"+op, payload, "resiliencehub", "", nil))
	}
	get := func(op string, q url.Values) map[string]any {
		return must(c.do(http.MethodGet, "/v2/"+op+"?"+q.Encode(), nil, "resiliencehub", "", nil))
	}

	// The service's data lives in a DynamoDB table (point-in-time recovery off).
	table := "orders" + suffix
	must(c.do(http.MethodPost, "/", map[string]any{
		"TableName": table, "BillingMode": "PAY_PER_REQUEST",
		"AttributeDefinitions": []any{map[string]any{"AttributeName": "id", "AttributeType": "S"}},
		"KeySchema":            []any{map[string]any{"AttributeName": "id", "KeyType": "HASH"}},
	}, "dynamodb", "", map[string]string{"Content-Type": "application/x-amz-json-1.0", "X-Amz-Target": "DynamoDB_20120810.CreateTable"}))
	tableArn := "arn:aws:dynamodb:" + c.region + ":" + account + ":table/" + table

	system := post("create-system", map[string]any{"name": "shop" + suffix})["system"].(map[string]any)["systemArn"].(string)
	journey := post("create-user-journey", map[string]any{"systemArn": system, "name": "checkout"})["userJourney"].(map[string]any)["userJourneyId"]
	policy := post("create-policy", map[string]any{"name": "gold" + suffix, "availabilitySlo": map[string]any{"target": 99.95},
		"dataRecovery": map[string]any{"timeBetweenBackupsInMinutes": 60}})["policy"].(map[string]any)["policyArn"]
	service := post("create-service", map[string]any{
		"name": "checkout" + suffix, "regions": []string{c.region}, "policyArn": policy,
		"permissionModel":   map[string]any{"invokerRoleName": "ResilienceHubAssessmentRole"},
		"associatedSystems": []any{map[string]any{"systemArn": system, "userJourneyIds": []any{journey}}},
	})["service"].(map[string]any)["serviceArn"].(string)
	fn := post("create-service-function", map[string]any{"serviceArn": service, "name": "place-order", "criticality": "PRIMARY"})["serviceFunction"].(map[string]any)["serviceFunctionId"]
	post("create-service-function-resources", map[string]any{"serviceArn": service, "serviceFunctionId": fn, "resources": []string{tableArn}})
	fmt.Printf("service %s owns %s\n", service, tableArn)

	assessment := post("start-failure-mode-assessment", map[string]any{"serviceArn": service})
	fmt.Printf("assessment %s is %s\n", assessment["assessmentId"], assessment["assessmentStatus"])
	svcQ := url.Values{"serviceArn": {service}}
	waitFor(func() bool {
		list := get("list-failure-mode-assessments", svcQ)["assessmentSummaries"].([]any)
		return list[0].(map[string]any)["assessmentStatus"] == "SUCCESS"
	})
	for _, f := range get("list-failure-mode-findings", svcQ)["findingsSummary"].([]any) {
		m := f.(map[string]any)
		fmt.Printf("finding [%s] %s: %s\n", m["severity"], m["name"], m["description"])
	}

	test := post("create-test", map[string]any{"serviceArn": service,
		"testTemplateArn": "arn:aws:resiliencehub:" + c.region + ":aws:test-template/dynamodb-pitr-restore"})["test"].(map[string]any)["testId"]
	run := post("start-test-run", map[string]any{"serviceArn": service, "testId": test})
	runID := run["testRunId"].(string)
	fmt.Printf("test run %s is %s\n", runID, run["status"])
	var status any
	waitFor(func() bool {
		status = get("get-test-run", url.Values{"serviceArn": {service}, "testRunId": {runID}})["testRun"].(map[string]any)["status"]
		return status == "PASSED" || status == "FAILED" || status == "ERROR"
	})
	targets := must(c.do(http.MethodGet, "/v2/test-runs/"+runID+"/resolved-target-resources?"+svcQ.Encode(), nil, "resiliencehub", "", nil))
	fmt.Printf("test run %s finished %s against %d target(s)\n", runID, status, len(targets["resolvedTargetResources"].([]any)))
	if status != "PASSED" {
		exitf("expected the test run to pass")
	}
}

// waitFor polls cond for up to 15 seconds.
func waitFor(cond func() bool) {
	for i := 0; i < 60; i++ {
		if cond() {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	exitf("timed out waiting")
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

// do sends a REST JSON request. With a signing name it is SigV4 signed; host
// overrides the Host header.
func (c client) do(method, path string, payload any, signing, host string, header map[string]string) (int, map[string]any) {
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
	if host != "" {
		req.Host = host
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	if signing != "" {
		creds, err := c.creds.Retrieve(ctx)
		if err != nil {
			exitf("%s %s: %v", method, path, err)
		}
		sum := sha256.Sum256(body)
		payloadHash := hex.EncodeToString(sum[:])
		req.Header.Set("X-Amz-Content-Sha256", payloadHash)
		if err := v4.NewSigner().SignHTTP(ctx, creds, req, payloadHash, signing, c.region, time.Now()); err != nil {
			exitf("%s %s: %v", method, path, err)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		exitf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	out := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			exitf("%s %s: decode %q: %v", method, path, raw, err)
		}
	}
	return resp.StatusCode, out
}

// must fails unless the request succeeded.
func must(status int, out map[string]any) map[string]any {
	if status/100 != 2 {
		exitf("unexpected HTTP %d: %v", status, out)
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
