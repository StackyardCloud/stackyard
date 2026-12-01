// Command billing builds an AWS Billing custom view over the primary view
// on Stackyard, filtered to one linked account, waits for it to become
// healthy, then redeems a promo code, splits the new credit between two
// teams and checks last month's Enterprise Support charge.
//
// The SDK has no Billing module in this repository's go.mod, so requests are
// signed by hand.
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
	fmt.Printf("Stackyard Billing client using %s\n", c.endpoint)
	primary := "arn:aws:billing::123456789012:billingview/primary"
	view := c.call("CreateBillingView", map[string]any{
		"name": fmt.Sprintf("research-%d", time.Now().UnixNano()%1_000_000), "sourceViews": []any{primary},
		"dataFilterExpression": map[string]any{"dimensions": map[string]any{"key": "LINKED_ACCOUNT", "values": []any{"123456789012"}}},
	})["arn"].(string)
	for i := 0; i < 20; i++ {
		got := c.call("GetBillingView", map[string]any{"arn": view})["billingView"].(map[string]any)
		status := got["healthStatus"].(map[string]any)["statusCode"]
		fmt.Printf("view %s: %v\n", view, status)
		if status == "HEALTHY" {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}

	code := fmt.Sprintf("EXAMPLE-%d", time.Now().UnixNano())
	c.call("RedeemCredits", map[string]any{"promoCode": code})
	var credit map[string]any
	for _, cr := range c.call("GetCredits", map[string]any{"accountId": "123456789012", "startDate": 0})["credits"].([]any) {
		if cm := cr.(map[string]any); cm["description"] == "Promo code "+code {
			credit = cm
		}
	}
	if credit == nil {
		exitf("redeemed credit not found")
	}
	amount := credit["remainingAmount"].(map[string]any)["currencyAmount"].(string)
	var dollars, cents int
	fmt.Sscanf(amount, "%d.%d", &dollars, &cents)
	total := dollars*100 + cents
	half := total / 2
	split := c.call("SplitCredit", map[string]any{"creditId": credit["creditId"], "portions": []any{
		map[string]any{"amount": fmt.Sprintf("%d.%02d", half/100, half%100), "description": "team-a"},
		map[string]any{"amount": fmt.Sprintf("%d.%02d", (total-half)/100, (total-half)%100), "description": "team-b"},
	}})
	fmt.Printf("credit %v (%s USD) split into %d credits\n", credit["creditId"], amount, len(split["childCredits"].([]any)))

	month := time.Now().UTC().AddDate(0, -1, 0).Format("2006-01")
	sum := c.call("GetEnterpriseSupportChargeSummary", map[string]any{"billingMonth": month})
	fmt.Printf("Enterprise Support for %s: %v USD on %v USD of eligible spend\n", month, sum["supportCharge"], sum["totalSupportEligibleSpend"])

	c.call("DeleteBillingView", map[string]any{"arn": view})
	fmt.Println("cleaned up")
}

// call sends one awsJson operation.
func (c client) call(op string, payload any) map[string]any {
	out, _ := c.send(op, http.MethodPost, "/", map[string]string{
		"Content-Type": "application/x-amz-json-1.0", "X-Amz-Target": "AWSBilling." + op,
	}, payload, "billing")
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
