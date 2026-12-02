// Command signin runs an AWS Sign-In login the way `aws login` does: an
// authorization code (from the Stackyard authorize helper, standing in for
// the browser) is exchanged with PKCE for credentials and a refresh token,
// the refresh token is rotated and introspected, and the session revoked.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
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
	clientID = "arn:aws:signin:::devtools/same-device"
	redirect = "http://127.0.0.1:8400/oauth/callback"
)

func main() {
	c := newClient()
	fmt.Printf("Stackyard Sign-In client using %s\n", c.endpoint)
	buf := make([]byte, 48)
	if _, err := rand.Read(buf); err != nil {
		exitf("verifier: %v", err)
	}
	verifier := base64.RawURLEncoding.EncodeToString(buf)
	sum := sha256.Sum256([]byte(verifier))
	code := must(c.do(http.MethodPost, "/_stackyard/signin/authorize", map[string]any{
		"clientId": clientID, "redirectUri": redirect,
		"codeChallenge": base64.RawURLEncoding.EncodeToString(sum[:]), "codeChallengeMethod": "S256",
	}, "", "", nil))["code"].(string)

	// CreateOAuth2Token is unauthenticated; its body is the token request.
	tokens := must(c.do(http.MethodPost, "/v1/token", map[string]any{
		"clientId": clientID, "grantType": "authorization_code", "code": code, "redirectUri": redirect, "codeVerifier": verifier,
	}, "", "", nil))
	refresh := tokens["refreshToken"].(string)
	fmt.Printf("signed in: credentials %s... valid %vs\n", tokens["accessToken"].(map[string]any)["accessKeyId"].(string)[:8], tokens["expiresIn"])

	rotated := must(c.do(http.MethodPost, "/v1/token", map[string]any{
		"clientId": clientID, "grantType": "refresh_token", "refreshToken": refresh,
	}, "", "", nil))["refreshToken"].(string)
	status, _ := c.do(http.MethodPost, "/v1/token", map[string]any{"clientId": clientID, "grantType": "refresh_token", "refreshToken": refresh}, "", "", nil)
	fmt.Printf("refresh token rotated; reusing the old one: HTTP %d\n", status)

	info := must(c.do(http.MethodPost, "/v1/introspect?x-amz-client-auth-method=iam", map[string]any{"token": rotated}, "signin", "", nil))
	session := info["signin_session"].(string)
	fmt.Printf("session %s for %s (active %v)\n", session, info["sub"], info["active"])

	sessions := must(c.do(http.MethodPost, "/list-sessions", map[string]any{"status": "ACTIVE"}, "signin", "", nil))["items"].([]any)
	fmt.Printf("%d active session(s)\n", len(sessions))
	must(c.do(http.MethodPost, "/batch-revoke-sessions", map[string]any{"sessionArns": []string{session}}, "signin", "", nil))
	status, _ = c.do(http.MethodPost, "/v1/token", map[string]any{"clientId": clientID, "grantType": "refresh_token", "refreshToken": rotated}, "", "", nil)
	fmt.Printf("session revoked; refreshing again: HTTP %d\n", status)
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
