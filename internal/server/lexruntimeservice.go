package server

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// Amazon Lex Runtime Service (V1, CLI lex-runtime), signed "lex". Its paths
// (/bot/{botName}/alias/{botAlias}/user/{userId}/text|content|session) use
// the singular /bot/ prefix, which neither Lex V2 models (/bots/{botId}/...)
// nor Lex V2 runtime (/bots/{id}/botAliases/{id}/botLocales/{id}/sessions/...)
// uses, so the router claims exactly that shape. Conversations run against
// bots built with the V1 models API (lexmodelbuildingservice*.go).

const lexr1MaxAudio = 1 << 20 // about 30 s of 16 kHz 16-bit audio

var lexr1Path = regexp.MustCompile(`^/bot/[^/]+/alias/[^/]+/user/[^/]+/(text|content|session)/?$`)

func (s *Server) handleLexRuntimeV1RESTRouter(w http.ResponseWriter, r *http.Request) bool {
	path := rawRequestPath(r)
	if !lexr1Path.MatchString(path) || !lexm1SignedFor(r, "runtime.lex.") {
		return false
	}
	if ok, status, code, msg, _ := s.validateSigV4WithService(r, "lex"); !ok {
		lexm1WriteError(w, &lexm1Err{status: status, code: code, msg: msg})
		return true
	}
	op, params := lexm1Match(lexr1Operations, r.Method, path)
	if op == nil {
		lexm1WriteError(w, lexm1BadRequest("unsupported method %s for this Lex runtime path", r.Method))
		return true
	}
	var e *lexm1Err
	switch op.Name {
	case "PostText":
		e = s.lexr1PostText(w, r, op, params)
	case "PostContent":
		e = s.lexr1PostContent(w, r, params)
	case "PutSession":
		e = s.lexr1PutSession(w, r, op, params)
	case "GetSession":
		e = s.lexr1GetSession(w, r, op, params)
	case "DeleteSession":
		e = s.lexr1DeleteSession(w, r, op, params)
	}
	if e != nil {
		lexm1WriteError(w, e)
	}
	return true
}

