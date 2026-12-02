// Command agent-registry-control creates an AWS Agent Registry on Stackyard,
// adds an MCP server record, takes it through approval, verifies a publisher
// domain and gives the record a public identifier under it.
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
	fmt.Printf("Stackyard Agent Registry control plane client using %s\n", c.endpoint)
	suffix := time.Now().UnixNano() % 1_000_000_000
	reg := c.rest(svc, "POST", "/registries", map[string]any{"name": fmt.Sprintf("tools-%d", suffix), "description": "Team tools"})["registryArn"].(string)
	regID := reg[strings.LastIndex(reg, "/")+1:]
	waitStatus(c, "/registries/"+regID, "READY")
	fmt.Printf("registry %s is READY\n", regID)

	rec := c.rest(svc, "POST", "/registries/"+regID+"/records", map[string]any{
		"name": "weather", "recordType": "MCP", "description": "Weather forecasts",
		"descriptors": map[string]any{"mcpServer": map[string]any{"data": `{"name":"weather","tools":["forecast"]}`}},
	})["recordArn"].(string)
	recPath := "/registries/" + regID + "/records/" + rec[strings.LastIndex(rec, "/")+1:]
	waitStatus(c, recPath, "DRAFT")
	fmt.Println(c.rest(svc, "POST", recPath+"/submit-for-approval", nil)["status"])
	out := c.rest(svc, "PATCH", recPath+"/status", map[string]any{"status": "APPROVED", "statusReason": "reviewed"})
	fmt.Printf("record %s is %s\n", out["recordId"], out["status"])

	pub := c.rest(svc, "POST", "/publishers", map[string]any{"value": map[string]any{"domain": fmt.Sprintf("tools%d.example.com", suffix)}})
	challenge := pub["domainChallenge"].(map[string]any)
	fmt.Printf("publish TXT %s = %s\n", challenge["recordName"], challenge["recordValue"])
	pubArn := pub["publisherArn"].(string)
	waitStatus(c, "/publishers/"+url.PathEscape(pubArn), "ACTIVE")
	assoc := c.rest(svc, "POST", "/associations", map[string]any{"recordArn": rec, "publisherArn": pubArn, "categories": []string{"weather"}})
	fmt.Printf("public identifier %s (%s)\n", assoc["publicIdentifier"], assoc["status"])
	c.rest(svc, "PATCH", "/associations/"+rec, map[string]any{"approvalStatus": "APPROVED", "approvalStatusReason": "ours"})

	c.rest(svc, "DELETE", "/associations/"+rec, nil)
	c.rest(svc, "DELETE", "/publishers/"+url.PathEscape(pubArn), nil)
	fmt.Println(c.rest(svc, "DELETE", "/registries/"+regID, nil)["status"])
}

// waitStatus polls a GET path until its status is want.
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
