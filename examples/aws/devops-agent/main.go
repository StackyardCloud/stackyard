// Command devopsagent sets up an AWS DevOps Agent space on Stackyard: it
// connects an event-channel webhook, stores a runbook asset, runs an
// investigation to completion, reviews the recommendation it leaves and
// chats with the agent, then cleans up.
//
// The SDK has no DevOps Agent module in this repository's go.mod, so
// requests are signed by hand (service aidevops).
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials"
)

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
	fmt.Printf("Stackyard DevOps Agent client using %s\n", c.endpoint)

	space := c.json(http.MethodPost, "/v1/agentspaces", map[string]any{
		"name": fmt.Sprintf("checkout-oncall-%d", time.Now().UnixNano()%1_000_000), "description": "Checkout on-call",
	})["agentSpace"].(map[string]any)["agentSpaceId"].(string)
	fmt.Printf("agent space %s\n", space)
	defer c.json(http.MethodDelete, "/v1/agentspaces/"+space, nil)

	// An event channel delivers alerts through a webhook; its secret is
	// shown once, here, and never again.
	svc := c.json(http.MethodPost, "/v1/register/eventChannel", map[string]any{
		"serviceDetails": map[string]any{"eventChannel": map[string]any{"type": "webhook"}},
	})["serviceId"].(string)
	assoc := c.json(http.MethodPost, "/v1/agentspaces/"+space+"/associations", map[string]any{
		"serviceId": svc, "configuration": map[string]any{"eventChannel": map[string]any{}},
	})
	hook := assoc["webhook"].(map[string]any)
	fmt.Printf("webhook %s (%s), secret of %d characters\n", hook["webhookUrl"], hook["webhookType"], len(fmt.Sprint(hook["webhookSecret"])))

	c.json(http.MethodPost, "/asset/agent-space/"+space+"/assets", map[string]any{
		"assetType": "runbook",
		"content": map[string]any{"file": map[string]any{"path": "checkout/restart.md",
			"body": map[string]any{"text": "1. Drain the checkout target group\n2. Restart the service\n3. Watch p99 latency\n"}}},
	})

	task := c.json(http.MethodPost, "/backlog/agent-space/"+space+"/tasks", map[string]any{
		"taskType": "INVESTIGATION", "title": "Checkout 5xx spike", "priority": "HIGH",
	})["task"].(map[string]any)["taskId"].(string)
	for i := 0; ; i++ {
		t := c.json(http.MethodGet, "/backlog/agent-space/"+space+"/tasks/"+task, nil)["task"].(map[string]any)
		if t["status"] == "COMPLETED" {
			fmt.Printf("investigation %s completed\n", task)
			break
		}
		if i == 40 {
			exitf("investigation never finished: %v", t["status"])
		}
		time.Sleep(250 * time.Millisecond)
	}
	recs := c.json(http.MethodPost, "/backlog/agent-space/"+space+"/recommendations/list", map[string]any{"taskId": task})["recommendations"].([]any)
	rec := recs[0].(map[string]any)
	fmt.Printf("recommendation [%s] %s\n", rec["priority"], rec["title"])
	c.json(http.MethodPatch, "/backlog/agent-space/"+space+"/recommendations/"+rec["recommendationId"].(string), map[string]any{"status": "ACCEPTED"})

	chat := c.json(http.MethodPost, "/agents/agent-space/"+space+"/chat/create?userId=oncall", nil)["executionId"].(string)
	fmt.Printf("agent: %s\n", c.send(space, chat, "Why is checkout returning 5xx errors?"))
	fmt.Printf("agent: %s\n", c.send(space, chat, "Restart the checkout service"))
}

// send posts a chat message and assembles the reply from the event stream.
func (c client) send(space, chat, text string) string {
	raw := c.do(http.MethodPost, "/agents/agent-space/"+space+"/chat/sendMessage", map[string]any{"executionId": chat, "content": text})
	dec := eventstream.NewDecoder()
	r := bytes.NewReader(raw)
	var reply strings.Builder
	for {
		msg, err := dec.Decode(r, nil)
		if errors.Is(err, io.EOF) {
			return reply.String()
		}
		if err != nil {
			exitf("decode event: %v", err)
		}
		if msg.Headers.Get(":event-type").String() != "contentBlockDelta" {
			continue
		}
		var ev struct {
			Delta struct {
				TextDelta struct {
					Text string `json:"text"`
				} `json:"textDelta"`
			} `json:"delta"`
		}
		_ = json.Unmarshal(msg.Payload, &ev)
		reply.WriteString(ev.Delta.TextDelta.Text)
	}
}

func (c client) json(method, path string, payload any) map[string]any {
	raw := c.do(method, path, payload)
	out := map[string]any{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			exitf("%s %s: decode: %v", method, path, err)
		}
	}
	return out
}

func (c client) do(method, path string, payload any) []byte {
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
	if err := v4.NewSigner().SignHTTP(ctx, creds, req, payloadHash, "aidevops", c.region, time.Now()); err != nil {
		exitf("%s %s: %v", method, path, err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		exitf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		exitf("%s %s: HTTP %d: %s", method, path, resp.StatusCode, raw)
	}
	return raw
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
