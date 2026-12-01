package server

import (
	"crypto/sha256"
	"encoding/binary"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Lex V1 runtime dialog: deterministic intent matching against the bot's
// sample utterances, slot elicitation in priority order, confirmation and
// fulfillment, all over a snapshot of the bot taken from the models store.

const (
	lexr1MatchWords       = 60  // input words considered when matching
	lexr1DefaultThreshold = 0.5 // when the bot sets no nluIntentConfidenceThreshold
)

// lexr1Bot is a snapshot of one bot version; the records it holds are never
// mutated by the models store (copy-on-write), so it is read without locks.
type lexr1Bot struct {
	name, version string
	rec           map[string]any
	intents       []*lexr1Intent
	threshold     float64
	ttl           time.Duration
}

type lexr1Intent struct {
	name      string
	rec       map[string]any
	slots     []map[string]any          // in elicitation (priority) order
	slotTypes map[string]map[string]any // slot name -> custom slot type record
	samples   [][]string                // tokenized utterances, "{slot}" tokens kept
}

// lexr1Implicit are phrases built-in parent intents answer to.
var lexr1Implicit = map[string][]string{
	"AMAZON.CancelIntent":    {"cancel", "never mind", "forget it"},
	"AMAZON.HelpIntent":      {"help", "help me", "what can you do"},
	"AMAZON.StopIntent":      {"stop", "quit", "exit"},
	"AMAZON.YesIntent":       {"yes", "yeah", "sure"},
	"AMAZON.NoIntent":        {"no", "nope"},
	"AMAZON.RepeatIntent":    {"repeat", "say that again"},
	"AMAZON.StartOverIntent": {"start over", "restart"},
}

// snapshot resolves botAlias ($LATEST or an alias name) to a built bot version.
func (st *lexm1Store) snapshot(botName, botAlias string) (*lexr1Bot, *lexm1Err) {
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now()
	if st.bots[botName] == nil {
		return nil, lexm1NotFound("bot %s not found", botName)
	}
	version := lexm1Latest
	if botAlias != lexm1Latest {
		alias := st.aliases[botName][botAlias]
		if alias == nil {
			return nil, lexm1NotFound("bot %s has no alias %s", botName, botAlias)
		}
		version = lexm1Str(alias, "botVersion")
	}
	rec := st.settleBotLocked(botName, version, now)
	if rec == nil {
		return nil, lexm1NotFound("bot %s has no version %s", botName, version)
	}
	if status := lexm1Str(rec, "status"); status != "READY" && status != "READY_BASIC_TESTING" {
		return nil, lexm1BadRequest("bot %s version %s is not built (status %s)", botName, version, status)
	}
	bot := &lexr1Bot{name: botName, version: version, rec: rec, threshold: lexr1DefaultThreshold, ttl: 300 * time.Second}
	if t, ok := rec["nluIntentConfidenceThreshold"].(float64); ok && t > 0 {
		bot.threshold = t
	}
	if ttl, ok := lexm1Int(rec, "idleSessionTTLInSeconds"); ok && ttl > 0 {
		bot.ttl = time.Duration(ttl) * time.Second
	}
	for _, item := range lexm1List(rec, "intents") {
		ref, _ := item.(map[string]any)
		irec := st.resourceLocked("INTENT", lexm1Str(ref, "intentName"), lexm1Str(ref, "intentVersion"))
		if irec == nil {
			continue
		}
		intent := &lexr1Intent{name: lexm1Str(irec, "name"), rec: irec, slots: lexm1SortedSlots(lexm1List(irec, "slots")), slotTypes: map[string]map[string]any{}}
		for _, slot := range intent.slots {
			if t := st.resourceLocked("SLOT_TYPE", lexm1Str(slot, "slotType"), lexm1Str(slot, "slotTypeVersion")); t != nil {
				intent.slotTypes[lexm1Str(slot, "name")] = t
			}
		}
		for _, item := range lexm1List(irec, "sampleUtterances") {
			if u, ok := item.(string); ok {
				intent.samples = append(intent.samples, lexr1Tokens(u))
			}
		}
		for _, phrase := range lexr1Implicit[lexm1Str(irec, "parentIntentSignature")] {
			intent.samples = append(intent.samples, lexr1Tokens(phrase))
		}
		bot.intents = append(bot.intents, intent)
	}
	sort.Slice(bot.intents, func(i, j int) bool { return bot.intents[i].name < bot.intents[j].name })
	return bot, nil
}

// lexr1Tokens lowercases text and splits it into words; "{Slot}" stays one token.
func lexr1Tokens(text string) []string {
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	inSlot := false
	for _, r := range text {
		switch {
		case r == '{':
			flush()
			inSlot = true
			cur.WriteRune(r)
		case r == '}' && inSlot:
			cur.WriteRune(r)
			inSlot = false
			flush()
		case inSlot:
			cur.WriteRune(r)
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '\'' || r == '.' || r == '@' || r == '-':
			cur.WriteRune(unicode.ToLower(r))
		default:
			flush()
		}
	}
	flush()
	return out
}

func lexr1IsSlot(tok string) bool { return strings.HasPrefix(tok, "{") && strings.HasSuffix(tok, "}") }

// lexr1MatchExact matches an utterance pattern against input words; a slot
// token takes one or more words. It returns the raw slot values.
func lexr1MatchExact(pattern, words []string) (map[string]string, bool) {
	memo := map[[2]int]bool{}
	slots := map[string]string{}
	var match func(i, j int) bool
	match = func(i, j int) bool {
		if i == len(pattern) {
			return j == len(words)
		}
		key := [2]int{i, j}
		if done, seen := memo[key]; seen && !done {
			return false
		}
		ok := false
		if lexr1IsSlot(pattern[i]) {
			for k := j + 1; k <= len(words) && !ok; k++ {
				if match(i+1, k) {
					slots[strings.ToLower(pattern[i][1:len(pattern[i])-1])] = strings.Join(words[j:k], " ")
					ok = true
				}
			}
		} else {
			ok = j < len(words) && pattern[i] == words[j] && match(i+1, j+1)
		}
		memo[key] = ok
		return ok
	}
	if match(0, 0) {
		return slots, true
	}
	return nil, false
}

// lexr1Overlap scores the literal words of an utterance against the input
// (Jaccard similarity).
func lexr1Overlap(pattern, words []string) float64 {
	set := map[string]bool{}
	for _, w := range words {
		set[w] = true
	}
	lit := map[string]bool{}
	for _, t := range pattern {
		if !lexr1IsSlot(t) {
			lit[t] = true
		}
	}
	inter := 0
	for t := range lit {
		if set[t] {
			inter++
		}
	}
	union := len(set) + len(lit) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

type lexr1Candidate struct {
	intent *lexr1Intent
	score  float64
	raw    map[string]string // slot name (lowercase) -> raw value
}

// classify scores every eligible intent; the best exact match scores 1.
func (b *lexr1Bot) classify(text string, active map[string]bool) []lexr1Candidate {
	words := lexr1Tokens(text)
	if len(words) > lexr1MatchWords {
		words = words[:lexr1MatchWords]
	}
	var out []lexr1Candidate
	for _, intent := range b.intents {
		if !lexr1ContextsActive(intent.rec, active) || lexm1Str(intent.rec, "parentIntentSignature") == "AMAZON.FallbackIntent" {
			continue
		}
		best := lexr1Candidate{intent: intent}
		for _, sample := range intent.samples {
			if raw, ok := lexr1MatchExact(sample, words); ok {
				best = lexr1Candidate{intent: intent, score: 1, raw: raw}
				break
			}
			if s := lexr1Overlap(sample, words); s > best.score {
				best.score = s
			}
		}
		best.score = math.Round(best.score*100) / 100
		if best.score > 0 {
			out = append(out, best)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].score > out[j].score })
	return out
}

func lexr1ContextsActive(intent map[string]any, active map[string]bool) bool {
	for _, item := range lexm1List(intent, "inputContexts") {
		ctx, _ := item.(map[string]any)
		if !active[lexm1Str(ctx, "name")] {
			return false
		}
	}
	return true
}

func (b *lexr1Bot) intent(name string) *lexr1Intent {
	for _, intent := range b.intents {
		if intent.name == name {
			return intent
		}
	}
	return nil
}

func (b *lexr1Bot) fallback() *lexr1Intent {
	for _, intent := range b.intents {
		if lexm1Str(intent.rec, "parentIntentSignature") == "AMAZON.FallbackIntent" {
			return intent
		}
	}
	return nil
}

var lexr1Numbers = map[string]string{"zero": "0", "one": "1", "two": "2", "three": "3", "four": "4", "five": "5", "six": "6",
	"seven": "7", "eight": "8", "nine": "9", "ten": "10", "eleven": "11", "twelve": "12", "twenty": "20"}

// resolveSlot turns what the user said into a slot value: custom types match
// values and synonyms (TOP_RESOLUTION returns the value, ORIGINAL_VALUE what
// was said; an AlphaNumeric parent accepts anything), AMAZON.NUMBER takes
// digits or number words, other built-ins take the text as said.
func (it *lexr1Intent) resolveSlot(slot map[string]any, raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	norm := strings.Join(lexr1Tokens(raw), " ")
	if t := it.slotTypes[lexm1Str(slot, "name")]; t != nil {
		for _, item := range lexm1List(t, "enumerationValues") {
			ev, _ := item.(map[string]any)
			names := append([]any{ev["value"]}, lexm1List(ev, "synonyms")...)
			for _, n := range names {
				s, _ := n.(string)
				if strings.Join(lexr1Tokens(s), " ") == norm {
					if lexm1Str(t, "valueSelectionStrategy") == "TOP_RESOLUTION" {
						return lexm1Str(ev, "value"), true
					}
					return raw, true
				}
			}
		}
		return raw, lexm1Str(t, "parentSlotTypeSignature") == "AMAZON.AlphaNumeric"
	}
	if lexm1Str(slot, "slotType") == "AMAZON.NUMBER" {
		if n, err := strconv.ParseFloat(norm, 64); err == nil {
			return strconv.FormatFloat(n, 'f', -1, 64), true
		}
		v, ok := lexr1Numbers[norm]
		return v, ok
	}
	return raw, true
}

// lexr1Audio "transcribes" audio deterministically: silence is no speech;
// otherwise a digest of the audio picks one of the things the bot expects
// to hear next (a slot value, "yes", or a sample utterance).
func lexr1Audio(b *lexr1Bot, sess *lexr1Session, audio []byte) string {
	if len(audio) < 320 || lexr1Silent(audio) {
		return ""
	}
	var options []string
	if intent := b.intent(sess.intent); intent != nil && sess.state == "ElicitSlot" {
		options = intent.slotChoices(sess.slotToElicit)
	} else if sess.state == "ConfirmIntent" {
		options = []string{"yes"}
	} else {
		for _, intent := range b.intents {
			for _, sample := range intent.samples {
				options = append(options, intent.fill(sample))
			}
		}
	}
	if len(options) == 0 {
		return ""
	}
	sum := sha256.Sum256(audio)
	return options[binary.BigEndian.Uint64(sum[:8])%uint64(len(options))]
}

// lexr1Silent reports whether audio is all zero samples.
func lexr1Silent(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// slotChoices lists values a slot accepts, for audio transcription.
func (it *lexr1Intent) slotChoices(slotName string) []string {
	if t := it.slotTypes[slotName]; t != nil {
		var out []string
		for _, item := range lexm1List(t, "enumerationValues") {
			ev, _ := item.(map[string]any)
			out = append(out, lexm1Str(ev, "value"))
		}
		return out
	}
	return []string{"1", "2", "3", "4", "5"}
}

// fill renders a sample utterance with each slot's first choice.
func (it *lexr1Intent) fill(sample []string) string {
	out := make([]string, len(sample))
	for i, tok := range sample {
		out[i] = tok
		if lexr1IsSlot(tok) {
			name := tok[1 : len(tok)-1]
			for _, slot := range it.slots {
				if strings.EqualFold(lexm1Str(slot, "name"), name) {
					if choices := it.slotChoices(lexm1Str(slot, "name")); len(choices) > 0 {
						out[i] = choices[0]
					}
				}
			}
		}
	}
	return strings.Join(out, " ")
}

var lexr1Positive = map[string]bool{"good": true, "great": true, "love": true, "thanks": true, "thank": true, "happy": true, "excellent": true, "awesome": true}
var lexr1Negative = map[string]bool{"bad": true, "terrible": true, "hate": true, "angry": true, "awful": true, "worst": true, "sad": true}

// lexr1Sentiment counts positive and negative words.
func lexr1Sentiment(text string) map[string]any {
	pos, neg := 0, 0
	for _, w := range lexr1Tokens(text) {
		if lexr1Positive[w] {
			pos++
		}
		if lexr1Negative[w] {
			neg++
		}
	}
	label := "NEUTRAL"
	switch {
	case pos > 0 && neg > 0:
		label = "MIXED"
	case pos > 0:
		label = "POSITIVE"
	case neg > 0:
		label = "NEGATIVE"
	}
	total := float64(pos + neg + 1)
	score := "{Positive: " + strconv.FormatFloat(float64(pos)/total, 'f', 2, 64) + ",Negative: " + strconv.FormatFloat(float64(neg)/total, 'f', 2, 64) +
		",Neutral: " + strconv.FormatFloat(1/total, 'f', 2, 64) + ",Mixed: 0.00}"
	return map[string]any{"sentimentLabel": label, "sentimentScore": score}
}

// lexr1Turn is the outcome of one user turn.
type lexr1Turn struct {
	candidates []lexr1Candidate
	detected   bool
}

func (it *lexr1Intent) slot(name string) map[string]any {
	for _, slot := range it.slots {
		if lexm1Str(slot, "name") == name {
			return slot
		}
	}
	return nil
}

// say sets the session's message from a prompt or statement.
func (sess *lexr1Session) say(prompt map[string]any) {
	sess.message, sess.format = lexr1Message(prompt, sess.slots)
}

// turn runs one user turn against the session.
func (b *lexr1Bot) turn(sess *lexr1Session, text string, now time.Time) lexr1Turn {
	sess.ageContexts(now)
	sess.lastActive = now
	switch sess.state {
	case "Fulfilled", "ReadyForFulfillment", "Failed":
		sess.intent, sess.slots, sess.state = "", nil, "ElicitIntent"
	}
	it := b.intent(sess.intent)
	switch {
	case it != nil && sess.state == "ElicitSlot":
		slot := it.slot(sess.slotToElicit)
		if v, ok := it.resolveSlot(slot, text); ok {
			sess.slots = lexr1With(sess.slots, sess.slotToElicit, v)
			sess.attempts = 0
			b.proceed(sess, it, now)
			return lexr1Turn{detected: true}
		}
		b.retry(sess, lexm1Map(slot, "valueElicitationPrompt"))
		return lexr1Turn{}
	case it != nil && sess.state == "ConfirmIntent":
		switch strings.Join(lexr1Tokens(text), " ") {
		case "yes", "yeah", "sure", "yes please", "confirm":
			sess.confirmation = "Confirmed"
			b.fulfill(sess, it, now)
			return lexr1Turn{detected: true}
		case "no", "nope", "cancel", "no thanks":
			sess.confirmation, sess.state = "Denied", "Failed"
			sess.say(lexm1Map(it.rec, "rejectionStatement"))
			sess.remember()
			return lexr1Turn{detected: true}
		}
		b.retry(sess, lexm1Map(it.rec, "confirmationPrompt"))
		return lexr1Turn{}
	}
	cands := b.classify(text, sess.activeNames())
	if len(cands) > 0 && cands[0].score >= b.threshold {
		b.start(sess, cands[0].intent, cands[0].raw, now)
		return lexr1Turn{candidates: cands, detected: true}
	}
	if fb := b.fallback(); fb != nil {
		b.start(sess, fb, nil, now)
		return lexr1Turn{candidates: cands}
	}
	sess.intent, sess.slots = "", nil
	b.retry(sess, lexm1Map(b.rec, "clarificationPrompt"))
	return lexr1Turn{candidates: cands}
}

func lexr1With(slots map[string]any, name string, v any) map[string]any {
	out := make(map[string]any, len(slots)+1)
	for k, val := range slots {
		out[k] = val
	}
	out[name] = v
	return out
}

// retry asks again; past the prompt's maxAttempts the conversation fails
// with the bot's abort statement.
func (b *lexr1Bot) retry(sess *lexr1Session, prompt map[string]any) {
	sess.attempts++
	if max, ok := lexm1Int(prompt, "maxAttempts"); ok && sess.attempts > max {
		sess.attempts = 0
		sess.state = "Failed"
		sess.say(lexm1Map(b.rec, "abortStatement"))
		sess.remember()
		return
	}
	if sess.intent == "" {
		sess.state = "ElicitIntent"
	}
	sess.say(prompt)
}

// start begins an intent with the slot values the utterance carried.
func (b *lexr1Bot) start(sess *lexr1Session, it *lexr1Intent, raw map[string]string, now time.Time) {
	sess.intent, sess.confirmation, sess.attempts = it.name, "None", 0
	sess.slots = map[string]any{}
	for _, slot := range it.slots {
		name := lexm1Str(slot, "name")
		sess.slots[name] = nil
		if v, ok := it.resolveSlot(slot, raw[strings.ToLower(name)]); ok {
			sess.slots[name] = v
		}
	}
	b.proceed(sess, it, now)
}

// proceed elicits the next required slot, then confirms, then fulfills.
func (b *lexr1Bot) proceed(sess *lexr1Session, it *lexr1Intent, now time.Time) {
	for _, slot := range it.slots {
		name := lexm1Str(slot, "name")
		if lexm1Str(slot, "slotConstraint") == "Required" && sess.slots[name] == nil {
			sess.state, sess.slotToElicit = "ElicitSlot", name
			sess.say(lexm1Map(slot, "valueElicitationPrompt"))
			return
		}
	}
	if prompt := lexm1Map(it.rec, "confirmationPrompt"); prompt != nil && sess.confirmation == "None" {
		sess.state = "ConfirmIntent"
		sess.say(prompt)
		return
	}
	b.fulfill(sess, it, now)
}

// fulfill ends the intent: ReturnIntent hands it back ReadyForFulfillment;
// a code hook is treated as fulfilled with the conclusion statement.
// ponytail: code hooks are not invoked; wire Stackyard Lambda in if a test needs it.
func (b *lexr1Bot) fulfill(sess *lexr1Session, it *lexr1Intent, now time.Time) {
	sess.state, sess.message, sess.format = "ReadyForFulfillment", "", ""
	if lexm1Str(lexm1Map(it.rec, "fulfillmentActivity"), "type") == "CodeHook" {
		sess.state = "Fulfilled"
		sess.say(lexm1Map(it.rec, "conclusionStatement"))
	}
	for _, item := range lexm1List(it.rec, "outputContexts") {
		ctx, _ := item.(map[string]any)
		ttl := map[string]any{"timeToLiveInSeconds": ctx["timeToLiveInSeconds"], "turnsToLive": ctx["turnsToLive"]}
		params := map[string]any{}
		for k, v := range sess.slots {
			if s, ok := v.(string); ok {
				params[k] = s
			}
		}
		sess.addContext(lexm1Str(ctx, "name"), ttl, params, now)
	}
	sess.remember()
}

// output shapes a PostText / PostContent response from the session.
func (b *lexr1Bot) output(sess *lexr1Session, t lexr1Turn, text string) map[string]any {
	out := map[string]any{"sessionAttributes": lexr1AnyMap(sess.attrs), "dialogState": sess.state, "sessionId": sess.id,
		"botVersion": b.version, "activeContexts": sess.contextsOut()}
	if sess.intent != "" {
		out["intentName"] = sess.intent
		out["slots"] = sess.slotsOut()
	}
	if sess.message != "" {
		out["message"], out["messageFormat"] = sess.message, sess.format
	}
	if sess.state == "ElicitSlot" {
		out["slotToElicit"] = sess.slotToElicit
	}
	var alternatives []any
	for i, c := range t.candidates {
		if i == 0 && c.intent.name == sess.intent {
			out["nluIntentConfidence"] = map[string]any{"score": c.score}
			continue
		}
		if len(alternatives) < 4 {
			alternatives = append(alternatives, map[string]any{"intentName": c.intent.name, "nluIntentConfidence": map[string]any{"score": c.score}, "slots": map[string]any{}})
		}
	}
	if alternatives != nil {
		out["alternativeIntents"] = alternatives
	}
	if lexm1Bool(b.rec, "detectSentiment") && text != "" {
		out["sentimentResponse"] = lexr1Sentiment(text)
	}
	return out
}
