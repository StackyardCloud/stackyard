// Command wisdom loads two help articles into an Amazon Connect Wisdom
// knowledge base on Stackyard, attaches it to an assistant, asks the
// assistant a question and reads the recommendations for a contact session.
//
// The SDK has no Wisdom module in this repository's go.mod, so requests are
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

var articles = map[string]string{
	"Refund policy":  "Customers can ask for a refund within 30 days. Refunds reach the original card in 5 business days.",
	"Shipping times": "Standard shipping takes 3 to 7 days. Express shipping arrives the next business day.",
}

func main() {
	c := newClient()
	fmt.Printf("Stackyard Wisdom client using %s\n", c.endpoint)
	suffix := fmt.Sprint(time.Now().UnixNano() % 1_000_000_000)

	kb := c.call("wisdom", http.MethodPost, "/knowledgeBases", nil, map[string]any{
		"name": "help-center-" + suffix, "knowledgeBaseType": "CUSTOM",
	})["knowledgeBase"].(map[string]any)["knowledgeBaseId"].(string)
	for _, title := range []string{"Refund policy", "Shipping times"} {
		up := c.call("wisdom", http.MethodPost, "/knowledgeBases/"+kb+"/upload", nil, map[string]any{"contentType": "text/plain"})
		req, _ := http.NewRequest(http.MethodPut, up["url"].(string), strings.NewReader(articles[title]))
		req.Header.Set("Content-Type", "text/plain")
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			exitf("upload %s: %v %v", title, err, resp)
		}
		resp.Body.Close()
		content := c.call("wisdom", http.MethodPost, "/knowledgeBases/"+kb+"/contents", nil, map[string]any{
			"name": strings.ReplaceAll(strings.ToLower(title), " ", "-"), "title": title, "uploadId": up["uploadId"],
		})["content"].(map[string]any)
		fmt.Printf("content %q is %s\n", title, content["status"])
	}

	assistant := c.call("wisdom", http.MethodPost, "/assistants", nil, map[string]any{
		"name": "agent-assist-" + suffix, "type": "AGENT",
	})["assistant"].(map[string]any)["assistantId"].(string)
	c.call("wisdom", http.MethodPost, "/assistants/"+assistant+"/associations", nil, map[string]any{
		"associationType": "KNOWLEDGE_BASE", "association": map[string]any{"knowledgeBaseId": kb},
	})
	time.Sleep(time.Second) // contents become ACTIVE once indexed

	results := c.call("wisdom", http.MethodPost, "/assistants/"+assistant+"/query", nil, map[string]any{
		"queryText": "how long does a refund take",
	})["results"].([]any)
	for _, r := range results {
		rm := r.(map[string]any)
		doc := rm["document"].(map[string]any)
		fmt.Printf("%.2f %s\n", rm["relevanceScore"], doc["title"].(map[string]any)["text"])
	}
	if len(results) == 0 {
		exitf("the query found nothing")
	}

	session := c.call("wisdom", http.MethodPost, "/assistants/"+assistant+"/sessions", nil, map[string]any{
		"name": "express shipping question",
	})["session"].(map[string]any)["sessionId"].(string)
	recs := c.call("wisdom", http.MethodGet, "/assistants/"+assistant+"/sessions/"+session+"/recommendations", nil, nil)["recommendations"].([]any)
	for _, r := range recs {
		rm := r.(map[string]any)
		fmt.Printf("recommended (%s): %s\n", rm["relevanceLevel"], rm["document"].(map[string]any)["title"].(map[string]any)["text"])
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
