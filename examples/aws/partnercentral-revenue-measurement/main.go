// Command partnercentral-revenue-measurement records how revenue from an AWS
// Marketplace product is shared, in AWS Partner Central Revenue Measurement on
// Stackyard over the Smithy RPC v2 CBOR protocol (the service's only
// protocol): it creates a revenue attribution for a Marketplace product, runs
// an allocations task that attributes an offer's revenue to a customer, then
// creates a Marketplace revenue share with an allocation.
//
// The SDK has no Partner Central Revenue Measurement module in this
// repository's go.mod, so requests are encoded with smithy-go's CBOR package
// (what the SDK's rpc-v2-cbor clients use) and signed by hand.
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

const service, signingName = "PartnerCentralRevenueMeasurement", "partnercentral"

type client struct {
	endpoint, region string
	creds            aws.CredentialsProvider
}

func s(v string) cbor.String { return cbor.String(v) }

func main() {
	c := client{
		endpoint: strings.TrimRight(getenv("STACKYARD_ENDPOINT", "http://localhost:4566"), "/"),
		region:   getenv("AWS_REGION", "us-east-1"),
		creds: credentials.NewStaticCredentialsProvider(
			getenv("AWS_ACCESS_KEY_ID", "stackyard"), getenv("AWS_SECRET_ACCESS_KEY", "stackyard"), ""),
	}
	fmt.Printf("Stackyard Partner Central Revenue Measurement client (rpc-v2-cbor) using %s\n", c.endpoint)
	catalog := s("AWS")

	attr := c.call("CreateRevenueAttribution", cbor.Map{"Catalog": catalog, "Name": s(fmt.Sprintf("observability-%d", time.Now().UnixNano())),
		"TenancyModel": s("MULTI_TENANT"), "ProductIdentifier": s("prod-obs-0001"), "Context": cbor.Map{"segment": s("enterprise")}})
	id := str(attr["Id"])
	product, _ := attr["MarketplaceProduct"].(cbor.Map)
	fmt.Printf("revenue attribution %s for %s (%s), revision %s\n", id, str(product["ProductName"]), str(product["ProductCode"]), str(attr["Revision"]))

	task := c.call("StartRevenueAttributionAllocationsTask", cbor.Map{"Catalog": catalog, "RevenueAttributionIdentifier": s(id),
		"RevenueAttributionRevision": s("1"), "RevenueShareAllocations": cbor.List{cbor.Map{"Action": s("CREATE"), "EntityType": s("OFFER"),
			"EntityIdentifier": s("offer-obs-public"), "CustomerAwsAccountId": s("111122223333"), "RevenueSharePercent": s("15"),
			"EffectiveFrom": s("2026-01-01"), "EffectiveUntil": s("2026-12-31")}}})
	fmt.Printf("allocations task %s: %s\n", str(task["TaskId"]), str(task["Status"]))
	for i := 0; ; i++ {
		got := c.call("GetRevenueAttributionAllocationsTask", cbor.Map{"Catalog": catalog, "RevenueAttributionIdentifier": s(id)})
		if status := str(got["Status"]); status != "IN_PROGRESS" {
			if status != "COMPLETE" {
				exitf("allocations task ended %s", status)
			}
			fmt.Printf("allocations task complete; attribution is at revision %s\n", str(got["RevenueAttributionLatestRevision"]))
			break
		}
		if i == 30 {
			exitf("allocations task never finished")
		}
		time.Sleep(250 * time.Millisecond)
	}
	allocs, _ := c.call("ListRevenueAttributionAllocations", cbor.Map{"Catalog": catalog, "RevenueAttributionIdentifier": s(id)})["RevenueAttributionAllocationSummaries"].(cbor.List)
	for _, a := range allocs {
		am := a.(cbor.Map)
		fmt.Printf("  %s: %s%% of %s (%s) for %s\n", str(am["RevenueAttributionAllocationId"]), str(am["RevenueSharePercent"]),
			str(am["EntityIdentifier"]), str(am["EntityName"]), str(am["CustomerAwsAccountId"]))
	}

	share := c.call("CreateMarketplaceRevenueShare", cbor.Map{"Catalog": catalog, "Products": cbor.List{cbor.Map{"ProductId": s("prod-obs-0001"),
		"Accounts": cbor.List{cbor.Map{"AccountType": s("DEPLOYMENT"), "AccountIds": cbor.List{s("111122223333")}}}}}})
	shareID := str(share["Id"])
	alloc := c.call("CreateMarketplaceRevenueShareAllocation", cbor.Map{"Catalog": catalog, "MarketplaceRevenueShareIdentifier": s(shareID),
		"MarketplaceRevenueShareRevision": s("1"), "EffectiveFrom": s("2026-01-01"), "EffectiveUntil": s("2026-12-31"), "RevenueSharePercent": s("20")})
	got := c.call("GetMarketplaceRevenueShare", cbor.Map{"Catalog": catalog, "Identifier": s(shareID)})
	fmt.Printf("revenue share %s: allocation %s at %s%%, %v active, effective %s to %s\n", shareID, str(alloc["MarketplaceRevenueShareAllocationId"]),
		str(alloc["RevenueSharePercent"]), got["TotalActiveMarketplaceRevenueShareAllocationCount"], str(got["EffectiveFrom"]), str(got["EffectiveUntil"]))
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
		exitf("%s: %d %s: %s", op, resp.StatusCode, str(out["__type"]), str(out["Message"]))
	}
	return out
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
