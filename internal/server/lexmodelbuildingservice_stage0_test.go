package server

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// newLexm1TestServer starts a server whose Lex V1 and Voice ID stores settle
// immediately (builds, imports, exports, jobs).
func newLexm1TestServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	srv := New(Config{Addr: "127.0.0.1:0", AccessKey: testAccessKey, SecretKey: testSecretKey, LogLevel: "error"})
	srv.lexm1.delay, srv.voiceID.delay = 0, 0
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts
}

// lexm1Do sends a lex-signed request and decodes a JSON reply.
func lexm1Do(t *testing.T, ts *httptest.Server, method, path, body string, headers map[string]string) (int, map[string]any, http.Header) {
	t.Helper()
	var raw []byte
	h := map[string]string{}
	if body != "" {
		raw = []byte(body)
		h["Content-Type"] = "application/json"
	}
	for k, v := range headers {
		h[k] = v
	}
	resp := signedRequestWithService(t, method, ts.URL+path, raw, h, "lex")
	data := mustBody(t, resp)
	out := map[string]any{}
	if len(data) > 0 && strings.Contains(resp.Header.Get("Content-Type"), "json") {
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatalf("%s %s: decode %q: %v", method, path, data, err)
		}
	}
	return resp.StatusCode, out, resp.Header
}

func lexm1OK(t *testing.T, ts *httptest.Server, method, path, body string, want int) map[string]any {
	t.Helper()
	status, out, _ := lexm1Do(t, ts, method, path, body, nil)
	if status != want {
		t.Fatalf("%s %s: want %d, got %d %v", method, path, want, status, out)
	}
	return out
}

// lexm1Fail expects status and returns the X-Amzn-ErrorType code.
func lexm1Fail(t *testing.T, ts *httptest.Server, method, path, body string, want int) string {
	t.Helper()
	status, out, hdr := lexm1Do(t, ts, method, path, body, nil)
	if status != want {
		t.Fatalf("%s %s: want %d, got %d %v", method, path, want, status, out)
	}
	return hdr.Get("X-Amzn-ErrorType")
}

const lexm1SizesBody = `{"enumerationValues":[{"value":"small","synonyms":["tiny"]},{"value":"large"}],"valueSelectionStrategy":"TOP_RESOLUTION","createVersion":true}`

func lexm1IntentBody(slotType string) string {
	return `{"slots":[{"name":"Size","slotConstraint":"Required","slotType":"` + slotType + `","slotTypeVersion":"1","priority":1,
		"valueElicitationPrompt":{"messages":[{"contentType":"PlainText","content":"What size?"}],"maxAttempts":2}}],
		"sampleUtterances":["order a {Size} pizza","I want pizza"],"fulfillmentActivity":{"type":"ReturnIntent"},
		"confirmationPrompt":{"messages":[{"contentType":"PlainText","content":"A {Size} pizza?"}],"maxAttempts":2},
		"rejectionStatement":{"messages":[{"contentType":"PlainText","content":"Cancelled."}]}}`
}

func lexm1BotBody(intent string, extra string) string {
	return `{"locale":"en-US","childDirected":false,"intents":[{"intentName":"` + intent + `","intentVersion":"$LATEST"}],
		"clarificationPrompt":{"messages":[{"contentType":"PlainText","content":"Sorry?"}],"maxAttempts":1},
		"abortStatement":{"messages":[{"contentType":"PlainText","content":"Bye."}]}` + extra + `}`
}

// lexm1Seed builds slot type Sizes, intent OrderPizza and bot PizzaBot
// (version 1, alias live).
func lexm1Seed(t *testing.T, ts *httptest.Server) {
	t.Helper()
	lexm1OK(t, ts, http.MethodPut, "/slottypes/Sizes/versions/$LATEST", lexm1SizesBody, http.StatusOK)
	lexm1OK(t, ts, http.MethodPut, "/intents/OrderPizza/versions/$LATEST", lexm1IntentBody("Sizes"), http.StatusOK)
	lexm1OK(t, ts, http.MethodPut, "/bots/PizzaBot/versions/$LATEST", lexm1BotBody("OrderPizza", `,"tags":[{"key":"team","value":"food"}]`), http.StatusOK)
	lexm1OK(t, ts, http.MethodPost, "/bots/PizzaBot/versions", `{}`, http.StatusCreated)
	lexm1OK(t, ts, http.MethodPut, "/bots/PizzaBot/aliases/live", `{"botVersion":"1"}`, http.StatusOK)
}

