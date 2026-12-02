// Command workmail-message-flow delivers an email into a WorkMail
// organization's mail flow on Stackyard, reads it with
// GetRawMessageContent, and redacts it with PutRawMessageContent from an S3
// object.
//
// The SDK has no WorkMail Message Flow module in this repository's go.mod,
// so requests are signed by hand.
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
	fmt.Printf("Stackyard WorkMail Message Flow client using %s\n", c.endpoint)
	alias := fmt.Sprintf("acme%d", time.Now().UnixNano()%1_000_000_000)
	status, raw := c.do("workmail", "POST", "/", map[string]string{
		"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "WorkMailService.CreateOrganization",
	}, []byte(`{"Alias":"`+alias+`"}`))
	org := map[string]any{}
	if status != http.StatusOK || json.Unmarshal(raw, &org) != nil {
		exitf("create organization: %d %s", status, raw)
	}
	orgID := org["OrganizationId"].(string)
	// Stackyard has no SMTP front end: deliver the message through its hook.
	msg := "From: partner@example.org\r\nTo: billing@" + alias + ".example.com\r\nSubject: Invoice 42\r\n\r\nAccount 1234-5678 is overdue.\r\n"
	resp, err := http.Post(c.endpoint+"/_stackyard/workmailmessageflow/organizations/"+url.PathEscape(orgID)+"/messages", "message/rfc822", strings.NewReader(msg))
	if err != nil {
		exitf("deliver: %v", err)
	}
	delivered := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&delivered)
	resp.Body.Close()
	id, _ := delivered["messageId"].(string)
	if id == "" {
		exitf("deliver: %v", delivered)
	}
	_, content := c.do("workmailmessageflow", "GET", "/messages/"+id, nil, nil)
	fmt.Printf("in flight:\n%s\n", content)

	// Redact the account number and put the rewritten message back from S3.
	bucket := "mailflow-" + alias
	if status, raw := c.do("s3", "PUT", "/"+bucket, nil, nil); status != http.StatusOK {
		exitf("create bucket: %d %s", status, raw)
	}
	redacted := strings.Replace(msg, "1234-5678", "XXXX-XXXX", 1)
	if status, raw := c.do("s3", "PUT", "/"+bucket+"/redacted/"+id, map[string]string{"Content-Type": "message/rfc822"}, []byte(redacted)); status != http.StatusOK {
		exitf("put object: %d %s", status, raw)
	}
	c.rest("workmailmessageflow", "POST", "/messages/"+id, map[string]any{"content": map[string]any{"s3Reference": map[string]any{"bucket": bucket, "key": "redacted/" + id}}})
	_, content = c.do("workmailmessageflow", "GET", "/messages/"+id, nil, nil)
	if !bytes.Contains(content, []byte("XXXX-XXXX")) {
		exitf("message was not rewritten: %s", content)
	}
	fmt.Printf("after rewrite:\n%s\n", content)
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
