// Command backup-search backs up an S3 bucket with AWS Backup on Stackyard
// (with a backup index), searches the recovery point for objects under
// docs/, and exports the matches as a CSV to S3.
//
// The SDK has no Backup or Backup Search module in this repository's go.mod,
// so those requests are signed by hand; S3 uses the SDK.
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
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

func main() {
	c := newClient()
	fmt.Printf("Stackyard Backup Search client using %s\n", c.endpoint)
	ctx := context.Background()
	s3c := s3.NewFromConfig(aws.Config{Region: c.region, Credentials: c.creds}, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(c.endpoint)
		o.UsePathStyle = true
	})
	bucket := fmt.Sprintf("search-src-%d", time.Now().UnixNano()%1_000_000_000)
	if _, err := s3c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil {
		exitf("CreateBucket: %v", err)
	}
	for _, key := range []string{"docs/handbook.pdf", "docs/roadmap.md", "logs/2026-12-01.log"} {
		if _, err := s3c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), Body: strings.NewReader("content of " + key)}); err != nil {
			exitf("PutObject %s: %v", key, err)
		}
	}

	// Back the bucket up with an index, which Backup Search reads.
	c.call("backup", http.MethodPut, "/backup-vaults/"+bucket, map[string]any{}, http.StatusOK)
	job := c.call("backup", http.MethodPut, "/backup-jobs", map[string]any{
		"BackupVaultName": bucket, "ResourceArn": "arn:aws:s3:::" + bucket,
		"IamRoleArn": "arn:aws:iam::123456789012:role/backup", "Index": "ENABLED",
	}, http.StatusOK)["BackupJobId"].(string)
	for state := ""; state != "COMPLETED"; {
		state, _ = c.call("backup", http.MethodGet, "/backup-jobs/"+job, nil, http.StatusOK)["State"].(string)
		fmt.Printf("backup job %s: %s\n", job, state)
	}

	search := c.call("backup-search", http.MethodPut, "/search-jobs", map[string]any{
		"Name":        "find-docs",
		"SearchScope": map[string]any{"BackupResourceTypes": []string{"S3"}, "SourceResourceArns": []string{"arn:aws:s3:::" + bucket}},
		"ItemFilters": map[string]any{"S3ItemFilters": []any{map[string]any{"ObjectKeys": []any{map[string]any{"Value": "docs/", "Operator": "BEGINS_WITH"}}}}},
	}, http.StatusOK)["SearchJobIdentifier"].(string)
	waitFor(func() bool {
		job := c.call("backup-search", http.MethodGet, "/search-jobs/"+search, nil, http.StatusOK)
		fmt.Printf("search %s: %s %v\n", search, job["Status"], job["CurrentSearchProgress"])
		return job["Status"] == "COMPLETED"
	})
	for _, r := range c.call("backup-search", http.MethodGet, "/search-jobs/"+search+"/search-results", nil, http.StatusOK)["Results"].([]any) {
		item := r.(map[string]any)["S3ResultItem"].(map[string]any)
		fmt.Printf("found %s (%v bytes)\n", item["ObjectKey"], item["ObjectSize"])
	}

	export := c.call("backup-search", http.MethodPut, "/export-search-jobs", map[string]any{
		"SearchJobIdentifier": search,
		"ExportSpecification": map[string]any{"s3ExportSpecification": map[string]any{"DestinationBucket": bucket, "DestinationPrefix": "exports/"}},
	}, http.StatusOK)["ExportJobIdentifier"].(string)
	waitFor(func() bool {
		return c.call("backup-search", http.MethodGet, "/export-search-jobs/"+export, nil, http.StatusOK)["Status"] == "COMPLETED"
	})
	obj, err := s3c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String("exports/" + search + "/" + export + "/results.csv")})
	if err != nil {
		exitf("GetObject export: %v", err)
	}
	defer obj.Body.Close()
	csv, _ := io.ReadAll(obj.Body)
	fmt.Printf("export:\n%s", csv)
}

// waitFor polls done for up to 30 seconds.
func waitFor(done func() bool) {
	for i := 0; i < 60; i++ {
		if done() {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	exitf("timed out")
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

// call sends a SigV4-signed REST JSON request and decodes the reply; a
// status other than want exits.
func (c client) call(signing, method, path string, payload any, want int) map[string]any {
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
	if err := v4.NewSigner().SignHTTP(ctx, creds, req, payloadHash, signing, c.region, time.Now()); err != nil {
		exitf("%s %s: %v", method, path, err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		exitf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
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
