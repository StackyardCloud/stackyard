// Command lex-models builds an Amazon Lex V1 bot on Stackyard: a slot type,
// an intent and a bot (waiting for its build), a numbered version and an
// alias; it downloads the bot's export, then migrates the bot to Lex V2.
//
// The SDK has no Lex V1 module in this repository's go.mod, so requests are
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
	fmt.Printf("Stackyard Lex V1 models client using %s\n", c.endpoint)
	suffix := ""
	for _, d := range fmt.Sprint(time.Now().UnixNano() % 1_000_000) {
		suffix += string('a' + d - '0')
	}
	sizes, intent, bot := "Sizes_"+suffix, "OrderPizza_"+suffix, "PizzaBot_"+suffix

	c.json("lex", http.MethodPut, "/slottypes/"+sizes+"/versions/$LATEST", nil, map[string]any{
		"enumerationValues":      []any{map[string]any{"value": "small", "synonyms": []string{"tiny"}}, map[string]any{"value": "large"}},
		"valueSelectionStrategy": "TOP_RESOLUTION", "createVersion": true,
	})
	c.json("lex", http.MethodPut, "/intents/"+intent+"/versions/$LATEST", nil, map[string]any{
		"slots": []any{map[string]any{"name": "Size", "slotConstraint": "Required", "slotType": sizes, "slotTypeVersion": "1",
			"valueElicitationPrompt": map[string]any{"messages": []any{map[string]any{"contentType": "PlainText", "content": "What size?"}}, "maxAttempts": 2}}},
		"sampleUtterances":    []string{"order a {Size} pizza", "I want a pizza"},
		"fulfillmentActivity": map[string]any{"type": "ReturnIntent"},
	})
	put := c.json("lex", http.MethodPut, "/bots/"+bot+"/versions/$LATEST", nil, map[string]any{
		"locale": "en-US", "childDirected": false, "intents": []any{map[string]any{"intentName": intent, "intentVersion": "$LATEST"}},
		"clarificationPrompt": map[string]any{"messages": []any{map[string]any{"contentType": "PlainText", "content": "Sorry?"}}, "maxAttempts": 2},
		"abortStatement":      map[string]any{"messages": []any{map[string]any{"contentType": "PlainText", "content": "Goodbye."}}},
	})
	fmt.Printf("bot %s: %s\n", bot, put["status"])
	for i := 0; i < 40; i++ {
		if status := c.json("lex", http.MethodGet, "/bots/"+bot+"/versions/$LATEST", nil, nil)["status"]; status == "READY" {
			fmt.Println("bot built: READY")
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	version := c.json("lex", http.MethodPost, "/bots/"+bot+"/versions", nil, map[string]any{})["version"]
	c.json("lex", http.MethodPut, "/bots/"+bot+"/aliases/live", nil, map[string]any{"botVersion": version})
	fmt.Printf("version %v published as alias live\n", version)

	var url string
	for i := 0; i < 40 && url == ""; i++ {
		exp := c.json("lex", http.MethodGet, "/exports/?name="+bot+"&version="+fmt.Sprint(version)+"&resourceType=BOT&exportType=LEX", nil, nil)
		url, _ = exp["url"].(string)
		time.Sleep(250 * time.Millisecond)
	}
	resp, err := http.Get(url)
	if err != nil {
		exitf("download export: %v", err)
	}
	zip, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	fmt.Printf("export: %d byte %s archive\n", len(zip), resp.Header.Get("Content-Type"))

	mig := c.json("lex", http.MethodPost, "/migrations", nil, map[string]any{
		"v1BotName": bot, "v1BotVersion": version, "v2BotName": "pizza-v2-" + suffix,
		"v2BotRole": "arn:aws:iam::123456789012:role/lex", "migrationStrategy": "CREATE_NEW",
	})
	fmt.Printf("migrated to Lex V2 bot %s (migration %s)\n", mig["v2BotId"], mig["migrationId"])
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

// send signs a request for service and returns the status, headers and body.
func (c client) send(service, method, path string, headers map[string]string, body []byte) (int, http.Header, []byte) {
	ctx := context.Background()
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint+path, bytes.NewReader(body))
	if err != nil {
		exitf("%s %s: %v", method, path, err)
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
	if err := v4.NewSigner().SignHTTP(ctx, creds, req, payloadHash, service, c.region, time.Now()); err != nil {
		exitf("sign: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		exitf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, raw
}

// json sends a JSON request and decodes the JSON reply, exiting on errors.
func (c client) json(service, method, path string, headers map[string]string, payload any) map[string]any {
	var body []byte
	if payload != nil {
		body, _ = json.Marshal(payload)
	}
	if headers == nil {
		headers = map[string]string{"Content-Type": "application/json"}
	}
	status, _, raw := c.send(service, method, path, headers, body)
	if status >= 300 {
		exitf("%s %s: HTTP %d: %s", method, path, status, raw)
	}
	out := map[string]any{}
	if len(raw) > 0 {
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
