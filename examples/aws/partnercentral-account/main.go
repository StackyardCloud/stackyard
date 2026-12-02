// Command partnercentral-account sets up a partner account in AWS Partner
// Central on Stackyard: it verifies the alliance lead's email and creates the
// partner (or reuses the account's existing one), updates the partner
// profile through a profile update task, publishes the profile, and opens a
// connection from an invitation, which it then cancels.
//
// Stackyard can't deliver email: the verification code it "sends" is always
// 123456. The SDK has no Partner Central Account module in this repository's
// go.mod, so requests are signed by hand.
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
	fmt.Printf("Stackyard Partner Central Account client using %s\n", c.endpoint)
	partner := partnerID(c)
	ident := map[string]any{"Catalog": "AWS", "Identifier": partner}

	with := func(extra map[string]any) map[string]any {
		out := map[string]any{"Catalog": "AWS", "Identifier": partner}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	task := c.call("StartProfileUpdateTask", with(map[string]any{"TaskDetails": map[string]any{
		"DisplayName": "Example Cloud", "Description": "Managed analytics on AWS", "WebsiteUrl": "https://example.com",
		"LogoUrl": "https://example.com/logo.png", "PrimarySolutionType": "MANAGED_SERVICES", "IndustrySegments": []string{"SOFTWARE_INTERNET"},
		"TranslationSourceLocale": "en-US"}}))
	fmt.Printf("profile update task %s: %s\n", str(task, "TaskId"), str(task, "Status"))
	for i := 0; str(c.call("GetProfileUpdateTask", ident), "Status") == "IN_PROGRESS"; i++ {
		if i == 40 {
			exitf("profile update task never finished")
		}
		time.Sleep(250 * time.Millisecond)
	}
	got := c.call("GetPartner", ident)
	fmt.Printf("partner %s profile: %s (%s)\n", partner, str(got, "Profile", "DisplayName"), str(got, "Profile", "PrimarySolutionType"))
	vis := c.call("PutProfileVisibility", with(map[string]any{"Visibility": "PUBLIC"}))
	fmt.Printf("profile %s is %s\n", str(vis, "ProfileId"), str(vis, "Visibility"))

	// An invitation addressed to this account arrives as a received one.
	reset(c)
	inv := c.call("CreateConnectionInvitation", map[string]any{"Catalog": "AWS", "ClientToken": fmt.Sprintf("ex-%d", time.Now().UnixNano()),
		"ConnectionType": "OPPORTUNITY_COLLABORATION", "Email": "pat@example.com", "Message": "Let's co-sell", "Name": "Pat Lee",
		"ReceiverIdentifier": account})
	conn := c.call("AcceptConnectionInvitation", map[string]any{"Catalog": "AWS", "Identifier": str(inv, "Id"),
		"ClientToken": fmt.Sprintf("ex-%d", time.Now().UnixNano())})
	id := str(conn, "Connection", "Id")
	fmt.Printf("invitation %s accepted: connection %s\n", str(inv, "Id"), id)
	canceled := c.call("CancelConnection", map[string]any{"Catalog": "AWS", "Identifier": id, "ConnectionType": "OPPORTUNITY_COLLABORATION",
		"Reason": "Example finished", "ClientToken": fmt.Sprintf("ex-%d", time.Now().UnixNano())})
	fmt.Printf("connection %s: %s\n", id, str(canceled, "ConnectionTypes", "OPPORTUNITY_COLLABORATION", "Status"))
}

// partnerID returns the catalog's partner, creating it after verifying the
// alliance lead's email.
func partnerID(c client) string {
	list, _ := c.call("ListPartners", map[string]any{"Catalog": "AWS"})["PartnerSummaryList"].([]any)
	if len(list) > 0 {
		first, _ := list[0].(map[string]any)
		fmt.Printf("using partner %s (%s)\n", str(first, "Id"), str(first, "LegalName"))
		return str(first, "Id")
	}
	c.call("SendEmailVerificationCode", map[string]any{"Catalog": "AWS", "Email": "pat@example.com"})
	p := c.call("CreatePartner", map[string]any{"Catalog": "AWS", "LegalName": "Example Cloud LLC", "PrimarySolutionType": "SOFTWARE_PRODUCTS",
		"EmailVerificationCode": "123456", "AllianceLeadContact": map[string]any{"FirstName": "Pat", "LastName": "Lee",
			"Email": "pat@example.com", "BusinessTitle": "Alliance Lead"}})
	fmt.Printf("created partner %s (%s)\n", str(p, "Id"), str(p, "Arn"))
	return str(p, "Id")
}

// reset cancels an active self-connection and clears pending received
// invitations left by an earlier run.
func reset(c client) {
	conns, _ := c.call("ListConnections", map[string]any{"Catalog": "AWS", "ConnectionType": "OPPORTUNITY_COLLABORATION:ACTIVE",
		"OtherParticipantIdentifiers": []string{account}})["ConnectionSummaries"].([]any)
	for _, item := range conns {
		m, _ := item.(map[string]any)
		c.call("CancelConnection", map[string]any{"Catalog": "AWS", "Identifier": str(m, "Id"), "ConnectionType": "OPPORTUNITY_COLLABORATION",
			"Reason": "reset", "ClientToken": fmt.Sprintf("ex-%d", time.Now().UnixNano())})
	}
	pending, _ := c.call("ListConnectionInvitations", map[string]any{"Catalog": "AWS", "ConnectionType": "OPPORTUNITY_COLLABORATION",
		"ParticipantType": "RECEIVER", "Status": "PENDING"})["ConnectionInvitationSummaries"].([]any)
	for _, item := range pending {
		m, _ := item.(map[string]any)
		c.call("RejectConnectionInvitation", map[string]any{"Catalog": "AWS", "Identifier": str(m, "Id"),
			"ClientToken": fmt.Sprintf("ex-%d", time.Now().UnixNano())})
	}
}

func (c client) call(op string, payload any) map[string]any {
	status, out := c.do("/", "partnercentral-account", map[string]string{
		"Content-Type": "application/x-amz-json-1.0", "X-Amz-Target": "PartnerCentralAccount." + op,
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
