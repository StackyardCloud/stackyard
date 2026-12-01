// Command pricing looks up On-Demand EC2 prices on Stackyard's built-in
// price catalog, lists the price list files for EC2 and downloads the
// us-east-1 file as CSV.
//
// The SDK has no Price List module in this repository's go.mod, so requests
// are signed by hand.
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
	fmt.Printf("Stackyard Price List client using %s\n", c.endpoint)
	types := c.call("GetAttributeValues", map[string]any{"ServiceCode": "AmazonEC2", "AttributeName": "instanceType"})["AttributeValues"].([]any)
	fmt.Printf("EC2 instance types: %d\n", len(types))
	products := c.call("GetProducts", map[string]any{"ServiceCode": "AmazonEC2", "Filters": []any{
		map[string]any{"Type": "TERM_MATCH", "Field": "regionCode", "Value": "us-east-1"},
		map[string]any{"Type": "TERM_MATCH", "Field": "operatingSystem", "Value": "Linux"},
	}})["PriceList"].([]any)
	for _, p := range products {
		var doc map[string]any
		if err := json.Unmarshal([]byte(p.(string)), &doc); err != nil {
			exitf("decode product: %v", err)
		}
		attrs := doc["product"].(map[string]any)["attributes"].(map[string]any)
		for _, term := range doc["terms"].(map[string]any)["OnDemand"].(map[string]any) {
			for _, dim := range term.(map[string]any)["priceDimensions"].(map[string]any) {
				fmt.Printf("  %-10s %s USD/hour\n", attrs["instanceType"], dim.(map[string]any)["pricePerUnit"].(map[string]any)["USD"])
			}
		}
	}
	lists := c.call("ListPriceLists", map[string]any{"ServiceCode": "AmazonEC2", "EffectiveDate": time.Now().Unix(), "CurrencyCode": "USD", "RegionCode": "us-east-1"})["PriceLists"].([]any)
	if len(lists) == 0 {
		exitf("no price lists")
	}
	arn := lists[0].(map[string]any)["PriceListArn"].(string)
	url := c.call("GetPriceListFileUrl", map[string]any{"PriceListArn": arn, "FileFormat": "csv"})["Url"].(string)
	resp, err := http.Get(url)
	if err != nil {
		exitf("download: %v", err)
	}
	csv, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		exitf("download: HTTP %d", resp.StatusCode)
	}
	fmt.Printf("downloaded %s (%d lines)\n", arn, strings.Count(string(csv), "\n"))
}

// call sends one awsJson operation.
func (c client) call(op string, payload any) map[string]any {
	out, _ := c.send(op, http.MethodPost, "/", map[string]string{
		"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "AWSPriceListService." + op,
	}, payload, "pricing")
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

// send signs and sends one request and decodes the JSON reply.
func (c client) send(op, method, path string, headers map[string]string, payload any, signing string) (map[string]any, http.Header) {
	body, err := json.Marshal(payload)
	if err != nil {
		exitf("%s: %v", op, err)
	}
	ctx := context.Background()
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint+path, bytes.NewReader(body))
	if err != nil {
		exitf("%s: %v", op, err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	creds, err := c.creds.Retrieve(ctx)
	if err != nil {
		exitf("%s: %v", op, err)
	}
	sum := sha256.Sum256(body)
	payloadHash := hex.EncodeToString(sum[:])
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if err := v4.NewSigner().SignHTTP(ctx, creds, req, payloadHash, signing, c.region, time.Now()); err != nil {
		exitf("%s: %v", op, err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		exitf("%s: %v", op, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		exitf("%s: HTTP %d: %s", op, resp.StatusCode, raw)
	}
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		exitf("%s: decode: %v", op, err)
	}
	return out, resp.Header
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