func TestLexModelsV1Stage0CatalogsMatchModels(t *testing.T) {
	for _, c := range []struct {
		name  string
		ops   []lexm1Op
		model *awsmodels.Model
	}{
		{"lex-models", lexm1Operations, awsmodels.LexModelsModel()},
		{"lex-runtime", lexr1Operations, awsmodels.LexRuntimeModel()},
	} {
		if len(c.ops) != len(c.model.Operations) {
			t.Fatalf("%s: catalog %d, model %d", c.name, len(c.ops), len(c.model.Operations))
		}
		for _, op := range c.ops {
			if _, ok := c.model.Operations[op.Name]; !ok {
				t.Errorf("%s: %s is not in the model", c.name, op.Name)
			}
			if c.name == "lex-models" && lexm1Handlers[op.Name] == nil {
				t.Errorf("%s has no handler", op.Name)
			}
		}
	}
	if len(lexm1Handlers) != len(lexm1Operations) {
		t.Fatalf("handlers %d, operations %d", len(lexm1Handlers), len(lexm1Operations))
	}
}

// TestLexModelsV1Stage0RoutingKeepsV2Traffic proves both directions: Lex V2
// models and runtime requests (bots, versions, locales, builds, intents,
// imports, tags, sessions) still reach Lex V2, and every V1 shape reaches V1,
// including the six shapes V1 and V2 share.
func TestLexModelsV1Stage0RoutingKeepsV2Traffic(t *testing.T) {
	_, ts := newLexm1TestServer(t)
	lexm1Seed(t, ts)

	// Lex V2 models.
	bot := lexm1OK(t, ts, http.MethodPut, "/bots/", `{"botName":"v2bot","roleArn":"arn:aws:iam::123456789012:role/r","dataPrivacy":{"childDirected":false},"idleSessionTTLInSeconds":300}`, http.StatusOK)
	botID, _ := bot["botId"].(string)
	if botID == "" {
		t.Fatalf("V2 CreateBot: %v", bot)
	}
	v2 := "/bots/" + botID + "/botversions/DRAFT/botlocales/"
	if out := lexm1OK(t, ts, http.MethodPut, v2, `{"localeId":"en_US","nluIntentConfidenceThreshold":0.4}`, http.StatusOK); out["localeId"] != "en_US" {
		t.Fatalf("V2 CreateBotLocale: %v", out)
	}
	if out := lexm1OK(t, ts, http.MethodPost, v2+"en_US/", ``, http.StatusOK); out["botLocaleStatus"] != "Built" {
		t.Fatalf("V2 BuildBotLocale: %v", out)
	}
	if out := lexm1OK(t, ts, http.MethodPut, v2+"en_US/intents/", `{"intentName":"Hello","sampleUtterances":[{"utterance":"hello there"}]}`, http.StatusOK); out["intentId"] == nil {
		t.Fatalf("V2 CreateIntent: %v", out)
	}
	if out := lexm1OK(t, ts, http.MethodPost, v2+"en_US/intents/", `{}`, http.StatusOK); out["intentSummaries"] == nil {
		t.Fatalf("V2 ListIntents: %v", out)
	}
	if out := lexm1OK(t, ts, http.MethodPost, "/bots/", `{}`, http.StatusOK); out["botSummaries"] == nil {
		t.Fatalf("V2 ListBots: %v", out)
	}
	if out := lexm1OK(t, ts, http.MethodPut, "/bots/"+botID+"/botversions/", `{"botVersionLocaleSpecification":{"en_US":{"sourceBotVersion":"DRAFT"}}}`, http.StatusOK); out["botVersion"] == nil {
		t.Fatalf("V2 CreateBotVersion: %v", out)
	}
	if out := lexm1OK(t, ts, http.MethodPost, "/imports/", `{"maxResults":5}`, http.StatusOK); out["importSummaries"] == nil {
		t.Fatalf("V2 ListImports: %v", out)
	}
	if out := lexm1OK(t, ts, http.MethodGet, "/imports/IMP000001/", ``, http.StatusOK); out["importStatus"] != "Completed" {
		t.Fatalf("V2 DescribeImport: %v", out)
	}
	v2Arn := "arn:aws:lex:us-east-1:123456789012:bot/A1B2C3D4E5"
	if out := lexm1OK(t, ts, http.MethodGet, "/tags/"+url.PathEscape(v2Arn), ``, http.StatusOK); out["tags"] == nil {
		t.Fatalf("V2 ListTagsForResource: %v", out)
	}
	// Lex V2 runtime sessions.
	session := "/bots/A1B2C3D4E5/botAliases/TSTALIASID/botLocales/en_US/sessions/s-1"
	lexm1OK(t, ts, http.MethodPost, session+"/text", `{"text":"hello"}`, http.StatusOK)
	if out := lexm1OK(t, ts, http.MethodGet, session, ``, http.StatusOK); out["sessionId"] != "s-1" {
		t.Fatalf("V2 runtime GetSession: %v", out)
	}
	lexm1OK(t, ts, http.MethodDelete, session, ``, http.StatusOK)
	// V2 DeleteBot of a V2 bot ID stays with V2.
	if out := lexm1OK(t, ts, http.MethodDelete, "/bots/"+botID+"/", ``, http.StatusOK); out["message"] != nil {
		t.Fatalf("V2 DeleteBot: %v", out)
	}

	// Lex V1 models: each shape reaches V1.
	if out := lexm1OK(t, ts, http.MethodGet, "/bots/", ``, http.StatusOK); len(lexm1List(out, "bots")) != 1 {
		t.Fatalf("V1 GetBots: %v", out)
	}
	if out := lexm1OK(t, ts, http.MethodGet, "/bots/PizzaBot/versions/live", ``, http.StatusOK); out["version"] != "1" {
		t.Fatalf("V1 GetBot by alias: %v", out)
	}
	tagPath := "/tags/" + url.PathEscape(lexm1BotArn("PizzaBot"))
	if out := lexm1OK(t, ts, http.MethodGet, tagPath, ``, http.StatusOK); len(lexm1List(out, "tags")) != 1 {
		t.Fatalf("V1 ListTagsForResource: %v", out)
	}
	payload := lexm1TestZip(t, `{"metadata":{"importType":"LEX","importFormat":"JSON"},"resource":{"name":"Colors","enumerationValues":[{"value":"red"}]}}`)
	imp := lexm1OK(t, ts, http.MethodPost, "/imports/", `{"payload":"`+payload+`","resourceType":"SLOT_TYPE","mergeStrategy":"FAIL_ON_CONFLICT"}`, http.StatusCreated)
	if out := lexm1OK(t, ts, http.MethodGet, "/imports/"+imp["importId"].(string), ``, http.StatusOK); out["importStatus"] != "COMPLETE" {
		t.Fatalf("V1 GetImport: %v", out)
	}
	lexm1OK(t, ts, http.MethodPut, "/bots/SpareBot/versions/$LATEST", lexm1BotBody("OrderPizza", ""), http.StatusOK)
	lexm1OK(t, ts, http.MethodDelete, "/bots/SpareBot", ``, http.StatusNoContent)
	if code := lexm1Fail(t, ts, http.MethodGet, "/bots/SpareBot/versions/$LATEST", "", http.StatusNotFound); code != "NotFoundException" {
		t.Fatalf("SpareBot after DeleteBot: %s", code)
	}
	// Lex V1 runtime.
	if out := lexm1OK(t, ts, http.MethodPost, "/bot/PizzaBot/alias/live/user/u1/text", `{"inputText":"order a large pizza"}`, http.StatusOK); out["intentName"] != "OrderPizza" {
		t.Fatalf("V1 PostText: %v", out)
	}

	// Signed for another service: never served by the V1 routers.
	for _, path := range []string{"/bots/", "/intents/", "/bot/PizzaBot/alias/live/user/u1/session"} {
		resp := signedRequestWithService(t, http.MethodGet, ts.URL+path, nil, nil, "s3")
		if body := string(mustBody(t, resp)); strings.Contains(body, `"bots"`) || strings.Contains(body, `"intents"`) || strings.Contains(body, "recentIntentSummaryView") {
			t.Fatalf("s3-signed %s was served by Lex V1: %s", path, body)
		}
	}
}

