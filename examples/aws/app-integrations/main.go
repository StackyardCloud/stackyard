// Command app-integrations runs Amazon AppIntegrations against Stackyard:
// register an application, create a data integration with an on-demand
// association and watch it execute, bind an event integration to the default
// EventBridge bus, then clean up.
//
// Requests are signed by hand (service app-integrations, REST JSON).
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
	fmt.Printf("Stackyard AppIntegrations client using %s\n", c.endpoint)
	call := func(method, path string, body any) map[string]any {
		return c.call("app-integrations", method, path, body, "")
	}
	suffix := time.Now().UnixNano()

	app := call(http.MethodPost, "/applications", map[string]any{
		"Name": fmt.Sprintf("crm-%d", suffix), "Namespace": fmt.Sprintf("crm.%d", suffix),
		"ApplicationSourceConfig": map[string]any{"ExternalUrlConfig": map[string]any{"AccessUrl": "https://crm.example.com"}},
	})
	fmt.Println("application:", app["Arn"])

	di := call(http.MethodPost, "/dataIntegrations", map[string]any{
		"Name": fmt.Sprintf("orders-%d", suffix), "KmsKey": "alias/orders", "SourceURI": "Salesforce://AppFlow/orders",
		"ScheduleConfig": map[string]any{"ScheduleExpression": "rate(1 hour)", "Object": "Order"},
	})
	diID := di["Id"].(string)
	assoc := call(http.MethodPost, "/dataIntegrations/"+diID+"/associations", map[string]any{
		"ClientId": "connect", "DestinationURI": "arn://connect/orders",
		"ExecutionConfiguration": map[string]any{"ExecutionMode": "ON_DEMAND", "OnDemandConfiguration": map[string]any{"StartTime": "1700000000"}},
	})["DataIntegrationAssociationId"].(string)
	for status := ""; status != "COMPLETED"; time.Sleep(200 * time.Millisecond) {
		list := call(http.MethodGet, "/dataIntegrations/"+diID+"/associations", nil)["DataIntegrationAssociations"].([]any)
		status, _ = list[0].(map[string]any)["LastExecutionStatus"].(map[string]any)["ExecutionStatus"].(string)
		fmt.Println("association", assoc, "execution:", status)
	}

	name := fmt.Sprintf("cases-%d", suffix)
	call(http.MethodPost, "/eventIntegrations", map[string]any{"Name": name, "EventFilter": map[string]any{"Source": "aws.cases"}, "EventBridgeBus": "default"})
	fmt.Println("event integration:", call(http.MethodGet, "/eventIntegrations/"+name, nil)["EventIntegrationArn"])

	call(http.MethodDelete, "/eventIntegrations/"+name, nil)
	call(http.MethodDelete, "/applications/"+app["Id"].(string), nil)
	fmt.Println("cleaned up")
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
