package server

import (
	"net/http"
	"regexp"
	"strings"
	"time"
)

// Intents, slot types and the built-in catalog.

var lexm1AllLocales = []string{"de-DE", "en-AU", "en-GB", "en-IN", "en-US", "es-419", "es-ES", "es-US", "fr-FR", "fr-CA", "it-IT", "ja-JP", "ko-KR"}

type lexm1Builtin struct {
	signature string
	locales   []string
	slots     []string
}

// ponytail: a representative slice of the built-in catalog, not all of it.
var lexm1BuiltinIntents = []lexm1Builtin{
	{"AMAZON.CancelIntent", lexm1AllLocales, nil},
	{"AMAZON.FallbackIntent", lexm1AllLocales, nil},
	{"AMAZON.HelpIntent", lexm1AllLocales, nil},
	{"AMAZON.KendraSearchIntent", []string{"en-US", "en-GB", "en-AU"}, nil},
	{"AMAZON.NoIntent", lexm1AllLocales, nil},
	{"AMAZON.RepeatIntent", lexm1AllLocales, nil},
	{"AMAZON.StartOverIntent", lexm1AllLocales, nil},
	{"AMAZON.StopIntent", lexm1AllLocales, nil},
	{"AMAZON.YesIntent", lexm1AllLocales, nil},
	{"AMAZON.SearchAction<object@Book>", []string{"en-US"}, []string{"object.name", "object.author.name", "object.type"}},
}

var lexm1BuiltinSlotTypes = []lexm1Builtin{
	{"AMAZON.AlphaNumeric", lexm1AllLocales, nil},
	{"AMAZON.Airport", []string{"en-US"}, nil},
	{"AMAZON.DATE", lexm1AllLocales, nil},
	{"AMAZON.DURATION", lexm1AllLocales, nil},
	{"AMAZON.EmailAddress", lexm1AllLocales, nil},
	{"AMAZON.FirstName", lexm1AllLocales, nil},
	{"AMAZON.LastName", lexm1AllLocales, nil},
	{"AMAZON.NUMBER", lexm1AllLocales, nil},
	{"AMAZON.Percentage", lexm1AllLocales, nil},
	{"AMAZON.PhoneNumber", lexm1AllLocales, nil},
	{"AMAZON.SpeedUnit", lexm1AllLocales, nil},
	{"AMAZON.State", lexm1AllLocales, nil},
	{"AMAZON.StreetName", lexm1AllLocales, nil},
	{"AMAZON.TIME", lexm1AllLocales, nil},
	{"AMAZON.US_CITY", []string{"en-US"}, nil},
	{"AMAZON.US_FIRST_NAME", []string{"en-US"}, nil},
	{"AMAZON.WeightUnit", lexm1AllLocales, nil},
}

func lexm1FindBuiltin(list []lexm1Builtin, signature string) *lexm1Builtin {
	for i := range list {
		if list[i].signature == signature {
			return &list[i]
		}
	}
	return nil
}

var lexm1SlotRef = regexp.MustCompile(`\{([^{}]*)\}`)

