// Command lambdaweb runs Lambda Web on Stackyard: it uploads code to
// Stackyard S3, creates a web function with a revision and a public endpoint,
// ships a second revision (the endpoint follows the latest one), splits a
// canary endpoint 90/10 across both revisions, and attaches a resource policy.
//
// The SDK in this repository's go.mod has no Lambda Web module, so requests
// are signed by hand (Lambda Web signs as "lambda").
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
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

func main() {
	c := newClient()
	fmt.Printf("Stackyard Lambda Web client using %s\n", c.endpoint)
	suffix := fmt.Sprint(time.Now().UnixNano() % 1_000_000_000)
	bucket := "web-code-" + suffix
	c.upload(bucket, "app.zip")

	revision := map[string]any{
		"buildConfig": map[string]any{
			"codeConfig":    map[string]any{"s3Object": map[string]any{"bucket": bucket, "key": "app.zip"}},
			"runtimeConfig": map[string]any{"runtime": "nodejs22.x"},
		},
		"serviceConfig": map[string]any{"executionRoleArn": "arn:aws:iam::123456789012:role/web-app", "timeoutSeconds": 30},
	}
	fn := "storefront-" + suffix
	created := c.call(http.MethodPut, "/2025-03-07/web-functions", map[string]any{
		"functionName": fn, "revisionConfig": revision,
		"endpointConfig": map[string]any{"endpointName": "public", "endpointType": "HomeRegion", "authType": "ApplicationManaged"},
	})
	first := created["revision"].(map[string]any)["revisionId"]
	fmt.Printf("created %s (%s), revision %v\n", created["functionArn"], created["state"], first)
	c.waitFor("/2025-03-07/web-functions/"+fn, "state", "Active")

	second := c.call(http.MethodPost, "/2025-03-07/web-functions/"+fn+"/revisions", revision)["revisionId"]
	public := c.call(http.MethodGet, "/2025-03-07/web-functions/"+fn+"/endpoints/public", nil)
	fmt.Printf("public endpoint %s now serves %v\n", public["domainName"], public["revisionWeights"])

	canary := c.call(http.MethodPut, "/2025-03-07/web-functions/"+fn+"/endpoints", map[string]any{
		"endpointName": "canary", "endpointType": "HomeRegion", "authType": "IamAuth", "autoDeploymentMode": "Disabled",
		"revisionWeights": []any{
			map[string]any{"revisionId": first, "weight": 90},
			map[string]any{"revisionId": second, "weight": 10},
		},
	})
	fmt.Printf("canary endpoint splits traffic %v\n", canary["revisionWeights"])

	arn := url.PathEscape(created["functionArn"].(string))
	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":"lambda:InvokeWebFunction"}]}`
	put := c.call(http.MethodPut, "/2025-03-07/resource-policy/"+arn, map[string]any{"Policy": policy})
	fmt.Printf("policy revision %v\n", put["RevisionId"])
	settings := c.call(http.MethodGet, "/2025-03-07/web-account-settings", nil)
	fmt.Printf("account usage: %v\n", settings["accountUsage"])
	c.call(http.MethodDelete, "/2025-03-07/web-functions/"+fn, nil)
}

// upload puts a tiny zip into a new Stackyard S3 bucket.
func (c client) upload(bucket, key string) {
	ctx := context.Background()
	api := s3.New(s3.Options{Region: c.region, Credentials: c.creds, BaseEndpoint: aws.String(c.endpoint), UsePathStyle: true})
	if _, err := api.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil {
		exitf("create bucket: %v", err)
	}
	if _, err := api.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), Body: bytes.NewReader([]byte("PK\x05\x06"))}); err != nil {
		exitf("put object: %v", err)
	}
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

// call sends a lambda-signed JSON request and decodes the reply.
func (c client) call(method, path string, payload any) map[string]any {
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
	creds, err := c.creds.Retrieve(ctx)
	if err != nil {
		exitf("%s %s: %v", method, path, err)
	}
	sum := sha256.Sum256(body)
	payloadHash := hex.EncodeToString(sum[:])
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if err := v4.NewSigner().SignHTTP(ctx, creds, req, payloadHash, "lambda", c.region, time.Now()); err != nil {
		exitf("%s %s: %v", method, path, err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		exitf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		exitf("%s %s: HTTP %d: %s", method, path, resp.StatusCode, raw)
	}
	out := map[string]any{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			exitf("%s %s: decode: %v", method, path, err)
		}
	}
	return out
}

// waitFor polls path until field equals want.
func (c client) waitFor(path, field, want string) map[string]any {
	for i := 0; i < 40; i++ {
		out := c.call(http.MethodGet, path, nil)
		if out[field] == want {
			return out
		}
		time.Sleep(250 * time.Millisecond)
	}
	exitf("%s never reached %s=%s", path, field, want)
	return nil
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
