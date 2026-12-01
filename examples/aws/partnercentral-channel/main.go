// Command partnercentral-channel sets up a managed services channel in AWS
// Partner Central on Stackyard: it creates a program management account and
// accepts its handshake, adds an end-customer relationship, starts its service
// period through a handshake and signs a managed services attestation, which
// the customer countersigns.
//
// The SDK has no Partner Central Channel module in this repository's go.mod,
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

const account = "123456789012"

func main() {
	c := newClient()
	fmt.Printf("Stackyard Partner Central Channel client using %s\n", c.endpoint)
	name := fmt.Sprintf("msp-%d", time.Now().UnixNano()%1_000_000)
	pma := str(c.call("CreateProgramManagementAccount", map[string]any{"catalog": "AWS", "program": "MANAGED_SERVICES_PROVIDER",
		"displayName": name, "accountId": account, "type": "MANAGED_SERVICES"}), "programManagementAccountDetail", "id")
	hs := c.call("ListChannelHandshakes", map[string]any{"catalog": "AWS", "handshakeType": "PROGRAM_MANAGEMENT_ACCOUNT",
		"participantType": "RECEIVER", "associatedResourceIdentifiers": []string{pma}})
	items, _ := hs["items"].([]any)
	if len(items) != 1 {
		exitf("expected one handshake for %s, got %d", pma, len(items))
	}
	first, _ := items[0].(map[string]any)
	accepted := c.call("AcceptChannelHandshake", map[string]any{"catalog": "AWS", "identifier": str(first, "id")})
	fmt.Printf("program management account %s: handshake %s\n", pma, str(accepted, "channelHandshakeDetail", "status"))

	rel := str(c.call("CreateRelationship", map[string]any{"catalog": "AWS", "associationType": "MANAGED_SERVICES_END_CUSTOMER",
		"programManagementAccountIdentifier": pma, "associatedAccountId": account, "displayName": "Example Corp",
		"sector": "COMMERCIAL"}), "relationshipDetail", "id")
	fmt.Printf("relationship %s created\n", rel)
	start := c.call("CreateChannelHandshake", map[string]any{"catalog": "AWS", "handshakeType": "START_SERVICE_PERIOD",
		"associatedResourceIdentifier": rel, "payload": map[string]any{"startServicePeriodPayload": map[string]any{
			"programManagementAccountIdentifier": pma, "servicePeriodType": "MINIMUM_NOTICE_PERIOD", "minimumNoticeDays": "30"}}})
	c.call("AcceptChannelHandshake", map[string]any{"catalog": "AWS", "identifier": str(start, "channelHandshakeDetail", "id")})

	cc := str(c.call("CreateChannelContract", map[string]any{"catalog": "AWS", "contractType": "MANAGED_SERVICES_ATTESTATION",
		"payload": map[string]any{"managedServicesAttestationPayload": map[string]any{
			"legalEntityName": "Example Corp", "relationshipIdentifier": rel, "programManagementAccountIdentifier": pma,
			"endDate": time.Now().AddDate(1, 0, 0).UTC().Format(time.RFC3339), "supportedServices": []string{"MONITORING", "PATCHING"},
			"legalEntityAddress": map[string]any{"city": "Seattle", "stateOrRegion": "WA", "postalCode": "98101", "countryCode": "US", "addressLine": "1 Main St"},
			"signatoryName":      "Sam Signer", "signatoryEmail": "sam@example.com"}}}), "channelContractDetail", "id")
	for i := 0; i < 20; i++ {
		got := c.call("GetChannelContract", map[string]any{"catalog": "AWS", "identifier": cc})
		status := str(got, "channelContractDetail", "status")
		fmt.Printf("contract %s: %s\n", cc, status)
		if status == "ACCEPTED" {
			relDetail := c.call("GetRelationship", map[string]any{"catalog": "AWS", "programManagementAccountIdentifier": pma, "identifier": rel})
			fmt.Printf("relationship %s now covered by contract %s\n", rel, str(relDetail, "relationshipDetail", "channelContractId"))
			return
		}
		time.Sleep(300 * time.Millisecond)
	}
	exitf("contract %s was never countersigned", cc)
}

func (c client) call(op string, payload any) map[string]any {
	status, out := c.do("/", "partnercentral-channel", map[string]string{
		"Content-Type": "application/x-amz-json-1.0", "X-Amz-Target": "PartnerCentralChannel." + op,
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