// putIntentLocked validates and stores $LATEST of an intent: slot names are
// unique, custom slot types exist at the named version, built-in ones are in
// the catalog, required slots have a prompt, and utterances name only the
// intent's slots.
func (st *lexm1Store) putIntentLocked(in map[string]any, checksum string, now time.Time) (map[string]any, *lexm1Err) {
	name := lexm1Str(in, "name")
	slots := map[string]bool{}
	for _, item := range lexm1List(in, "slots") {
		slot, _ := item.(map[string]any)
		sname, stype, sver := lexm1Str(slot, "name"), lexm1Str(slot, "slotType"), lexm1Str(slot, "slotTypeVersion")
		if slots[strings.ToLower(sname)] {
			return nil, lexm1BadRequest("slot %s is defined twice", sname)
		}
		slots[strings.ToLower(sname)] = true
		if strings.HasPrefix(stype, "AMAZON.") {
			if lexm1FindBuiltin(lexm1BuiltinSlotTypes, stype) == nil {
				return nil, lexm1BadRequest("built-in slot type %s does not exist", stype)
			}
		} else if v := st.slotTypes[stype]; v == nil || sver == "" || v.versions[sver] == nil {
			return nil, lexm1BadRequest("slot type %s version %q does not exist", stype, sver)
		}
		if lexm1Str(slot, "slotConstraint") == "Required" && lexm1Map(slot, "valueElicitationPrompt") == nil {
			return nil, lexm1BadRequest("required slot %s needs a valueElicitationPrompt", sname)
		}
	}
	seen := map[string]bool{}
	for _, item := range lexm1List(in, "sampleUtterances") {
		u, _ := item.(string)
		key := strings.ToLower(strings.TrimSpace(u))
		if seen[key] {
			return nil, lexm1BadRequest("sample utterance %q is listed twice", u)
		}
		seen[key] = true
		for _, m := range lexm1SlotRef.FindAllStringSubmatch(u, -1) {
			if !slots[strings.ToLower(m[1])] {
				return nil, lexm1BadRequest("sample utterance %q names slot {%s}, which the intent does not define", u, m[1])
			}
		}
	}
	if sig := lexm1Str(in, "parentIntentSignature"); sig != "" && lexm1FindBuiltin(lexm1BuiltinIntents, sig) == nil {
		return nil, lexm1BadRequest("built-in intent %s does not exist", sig)
	}
	if fa := lexm1Map(in, "fulfillmentActivity"); lexm1Str(fa, "type") == "CodeHook" && lexm1Map(fa, "codeHook") == nil {
		return nil, lexm1BadRequest("a CodeHook fulfillmentActivity needs a codeHook")
	}
	rec := lexm1Content(in)
	if _, e := st.putLatestLocked(st.intents, lexm1MaxIntents, "intent", name, checksum, rec, now); e != nil {
		return nil, e
	}
	return rec, nil
}

// putSlotTypeLocked validates and stores $LATEST of a slot type.
func (st *lexm1Store) putSlotTypeLocked(in map[string]any, checksum string, now time.Time) (map[string]any, *lexm1Err) {
	seen := map[string]bool{}
	for _, item := range lexm1List(in, "enumerationValues") {
		ev, _ := item.(map[string]any)
		key := strings.ToLower(lexm1Str(ev, "value"))
		if seen[key] {
			return nil, lexm1BadRequest("enumeration value %q is listed twice", lexm1Str(ev, "value"))
		}
		seen[key] = true
	}
	parent := lexm1Str(in, "parentSlotTypeSignature")
	if parent != "" && parent != "AMAZON.AlphaNumeric" {
		return nil, lexm1BadRequest("only AMAZON.AlphaNumeric can be a parent slot type")
	}
	if parent == "" && len(seen) == 0 {
		return nil, lexm1BadRequest("a slot type needs enumerationValues or a parentSlotTypeSignature")
	}
	rec := lexm1Content(in)
	if rec["valueSelectionStrategy"] == nil {
		rec["valueSelectionStrategy"] = "ORIGINAL_VALUE"
	}
	if _, e := st.putLatestLocked(st.slotTypes, lexm1MaxSlotTypes, "slot type", lexm1Str(in, "name"), checksum, rec, now); e != nil {
		return nil, e
	}
	return rec, nil
}

func lexm1WithCreateVersion(st *lexm1Store, kind map[string]*lexm1Versioned, rec, in map[string]any, now time.Time) (map[string]any, *lexm1Err) {
	out := lexm1Clone(rec)
	if lexm1Bool(in, "createVersion") {
		if _, e := newVersionLocked(kind[lexm1Str(in, "name")], "", now); e != nil {
			return nil, e
		}
		out["createVersion"] = true
	}
	return out, nil
}