func lexr1WriteJSON(w http.ResponseWriter, shape string, out map[string]any) {
	body, _ := json.Marshal(awsmodels.LexRuntimeModel().Conform(shape, out))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (s *Server) lexr1PostText(w http.ResponseWriter, r *http.Request, op *lexm1Op, params map[string]string) *lexm1Err {
	in, e := lexm1Decode(r, awsmodels.LexRuntimeModel(), op, params)
	if e != nil {
		return e
	}
	attrs, reqAttrs := lexr1StringMap(in["sessionAttributes"]), lexr1StringMap(in["requestAttributes"])
	if e := lexr1CheckAttrs(attrs); e != nil {
		return e
	}
	if e := lexr1CheckAttrs(reqAttrs); e != nil {
		return e
	}
	text := lexm1Str(in, "inputText")
	_, hasCtx := in["activeContexts"]
	out, detected, version, e := s.lexr1Converse(lexm1Str(in, "botName"), lexm1Str(in, "botAlias"), lexm1Str(in, "userId"),
		lexr1Input{text: text, attrs: attrs, setAttrs: in["sessionAttributes"] != nil, contexts: lexm1List(in, "activeContexts"), setContexts: hasCtx})
	if e != nil {
		return e
	}
	s.lexm1.recordUtterance(lexm1Str(in, "botName"), version, lexm1Str(in, "userId"), text, detected)
	lexr1WriteJSON(w, "PostTextResponse", out)
	return nil
}

type lexr1Input struct {
	text        string
	audio       []byte
	isAudio     bool
	attrs       map[string]string
	setAttrs    bool
	contexts    []any
	setContexts bool
}

// lexr1Converse takes a bot snapshot (models lock), then runs the turn under
// the runtime lock. It returns the response, whether an intent or slot value
// was recognized, and the bot version spoken to.
func (s *Server) lexr1Converse(botName, alias, user string, in lexr1Input) (map[string]any, bool, string, *lexm1Err) {
	bot, e := s.lexm1.snapshot(botName, alias)
	if e != nil {
		return nil, false, "", e
	}
	st, now := s.lexr1, time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	sess := st.sessionLocked(lexr1Key(botName, alias, user), bot, now)
	if in.setAttrs {
		sess.attrs = in.attrs
	}
	if in.setContexts {
		sess.setContexts(in.contexts, now)
	}
	text := in.text
	if in.isAudio {
		text = lexr1Audio(bot, sess, in.audio)
	}
	t := bot.turn(sess, text, now)
	out := bot.output(sess, t, text)
	out["inputTranscript"] = text
	return out, t.detected, bot.version, nil
}

// lexr1JSONHeader decodes a base64 JSON request header (a jsonvalue member).
func lexr1JSONHeader(r *http.Request, name string, into any) *lexm1Err {
	v := r.Header.Get(name)
	if v == "" {
		return nil
	}
	if len(v) > 2*lexr1MaxAttrBytes {
		return lexm1BadRequest("%s is too large", name)
	}
	raw, err := base64.StdEncoding.DecodeString(v)
	if err != nil || json.Unmarshal(raw, into) != nil {
		return lexm1BadRequest("%s must be base64-encoded JSON", name)
	}
	return nil
}

func (s *Server) lexr1PostContent(w http.ResponseWriter, r *http.Request, params map[string]string) *lexm1Err {
	if r.ContentLength < 0 || r.ContentLength > lexr1MaxAudio {
		return lexm1BadRequest("request body must declare a Content-Length of at most %d bytes", lexr1MaxAudio)
	}
	ctype := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	in := lexr1Input{}
	switch {
	case ctype == "":
		return lexm1BadRequest("missing required parameter contentType")
	case strings.HasPrefix(ctype, "text/plain"):
	case strings.HasPrefix(ctype, "audio/l16"), strings.HasPrefix(ctype, "audio/x-l16"), strings.HasPrefix(ctype, "audio/lpcm"),
		strings.HasPrefix(ctype, "audio/x-cbr-opus-with-preamble"):
		in.isAudio = true
	default:
		return &lexm1Err{status: http.StatusUnsupportedMediaType, code: "UnsupportedMediaTypeException", msg: "unsupported Content-Type " + ctype}
	}
	accept, ok := lexr1Accept(r.Header.Get("Accept"))
	if !ok {
		return &lexm1Err{status: http.StatusNotAcceptable, code: "NotAcceptableException", msg: "unsupported Accept type"}
	}
	var attrs, reqAttrs map[string]string
	var contexts []any
	for name, into := range map[string]any{"x-amz-lex-session-attributes": &attrs, "x-amz-lex-request-attributes": &reqAttrs, "x-amz-lex-active-contexts": &contexts} {
		if e := lexr1JSONHeader(r, name, into); e != nil {
			return e
		}
	}
	if e := lexr1CheckAttrs(attrs); e != nil {
		return e
	}
	if e := lexr1CheckAttrs(reqAttrs); e != nil {
		return e
	}
	if len(contexts) > 20 {
		return lexm1BadRequest("at most 20 active contexts")
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, lexr1MaxAudio))
	if err != nil {
		return lexm1BadRequest("cannot read the request body")
	}
	if in.isAudio {
		in.audio = body
	} else {
		in.text = strings.TrimSpace(string(body))
		if n := utf8.RuneCountInString(in.text); n < 1 || n > 1024 || !utf8.ValidString(in.text) {
			return lexm1BadRequest("text input must be 1 to 1024 characters of UTF-8")
		}
	}
	in.attrs, in.setAttrs = attrs, attrs != nil
	in.contexts, in.setContexts = contexts, contexts != nil
	out, detected, version, e := s.lexr1Converse(params["botName"], params["botAlias"], params["userId"], in)
	if e != nil {
		return e
	}
	s.lexm1.recordUtterance(params["botName"], version, params["userId"], lexm1Str(out, "inputTranscript"), detected)
	lexr1WriteStream(w, accept, out)
	return nil
}

// lexr1Accept validates the Accept header; "" means no audio is returned.
func lexr1Accept(accept string) (string, bool) {
	a := strings.ToLower(strings.TrimSpace(accept))
	switch {
	case a == "":
		return "", true
	case strings.HasPrefix(a, "text/plain"):
		return "text/plain", true
	case a == "audio/mpeg", a == "audio/*", a == "*/*":
		return "audio/mpeg", true
	case a == "audio/ogg":
		return "audio/ogg", true
	case a == "audio/pcm":
		return "audio/pcm", true
	}
	return "", false
}

// lexr1Speech renders the response message as the Accept type asked for;
// audio is silence of the message's spoken length (Polly's encoders).
func lexr1Speech(accept, message string) []byte {
	ms := min(30000, 300+60*utf8.RuneCountInString(message))
	switch accept {
	case "text/plain":
		return []byte(message)
	case "audio/mpeg":
		return pollyMP3(16000, ms)
	case "audio/ogg":
		return pollyOggOpus(48000, ms)
	case "audio/pcm":
		return make([]byte, 32*ms)
	}
	return nil
}

func lexr1B64JSON(v any) string {
	raw, _ := json.Marshal(v)
	return base64.StdEncoding.EncodeToString(raw)
}

