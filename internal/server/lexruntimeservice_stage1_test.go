package server

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

const lexr1Path1 = "/bot/PizzaBot/alias/live/user/"

func TestLexRuntimeV1Stage1TextDialog(t *testing.T) {
	_, ts := newLexm1TestServer(t)
	lexm1Seed(t, ts)

	// An utterance with the slot goes straight to confirmation; "yes" fulfills.
	out := lexm1OK(t, ts, http.MethodPost, lexr1Path1+"ua/text", `{"inputText":"Order a TINY pizza","sessionAttributes":{"k":"v"}}`, http.StatusOK)
	if out["dialogState"] != "ConfirmIntent" || out["message"] != "A small pizza?" || lexm1Map(out, "slots")["Size"] != "small" {
		t.Fatalf("first turn: %v", out)
	}
	if lexm1Map(out, "nluIntentConfidence")["score"] != float64(1) || lexm1Map(out, "sessionAttributes")["k"] != "v" {
		t.Fatalf("confidence or attributes: %v", out)
	}
	out = lexm1OK(t, ts, http.MethodPost, lexr1Path1+"ua/text", `{"inputText":"yes"}`, http.StatusOK)
	if out["dialogState"] != "ReadyForFulfillment" || out["intentName"] != "OrderPizza" {
		t.Fatalf("confirmed: %v", out)
	}

	// Without the slot, the bot elicits it; an unknown value is asked again.
	out = lexm1OK(t, ts, http.MethodPost, lexr1Path1+"ub/text", `{"inputText":"I want pizza"}`, http.StatusOK)
	if out["dialogState"] != "ElicitSlot" || out["slotToElicit"] != "Size" || out["message"] != "What size?" {
		t.Fatalf("elicit: %v", out)
	}
	if out = lexm1OK(t, ts, http.MethodPost, lexr1Path1+"ub/text", `{"inputText":"enormous"}`, http.StatusOK); out["dialogState"] != "ElicitSlot" {
		t.Fatalf("bad value: %v", out)
	}
	if out = lexm1OK(t, ts, http.MethodPost, lexr1Path1+"ub/text", `{"inputText":"large"}`, http.StatusOK); out["dialogState"] != "ConfirmIntent" {
		t.Fatalf("filled: %v", out)
	}
	if out = lexm1OK(t, ts, http.MethodPost, lexr1Path1+"ub/text", `{"inputText":"no"}`, http.StatusOK); out["dialogState"] != "Failed" || out["message"] != "Cancelled." {
		t.Fatalf("denied: %v", out)
	}
	sess := lexm1OK(t, ts, http.MethodGet, lexr1Path1+"ub/session/", "", http.StatusOK)
	recent := lexm1List(sess, "recentIntentSummaryView")
	if len(recent) != 1 || recent[0].(map[string]any)["confirmationStatus"] != "Denied" {
		t.Fatalf("GetSession: %v", sess)
	}

	// Gibberish is clarified once, then aborted (maxAttempts 1).
	if out = lexm1OK(t, ts, http.MethodPost, lexr1Path1+"uc/text", `{"inputText":"weather in paris"}`, http.StatusOK); out["dialogState"] != "ElicitIntent" || out["message"] != "Sorry?" {
		t.Fatalf("clarify: %v", out)
	}
	if out = lexm1OK(t, ts, http.MethodPost, lexr1Path1+"uc/text", `{"inputText":"weather in rome"}`, http.StatusOK); out["dialogState"] != "Failed" || out["message"] != "Bye." {
		t.Fatalf("abort: %v", out)
	}

	// Errors: unknown alias, unbuilt bot, missing session, bad input.
	lexm1Fail(t, ts, http.MethodPost, "/bot/PizzaBot/alias/nope/user/ua/text", `{"inputText":"hi"}`, http.StatusNotFound)
	lexm1OK(t, ts, http.MethodPut, "/bots/DraftBot/versions/$LATEST", lexm1BotBody("OrderPizza", `,"processBehavior":"SAVE"`), http.StatusOK)
	if code := lexm1Fail(t, ts, http.MethodPost, "/bot/DraftBot/alias/$LATEST/user/ua/text", `{"inputText":"hi"}`, http.StatusBadRequest); code != "BadRequestException" {
		t.Fatalf("unbuilt bot: %s", code)
	}
	lexm1Fail(t, ts, http.MethodGet, lexr1Path1+"nobody/session/", "", http.StatusNotFound)
	lexm1Fail(t, ts, http.MethodPost, lexr1Path1+"ua/text", `{"inputText":""}`, http.StatusBadRequest)
	lexm1Fail(t, ts, http.MethodPost, lexr1Path1+"ua/text", `{"inputText":"hi","sessionAttributes":{"k":"`+strings.Repeat("x", lexr1MaxAttrBytes)+`"}}`, http.StatusBadRequest)
	if out := lexm1OK(t, ts, http.MethodDelete, lexr1Path1+"ua/session", "", http.StatusOK); out["sessionId"] == nil {
		t.Fatalf("DeleteSession: %v", out)
	}
}

