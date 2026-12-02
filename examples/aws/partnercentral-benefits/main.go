// Command partnercentral-benefits applies for a proof-of-concept credits
// benefit in AWS Partner Central on Stackyard: it reads the benefit's request
// schema, drafts an application, submits it, waits for the review to approve
// it and reads the credits that were allocated.
//
// The SDK has no Partner Central Benefits module in this repository's go.mod,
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
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials"
)

func main() {
	c := newClient()
	fmt.Printf("Stackyard Partner Central Benefits client using %s\n", c.endpoint)
	benefit := c.call("GetBenefit", map[string]any{"Catalog": "AWS", "Identifier": "ben-poccredits0001"})
	schema, _ := benefit["BenefitRequestSchema"].(map[string]any)
	fmt.Printf("benefit %s requires %v\n", str(benefit, "Name"), schema["required"])

	app := c.call("CreateBenefitApplication", map[string]any{
		"Catalog": "AWS", "ClientToken": fmt.Sprintf("example-%d", time.Now().UnixNano()), "BenefitIdentifier": "ben-poccredits0001",
		"Name": "Example Corp POC", "BenefitApplicationDetails": map[string]any{"ProjectName": "Data lake POC", "CustomerName": "Example Corp"},
		"PartnerContacts": []any{map[string]any{"Email": "alliances@example.com", "FirstName": "Pat"}},
	})
	id := str(app, "Id")
	fmt.Printf("application %s drafted (revision %s)\n", id, str(app, "Revision"))
	c.call("SubmitBenefitApplication", map[string]any{"Catalog": "AWS", "Identifier": id})

	for i := 0; i < 40; i++ {
		got := c.call("GetBenefitApplication", map[string]any{"Catalog": "AWS", "Identifier": id})
		fmt.Printf("status %s (%s)\n", str(got, "Status"), str(got, "Stage"))
		if str(got, "Status") == "APPROVED" {
			allocs := c.call("ListBenefitAllocations", map[string]any{"Catalog": "AWS", "BenefitApplicationIdentifiers": []string{id}})
			list, _ := allocs["BenefitAllocationSummaries"].([]any)
			for _, a := range list {
				m, _ := a.(map[string]any)
				alloc := c.call("GetBenefitAllocation", map[string]any{"Catalog": "AWS", "Identifier": str(m, "Id")})
				fmt.Printf("allocation %s: %s USD in credits\n", str(alloc, "Id"),
					str(alloc, "FulfillmentDetail", "CreditDetails", "AllocatedAmount", "Amount"))
			}
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	exitf("application %s was never approved", id)
}

func (c client) call(op string, payload any) map[string]any {
	status, out := c.do("/", "partnercentral-benefits", map[string]string{
		"Content-Type": "application/x-amz-json-1.0", "X-Amz-Target": "PartnerCentralBenefitsService." + op,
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
