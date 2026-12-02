// Command connect-health runs Amazon Connect Health against Stackyard: create
// a domain and subscription, run a medical coding job until it succeeds, read
// it back and delete the domain.
//
// Requests are signed by hand (service health-agent, REST JSON).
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
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials"
)

func main() {
	c := newClient()
	fmt.Printf("Stackyard Connect Health client using %s\n", c.endpoint)
	call := func(method, path string, body any) map[string]any {
		return c.call("health-agent", method, path, body, "")
	}

	d := call(http.MethodPost, "/domain", map[string]any{"name": fmt.Sprintf("clinic-%d", time.Now().UnixNano()%1e9)})["domainId"].(string)
	sub := call(http.MethodPost, "/domains/"+d+"/subscriptions", nil)
	fmt.Println("domain:", d, "subscription:", sub["subscriptionId"], sub["status"])

	job := call(http.MethodPost, "/domain/"+d+"/medical-coding-job", map[string]any{
		"text":             "Patient presents with a persistent dry cough for two weeks.",
		"outputDataConfig": map[string]any{"s3OutputPath": "s3://clinic-notes/coding"},
		"encounterContext": map[string]any{"encounterType": "TELEHEALTH", "encounterReason": "cough"},
	})["jobId"].(string)
	for status := ""; status != "SUCCEEDED"; time.Sleep(200 * time.Millisecond) {
		got := call(http.MethodGet, "/domain/"+d+"/medical-coding-job/"+job, nil)
		status, _ = got["jobStatus"].(string)
		fmt.Println("coding job:", status, got["medicalCodingOutput"])
	}
	call(http.MethodPost, "/domain/"+d+"/feedback", map[string]any{
		"artifactSourceId": job, "artifactType": "MEDICAL_CODES", "signedArtifactS3Uri": "s3://clinic-notes/signed/codes.json"})
	fmt.Println("deleted:", call(http.MethodDelete, "/domain/"+d, nil)["status"])
}

// call sends a JSON request signed for service (or unsigned with a bearer
// token) and exits unless it returns 2xx.
func (c client) call(service, method, path string, payload any, bearer string) map[string]any {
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
	if bearer != "" {
		req.Header.Set("X-Amz-Bearer", bearer)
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
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		exitf("%s %s: HTTP %d: %s", method, path, resp.StatusCode, raw)
	}
	out := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			exitf("%s %s: decode: %v", method, path, err)
		}
	}
	return out
}

func newClient() client {
	return client{
		endpoint: strings.TrimRight(getenv("STACKYARD_ENDPOINT", "http://localhost:4566"), "/"),
		region:   getenv("AWS_REGION", "us-east-1"),
		creds: credentials.NewStaticCredentialsProvider(
			getenv("AWS_ACCESS_KEY_ID", "stackyard"), getenv("AWS_SECRET_ACCESS_KEY", "stackyard"), ""),
	}
}

type client struct {
	endpoint, region string
	creds            aws.CredentialsProvider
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
