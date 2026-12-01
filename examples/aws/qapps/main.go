// Command qapps builds an Amazon Q App on a Q Business application in
// Stackyard, publishes it to the library, runs a session that fills in the
// input card and reads the generated answer, then collects form responses
// and lists them.
//
// The SDK has no Q Apps module in this repository's go.mod, so requests are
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

const (
	topicCard  = "6f0c9b4e-1d2a-4c3b-9e8f-0a1b2c3d4e5f"
	answerCard = "7a1d0c5f-2e3b-4d4c-8f90-1b2c3d4e5f60"
	voteCard   = "8b2e1d60-3f4c-4e5d-9a01-2c3d4e5f6071"
)

func main() {
	c := newClient()
	fmt.Printf("Stackyard Q Apps client using %s\n", c.endpoint)
	instance := c.call("qbusiness", http.MethodPost, "/applications", nil, map[string]any{
		"displayName": "support-assistant",
	})["applicationId"].(string)
	h := map[string]string{"instance-id": instance}

	app := c.call("qapps", http.MethodPost, "/apps.create", h, map[string]any{
		"title": fmt.Sprintf("Release notes %d", time.Now().UnixNano()%1_000_000),
		"appDefinition": map[string]any{"cards": []any{
			map[string]any{"textInput": map[string]any{"id": topicCard, "title": "Feature", "type": "text-input"}},
			map[string]any{"qQuery": map[string]any{"id": answerCard, "title": "Notes", "type": "q-query", "prompt": "Write release notes for @Feature"}},
			map[string]any{"formInput": map[string]any{"id": voteCard, "title": "Vote", "type": "form-input", "metadata": map[string]any{"schema": map[string]any{"type": "object"}}}},
		}},
	})
	appID := app["appId"].(string)
	fmt.Printf("app %s version %v needs %v\n", appID, app["appVersion"], app["requiredCapabilities"])
	item := c.call("qapps", http.MethodPost, "/catalog.createItem", h, map[string]any{"appId": appID, "appVersion": 1, "categories": []any{}})
	fmt.Printf("library item %s is %s\n", item["libraryItemId"], item["status"])

	session := c.call("qapps", http.MethodPost, "/runtime.startQAppSession", h, map[string]any{
		"appId": appID, "appVersion": 1,
		"initialValues": []any{map[string]any{"cardId": topicCard, "value": "dark mode"}},
	})["sessionId"].(string)
	c.call("qapps", http.MethodPost, "/runtime.updateQAppSessionMetadata", h, map[string]any{
		"sessionId": session, "sharingConfiguration": map[string]any{"enabled": true, "acceptResponses": true},
	})
	for _, v := range []string{`{"ship":true}`, `{"ship":false}`} {
		c.call("qapps", http.MethodPost, "/runtime.updateQAppSession", h, map[string]any{
			"sessionId": session, "values": []any{map[string]any{"cardId": voteCard, "value": v}},
		})
	}
	answered := false
	for i := 0; i < 20 && !answered; i++ {
		out := c.call("qapps", http.MethodGet, "/runtime.getQAppSession?sessionId="+session, h, nil)
		if out["status"] == "COMPLETED" {
			fmt.Printf("answer: %s\n", out["cardStatus"].(map[string]any)[answerCard].(map[string]any)["currentValue"])
			answered = true
			continue
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !answered {
		exitf("the session never completed")
	}
	data := c.call("qapps", http.MethodGet, "/runtime.listQAppSessionData?sessionId="+session, h, nil)["sessionData"].([]any)
	fmt.Printf("collected %d responses\n", len(data))
	if len(data) != 2 {
		exitf("expected 2 responses")
	}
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

// call sends a SigV4-signed JSON request for service and decodes the reply.
func (c client) call(service, method, path string, headers map[string]string, payload any) map[string]any {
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
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	creds, err := c.creds.Retrieve(ctx)
	if err != nil {
		exitf("%s %s: %v", method, path, err)
	}
	sum := sha256.Sum256(body)
	payloadHash := hex.EncodeToString(sum[:])
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if err := v4.NewSigner().SignHTTP(ctx, creds, req, payloadHash, service, c.region, time.Now()); err != nil {
		exitf("%s %s: %v", method, path, err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		exitf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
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
