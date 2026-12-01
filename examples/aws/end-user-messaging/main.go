// Command end-user-messaging builds an AWS End User Messaging brand profile
// on Stackyard, creates an SMS registration from it (in SMS Voice v2), and
// sends and validates a one-time code from the seeded SMS phone number.
//
// Stackyard derives each code from its verification ID (SHA-256 of
// "eum-code:"+verificationId, one byte per digit), standing in for the SMS a
// real phone would receive.
//
// The SDK has no End User Messaging module in this repository's go.mod, so
// requests are signed by hand.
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

const signing = "end-user-messaging"

func main() {
	c := newClient()
	fmt.Printf("Stackyard End User Messaging client using %s\n", c.endpoint)
	name := fmt.Sprintf("acme-%d", time.Now().UnixNano()%1_000_000_000)

	bp := c.call(signing, http.MethodPost, "/v1/brand-profiles", map[string]any{"brandProfileName": name}, http.StatusOK)
	id := bp["brandProfileId"].(string)
	fmt.Printf("brand profile %s (%s)\n", id, bp["status"])
	c.call(signing, http.MethodPost, "/v1/brand-profiles/"+id+"/attributes", map[string]any{"attributes": []any{
		map[string]any{"attributeName": "company-name", "attributeType": "TEXT", "attributeValue": "Acme Inc.", "category": "company"},
		map[string]any{"attributeName": "website", "attributeType": "TEXT", "attributeValue": "https://acme.example.com"},
	}}, http.StatusOK)
	for _, a := range c.call(signing, http.MethodGet, "/v1/brand-profiles/"+id+"/attributes", nil, http.StatusOK)["brandProfileAttributes"].([]any) {
		fmt.Printf("attribute %s\n", a.(map[string]any)["attributeName"])
	}

	res := c.call(signing, http.MethodPost, "/v1/brand-profiles/"+id+"/create-registrations", map[string]any{
		"registrationTypes": []string{"US_TEN_DLC_BRAND_REGISTRATION"},
	}, http.StatusOK)["results"].([]any)[0].(map[string]any)
	for i := 0; i < 20; i++ {
		job := c.call(signing, http.MethodGet, "/v1/jobs/"+res["jobId"].(string), nil, http.StatusOK)
		if job["status"] == "SUCCESS" {
			fmt.Printf("registration %s created by job %s\n", res["resourceIdentifier"], job["jobId"])
			break
		}
		time.Sleep(250 * time.Millisecond)
	}

	cfg := c.call(signing, http.MethodPost, "/v1/notify-code-configurations", map[string]any{
		"notifyCodeConfigurationName": name,
		"codeConfigurationParameters": map[string]any{"codeType": "NUMERIC", "codeLength": 6, "validityPeriodMinutes": 5, "maxAttempts": 3},
		"channelParameters":           map[string]any{"text": map[string]any{"inlineTemplateBody": "Your Acme code is {{code}}"}},
	}, http.StatusOK)["notifyCodeConfiguration"].(map[string]any)
	dest := "+12065550142"
	sent := c.call(signing, http.MethodPost, "/v1/notify-code-verifications/send", map[string]any{
		"channel": "TEXT", "destinationIdentity": dest, "originationIdentity": "pn-000001",
		"notifyCodeConfiguration": cfg["notifyCodeConfigurationId"], "referenceId": "login",
	}, http.StatusOK)
	sum := sha256.Sum256([]byte("eum-code:" + sent["verificationId"].(string)))
	code := ""
	for _, b := range sum[:6] {
		code += fmt.Sprint(int(b) % 10)
	}
	for _, try := range []string{"000000", code} {
		out := c.call(signing, http.MethodPost, "/v1/notify-code-verifications/validate", map[string]any{
			"destinationIdentity": dest, "referenceId": "login", "code": try,
		}, http.StatusOK)
		fmt.Printf("code %s: %s\n", try, out["status"])
	}
	c.call(signing, http.MethodDelete, "/v1/brand-profiles/"+id, nil, http.StatusOK)
	fmt.Println("brand profile deleted")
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
