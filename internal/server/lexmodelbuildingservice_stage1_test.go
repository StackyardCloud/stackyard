package server

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestLexModelsV1Stage1VersionsAndChecksums(t *testing.T) {
	_, ts := newLexm1TestServer(t)
	lexm1Seed(t, ts)

	// $LATEST updates need the current checksum; a new resource takes none.
	latest := lexm1OK(t, ts, http.MethodGet, "/intents/OrderPizza/versions/$LATEST", "", http.StatusOK)
	if code := lexm1Fail(t, ts, http.MethodPut, "/intents/OrderPizza/versions/$LATEST", lexm1IntentBody("Sizes"), http.StatusPreconditionFailed); code != "PreconditionFailedException" {
		t.Fatalf("update without checksum: %s", code)
	}
	if code := lexm1Fail(t, ts, http.MethodPut, "/intents/Fresh/versions/$LATEST", `{"checksum":"abc"}`, http.StatusPreconditionFailed); code != "PreconditionFailedException" {
		t.Fatalf("create with checksum: %s", code)
	}
	body := strings.Replace(lexm1IntentBody("Sizes"), `{"slots"`, `{"checksum":"`+latest["checksum"].(string)+`","description":"v2","slots"`, 1)
	updated := lexm1OK(t, ts, http.MethodPut, "/intents/OrderPizza/versions/$LATEST", body, http.StatusOK)
	if updated["checksum"] == latest["checksum"] || updated["createdDate"] != latest["createdDate"] {
		t.Fatalf("update: %v", updated)
	}
	// An unchanged $LATEST makes no new version.
	v1 := lexm1OK(t, ts, http.MethodPost, "/intents/OrderPizza/versions", `{}`, http.StatusCreated)
	again := lexm1OK(t, ts, http.MethodPost, "/intents/OrderPizza/versions", `{}`, http.StatusCreated)
	if v1["version"] != "1" || again["version"] != "1" {
		t.Fatalf("versions: %v %v", v1["version"], again["version"])
	}
	if out := lexm1OK(t, ts, http.MethodGet, "/intents/OrderPizza/versions/", "", http.StatusOK); len(lexm1List(out, "intents")) != 2 {
		t.Fatalf("GetIntentVersions: %v", out)
	}

	// Builds: BUILDING until the delay passes, then READY; no intents fails; SAVE is NOT_BUILT.
	srv2, ts2 := newLexm1TestServer(t)
	srv2.lexm1.delay = time.Hour
	lexm1Seed2 := func() {
		lexm1OK(t, ts2, http.MethodPut, "/slottypes/Sizes/versions/$LATEST", lexm1SizesBody, http.StatusOK)
		lexm1OK(t, ts2, http.MethodPut, "/intents/OrderPizza/versions/$LATEST", lexm1IntentBody("Sizes"), http.StatusOK)
	}
	lexm1Seed2()
	if out := lexm1OK(t, ts2, http.MethodPut, "/bots/SlowBot/versions/$LATEST", lexm1BotBody("OrderPizza", ""), http.StatusOK); out["status"] != "BUILDING" {
		t.Fatalf("PutBot: %v", out)
	}
	if code := lexm1Fail(t, ts2, http.MethodPost, "/bots/SlowBot/versions", `{}`, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("version while building: %s", code)
	}
	srv2.lexm1.mu.Lock()
	srv2.lexm1.delay = 0
	rec := lexm1Clone(srv2.lexm1.bots["SlowBot"].versions[lexm1Latest])
	rec["_readyAt"] = float64(0)
	srv2.lexm1.bots["SlowBot"].versions[lexm1Latest] = rec
	srv2.lexm1.mu.Unlock()
	if out := lexm1OK(t, ts2, http.MethodGet, "/bots/SlowBot/versions/$LATEST", "", http.StatusOK); out["status"] != "READY" {
		t.Fatalf("after build: %v", out)
	}
	if out := lexm1OK(t, ts2, http.MethodPut, "/bots/EmptyBot/versions/$LATEST", `{"locale":"en-US","childDirected":false}`, http.StatusOK); out["status"] != "FAILED" || out["failureReason"] == nil {
		t.Fatalf("no intents: %v", out)
	}
	if out := lexm1OK(t, ts2, http.MethodPut, "/bots/SavedBot/versions/$LATEST", lexm1BotBody("OrderPizza", `,"processBehavior":"SAVE"`), http.StatusOK); out["status"] != "NOT_BUILT" {
		t.Fatalf("SAVE: %v", out)
	}
}

