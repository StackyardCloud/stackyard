// Command agent-registry publishes two MCP server records in an
// auto-approving AWS Agent Registry on Stackyard and discovers them through
// the data plane: keyword search with a metadata filter, list and batch get.
//
// The SDK has no Agent Registry module in this repository's go.mod, so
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

const svc = "agent-registry"

func main() {
	c := newClient()
	fmt.Printf("Stackyard Agent Registry discovery client using %s\n", c.endpoint)
	reg := c.rest(svc, "POST", "/registries", map[string]any{
		"name":                  fmt.Sprintf("catalog-%d", time.Now().UnixNano()%1_000_000_000),
		"approvalConfiguration": map[string]any{"autoApprovalRules": []string{"APPROVE_ALL"}},
	})["registryArn"].(string)
	regID := reg[strings.LastIndex(reg, "/")+1:]
	waitStatus(c, "/registries/"+regID, "READY")
	var records []string
	for _, r := range [][2]string{{"weather", "Weather forecasts"}, {"tides", "Tide tables and coastal tides"}} {
		rec := c.rest(svc, "POST", "/registries/"+regID+"/records", map[string]any{
			"name": r[0], "recordType": "MCP", "description": r[1],
			"descriptors":    map[string]any{"mcpServer": map[string]any{"data": `{"name":"` + r[0] + `"}`}},
			"customMetadata": map[string]any{"env": "prod"},
		})["recordArn"].(string)
		path := "/registries/" + regID + "/records/" + rec[strings.LastIndex(rec, "/")+1:]
		waitStatus(c, path, "DRAFT")
		c.rest(svc, "POST", path+"/submit-for-approval", nil) // auto-approved
		records = append(records, rec)
	}
	hits := c.rest(svc, "POST", "/discoverable-records-search", map[string]any{
		"registryIds": []string{regID}, "searchQuery": "tides", "filters": map[string]any{"customMetadata.env": map[string]any{"$eq": "prod"}},
	})["registryRecords"].([]any)
	for _, h := range hits {
		fmt.Printf("search hit: %s\n", h.(map[string]any)["name"])
	}
	list := c.rest(svc, "POST", "/registries/"+regID+"/discoverable-records-list", map[string]any{})["registryRecords"].([]any)
	fmt.Printf("%d discoverable records\n", len(list))
	got := c.rest(svc, "POST", "/discoverable-records-batch", map[string]any{"entries": []any{map[string]any{"registryId": regID, "recordIds": records}}})
	fmt.Printf("batch: %d records, %d errors\n", len(got["registryRecords"].([]any)), len(got["errors"].([]any)))
	c.rest(svc, "DELETE", "/registries/"+url.PathEscape(regID), nil)
}

func waitStatus(c client, path, want string) {
	for i := 0; i < 40; i++ {
		if c.rest(svc, "GET", path, nil)["status"] == want {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	exitf("%s never reached %s", path, want)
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