func (s *Server) lexm1PutIntent(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	st, now := s.lexm1, time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	rec, e := st.putIntentLocked(in, lexm1Str(in, "checksum"), now)
	if e != nil {
		return nil, e
	}
	return lexm1WithCreateVersion(st, st.intents, rec, in, now)
}

func (s *Server) lexm1PutSlotType(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	st, now := s.lexm1, time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	rec, e := st.putSlotTypeLocked(in, lexm1Str(in, "checksum"), now)
	if e != nil {
		return nil, e
	}
	return lexm1WithCreateVersion(st, st.slotTypes, rec, in, now)
}

func lexm1GetVersioned(st *lexm1Store, kind map[string]*lexm1Versioned, what string, in map[string]any) (map[string]any, *lexm1Err) {
	st.mu.Lock()
	defer st.mu.Unlock()
	name, version := lexm1Str(in, "name"), lexm1Str(in, "version")
	if v := kind[name]; v != nil && v.versions[version] != nil {
		return v.versions[version], nil
	}
	return nil, lexm1NotFound("%s %s version %s not found", what, name, version)
}

func (s *Server) lexm1GetIntent(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	return lexm1GetVersioned(s.lexm1, s.lexm1.intents, "intent", in)
}

func (s *Server) lexm1GetSlotType(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	return lexm1GetVersioned(s.lexm1, s.lexm1.slotTypes, "slot type", in)
}

func lexm1ListVersioned(st *lexm1Store, kind map[string]*lexm1Versioned, key, what string, in map[string]any, versions bool) (map[string]any, *lexm1Err) {
	st.mu.Lock()
	defer st.mu.Unlock()
	name := ""
	if versions {
		name = lexm1Str(in, "name")
		if kind[name] == nil {
			return nil, lexm1NotFound("%s %s not found", what, name)
		}
	}
	return lexm1Paged(in, key, st.metadataLocked(kind, name, lexm1Str(in, "nameContains"), false, time.Now()))
}

func (s *Server) lexm1GetIntents(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	return lexm1ListVersioned(s.lexm1, s.lexm1.intents, "intents", "intent", in, false)
}

func (s *Server) lexm1GetIntentVersions(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	return lexm1ListVersioned(s.lexm1, s.lexm1.intents, "intents", "intent", in, true)
}

func (s *Server) lexm1GetSlotTypes(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	return lexm1ListVersioned(s.lexm1, s.lexm1.slotTypes, "slotTypes", "slot type", in, false)
}

func (s *Server) lexm1GetSlotTypeVersions(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	return lexm1ListVersioned(s.lexm1, s.lexm1.slotTypes, "slotTypes", "slot type", in, true)
}

func lexm1CreateVersioned(st *lexm1Store, kind map[string]*lexm1Versioned, what string, in map[string]any) (map[string]any, *lexm1Err) {
	st.mu.Lock()
	defer st.mu.Unlock()
	v := kind[lexm1Str(in, "name")]
	if v == nil {
		return nil, lexm1NotFound("%s %s not found", what, lexm1Str(in, "name"))
	}
	return newVersionLocked(v, lexm1Str(in, "checksum"), time.Now())
}

func (s *Server) lexm1CreateIntentVersion(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	return lexm1CreateVersioned(s.lexm1, s.lexm1.intents, "intent", in)
}

func (s *Server) lexm1CreateSlotTypeVersion(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	return lexm1CreateVersioned(s.lexm1, s.lexm1.slotTypes, "slot type", in)
}

// intentUserLocked finds a bot version that uses intent name (at version,
// or at any version when version is "").
func (st *lexm1Store) intentUserLocked(name, version string) *lexm1Err {
	for _, bot := range lexm1SortedKeys(st.bots) {
		for _, ver := range versionOrder(st.bots[bot]) {
			for _, item := range lexm1List(st.bots[bot].versions[ver], "intents") {
				ref, _ := item.(map[string]any)
				if lexm1Str(ref, "intentName") == name && (version == "" || lexm1Str(ref, "intentVersion") == version) {
					return lexm1InUse("Bot", bot, ver)
				}
			}
		}
	}
	return nil
}

