// Command signer-data signs code with AWS Signer, revokes the signing
// profile and the signing job, and asks the Signer data plane which of them
// a signature made now is affected by.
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

const platform = "AWSLambda-SHA384-ECDSA"

func main() {
	c := newClient()
	fmt.Printf("Stackyard Signer Data client using %s\n", c.endpoint)
	signer := func(method, path string, payload any) map[string]any {
		return must(c.do(method, path, payload, "signer", "", nil))
	}
	name := fmt.Sprintf("release%d", time.Now().UnixNano()%1_000_000)
	profile := signer(http.MethodPut, "/signing-profiles/"+name, map[string]any{"platformId": platform})
	versionArn := profile["profileVersionArn"].(string)
	job := signer(http.MethodPost, "/signing-jobs", map[string]any{
		"profileName": name, "clientRequestToken": name,
		"source":      map[string]any{"s3": map[string]any{"bucketName": "code", "key": "app.zip", "version": "1"}},
		"destination": map[string]any{"s3": map[string]any{"bucketName": "signed"}},
	})["jobId"].(string)
	jobArn := "arn:aws:signer:us-east-1:123456789012:/signing-jobs/" + job

	// The data plane is served at data-signer.*; its paths are Signer's own.
	status := func(label string) {
		q := url.Values{"signatureTimestamp": {time.Now().UTC().Format(time.RFC3339)}, "platformId": {platform},
			"profileVersionArn": {versionArn}, "jobArn": {jobArn}, "certificateHashes": {"a1b2c3"}}
		out := must(c.do(http.MethodGet, "/revocations?"+q.Encode(), nil, "signer", "data-signer."+c.region+".amazonaws.com", nil))
		fmt.Printf("%s: revoked %v\n", label, out["revokedEntities"])
	}
	status("before revocation")
	signer(http.MethodPut, "/signing-profiles/"+name+"/revoke", map[string]any{
		"profileVersion": versionArn[strings.LastIndexByte(versionArn, '/')+1:], "reason": "key rotation",
		"effectiveTime": time.Now().Add(-time.Hour).Unix(),
	})
	status("profile revoked")
	signer(http.MethodPut, "/signing-jobs/"+job+"/revoke", map[string]any{"reason": "bad build"})
	status("job revoked")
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