func TestLexRuntimeV1Stage1ContentAndPutSession(t *testing.T) {
	_, ts := newLexm1TestServer(t)
	lexm1Seed(t, ts)
	post := func(user, ctype, accept string, body []byte, attrs string) *http.Response {
		h := map[string]string{"Content-Type": ctype}
		if accept != "" {
			h["Accept"] = accept
		}
		if attrs != "" {
			h["x-amz-lex-session-attributes"] = base64.StdEncoding.EncodeToString([]byte(attrs))
		}
		return signedRequestWithService(t, http.MethodPost, ts.URL+lexr1Path1+user+"/content", body, h, "lex")
	}
	decode := func(resp *http.Response, name string, into any) {
		raw, err := base64.StdEncoding.DecodeString(resp.Header.Get(name))
		if err != nil || json.Unmarshal(raw, into) != nil {
			t.Fatalf("%s: %q", name, resp.Header.Get(name))
		}
	}

	// text/plain is text; the reply message comes back as the body.
	resp := post("ut", "text/plain; charset=utf-8", "text/plain; charset=utf-8", []byte("I want pizza"), `{"a":"b"}`)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "What size?" || resp.Header.Get("x-amz-lex-dialog-state") != "ElicitSlot" {
		t.Fatalf("text content: %d %q %v", resp.StatusCode, body, resp.Header)
	}
	var attrs map[string]string
	decode(resp, "x-amz-lex-session-attributes", &attrs)
	if attrs["a"] != "b" || resp.Header.Get("x-amz-lex-encoded-input-transcript") != base64.StdEncoding.EncodeToString([]byte("I want pizza")) {
		t.Fatalf("headers: %v", resp.Header)
	}

	// Audio: the slot being elicited takes one of its values; same audio, same value.
	audio := []byte(strings.Repeat("\x01\x02", 400))
	resp = post("ut", "audio/l16; rate=16000; channels=1", "audio/mpeg", audio, "")
	mp3, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var slots map[string]string
	decode(resp, "x-amz-lex-slots", &slots)
	if resp.Header.Get("Content-Type") != "audio/mpeg" || len(mp3) == 0 || mp3[0] != 0xFF || (slots["Size"] != "small" && slots["Size"] != "large") {
		t.Fatalf("audio turn: %v %v", resp.Header, slots)
	}
	// Silence is no speech.
	resp = post("silent", "audio/l16; rate=16000; channels=1", "", make([]byte, 3200), "")
	resp.Body.Close()
	if resp.Header.Get("x-amz-lex-dialog-state") != "ElicitIntent" {
		t.Fatalf("silence: %v", resp.Header)
	}
	for name, c := range map[string]struct {
		ctype, accept string
		status        int
	}{
		"video":           {"video/mp4", "", http.StatusUnsupportedMediaType},
		"bad accept":      {"text/plain", "image/png", http.StatusNotAcceptable},
		"empty text body": {"text/plain", "", http.StatusBadRequest},
	} {
		body := []byte("hi")
		if name == "empty text body" {
			body = []byte(" ")
		}
		resp := post("ue", c.ctype, c.accept, body, "")
		resp.Body.Close()
		if resp.StatusCode != c.status {
			t.Errorf("%s: %d", name, resp.StatusCode)
		}
	}

	// PutSession with Delegate asks for the missing slot; ElicitSlot needs a real slot.
	h := map[string]string{"Accept": "text/plain; charset=utf-8"}
	status, _, hdr := lexm1Do(t, ts, http.MethodPost, lexr1Path1+"up/session", `{"dialogAction":{"type":"Delegate","intentName":"OrderPizza"},"sessionAttributes":{"x":"y"}}`, h)
	if status != http.StatusOK || hdr.Get("x-amz-lex-dialog-state") != "ElicitSlot" || hdr.Get("x-amz-lex-slot-to-elicit") != "Size" {
		t.Fatalf("PutSession Delegate: %d %v", status, hdr)
	}
	lexm1Fail(t, ts, http.MethodPost, lexr1Path1+"up/session", `{"dialogAction":{"type":"ElicitSlot","intentName":"OrderPizza","slotToElicit":"Nope"}}`, http.StatusBadRequest)
	lexm1Fail(t, ts, http.MethodPost, lexr1Path1+"up/session", `{"dialogAction":{"type":"Close"}}`, http.StatusBadRequest)
	lexm1OK(t, ts, http.MethodPost, lexr1Path1+"up/session", `{"dialogAction":{"type":"Close","fulfillmentState":"Fulfilled","intentName":"OrderPizza","slots":{"Size":"large"}}}`, http.StatusOK)
	sess := lexm1OK(t, ts, http.MethodGet, lexr1Path1+"up/session/", "", http.StatusOK)
	if action := lexm1Map(sess, "dialogAction"); action["type"] != "Close" || action["fulfillmentState"] != "Fulfilled" || lexm1Map(sess, "sessionAttributes")["x"] != "y" {
		t.Fatalf("GetSession after Close: %v", sess)
	}
}