func TestLexModelsV1Stage1ValidationAndReferences(t *testing.T) {
	_, ts := newLexm1TestServer(t)
	lexm1Seed(t, ts)
	for name, c := range map[string]struct {
		method, path, body string
		status             int
	}{
		"digits in a bot name":       {http.MethodPut, "/bots/Bot1/versions/$LATEST", lexm1BotBody("OrderPizza", ""), http.StatusBadRequest},
		"missing locale":             {http.MethodPut, "/bots/NoLocale/versions/$LATEST", `{"childDirected":false}`, http.StatusBadRequest},
		"unknown intent":             {http.MethodPut, "/bots/Other/versions/$LATEST", lexm1BotBody("Nope", ""), http.StatusBadRequest},
		"unknown slot type":          {http.MethodPut, "/intents/Bad/versions/$LATEST", lexm1IntentBody("Nope"), http.StatusBadRequest},
		"utterance names no slot":    {http.MethodPut, "/intents/Bad/versions/$LATEST", `{"sampleUtterances":["buy {Thing}"]}`, http.StatusBadRequest},
		"required slot no prompt":    {http.MethodPut, "/intents/Bad/versions/$LATEST", `{"slots":[{"name":"N","slotConstraint":"Required","slotType":"AMAZON.NUMBER"}]}`, http.StatusBadRequest},
		"unknown builtin parent":     {http.MethodPut, "/intents/Bad/versions/$LATEST", `{"parentIntentSignature":"AMAZON.Nope"}`, http.StatusBadRequest},
		"duplicate enum value":       {http.MethodPut, "/slottypes/Bad/versions/$LATEST", `{"enumerationValues":[{"value":"a"},{"value":"A"}]}`, http.StatusBadRequest},
		"alias to a missing version": {http.MethodPut, "/bots/PizzaBot/aliases/beta", `{"botVersion":"9"}`, http.StatusBadRequest},
		"audio logs to CloudWatch": {http.MethodPut, "/bots/PizzaBot/aliases/beta", `{"botVersion":"1","conversationLogs":{"iamRoleArn":"arn:aws:iam::123456789012:role/lex-logs",
			"logSettings":[{"logType":"AUDIO","destination":"CLOUDWATCH_LOGS","resourceArn":"arn:aws:logs:us-east-1:123456789012:log-group:x"}]}}`, http.StatusBadRequest},
		"missing bot":            {http.MethodGet, "/bots/Nope/versions/$LATEST", "", http.StatusNotFound},
		"bad nextToken":          {http.MethodGet, "/bots/?nextToken=x", "", http.StatusBadRequest},
		"non-integer maxResults": {http.MethodGet, "/intents/?maxResults=abc", "", http.StatusBadRequest},
	} {
		if status, out, _ := lexm1Do(t, ts, c.method, c.path, c.body, nil); status != c.status || out["message"] == nil {
			t.Errorf("%s: want %d, got %d %v", name, c.status, status, out)
		}
	}

	// References block deletes, with ResourceInUseException naming the user.
	status, out, hdr := lexm1Do(t, ts, http.MethodDelete, "/bots/PizzaBot", "", nil)
	if status != http.StatusBadRequest || hdr.Get("X-Amzn-ErrorType") != "ResourceInUseException" || out["referenceType"] != "BotAlias" {
		t.Fatalf("delete aliased bot: %d %v", status, out)
	}
	if _, out, _ := lexm1Do(t, ts, http.MethodDelete, "/intents/OrderPizza", "", nil); out["referenceType"] != "Bot" {
		t.Fatalf("delete used intent: %v", out)
	}
	if _, out, _ := lexm1Do(t, ts, http.MethodDelete, "/slottypes/Sizes/version/1", "", nil); out["referenceType"] != "Intent" {
		t.Fatalf("delete used slot type version: %v", out)
	}
	if code := lexm1Fail(t, ts, http.MethodDelete, "/bots/PizzaBot/versions/1", "", http.StatusBadRequest); code != "ResourceInUseException" {
		t.Fatalf("delete aliased version: %s", code)
	}
	lexm1OK(t, ts, http.MethodDelete, "/bots/PizzaBot/aliases/live", "", http.StatusNoContent)
	lexm1OK(t, ts, http.MethodDelete, "/bots/PizzaBot/versions/1", "", http.StatusNoContent)
	lexm1OK(t, ts, http.MethodDelete, "/bots/PizzaBot", "", http.StatusNoContent)
	lexm1OK(t, ts, http.MethodDelete, "/intents/OrderPizza", "", http.StatusNoContent)
	lexm1OK(t, ts, http.MethodDelete, "/slottypes/Sizes", "", http.StatusNoContent)
	if code := lexm1Fail(t, ts, http.MethodGet, "/tags/"+url.PathEscape(lexm1BotArn("PizzaBot")), "", http.StatusNotFound); code != "NotFoundException" {
		t.Fatalf("tags of a deleted bot: %s", code)
	}
}

