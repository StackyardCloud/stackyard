// Command marketplace-entitlement reads a SaaS product's customer
// entitlements from the AWS Marketplace Entitlement Service on Stackyard over
// the Smithy RPC v2 CBOR protocol, page by page and filtered by customer
// account.
//
// The SDK has no Marketplace Entitlement module in this repository's go.mod,
// so requests are encoded with smithy-go's CBOR package (what the SDK's
// rpc-v2-cbor clients use) and signed by hand.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/smithy-go/encoding/cbor"
)

const service, signingName = "AWSMPEntitlementService", "aws-marketplace"

// productCode is the Stackyard Observability Cloud listing of the Marketplace
// Discovery catalog, sold under an annual contract.
const productCode = "prodobs0001"

type client struct {
	endpoint, region string
	creds            aws.CredentialsProvider
}

func main() {
	c := client{
		endpoint: strings.TrimRight(getenv("STACKYARD_ENDPOINT", "http://localhost:4566"), "/"),
		region:   getenv("AWS_REGION", "us-east-1"),
		creds: credentials.NewStaticCredentialsProvider(
			getenv("AWS_ACCESS_KEY_ID", "stackyard"), getenv("AWS_SECRET_ACCESS_KEY", "stackyard"), ""),
	}
	fmt.Printf("Stackyard Marketplace Entitlement client (rpc-v2-cbor) using %s\n", c.endpoint)

	in := cbor.Map{"ProductCode": cbor.String(productCode), "MaxResults": cbor.Uint(1)}
	total := 0
	for {
		out := c.call("GetEntitlements", in)
		list, _ := out["Entitlements"].(cbor.List)
		for _, e := range list {
			em := e.(cbor.Map)
			value, _ := em["Value"].(cbor.Map)
			fmt.Printf("customer %s (account %s): %s = %v until %v\n", str(em["CustomerIdentifier"]), str(em["CustomerAWSAccountId"]),
				str(em["Dimension"]), value["IntegerValue"], expiry(em["ExpirationDate"]))
			total++
		}
		next := str(out["NextToken"])
		if next == "" {
			break
		}
		in["NextToken"] = cbor.String(next)
	}
	if total == 0 {
		exitf("no entitlements for %s", productCode)
	}
	one := c.call("GetEntitlements", cbor.Map{"ProductCode": cbor.String(productCode),
		"Filter": cbor.Map{"CUSTOMER_AWS_ACCOUNT_ID": cbor.List{cbor.String("444455556666")}}})
	list, _ := one["Entitlements"].(cbor.List)
	if len(list) != 1 {
		exitf("filtered entitlements: %d", len(list))
	}
	fmt.Printf("%d entitlements, account 444455556666 holds %s\n", total, str(list[0].(cbor.Map)["LicenseArn"]))
}

// call sends one rpc-v2-cbor request and returns the decoded reply.
func (c client) call(op string, in cbor.Map) cbor.Map {
	body := cbor.Encode(in)
	req, err := http.NewRequest(http.MethodPost, c.endpoint+"/service/"+service+"/operation/"+op, bytes.NewReader(body))
	if err != nil {
		exitf("%s: %v", op, err)
	}
	req.Header.Set("Smithy-Protocol", "rpc-v2-cbor")
	req.Header.Set("Content-Type", "application/cbor")
	req.Header.Set("Accept", "application/cbor")
	creds, err := c.creds.Retrieve(context.Background())
	if err != nil {
		exitf("credentials: %v", err)
	}
	sum := sha256.Sum256(body)
	if err := v4.NewSigner().SignHTTP(context.Background(), creds, req, hex.EncodeToString(sum[:]), signingName, c.region, time.Now()); err != nil {
		exitf("sign %s: %v", op, err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		exitf("%s: %v", op, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	v, err := cbor.Decode(raw)
	out, ok := v.(cbor.Map)
	if err != nil || !ok || resp.Header.Get("Smithy-Protocol") != "rpc-v2-cbor" {
		exitf("%s: %d, not an rpc-v2-cbor reply (%v)", op, resp.StatusCode, err)
	}
	if resp.StatusCode != http.StatusOK {
		exitf("%s: %d %s: %s", op, resp.StatusCode, str(out["__type"]), str(out["message"]))
	}
	return out
}

// expiry reads a tag-1 (epoch seconds) timestamp.
func expiry(v cbor.Value) string {
	if t, ok := v.(*cbor.Tag); ok && t.ID == 1 {
		switch n := t.Value.(type) {
		case cbor.Uint:
			return time.Unix(int64(n), 0).UTC().Format(time.DateOnly)
		case cbor.Float64:
			return time.Unix(int64(n), 0).UTC().Format(time.DateOnly)
		}
	}
	return "no expiry"
}

func str(v cbor.Value) string {
	s, _ := v.(cbor.String)
	return string(s)
}

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func exitf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}