// slotTypeUserLocked finds an intent version whose slots use slot type name.
func (st *lexm1Store) slotTypeUserLocked(name, version string) *lexm1Err {
	for _, intent := range lexm1SortedKeys(st.intents) {
		for _, ver := range versionOrder(st.intents[intent]) {
			for _, item := range lexm1List(st.intents[intent].versions[ver], "slots") {
				slot, _ := item.(map[string]any)
				if lexm1Str(slot, "slotType") == name && (version == "" || lexm1Str(slot, "slotTypeVersion") == version) {
					return lexm1InUse("Intent", intent, ver)
				}
			}
		}
	}
	return nil
}

func lexm1DeleteVersioned(st *lexm1Store, kind map[string]*lexm1Versioned, what string, in map[string]any, user func(name, version string) *lexm1Err, oneVersion bool) *lexm1Err {
	st.mu.Lock()
	defer st.mu.Unlock()
	name, version := lexm1Str(in, "name"), ""
	if oneVersion {
		version = lexm1Str(in, "version")
	}
	v := kind[name]
	if v == nil || (oneVersion && (version == lexm1Latest || v.versions[version] == nil)) {
		return lexm1NotFound("%s %s version %q not found", what, name, version)
	}
	if e := user(name, version); e != nil {
		return e
	}
	if oneVersion {
		delete(v.versions, version)
	} else {
		delete(kind, name)
	}
	return nil
}

func (s *Server) lexm1DeleteIntent(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	return nil, lexm1DeleteVersioned(s.lexm1, s.lexm1.intents, "intent", in, s.lexm1.intentUserLocked, false)
}

func (s *Server) lexm1DeleteIntentVersion(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	return nil, lexm1DeleteVersioned(s.lexm1, s.lexm1.intents, "intent", in, s.lexm1.intentUserLocked, true)
}

func (s *Server) lexm1DeleteSlotType(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	return nil, lexm1DeleteVersioned(s.lexm1, s.lexm1.slotTypes, "slot type", in, s.lexm1.slotTypeUserLocked, false)
}

func (s *Server) lexm1DeleteSlotTypeVersion(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	return nil, lexm1DeleteVersioned(s.lexm1, s.lexm1.slotTypes, "slot type", in, s.lexm1.slotTypeUserLocked, true)
}

func lexm1BuiltinList(list []lexm1Builtin, in map[string]any) []any {
	var out []any
	for _, b := range list {
		if locale := lexm1Str(in, "locale"); locale != "" && !containsString(b.locales, locale) {
			continue
		}
		if lexm1Contains(b.signature, lexm1Str(in, "signatureContains")) {
			out = append(out, map[string]any{"signature": b.signature, "supportedLocales": lexm1StringsAny(b.locales)})
		}
	}
	return out
}

func lexm1StringsAny(items []string) []any {
	out := make([]any, len(items))
	for i, v := range items {
		out[i] = v
	}
	return out
}

func (s *Server) lexm1GetBuiltinIntents(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	return lexm1Paged(in, "intents", lexm1BuiltinList(lexm1BuiltinIntents, in))
}

func (s *Server) lexm1GetBuiltinSlotTypes(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	return lexm1Paged(in, "slotTypes", lexm1BuiltinList(lexm1BuiltinSlotTypes, in))
}

func (s *Server) lexm1GetBuiltinIntent(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	b := lexm1FindBuiltin(lexm1BuiltinIntents, lexm1Str(in, "signature"))
	if b == nil {
		return nil, lexm1NotFound("built-in intent %s not found", lexm1Str(in, "signature"))
	}
	slots := []any{}
	for _, name := range b.slots {
		slots = append(slots, map[string]any{"name": name})
	}
	return map[string]any{"signature": b.signature, "supportedLocales": lexm1StringsAny(b.locales), "slots": slots}, nil
}
