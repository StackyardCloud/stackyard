// Command account-access creates the account's account access manager
// application against the Stackyard IAM Identity Center instance, waits for
// it to become ACTIVE, grants an Identity Center user an IAM role, lists
// and filters entitlements, and cleans up.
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

const (
	instanceArn = "arn:aws:sso:::instance/ssoins-0000000000000000"
	seedUser    = "0000000011-00000000-0000-0000-0000-000000000011"
	role        = "arn:aws:iam::123456789012:role/stackyard-role"
)

func main() {
	c := newClient()
	fmt.Printf("Stackyard Account Access client using %s\n", c.endpoint)
	call := func(method, path string, payload any) map[string]any {
		return must(c.do(method, path, payload, "account-access", "", nil))
	}
	app := call(http.MethodPost, "/applications", map[string]any{
		"identitySource": map[string]any{"identityCenter": map[string]any{"instanceArn": instanceArn}},
		"tags":           map[string]any{"team": "identity"},
	})["applicationArn"].(string)
	fmt.Printf("application %s\n", app)
	appPath := "/applications/" + url.PathEscape(app)
	for i := 0; ; i++ {
		out := call(http.MethodGet, appPath, nil)
		if out["status"] == "ACTIVE" {
			fmt.Printf("ACTIVE, tenant %s\n", out["tenantId"])
			break
		}
		if i == 40 {
			exitf("application never became ACTIVE: %v", out)
		}
		time.Sleep(100 * time.Millisecond)
	}

	id := call(http.MethodPost, "/entitlements", map[string]any{
		"applicationArn": app,
		"entitlement": map[string]any{"principalRole": map[string]any{
			"principal": map[string]any{"identityCenter": map[string]any{"userId": seedUser}}, "roleArn": role,
		}},
	})["entitlementId"].(string)
	fmt.Printf("entitlement %s grants %s\n", id, role)

	// A role that doesn't exist in IAM is refused.
	status, out := c.do(http.MethodPost, "/entitlements", map[string]any{
		"applicationArn": app,
		"entitlement": map[string]any{"principalRole": map[string]any{
			"principal": map[string]any{"identityCenter": map[string]any{"userId": seedUser}},
			"roleArn":   "arn:aws:iam::123456789012:role/does-not-exist",
		}},
	}, "account-access", "", nil)
	fmt.Printf("missing role: HTTP %d %s\n", status, out["message"])

	list := call(http.MethodPost, "/entitlements-list", map[string]any{
		"applicationArn": app, "filter": map[string]any{"principalRole": map[string]any{"account": "123456789012"}},
	})["entitlements"].([]any)
	fmt.Printf("%d entitlement(s) in account 123456789012\n", len(list))

	call(http.MethodDelete, "/entitlements/"+id+"?applicationArn="+url.QueryEscape(app), nil)
	call(http.MethodDelete, appPath, nil)
	fmt.Println("entitlement and application deleted")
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
