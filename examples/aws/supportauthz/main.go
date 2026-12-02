// Command supportauthz creates a KMS signing key, grants AWS Support a permit
// for a catalogued action on a support case (which accepts the operator's
// pending request for that case), rejects another request and deletes the
// permit.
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
	fmt.Printf("Stackyard SupportAuthZ client using %s\n", c.endpoint)
	call := func(method, path string, payload any) map[string]any {
		return must(c.do(method, path, payload, "supportauthz", "", nil))
	}
	// Permits are signed with an ECC_NIST_P384 SIGN_VERIFY key from KMS.
	key := must(c.do(http.MethodPost, "/", map[string]any{"KeySpec": "ECC_NIST_P384", "KeyUsage": "SIGN_VERIFY"}, "kms", "",
		map[string]string{"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "TrentService.CreateKey"}))
	keyArn := key["KeyMetadata"].(map[string]any)["Arn"].(string)

	for _, a := range call(http.MethodGet, "/actions?service=ec2", nil)["actionSummaries"].([]any) {
		fmt.Printf("action %s: %s\n", a.(map[string]any)["action"], a.(map[string]any)["description"])
	}
	caseID := fmt.Sprintf("case-%d", time.Now().UnixNano()%1_000_000)
	operatorAsk := func(id string) string {
		return must(c.do(http.MethodPost, "/_stackyard/supportauthz/permit-requests", map[string]any{
			"supportCaseDisplayId": id,
			"permit": map[string]any{"actions": map[string]any{"actions": []string{"ec2:GetConsoleOutput"}},
				"resources": map[string]any{"allResourcesInRegion": map[string]any{}}},
		}, "", "", nil))["requestArn"].(string)
	}
	accepted, rejected := operatorAsk(caseID), operatorAsk(caseID+"-other")

	permit := call(http.MethodPost, "/support-permits", map[string]any{
		"name": fmt.Sprintf("console%d", time.Now().UnixNano()%1_000_000), "supportCaseDisplayId": caseID,
		"permit": map[string]any{"actions": map[string]any{"actions": []string{"ec2:GetConsoleOutput"}},
			"resources": map[string]any{"allResourcesInRegion": map[string]any{}}},
		"signingKeyInfo": map[string]any{"kmsKey": keyArn},
	})
	fmt.Printf("permit %s is %s\n", permit["arn"], permit["status"])
	call(http.MethodPut, "/support-permit-requests/"+url.PathEscape(rejected)+"/reject", nil)
	for _, r := range call(http.MethodGet, "/support-permit-requests", nil)["supportPermitRequests"].([]any) {
		req := r.(map[string]any)
		if req["requestArn"] == accepted || req["requestArn"] == rejected {
			fmt.Printf("request for %s: %s\n", req["supportCaseDisplayId"], req["status"])
		}
	}
	del := call(http.MethodDelete, "/support-permits/"+url.PathEscape(permit["arn"].(string)), nil)
	fmt.Printf("permit %s\n", del["status"])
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