func TestLexModelsV1Stage1ChannelsAliasesAndTags(t *testing.T) {
	_, ts := newLexm1TestServer(t)
	lexm1Seed(t, ts)
	alias := lexm1OK(t, ts, http.MethodPut, "/bots/PizzaBot/aliases/beta", `{"botVersion":"1","tags":[{"key":"stage","value":"beta"}],
		"conversationLogs":{"iamRoleArn":"arn:aws:iam::123456789012:role/lex-logs","logSettings":[{"logType":"TEXT","destination":"CLOUDWATCH_LOGS","resourceArn":"arn:aws:logs:us-east-1:123456789012:log-group:x"}]}}`, http.StatusOK)
	logs := lexm1List(lexm1Map(alias, "conversationLogs"), "logSettings")
	if len(logs) != 1 || logs[0].(map[string]any)["resourcePrefix"] != "aws/lex/PizzaBot/beta/1" {
		t.Fatalf("PutBotAlias logs: %v", alias)
	}
	if out := lexm1OK(t, ts, http.MethodGet, "/bots/PizzaBot/aliases/?nameContains=BET", "", http.StatusOK); len(lexm1List(out, "BotAliases")) != 1 {
		t.Fatalf("GetBotAliases: %v", out)
	}

	// The console step, then the API reads with secrets masked.
	ch := lexm1OK(t, ts, http.MethodPut, "/_stackyard/lex-models/bots/PizzaBot/aliases/beta/channels/slack", `{"type":"Slack","botConfiguration":{"clientId":"1.2","verificationToken":"secret-token"}}`, http.StatusOK)
	if lexm1Map(ch, "botConfiguration")["verificationToken"] != "****" {
		t.Fatalf("channel token leaked: %v", ch)
	}
	if out := lexm1OK(t, ts, http.MethodGet, "/bots/PizzaBot/aliases/beta/channels/slack", "", http.StatusOK); out["status"] != "CREATED" || out["type"] != "Slack" {
		t.Fatalf("GetBotChannelAssociation: %v", out)
	}
	if out := lexm1OK(t, ts, http.MethodGet, "/bots/PizzaBot/aliases/-/channels/", "", http.StatusOK); len(lexm1List(out, "botChannelAssociations")) != 1 {
		t.Fatalf("GetBotChannelAssociations: %v", out)
	}
	chArn := url.PathEscape(lexm1ChannelArn("PizzaBot", "beta", "slack"))
	lexm1OK(t, ts, http.MethodPost, "/tags/"+chArn, `{"tags":[{"key":"a","value":"b"}]}`, http.StatusNoContent)
	if out := lexm1OK(t, ts, http.MethodGet, "/tags/"+chArn, "", http.StatusOK); len(lexm1List(out, "tags")) != 1 {
		t.Fatalf("channel tags: %v", out)
	}
	if code := lexm1Fail(t, ts, http.MethodDelete, "/bots/PizzaBot/aliases/beta", "", http.StatusBadRequest); code != "ResourceInUseException" {
		t.Fatalf("delete alias with channel: %s", code)
	}
	lexm1OK(t, ts, http.MethodDelete, "/bots/PizzaBot/aliases/beta/channels/slack", "", http.StatusNoContent)
	lexm1OK(t, ts, http.MethodDelete, "/bots/PizzaBot/aliases/beta", "", http.StatusNoContent)

	aliasArn := url.PathEscape(lexm1AliasArn("PizzaBot", "live"))
	lexm1OK(t, ts, http.MethodPost, "/tags/"+aliasArn, `{"tags":[{"key":"x","value":"1"},{"key":"y","value":"2"}]}`, http.StatusNoContent)
	lexm1OK(t, ts, http.MethodDelete, "/tags/"+aliasArn+"?tagKeys=x", "", http.StatusNoContent)
	if out := lexm1OK(t, ts, http.MethodGet, "/tags/"+aliasArn, "", http.StatusOK); len(lexm1List(out, "tags")) != 1 {
		t.Fatalf("alias tags: %v", out)
	}
	if code := lexm1Fail(t, ts, http.MethodPost, "/tags/"+aliasArn, `{"tags":[{"key":"aws:x","value":"1"}]}`, http.StatusBadRequest); code != "BadRequestException" {
		t.Fatalf("reserved tag key: %s", code)
	}
}