func lexm1TestZip(t *testing.T, doc string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	f, err := zw.Create("export.json")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte(doc))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func TestLexModelsV1Stage0SharedShapeClaims(t *testing.T) {
	srv, _ := newLexm1TestServer(t)
	srv.lexm1.bots["Known"] = &lexm1Versioned{versions: map[string]map[string]any{lexm1Latest: {}}}
	srv.lexm1.imports["v1-import"] = map[string]any{}
	req := func(method, path, ua, body string) *http.Request {
		r := httptestRequest(method, path, body)
		if ua != "" {
			r.Header.Set("User-Agent", ua)
		}
		return r
	}
	cases := []struct {
		name string
		r    *http.Request
		want bool
	}{
		{"V1 bot by name", req("DELETE", "/bots/Known", "", ""), true},
		{"unknown bot goes to V2", req("DELETE", "/bots/Unknown", "", ""), false},
		{"V2 bot ID", req("DELETE", "/bots/A1B2C3D4E5/", "", ""), false},
		{"V1 CLI", req("DELETE", "/bots/Unknown", "aws-cli/2 md/command#lex-models.delete-bot", ""), true},
		{"V2 CLI on a V1 name", req("DELETE", "/bots/Known", "aws-cli/2 md/command#lexv2-models.delete-bot", ""), false},
		{"V1 SDK", req("DELETE", "/bots/Unknown", "aws-sdk-go-v2/1 api/lexmodelbuildingservice#1.0", ""), true},
		{"V1 import", req("GET", "/imports/v1-import", "", ""), true},
		{"V2 import", req("GET", "/imports/IMP000001/", "", ""), false},
		{"StartImport body", req("POST", "/imports/", "", `{"payload":"UEs=","resourceType":"BOT","mergeStrategy":"FAIL_ON_CONFLICT"}`), true},
		{"ListImports body", req("POST", "/imports/", "", `{"botId":"A1B2C3D4E5","maxResults":5}`), false},
		{"V1 bot ARN", req("GET", "/tags/arn%3Aaws%3Alex%3Aus-east-1%3A123456789012%3Abot%3AKnown", "", ""), true},
		{"V1 alias ARN", req("GET", "/tags/arn:aws:lex:us-east-1:123456789012:bot:Known:live", "", ""), true},
		{"V1 channel ARN", req("GET", "/tags/arn:aws:lex:us-east-1:123456789012:bot-channel:Known:live:slack", "", ""), true},
		{"V2 bot ARN", req("GET", "/tags/arn:aws:lex:us-east-1:123456789012:bot/A1B2C3D4E5", "", ""), false},
		{"V2 alias ARN", req("GET", "/tags/arn:aws:lex:us-east-1:123456789012:bot-alias/A1B2C3D4E5/TSTALIASID", "", ""), false},
	}
	for _, c := range cases {
		op, params := lexm1Match(lexm1Operations, c.r.Method, rawRequestPath(c.r))
		if got := op != nil && srv.lexm1Claims(c.r, op, params); got != c.want {
			t.Errorf("%s: claimed %v, want %v", c.name, got, c.want)
		}
	}
	// V2-only shapes never match a V1 operation.
	for _, c := range []struct{ method, path string }{
		{"PUT", "/bots/"}, {"POST", "/bots/"}, {"PUT", "/bots/A1B2C3D4E5/botversions/DRAFT/botlocales/"},
		{"POST", "/bots/A1B2C3D4E5/botversions/DRAFT/botlocales/en_US/"}, {"PUT", "/bots/A1B2C3D4E5/botversions/DRAFT/botlocales/en_US/intents/"},
		{"GET", "/bots/A1B2C3D4E5/botversions/DRAFT/"}, {"PUT", "/bots/A1B2C3D4E5/botaliases/"}, {"GET", "/bots/A1B2C3D4E5/"},
		{"POST", "/bots/A1B2C3D4E5/botAliases/TSTALIASID/botLocales/en_US/sessions/s/text"},
		{"GET", "/bots/A1B2C3D4E5/botAliases/TSTALIASID/botLocales/en_US/sessions/s"},
		{"PUT", "/exports/"}, {"POST", "/exports/"}, {"GET", "/exports/EXP000001/"}, {"PUT", "/imports/"},
	} {
		if op, _ := lexm1Match(lexm1Operations, c.method, c.path); op != nil {
			t.Errorf("%s %s matched V1 %s", c.method, c.path, op.Name)
		}
		if lexr1Path.MatchString(c.path) {
			t.Errorf("%s %s matched the V1 runtime path", c.method, c.path)
		}
	}
}

func httptestRequest(method, path, body string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.ContentLength = int64(len(body))
	return r
}