func lexr1Printable(s string) bool {
	for _, r := range s {
		if r < 0x20 || r > 0x7e {
			return false
		}
	}
	return true
}

// lexr1WriteStream answers PostContent and PutSession: everything but the
// audio travels in x-amz-lex-* headers (JSON values base64-encoded).
func lexr1WriteStream(w http.ResponseWriter, accept string, out map[string]any) {
	h := w.Header()
	message := lexm1Str(out, "message")
	if v := lexm1Str(out, "intentName"); v != "" {
		h.Set("x-amz-lex-intent-name", v)
	}
	if v, ok := out["slots"]; ok {
		h.Set("x-amz-lex-slots", lexr1B64JSON(v))
	}
	if v, ok := out["nluIntentConfidence"]; ok {
		h.Set("x-amz-lex-nlu-intent-confidence", lexr1B64JSON(v))
	}
	if v, ok := out["alternativeIntents"]; ok {
		h.Set("x-amz-lex-alternative-intents", lexr1B64JSON(v))
	}
	h.Set("x-amz-lex-session-attributes", lexr1B64JSON(out["sessionAttributes"]))
	h.Set("x-amz-lex-active-contexts", lexr1B64JSON(out["activeContexts"]))
	if message != "" {
		if lexr1Printable(message) {
			h.Set("x-amz-lex-message", message)
		}
		h.Set("x-amz-lex-encoded-message", base64.StdEncoding.EncodeToString([]byte(message)))
		h.Set("x-amz-lex-message-format", lexm1Str(out, "messageFormat"))
	}
	h.Set("x-amz-lex-dialog-state", lexm1Str(out, "dialogState"))
	if v := lexm1Str(out, "slotToElicit"); v != "" {
		h.Set("x-amz-lex-slot-to-elicit", v)
	}
	if transcript, ok := out["inputTranscript"].(string); ok {
		if lexr1Printable(transcript) {
			h.Set("x-amz-lex-input-transcript", transcript)
		}
		h.Set("x-amz-lex-encoded-input-transcript", base64.StdEncoding.EncodeToString([]byte(transcript)))
	}
	if v := lexm1Str(out, "botVersion"); v != "" {
		h.Set("x-amz-lex-bot-version", v)
	}
	h.Set("x-amz-lex-session-id", lexm1Str(out, "sessionId"))
	body := lexr1Speech(accept, message)
	// The reply carries bot text derived from caller input: each branch sets a
	// constant, non-HTML content type immediately before writing the body.
	w.Header().Set("X-Content-Type-Options", "nosniff")
	switch accept {
	case "text/plain":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	case "audio/mpeg":
		w.Header().Set("Content-Type", "audio/mpeg")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	case "audio/ogg":
		w.Header().Set("Content-Type", "audio/ogg")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	case "audio/pcm":
		w.Header().Set("Content-Type", "audio/pcm")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	default:
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}
}

// PutSession sets the session's attributes, contexts, recent intents and
// next dialog action; Delegate lets the bot choose the next step.
func (s *Server) lexr1PutSession(w http.ResponseWriter, r *http.Request, op *lexm1Op, params map[string]string) *lexm1Err {
	in, e := lexm1Decode(r, awsmodels.LexRuntimeModel(), op, params)
	if e != nil {
		return e
	}
	accept, ok := lexr1Accept(lexm1Str(in, "accept"))
	if !ok {
		return &lexm1Err{status: http.StatusNotAcceptable, code: "NotAcceptableException", msg: "unsupported Accept type"}
	}
	attrs := lexr1StringMap(in["sessionAttributes"])
	if e := lexr1CheckAttrs(attrs); e != nil {
		return e
	}
	botName, alias, user := lexm1Str(in, "botName"), lexm1Str(in, "botAlias"), lexm1Str(in, "userId")
	bot, e := s.lexm1.snapshot(botName, alias)
	if e != nil {
		return e
	}
	action := lexm1Map(in, "dialogAction")
	var it *lexr1Intent
	if name := lexm1Str(action, "intentName"); name != "" {
		if it = bot.intent(name); it == nil {
			return lexm1BadRequest("bot %s has no intent %s", botName, name)
		}
	}
	switch lexm1Str(action, "type") {
	case "ElicitSlot", "ConfirmIntent", "Delegate":
		if it == nil {
			return lexm1BadRequest("dialogAction %s needs an intentName", lexm1Str(action, "type"))
		}
	case "Close":
		if lexm1Str(action, "fulfillmentState") == "" {
			return lexm1BadRequest("a Close dialogAction needs a fulfillmentState")
		}
	}
	if lexm1Str(action, "type") == "ElicitSlot" && it.slot(lexm1Str(action, "slotToElicit")) == nil {
		return lexm1BadRequest("intent %s has no slot %q", it.name, lexm1Str(action, "slotToElicit"))
	}
	st, now := s.lexr1, time.Now()
	st.mu.Lock()
	sess := st.sessionLocked(lexr1Key(botName, alias, user), bot, now)
	sess.lastActive = now
	if in["sessionAttributes"] != nil {
		sess.attrs = attrs
	}
	if _, ok := in["activeContexts"]; ok {
		sess.setContexts(lexm1List(in, "activeContexts"), now)
	}
	if recent, ok := in["recentIntentSummaryView"].([]any); ok {
		sess.recent = nil
		for _, item := range recent {
			if m, ok := item.(map[string]any); ok {
				sess.recent = append(sess.recent, m)
			}
		}
	}
	if action != nil {
		bot.applyAction(sess, it, action, now)
	}
	out := bot.output(sess, lexr1Turn{}, "")
	st.mu.Unlock()
	lexr1WriteStream(w, accept, out)
	return nil
}

