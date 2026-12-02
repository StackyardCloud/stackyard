// Command marketplace-commerce-analytics asks AWS Marketplace Commerce
// Analytics on Stackyard for yesterday's daily fees data set and a support
// contacts export, delivered to an S3 bucket with a notification on an SNS
// topic, then lists what was written to the bucket.
//
// The SDK has no Commerce Analytics module in this repository's go.mod, so
// those requests are signed by hand; S3 and SNS use the SDK.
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
	"github.com/aws/aws-sdk-go-v2/service/sns"
)

func main() {
	c := newClient()
	fmt.Printf("Stackyard Marketplace Commerce Analytics client using %s\n", c.endpoint)
	ctx := context.Background()
	cfg := aws.Config{Region: c.region, Credentials: c.creds}
	s3c := s3.NewFromConfig(cfg, func(o *s3.Options) { o.BaseEndpoint = aws.String(c.endpoint); o.UsePathStyle = true })
	snsc := sns.NewFromConfig(cfg, func(o *sns.Options) { o.BaseEndpoint = aws.String(c.endpoint) })

	bucket := fmt.Sprintf("seller-reports-%d", time.Now().UnixNano()%1_000_000_000)
	if _, err := s3c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil {
		exitf("CreateBucket: %v", err)
	}
	topic, err := snsc.CreateTopic(ctx, &sns.CreateTopicInput{Name: aws.String("seller-reports")})
	if err != nil {
		exitf("CreateTopic: %v", err)
	}
	yesterday := time.Now().UTC().Add(-24 * time.Hour).Format("2006-01-02T00:00:00Z")
	common := map[string]any{"roleNameArn": "arn:aws:iam::123456789012:role/MarketplaceCommerceAnalytics",
		"destinationS3BucketName": bucket, "destinationS3Prefix": "daily", "snsTopicArn": aws.ToString(topic.TopicArn),
		"customerDefinedValues": map[string]string{"requestedBy": "example"}}

	out := c.call("GenerateDataSet", merge(common, map[string]any{"dataSetType": "daily_business_fees", "dataSetPublicationDate": yesterday}))
	fmt.Printf("data set request %s\n", str(out, "dataSetRequestId"))
	out = c.call("StartSupportDataExport", merge(common, map[string]any{"dataSetType": "test_customer_support_contacts_data", "fromDate": yesterday}))
	fmt.Printf("support export request %s\n", str(out, "dataSetRequestId"))

	listed, err := s3c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket)})
	if err != nil {
		exitf("ListObjectsV2: %v", err)
	}
	if len(listed.Contents) != 4 {
		exitf("expected 4 objects (2 data sets and their metadata), found %d", len(listed.Contents))
	}
	for _, o := range listed.Contents {
		fmt.Printf("s3://%s/%s (%d bytes)\n", bucket, aws.ToString(o.Key), aws.ToInt64(o.Size))
	}
}

func merge(a, b map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}

func (c client) call(op string, payload any) map[string]any {
	status, out := c.do("/", "marketplacecommerceanalytics", map[string]string{
		"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "MarketplaceCommerceAnalytics20150701." + op,
	}, payload)
	if status != http.StatusOK {
		exitf("%s: HTTP %d: %v", op, status, out)
	}
	return out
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

// do signs a POST of payload to path for signing name and decodes the reply.
func (c client) do(path, signing string, headers map[string]string, payload any) (int, map[string]any) {
	body, err := json.Marshal(payload)
	if err != nil {
		exitf("%s: %v", path, err)
	}
	ctx := context.Background()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint+path, bytes.NewReader(body))
	if err != nil {
		exitf("%s: %v", path, err)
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
	if err := v4.NewSigner().SignHTTP(ctx, creds, req, payloadHash, signing, c.region, time.Now()); err != nil {
		exitf("sign: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		exitf("%s: %v", path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	out := map[string]any{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			exitf("%s: decode %s: %v", path, raw, err)
		}
	}
	return resp.StatusCode, out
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

// str reads a string at a path of object keys, or "" when absent.
func str(m map[string]any, keys ...string) string {
	var cur any = m
	for _, k := range keys {
		obj, ok := cur.(map[string]any)
		if !ok {
			return ""
		}
		cur = obj[k]
	}
	s, _ := cur.(string)
	return s
}
