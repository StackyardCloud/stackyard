// Command iam-toolbox puts a data-perimeter statement in the account's
// Sign-In resource-based policy that denies sign-in from outside a network,
// tries to sign in, and uses IAM Toolbox to see why the request was denied.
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
	fmt.Printf("Stackyard IAM Toolbox client using %s\n", c.endpoint)
	stmt := must(c.do(http.MethodPost, "/put-resource-permission-statement", map[string]any{"sourceIp": "203.0.113.0/24"}, "signin", "", nil))["statementId"].(string)
	defer c.do(http.MethodPost, "/delete-resource-permission-statement", map[string]any{"statementId": stmt}, "signin", "", nil)

	status, denied := c.do(http.MethodPost, "/_stackyard/signin/authorize", map[string]any{
		"clientId": "arn:aws:signin:::devtools/same-device", "redirectUri": "http://127.0.0.1:8400/cb",
		"codeChallenge": "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM", "codeChallengeMethod": "S256",
	}, "", "", nil)
	id, _ := denied["authorizationId"].(string)
	if status != http.StatusForbidden || id == "" {
		exitf("sign-in was not denied: HTTP %d %v", status, denied)
	}
	fmt.Printf("sign-in denied: %s\n", denied["message"])

	details := must(c.do(http.MethodGet, "/authorization-details/"+id, nil, "iam", "", nil))
	for k, v := range details["requestContext"].(map[string]any) {
		fmt.Printf("  context %s = %v\n", k, v)
	}
	for _, e := range details["evaluations"].([]any) {
		ev := e.(map[string]any)
		fmt.Printf("  %s on %s: %s\n", ev["action"], ev["resource"], ev["evaluatedEffect"])
	}
	uri := details["policies"].([]any)[0].(map[string]any)["uri"].(string)
	doc := must(c.do(http.MethodGet, "/authorization-details/"+id+"/policy?policyUri="+url.QueryEscape(uri), nil, "iam", "", nil))["policyDocument"]
	raw, _ := json.MarshalIndent(doc, "  ", "  ")
	fmt.Printf("  policy as evaluated:\n  %s\n", raw)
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
