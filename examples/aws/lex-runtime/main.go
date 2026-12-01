// Command lex-runtime builds a small Amazon Lex V1 bot on Stackyard and talks
// to it: a text turn that asks for a missing slot, a text answer that fills
// it, then the same conversation through PostContent with text/plain input,
// and finally the session as GetSession sees it.
//
// The SDK has no Lex V1 module in this repository's go.mod, so requests are
// signed by hand.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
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
	fmt.Printf("Stackyard Lex V1 runtime client using %s\n", c.endpoint)
	suffix := ""
	for _, d := range fmt.Sprint(time.Now().UnixNano() % 1_000_000) {
		suffix += string('a' + d - '0')
	}
	intent, bot := "BookRoom_"+suffix, "HotelBot_"+suffix
	c.json("lex", http.MethodPut, "/intents/"+intent+"/versions/$LATEST", nil, map[string]any{
		"slots": []any{map[string]any{"name": "Nights", "slotConstraint": "Required", "slotType": "AMAZON.NUMBER",
			"valueElicitationPrompt": map[string]any{"messages": []any{map[string]any{"contentType": "PlainText", "content": "How many nights?"}}, "maxAttempts": 2}}},
		"sampleUtterances":    []string{"book a room for {Nights} nights", "book a room"},
		"fulfillmentActivity": map[string]any{"type": "ReturnIntent"},
	})
	c.json("lex", http.MethodPut, "/bots/"+bot+"/versions/$LATEST", nil, map[string]any{
		"locale": "en-US", "childDirected": false, "intents": []any{map[string]any{"intentName": intent, "intentVersion": "$LATEST"}},
		"clarificationPrompt": map[string]any{"messages": []any{map[string]any{"contentType": "PlainText", "content": "Sorry?"}}, "maxAttempts": 2},
		"abortStatement":      map[string]any{"messages": []any{map[string]any{"contentType": "PlainText", "content": "Goodbye."}}},
	})
	for i := 0; i < 40; i++ {
		if c.json("lex", http.MethodGet, "/bots/"+bot+"/versions/$LATEST", nil, nil)["status"] == "READY" {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	base := "/bot/" + bot + "/alias/$LATEST/user/guest/"

	turn := c.json("lex", http.MethodPost, base+"text", nil, map[string]any{"inputText": "book a room"})
	fmt.Printf("user: book a room -> %s %q\n", turn["dialogState"], turn["message"])
	turn = c.json("lex", http.MethodPost, base+"text", nil, map[string]any{"inputText": "three"})
	fmt.Printf("user: three -> %s, slots %v\n", turn["dialogState"], turn["slots"])

	headers := map[string]string{"Content-Type": "text/plain; charset=utf-8", "Accept": "text/plain; charset=utf-8",
		"x-amz-lex-session-attributes": base64.StdEncoding.EncodeToString([]byte(`{"channel":"voice"}`))}
	status, hdr, reply := c.send("lex", http.MethodPost, "/bot/"+bot+"/alias/$LATEST/user/caller/content", headers, []byte("book a room for 2 nights"))
	if status != http.StatusOK {
		exitf("PostContent: HTTP %d: %s", status, reply)
	}
	fmt.Printf("PostContent: %s (intent %s)\n", hdr.Get("x-amz-lex-dialog-state"), hdr.Get("x-amz-lex-intent-name"))

	sess := c.json("lex", http.MethodGet, base+"session/", nil, nil)
	fmt.Printf("session %s remembers %d intent(s)\n", sess["sessionId"], len(sess["recentIntentSummaryView"].([]any)))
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
