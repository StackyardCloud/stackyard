// Command account-access-runtime signs an IAM Identity Center user in to an
// account access manager tenant (through the Stackyard sign-in helper), lists
// the roles the user is entitled to and gets short-lived credentials for
// one.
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
	seedGroup   = "0000000012-00000000-0000-0000-0000-000000000012"
	seedUser    = "0000000011-00000000-0000-0000-0000-000000000011"
	role        = "arn:aws:iam::123456789012:role/stackyard-role"
)

func main() {
	c := newClient()
	fmt.Printf("Stackyard Account Access Runtime client using %s\n", c.endpoint)
	admin := func(method, path string, payload any) map[string]any {
		return must(c.do(method, path, payload, "account-access", "", nil))
	}
	app := admin(http.MethodPost, "/applications", map[string]any{
		"identitySource": map[string]any{"identityCenter": map[string]any{"instanceArn": instanceArn}},
	})["applicationArn"].(string)
	var tenant string
	for i := 0; tenant == ""; i++ {
		out := admin(http.MethodGet, "/applications/"+url.PathEscape(app), nil)
		if out["status"] == "ACTIVE" {
			tenant = out["tenantId"].(string)
		} else if i == 40 {
			exitf("application never became ACTIVE: %v", out)
		}
		time.Sleep(100 * time.Millisecond)
	}
	// The seed user is in the seed group, which is entitled to the role.
	admin(http.MethodPost, "/entitlements", map[string]any{
		"applicationArn": app,
		"entitlement": map[string]any{"principalRole": map[string]any{
			"principal": map[string]any{"identityCenter": map[string]any{"groupId": seedGroup}}, "roleArn": role,
		}},
	})

	token := must(c.do(http.MethodPost, "/_stackyard/account-access/tenants/"+tenant+"/tokens", map[string]any{"userId": seedUser}, "", "", nil))["accessToken"].(string)
	bearer := map[string]string{"Authorization": "Bearer " + token}
	roles := must(c.do(http.MethodGet, "/access?tenantId="+tenant, nil, "", "", bearer))["roles"].([]any)
	for _, r := range roles {
		fmt.Printf("entitled to %s in %s\n", r.(map[string]any)["roleArn"], r.(map[string]any)["accountId"])
	}
	q := url.Values{"tenantId": {tenant}, "roleArn": {role}, "accessType": {"PROGRAMMATIC_ACCESS"}, "sessionDuration": {"900"}}
	creds := must(c.do(http.MethodGet, "/access/credentials?"+q.Encode(), nil, "", "", bearer))
	pa := creds["credentialsDetails"].(map[string]any)["programmaticAccess"].(map[string]any)
	fmt.Printf("credentials %s... expire at %v\n", pa["accessKeyId"].(string)[:8], time.Unix(int64(pa["expiresAt"].(float64)), 0).UTC())

	status, out := c.do(http.MethodGet, "/access?tenantId="+tenant, nil, "", "", map[string]string{"Authorization": "Bearer forged"})
	fmt.Printf("forged token: HTTP %d %s\n", status, out["message"])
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
