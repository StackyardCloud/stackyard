// Command marketplace-discovery browses the AWS Marketplace Discovery catalog
// on Stackyard: it searches listings, reads facets, opens the top listing's
// product, offer and terms, and lists private purchase options.
//
// The SDK has no Marketplace Discovery module in this repository's go.mod, so
// requests are signed by hand (signing name aws-marketplace).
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
	fmt.Printf("Stackyard Marketplace Discovery client using %s\n", c.endpoint)
	found := c.call("searchListings", map[string]any{"searchText": "cloud", "sortBy": "AVERAGE_CUSTOMER_RATING"})
	listings, _ := found["listingSummaries"].([]any)
	if len(listings) == 0 {
		exitf("no listings matched")
	}
	for _, l := range listings {
		m, _ := l.(map[string]any)
		fmt.Printf("listing %s: %s by %s\n", str(m, "listingId"), str(m, "listingName"), str(m, "publisher", "displayName"))
	}
	facets := c.call("searchFacets", map[string]any{"facetTypes": []string{"PRICING_MODEL"}})
	byType, _ := facets["listingFacets"].(map[string]any)
	models, _ := byType["PRICING_MODEL"].([]any)
	for _, f := range models {
		m, _ := f.(map[string]any)
		fmt.Printf("pricing model %s: %v listings\n", str(m, "displayName"), m["count"])
	}

	first, _ := listings[0].(map[string]any)
	listing := c.call("getListing", map[string]any{"listingId": str(first, "listingId")})
	entities, _ := listing["associatedEntities"].([]any)
	if len(entities) == 0 {
		exitf("listing has no public offer")
	}
	entity, _ := entities[0].(map[string]any)
	offerID := str(entity, "offer", "offerId")
	product := c.call("getProduct", map[string]any{"productId": str(entity, "product", "productId")})
	fmt.Printf("product %s deployed on AWS: %s\n", str(product, "productName"), str(product, "deployedOnAws"))
	offer := c.call("getOffer", map[string]any{"offerId": offerID})
	fmt.Printf("offer %s (%s)\n", str(offer, "offerName"), str(offer, "pricingModel", "displayName"))
	terms := c.call("getOfferTerms", map[string]any{"offerId": offerID})
	list, _ := terms["offerTerms"].([]any)
	for _, t := range list {
		term, _ := t.(map[string]any)
		for kind := range term {
			fmt.Printf("  term %s\n", kind)
		}
	}
	private := c.call("listPurchaseOptions", map[string]any{"filters": []any{
		map[string]any{"filterType": "VISIBILITY_SCOPE", "filterValues": []string{"PRIVATE"}}}})
	opts, _ := private["purchaseOptions"].([]any)
	fmt.Printf("%d private purchase options\n", len(opts))
}

func (c client) call(op string, payload any) map[string]any {
	status, out := c.do("/2026-02-05/"+op, "aws-marketplace", map[string]string{"Content-Type": "application/json"}, payload)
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
