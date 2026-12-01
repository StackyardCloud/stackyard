package server

import (
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Lex V1 runtime sessions, keyed by bot, alias and user. Every read and
// write happens under lexr1Store.mu; output maps are built fresh there.

const (
	lexr1MaxSessions  = 1000
	lexr1MaxAttrs     = 100
	lexr1MaxAttrBytes = 12 << 10
	lexr1MaxRecent    = 3
)

type lexr1Session struct {
	id, version     string
	attrs           map[string]string
	intent          string
	slots           map[string]any // slot name -> value, nil while unfilled
	state           string
	slotToElicit    string
	confirmation    string
	message, format string
	checkpoint      string
	attempts        int
	recent          []map[string]any
	contexts        []map[string]any // ActiveContext plus "_expires" (epoch)
	lastActive      time.Time
}

type lexr1Store struct {
	mu       sync.Mutex
	sessions map[string]*lexr1Session
}

func newLexRuntimeV1Store() *lexr1Store {
	return &lexr1Store{sessions: map[string]*lexr1Session{}}
}

func lexr1Key(bot, alias, user string) string { return bot + "\x00" + alias + "\x00" + user }

// sessionLocked returns the live session or starts a new one (an idle one
// past the bot's TTL is replaced); at the cap the least recently used goes.
func (st *lexr1Store) sessionLocked(key string, bot *lexr1Bot, now time.Time) *lexr1Session {
	if sess := st.sessions[key]; sess != nil && now.Sub(sess.lastActive) <= bot.ttl {
		return sess
	}
	if len(st.sessions) >= lexr1MaxSessions {
		oldest := ""
		for k, s := range st.sessions {
			if oldest == "" || s.lastActive.Before(st.sessions[oldest].lastActive) {
				oldest = k
			}
		}
		delete(st.sessions, oldest)
	}
	sess := &lexr1Session{id: now.UTC().Format("2006-01-02T15:04:05.000Z") + "-" + uuid.NewString()[:8], version: bot.version,
		attrs: map[string]string{}, state: "ElicitIntent", confirmation: "None", lastActive: now}
	st.sessions[key] = sess
	return sess
}

// lexr1CheckAttrs bounds a session or request attribute map.
func lexr1CheckAttrs(attrs map[string]string) *lexm1Err {
	size := 0
	for k, v := range attrs {
		size += len(k) + len(v)
	}
	if len(attrs) > lexr1MaxAttrs || size > lexr1MaxAttrBytes {
		return lexm1BadRequest("attributes take at most %d entries and %d bytes", lexr1MaxAttrs, lexr1MaxAttrBytes)
	}
	return nil
}

func lexr1StringMap(v any) map[string]string {
	m, _ := v.(map[string]any)
	out := make(map[string]string, len(m))
	for k, item := range m {
		if s, ok := item.(string); ok {
			out[k] = s
		}
	}
	return out
}

func lexr1AnyMap(m map[string]string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// setContexts replaces the active contexts with ones the caller sent.
func (sess *lexr1Session) setContexts(items []any, now time.Time) {
	sess.contexts = nil
	for _, item := range items {
		ctx, ok := item.(map[string]any)
		if !ok {
			continue
		}
		sess.addContext(lexm1Str(ctx, "name"), lexm1Map(ctx, "timeToLive"), lexm1Map(ctx, "parameters"), now)
	}
}

func (sess *lexr1Session) addContext(name string, ttl, params map[string]any, now time.Time) {
	secs, ok := lexm1Int(ttl, "timeToLiveInSeconds")
	if !ok {
		secs = 86400
	}
	turns, ok := lexm1Int(ttl, "turnsToLive")
	if !ok {
		turns = 20
	}
	kept := sess.contexts[:0:0]
	for _, c := range sess.contexts {
		if lexm1Str(c, "name") != name {
			kept = append(kept, c)
		}
	}
	if params == nil {
		params = map[string]any{}
	}
	sess.contexts = append(kept, map[string]any{"name": name, "parameters": params,
		"timeToLive": map[string]any{"timeToLiveInSeconds": float64(secs), "turnsToLive": float64(turns)},
		"_expires":   lexm1Epoch(now.Add(time.Duration(secs) * time.Second))})
}

// ageContexts spends one turn of every context and drops expired ones.
func (sess *lexr1Session) ageContexts(now time.Time) {
	kept := sess.contexts[:0:0]
	for _, c := range sess.contexts {
		ttl := lexm1Map(c, "timeToLive")
		turns, _ := lexm1Int(ttl, "turnsToLive")
		exp, _ := c["_expires"].(float64)
		if turns <= 1 || exp <= lexm1Epoch(now) {
			continue
		}
		next := lexm1Clone(c)
		next["timeToLive"] = map[string]any{"timeToLiveInSeconds": ttl["timeToLiveInSeconds"], "turnsToLive": float64(turns - 1)}
		kept = append(kept, next)
	}
	sess.contexts = kept
}

func (sess *lexr1Session) activeNames() map[string]bool {
	out := map[string]bool{}
	for _, c := range sess.contexts {
		out[lexm1Str(c, "name")] = true
	}
	return out
}

func (sess *lexr1Session) contextsOut() []any {
	out := make([]any, 0, len(sess.contexts))
	for _, c := range sess.contexts {
		out = append(out, map[string]any{"name": c["name"], "timeToLive": c["timeToLive"], "parameters": c["parameters"]})
	}
	return out
}

func (sess *lexr1Session) slotsOut() map[string]any {
	out := make(map[string]any, len(sess.slots))
	for k, v := range sess.slots {
		if v != nil {
			out[k] = v
		}
	}
	return out
}

// dialogActionType maps a dialog state to the dialog action that produced it.
func lexr1ActionType(state string) string {
	switch state {
	case "ElicitSlot", "ConfirmIntent", "ElicitIntent":
		return state
	}
	return "Close"
}

func (sess *lexr1Session) summary() map[string]any {
	out := map[string]any{"intentName": sess.intent, "slots": sess.slotsOut(), "confirmationStatus": sess.confirmation,
		"dialogActionType": lexr1ActionType(sess.state)}
	if sess.checkpoint != "" {
		out["checkpointLabel"] = sess.checkpoint
	}
	switch sess.state {
	case "ElicitSlot":
		out["slotToElicit"] = sess.slotToElicit
	case "Fulfilled", "Failed", "ReadyForFulfillment":
		out["fulfillmentState"] = sess.state
	}
	return out
}

// remember pushes the session's intent onto the recent-intent view.
func (sess *lexr1Session) remember() {
	if sess.intent == "" {
		return
	}
	sess.recent = append([]map[string]any{sess.summary()}, sess.recent...)
	if len(sess.recent) > lexr1MaxRecent {
		sess.recent = sess.recent[:lexr1MaxRecent]
	}
}

func (sess *lexr1Session) dialogAction() map[string]any {
	out := map[string]any{"type": lexr1ActionType(sess.state)}
	if sess.intent != "" {
		out["intentName"] = sess.intent
		out["slots"] = sess.slotsOut()
	}
	if sess.state == "ElicitSlot" {
		out["slotToElicit"] = sess.slotToElicit
	}
	if out["type"] == "Close" {
		out["fulfillmentState"] = sess.state
	}
	if sess.message != "" {
		out["message"] = sess.message
		out["messageFormat"] = sess.format
	}
	return out
}

// lexr1Message renders a prompt or statement: one message as itself, several
// as a Composite JSON document; {Slot} references take the slot's value.
func lexr1Message(prompt map[string]any, slots map[string]any) (string, string) {
	render := func(content string) string {
		return lexm1SlotRef.ReplaceAllStringFunc(content, func(ref string) string {
			for k, v := range slots {
				if s, ok := v.(string); ok && strings.EqualFold(k, ref[1:len(ref)-1]) {
					return s
				}
			}
			return ref
		})
	}
	msgs := lexm1List(prompt, "messages")
	switch len(msgs) {
	case 0:
		return "", ""
	case 1:
		m, _ := msgs[0].(map[string]any)
		return render(lexm1Str(m, "content")), lexm1Str(m, "contentType")
	}
	var parts []any
	for _, item := range msgs {
		m, _ := item.(map[string]any)
		group, _ := lexm1Int(m, "groupNumber")
		parts = append(parts, map[string]any{"type": lexm1Str(m, "contentType"), "group": group, "value": render(lexm1Str(m, "content"))})
	}
	raw, _ := json.Marshal(map[string]any{"messages": parts})
	return string(raw), "Composite"
}