func (b *lexr1Bot) applyAction(sess *lexr1Session, it *lexr1Intent, action map[string]any, now time.Time) {
	typ := lexm1Str(action, "type")
	sess.message, sess.format, sess.attempts = lexm1Str(action, "message"), lexm1Str(action, "messageFormat"), 0
	if sess.message != "" && sess.format == "" {
		sess.format = "PlainText"
	}
	if it != nil {
		sess.intent, sess.confirmation = it.name, "None"
		slots := map[string]any{}
		for _, slot := range it.slots {
			slots[lexm1Str(slot, "name")] = nil
		}
		for k, v := range lexm1Map(action, "slots") {
			if _, known := slots[k]; known {
				slots[k] = v
			}
		}
		sess.slots = slots
	}
	switch typ {
	case "ElicitIntent":
		sess.intent, sess.slots, sess.state = "", nil, "ElicitIntent"
	case "ElicitSlot":
		sess.state, sess.slotToElicit = "ElicitSlot", lexm1Str(action, "slotToElicit")
	case "ConfirmIntent":
		sess.state = "ConfirmIntent"
	case "Close":
		sess.state = lexm1Str(action, "fulfillmentState")
		sess.remember()
	case "Delegate":
		message := sess.message
		b.proceed(sess, it, now)
		if message != "" {
			sess.message = message
		}
	}
}

func (s *Server) lexr1SessionFor(r *http.Request, op *lexm1Op, params map[string]string) (map[string]any, *lexm1Err) {
	return lexm1Decode(r, awsmodels.LexRuntimeModel(), op, params)
}

func (s *Server) lexr1GetSession(w http.ResponseWriter, r *http.Request, op *lexm1Op, params map[string]string) *lexm1Err {
	in, e := s.lexr1SessionFor(r, op, params)
	if e != nil {
		return e
	}
	st := s.lexr1
	st.mu.Lock()
	sess := st.sessions[lexr1Key(lexm1Str(in, "botName"), lexm1Str(in, "botAlias"), lexm1Str(in, "userId"))]
	if sess == nil {
		st.mu.Unlock()
		return lexm1NotFound("no session for this user")
	}
	recent := []any{}
	for _, item := range sess.recent {
		if label := lexm1Str(in, "checkpointLabelFilter"); label == "" || lexm1Str(item, "checkpointLabel") == label {
			recent = append(recent, item)
		}
	}
	out := map[string]any{"recentIntentSummaryView": recent, "sessionAttributes": lexr1AnyMap(sess.attrs), "sessionId": sess.id,
		"dialogAction": sess.dialogAction(), "activeContexts": sess.contextsOut()}
	st.mu.Unlock()
	lexr1WriteJSON(w, "GetSessionResponse", out)
	return nil
}

func (s *Server) lexr1DeleteSession(w http.ResponseWriter, r *http.Request, op *lexm1Op, params map[string]string) *lexm1Err {
	in, e := s.lexr1SessionFor(r, op, params)
	if e != nil {
		return e
	}
	bot, alias, user := lexm1Str(in, "botName"), lexm1Str(in, "botAlias"), lexm1Str(in, "userId")
	st := s.lexr1
	st.mu.Lock()
	key := lexr1Key(bot, alias, user)
	sess := st.sessions[key]
	if sess == nil {
		st.mu.Unlock()
		return lexm1NotFound("no session for this user")
	}
	delete(st.sessions, key)
	st.mu.Unlock()
	lexr1WriteJSON(w, "DeleteSessionResponse", map[string]any{"botName": bot, "botAlias": alias, "userId": user, "sessionId": sess.id})
	return nil
}