func TestLexModelsV1Stage1ExportImportAndMigration(t *testing.T) {
	srv, ts := newLexm1TestServer(t)
	lexm1Seed(t, ts)
	exp := lexm1OK(t, ts, http.MethodGet, "/exports/?name=PizzaBot&version=1&resourceType=BOT&exportType=LEX", "", http.StatusOK)
	link, _ := exp["url"].(string)
	if exp["exportStatus"] != "READY" || !strings.Contains(link, lexm1ExportPath) {
		t.Fatalf("GetExport: %v", exp)
	}
	resp, err := http.Get(link)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/zip" {
		t.Fatalf("download: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if r, err := http.Get(link + "x"); err == nil {
		r.Body.Close()
		if r.StatusCode != http.StatusNotFound {
			t.Fatalf("unknown token: %d", r.StatusCode)
		}
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil || len(zr.File) != 1 || zr.File[0].Name != "PizzaBot_Export.json" {
		t.Fatalf("export zip: %v", err)
	}
	if out := lexm1OK(t, ts, http.MethodGet, "/exports/?name=OrderPizza&version=1&resourceType=INTENT&exportType=ALEXA_SKILLS_KIT", "", http.StatusBadRequest); out["message"] == nil {
		t.Fatal("ALEXA_SKILLS_KIT export of an intent")
	}

	// Re-import the bot export: conflicts fail; OVERWRITE_LATEST replaces $LATEST.
	payload := base64.StdEncoding.EncodeToString(data)
	imp := lexm1OK(t, ts, http.MethodPost, "/imports/", `{"payload":"`+payload+`","resourceType":"BOT","mergeStrategy":"FAIL_ON_CONFLICT"}`, http.StatusCreated)
	if out := lexm1OK(t, ts, http.MethodGet, "/imports/"+imp["importId"].(string), "", http.StatusOK); out["importStatus"] != "FAILED" || len(lexm1List(out, "failureReason")) == 0 {
		t.Fatalf("conflicting import: %v", out)
	}
	imp = lexm1OK(t, ts, http.MethodPost, "/imports/", `{"payload":"`+payload+`","resourceType":"BOT","mergeStrategy":"OVERWRITE_LATEST"}`, http.StatusCreated)
	if out := lexm1OK(t, ts, http.MethodGet, "/imports/"+imp["importId"].(string), "", http.StatusOK); out["importStatus"] != "COMPLETE" || out["name"] != "PizzaBot" {
		t.Fatalf("overwrite import: %v", out)
	}
	for name, p := range map[string]string{
		"not base64": "!!!", "not a zip": base64.StdEncoding.EncodeToString([]byte("plain")),
		"not LEX": lexm1TestZip(t, `{"metadata":{"importType":"ALEXA"},"resource":{}}`),
	} {
		imp := lexm1OK(t, ts, http.MethodPost, "/imports/", `{"payload":"`+p+`","resourceType":"BOT","mergeStrategy":"FAIL_ON_CONFLICT"}`, http.StatusCreated)
		if out := lexm1OK(t, ts, http.MethodGet, "/imports/"+imp["importId"].(string), "", http.StatusOK); out["importStatus"] != "FAILED" {
			t.Errorf("%s: %v", name, out)
		}
	}
	// An oversized entry is refused without being read in full.
	var big bytes.Buffer
	zw := zip.NewWriter(&big)
	f, _ := zw.Create("big.json")
	_, _ = f.Write(bytes.Repeat([]byte(" "), lexm1MaxZipEntrySize+1))
	_ = zw.Close()
	if _, problem := lexm1ReadImport(base64.StdEncoding.EncodeToString(big.Bytes())); !strings.Contains(problem, "1 MiB") {
		t.Fatalf("oversized entry: %q", problem)
	}

	// Migration creates the bot, locale and intents in the Lex V2 store.
	mig := lexm1OK(t, ts, http.MethodPost, "/migrations", `{"v1BotName":"PizzaBot","v1BotVersion":"1","v2BotName":"PizzaV2","v2BotRole":"arn:aws:iam::123456789012:role/lex","migrationStrategy":"CREATE_NEW"}`, http.StatusAccepted)
	v2ID, _ := mig["v2BotId"].(string)
	srv.lexv2.mu.Lock()
	locale := srv.lexv2.locales[v2ID]["en_US"]
	var utterances []string
	if locale != nil {
		for _, intent := range locale.Intents {
			utterances = append(utterances, intent.Utterances...)
		}
	}
	srv.lexv2.mu.Unlock()
	if len(utterances) != 2 {
		t.Fatalf("V2 bot %s utterances: %v", v2ID, utterances)
	}
	if out := lexm1OK(t, ts, http.MethodGet, "/migrations/"+mig["migrationId"].(string), "", http.StatusOK); out["migrationStatus"] != "COMPLETED" {
		t.Fatalf("GetMigration: %v", out)
	}
	if code := lexm1Fail(t, ts, http.MethodPost, "/migrations", `{"v1BotName":"PizzaBot","v1BotVersion":"1","v2BotName":"PizzaV2","v2BotRole":"arn:aws:iam::123456789012:role/lex","migrationStrategy":"CREATE_NEW"}`, http.StatusBadRequest); code != "BadRequestException" {
		t.Fatalf("CREATE_NEW over an existing V2 bot: %s", code)
	}
	lexm1OK(t, ts, http.MethodPost, "/migrations", `{"v1BotName":"PizzaBot","v1BotVersion":"1","v2BotName":"PizzaV2","v2BotRole":"arn:aws:iam::123456789012:role/lex","migrationStrategy":"UPDATE_EXISTING"}`, http.StatusAccepted)
	if out := lexm1OK(t, ts, http.MethodGet, "/migrations?sortByAttribute=V1_BOT_NAME&migrationStatusEquals=COMPLETED", "", http.StatusOK); len(lexm1List(out, "migrationSummaries")) != 2 {
		t.Fatalf("GetMigrations: %v", out)
	}
}

func TestLexModelsV1Stage1BuiltinsAndUtterances(t *testing.T) {
	_, ts := newLexm1TestServer(t)
	lexm1Seed(t, ts)
	if out := lexm1OK(t, ts, http.MethodGet, "/builtins/intents/AMAZON.HelpIntent", "", http.StatusOK); out["signature"] != "AMAZON.HelpIntent" {
		t.Fatalf("GetBuiltinIntent: %v", out)
	}
	if out := lexm1OK(t, ts, http.MethodGet, "/builtins/intents/?signatureContains=stop&locale=en-US", "", http.StatusOK); len(lexm1List(out, "intents")) != 1 {
		t.Fatalf("GetBuiltinIntents: %v", out)
	}
	out := lexm1OK(t, ts, http.MethodGet, "/builtins/slottypes/?locale=en-US&maxResults=2", "", http.StatusOK)
	if len(lexm1List(out, "slotTypes")) != 2 || out["nextToken"] != "2" {
		t.Fatalf("GetBuiltinSlotTypes page: %v", out)
	}
	for _, text := range []string{"order a large pizza", "what is the weather"} {
		for _, user := range []string{"u1", "u2"} {
			lexm1OK(t, ts, http.MethodPost, "/bot/PizzaBot/alias/live/user/"+user+"/text", `{"inputText":"`+text+`"}`, http.StatusOK)
			lexm1OK(t, ts, http.MethodDelete, "/bot/PizzaBot/alias/live/user/"+user+"/session", "", http.StatusOK)
		}
	}
	view := lexm1OK(t, ts, http.MethodGet, "/bots/PizzaBot/utterances?view=aggregation&bot_versions=1&status_type=Missed", "", http.StatusOK)
	lists := lexm1List(view, "utterances")
	got := lexm1List(lists[0].(map[string]any), "utterances")
	if len(got) != 1 || got[0].(map[string]any)["utteranceString"] != "what is the weather" || got[0].(map[string]any)["distinctUsers"] != float64(2) {
		t.Fatalf("missed utterances: %v", view)
	}
	lexm1OK(t, ts, http.MethodDelete, "/bots/PizzaBot/utterances/u1", "", http.StatusNoContent)
	view = lexm1OK(t, ts, http.MethodGet, "/bots/PizzaBot/utterances?view=aggregation&bot_versions=1&status_type=Detected", "", http.StatusOK)
	got = lexm1List(lexm1List(view, "utterances")[0].(map[string]any), "utterances")
	if len(got) != 1 || got[0].(map[string]any)["count"] != float64(1) {
		t.Fatalf("detected after DeleteUtterances: %v", view)
	}
}
