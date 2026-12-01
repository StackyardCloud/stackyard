package server

import (
	"archive/zip"
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/stackyard/stackyard/internal/awsmodels"
)

// Export, import, migration to Lex V2, utterance statistics and tags.

const (
	lexm1ExportTTL       = 10 * time.Minute
	lexm1MaxZipEntries   = 10
	lexm1MaxZipEntrySize = 1 << 20
)

type lexm1Export struct {
	name, version, resourceType, exportType string
	created, expires                        time.Time
	token                                   string
	zip                                     []byte
}

// resourceLocked returns the record of a BOT, INTENT or SLOT_TYPE version.
func (st *lexm1Store) resourceLocked(resourceType, name, version string) map[string]any {
	kind := map[string]map[string]*lexm1Versioned{"BOT": st.bots, "INTENT": st.intents, "SLOT_TYPE": st.slotTypes}[resourceType]
	if v := kind[name]; v != nil {
		return v.versions[version]
	}
	return nil
}

// lexm1Portable drops dates, status and bookkeeping from a record for export.
func lexm1Portable(rec map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range rec {
		switch {
		case strings.HasPrefix(k, "_"), k == "createdDate", k == "lastUpdatedDate", k == "checksum", k == "status", k == "failureReason":
		default:
			out[k] = v
		}
	}
	return out
}

// exportDocLocked builds the LEX-format document: a bot embeds its intents
// and their custom slot types; an intent embeds its custom slot types.
func (st *lexm1Store) exportDocLocked(resourceType string, rec map[string]any) map[string]any {
	slotTypes := map[string]map[string]any{}
	addSlots := func(intent map[string]any) {
		for _, item := range lexm1List(intent, "slots") {
			slot, _ := item.(map[string]any)
			if t := st.resourceLocked("SLOT_TYPE", lexm1Str(slot, "slotType"), lexm1Str(slot, "slotTypeVersion")); t != nil {
				slotTypes[lexm1Str(t, "name")] = lexm1Portable(t)
			}
		}
	}
	resource := lexm1Portable(rec)
	switch resourceType {
	case "BOT":
		intents := []any{}
		for _, item := range lexm1List(rec, "intents") {
			ref, _ := item.(map[string]any)
			if intent := st.resourceLocked("INTENT", lexm1Str(ref, "intentName"), lexm1Str(ref, "intentVersion")); intent != nil {
				intents = append(intents, lexm1Portable(intent))
				addSlots(intent)
			}
		}
		resource["intents"] = intents
	case "INTENT":
		addSlots(rec)
	}
	if resourceType != "SLOT_TYPE" {
		list := []any{}
		for _, name := range lexm1SortedKeys(slotTypes) {
			list = append(list, slotTypes[name])
		}
		resource["slotTypes"] = list
	}
	return map[string]any{
		"metadata": map[string]any{"schemaVersion": "1.0", "importType": "LEX", "importFormat": "JSON"},
		"resource": resource,
	}
}

// alexaDocLocked builds an Alexa Skills Kit interaction model for a bot.
func (st *lexm1Store) alexaDocLocked(rec map[string]any) map[string]any {
	intents, types := []any{}, map[string]any{}
	for _, item := range lexm1List(rec, "intents") {
		ref, _ := item.(map[string]any)
		intent := st.resourceLocked("INTENT", lexm1Str(ref, "intentName"), lexm1Str(ref, "intentVersion"))
		if intent == nil {
			continue
		}
		slots := []any{}
		for _, s := range lexm1List(intent, "slots") {
			slot, _ := s.(map[string]any)
			slots = append(slots, map[string]any{"name": slot["name"], "type": slot["slotType"]})
			if t := st.resourceLocked("SLOT_TYPE", lexm1Str(slot, "slotType"), lexm1Str(slot, "slotTypeVersion")); t != nil {
				values := []any{}
				for _, ev := range lexm1List(t, "enumerationValues") {
					e, _ := ev.(map[string]any)
					values = append(values, map[string]any{"name": map[string]any{"value": e["value"], "synonyms": e["synonyms"]}})
				}
				types[lexm1Str(t, "name")] = map[string]any{"name": t["name"], "values": values}
			}
		}
		intents = append(intents, map[string]any{"name": intent["name"], "slots": slots, "samples": intent["sampleUtterances"]})
	}
	typeList := []any{}
	for _, name := range lexm1SortedKeys(types) {
		typeList = append(typeList, types[name])
	}
	return map[string]any{"interactionModel": map[string]any{"languageModel": map[string]any{
		"invocationName": strings.ToLower(lexm1Str(rec, "name")), "intents": intents, "types": typeList,
	}}}
}

func lexm1Zip(file string, doc map[string]any) []byte {
	raw, _ := json.MarshalIndent(doc, "", "  ")
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	if f, err := zw.Create(file); err == nil {
		_, _ = f.Write(raw)
	}
	_ = zw.Close()
	return buf.Bytes()
}

func lexm1Token() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// GetExport starts an export on first call (IN_PROGRESS); once the store
// delay has passed it is READY with a ten-minute download URL on Stackyard.
func (s *Server) lexm1GetExport(r *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	st, now := s.lexm1, time.Now()
	name, version := lexm1Str(in, "name"), lexm1Str(in, "version")
	rt, et := lexm1Str(in, "resourceType"), lexm1Str(in, "exportType")
	if et == "ALEXA_SKILLS_KIT" && rt != "BOT" {
		return nil, lexm1BadRequest("only bots can be exported in ALEXA_SKILLS_KIT format")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	rec := st.resourceLocked(rt, name, version)
	if rec == nil {
		return nil, lexm1NotFound("%s %s version %s not found", rt, name, version)
	}
	key := strings.Join([]string{rt, name, version, et}, "\x00")
	exp := st.exports[key]
	if exp == nil || (exp.zip != nil && now.After(exp.expires)) {
		st.pruneExportsLocked(now)
		exp = &lexm1Export{name: name, version: version, resourceType: rt, exportType: et, created: now}
		st.exports[key] = exp
	}
	out := map[string]any{"name": name, "version": version, "resourceType": rt, "exportType": et, "exportStatus": "IN_PROGRESS"}
	if now.Before(exp.created.Add(st.delay)) {
		return out, nil
	}
	if exp.zip == nil {
		if et == "ALEXA_SKILLS_KIT" {
			exp.zip = lexm1Zip(name+"_AlexaSkill.json", st.alexaDocLocked(rec))
		} else {
			exp.zip = lexm1Zip(name+"_Export.json", st.exportDocLocked(rt, rec))
		}
		exp.token, exp.expires = lexm1Token(), now.Add(lexm1ExportTTL)
		st.downloads[exp.token] = exp
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	out["exportStatus"] = "READY"
	out["url"] = scheme + "://" + r.Host + lexm1ExportPath + exp.token
	return out, nil
}

// pruneExportsLocked drops expired exports and, at the cap, the oldest one.
func (st *lexm1Store) pruneExportsLocked(now time.Time) {
	var oldest string
	for key, exp := range st.exports {
		if exp.zip != nil && now.After(exp.expires) {
			delete(st.downloads, exp.token)
			delete(st.exports, key)
			continue
		}
		if oldest == "" || exp.created.Before(st.exports[oldest].created) {
			oldest = key
		}
	}
	if len(st.exports) >= lexm1MaxExports && oldest != "" {
		delete(st.downloads, st.exports[oldest].token)
		delete(st.exports, oldest)
	}
}

// handleLexModelsV1Export serves an export zip; the token is the credential.
func (s *Server) handleLexModelsV1Export(w http.ResponseWriter, r *http.Request) {
	st := s.lexm1
	st.mu.Lock()
	exp := st.downloads[r.PathValue("token")]
	var data []byte
	if exp != nil && time.Now().Before(exp.expires) {
		data = exp.zip
	}
	st.mu.Unlock()
	if data == nil {
		http.Error(w, "export not found or expired", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", "attachment")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// lexm1ReadImport opens the import zip and decodes its one JSON document,
// bounding entries and their uncompressed size.
func lexm1ReadImport(payload string) (map[string]any, string) {
	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return nil, "payload is not base64"
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, "payload is not a zip archive"
	}
	if len(zr.File) == 0 || len(zr.File) > lexm1MaxZipEntries {
		return nil, "the archive must hold 1 to 10 entries"
	}
	for _, f := range zr.File {
		if !strings.HasSuffix(strings.ToLower(f.Name), ".json") {
			continue
		}
		if f.UncompressedSize64 > lexm1MaxZipEntrySize {
			return nil, "the JSON document is larger than 1 MiB"
		}
		rc, err := f.Open()
		if err != nil {
			return nil, "the JSON document cannot be read"
		}
		raw, err := io.ReadAll(io.LimitReader(rc, lexm1MaxZipEntrySize+1))
		_ = rc.Close()
		if err != nil || len(raw) > lexm1MaxZipEntrySize {
			return nil, "the JSON document is larger than 1 MiB"
		}
		doc := map[string]any{}
		if json.Unmarshal(raw, &doc) != nil {
			return nil, "the JSON document is malformed"
		}
		return doc, ""
	}
	return nil, "the archive holds no JSON document"
}

// lexm1ImportPlan is the resources an import creates, as Put* inputs.
type lexm1ImportPlan struct {
	slotTypes, intents []map[string]any
	bot                map[string]any
	name               string
}

// lexm1PlanImport turns an export document into validated Put* inputs.
func lexm1PlanImport(doc map[string]any, resourceType string) (*lexm1ImportPlan, []string) {
	model := awsmodels.LexModelsModel()
	meta, resource := lexm1Map(doc, "metadata"), lexm1Map(doc, "resource")
	if lexm1Str(meta, "importType") != "LEX" || resource == nil {
		return nil, []string{"the document is not a LEX-format export"}
	}
	plan := &lexm1ImportPlan{name: lexm1Str(resource, "name")}
	var problems []string
	conform := func(shape string, rec map[string]any) map[string]any {
		in, _ := model.Conform(shape, rec).(map[string]any)
		if in == nil {
			in = map[string]any{}
		}
		for _, k := range []string{"checksum", "createVersion", "processBehavior", "tags"} {
			delete(in, k)
		}
		in["name"] = rec["name"]
		for _, p := range model.Validate(shape, in) {
			problems = append(problems, lexm1Str(rec, "name")+": "+p)
		}
		return in
	}
	custom := map[string]bool{}
	slotSources := lexm1List(resource, "slotTypes")
	if resourceType == "SLOT_TYPE" {
		slotSources = []any{resource}
	}
	for _, item := range slotSources {
		rec, _ := item.(map[string]any)
		custom[lexm1Str(rec, "name")] = true
		plan.slotTypes = append(plan.slotTypes, conform("PutSlotTypeRequest", rec))
	}
	intentSources := lexm1List(resource, "intents")
	if resourceType == "INTENT" {
		intentSources = []any{resource}
	}
	var refs []any
	for _, item := range intentSources {
		rec, _ := item.(map[string]any)
		in := conform("PutIntentRequest", rec)
		slots := []any{}
		for _, item := range lexm1List(in, "slots") {
			src, ok := item.(map[string]any)
			if !ok {
				continue
			}
			slot := lexm1Clone(src)
			if custom[lexm1Str(slot, "slotType")] {
				slot["slotTypeVersion"] = lexm1Latest
			}
			slots = append(slots, slot)
		}
		if len(slots) > 0 {
			in["slots"] = slots
		}
		plan.intents = append(plan.intents, in)
		refs = append(refs, map[string]any{"intentName": in["name"], "intentVersion": lexm1Latest})
	}
	if resourceType == "BOT" {
		bot := lexm1Clone(resource)
		bot["intents"] = refs
		delete(bot, "slotTypes")
		plan.bot = conform("PutBotRequest", bot)
	}
	if plan.name == "" {
		problems = append(problems, "the resource has no name")
	}
	return plan, problems
}

// applyImportLocked checks conflicts, then stores every planned resource.
func (st *lexm1Store) applyImportLocked(plan *lexm1ImportPlan, overwrite bool, tags []any, now time.Time) []string {
	checksum := func(kind map[string]*lexm1Versioned, name string) (string, bool) {
		if v := kind[name]; v != nil {
			return lexm1Str(v.versions[lexm1Latest], "checksum"), true
		}
		return "", false
	}
	type step struct {
		kind map[string]*lexm1Versioned
		what string
		in   map[string]any
	}
	var steps []step
	for _, in := range plan.slotTypes {
		steps = append(steps, step{st.slotTypes, "slot type", in})
	}
	for _, in := range plan.intents {
		steps = append(steps, step{st.intents, "intent", in})
	}
	if plan.bot != nil {
		steps = append(steps, step{st.bots, "bot", plan.bot})
	}
	for _, s := range steps {
		if _, exists := checksum(s.kind, lexm1Str(s.in, "name")); exists && !overwrite {
			return []string{"a " + s.what + " named " + lexm1Str(s.in, "name") + " already exists"}
		}
	}
	botCreated := plan.bot != nil && st.bots[lexm1Str(plan.bot, "name")] == nil
	for _, s := range steps {
		sum, _ := checksum(s.kind, lexm1Str(s.in, "name"))
		var e *lexm1Err
		switch s.what {
		case "slot type":
			_, e = st.putSlotTypeLocked(s.in, sum, now)
		case "intent":
			_, e = st.putIntentLocked(s.in, sum, now)
		default:
			_, e = st.putBotLocked(s.in, sum, now)
		}
		if e != nil {
			return []string{s.what + " " + lexm1Str(s.in, "name") + ": " + e.msg}
		}
	}
	if botCreated {
		if e := st.tagsOnCreateLocked(lexm1BotArn(lexm1Str(plan.bot, "name")), tags); e != nil {
			return []string{e.msg}
		}
	}
	return nil
}

func (s *Server) lexm1StartImport(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	st, now := s.lexm1, time.Now()
	rt := lexm1Str(in, "resourceType")
	if len(lexm1List(in, "tags")) > 0 && rt != "BOT" {
		return nil, lexm1BadRequest("tags can only be given when importing a bot")
	}
	doc, problem := lexm1ReadImport(lexm1Str(in, "payload"))
	var plan *lexm1ImportPlan
	var failures []string
	if problem != "" {
		failures = []string{problem}
	} else {
		plan, failures = lexm1PlanImport(doc, rt)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.imports) >= lexm1MaxImports {
		return nil, lexm1Limit("at most %d imports are kept", lexm1MaxImports)
	}
	if len(failures) == 0 {
		failures = st.applyImportLocked(plan, lexm1Str(in, "mergeStrategy") == "OVERWRITE_LATEST", lexm1List(in, "tags"), now)
	}
	rec := map[string]any{"importId": uuid.NewString(), "resourceType": rt, "mergeStrategy": in["mergeStrategy"],
		"createdDate": lexm1Epoch(now), "tags": in["tags"], "_done": lexm1Epoch(now.Add(st.delay))}
	if plan != nil {
		rec["name"] = plan.name
	}
	if len(failures) > 0 {
		rec["_failures"] = lexm1StringsAny(failures)
	}
	st.imports[lexm1Str(rec, "importId")] = rec
	out := lexm1Clone(rec)
	out["importStatus"] = "IN_PROGRESS"
	return out, nil
}

func (s *Server) lexm1GetImport(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	st := s.lexm1
	st.mu.Lock()
	defer st.mu.Unlock()
	rec := st.imports[lexm1Str(in, "importId")]
	if rec == nil {
		return nil, lexm1NotFound("import %s not found", lexm1Str(in, "importId"))
	}
	out := lexm1Clone(rec)
	done, _ := rec["_done"].(float64)
	switch {
	case lexm1Epoch(time.Now()) < done:
		out["importStatus"] = "IN_PROGRESS"
	case rec["_failures"] != nil:
		out["importStatus"] = "FAILED"
		out["failureReason"] = rec["_failures"]
	default:
		out["importStatus"] = "COMPLETE"
	}
	return out, nil
}

// StartMigration copies a V1 bot version into the Lex V2 store: the V2 bot
// (new, or found by name for UPDATE_EXISTING), its locale, and one intent
// per V1 intent with its sample utterances and slots. Lex V2 is called with
// the V1 lock released.
func (s *Server) lexm1StartMigration(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	st, now := s.lexm1, time.Now()
	botName, version := lexm1Str(in, "v1BotName"), lexm1Str(in, "v1BotVersion")
	st.mu.Lock()
	bot := st.settleBotLocked(botName, version, now)
	var intents []map[string]any
	for _, item := range lexm1List(bot, "intents") {
		ref, _ := item.(map[string]any)
		if intent := st.resourceLocked("INTENT", lexm1Str(ref, "intentName"), lexm1Str(ref, "intentVersion")); intent != nil {
			intents = append(intents, intent)
		}
	}
	full := len(st.migrations) >= lexm1MaxMigrations
	st.mu.Unlock()
	if bot == nil {
		return nil, lexm1NotFound("bot %s version %s not found", botName, version)
	}
	if full {
		return nil, lexm1Limit("at most %d migrations are kept", lexm1MaxMigrations)
	}
	v2BotID, alerts, e := s.lexm1MigrateToV2(in, bot, intents)
	if e != nil {
		return nil, e
	}
	rec := map[string]any{"migrationId": strings.ToUpper(lexm1Token()[:10]), "v1BotName": botName, "v1BotVersion": version,
		"v1BotLocale": bot["locale"], "v2BotId": v2BotID, "v2BotRole": in["v2BotRole"], "migrationStrategy": in["migrationStrategy"],
		"migrationTimestamp": lexm1Epoch(now), "alerts": alerts, "_done": lexm1Epoch(now.Add(st.delay))}
	st.mu.Lock()
	st.migrations[lexm1Str(rec, "migrationId")] = rec
	st.mu.Unlock()
	return rec, nil
}

func (s *Server) lexm1MigrateToV2(in, bot map[string]any, intents []map[string]any) (string, []any, *lexm1Err) {
	v2Name := lexm1Str(in, "v2BotName")
	existing := ""
	listed := s.lexv2.Handle("ListBots", map[string]any{}, nil, nil)
	for _, item := range lexm1List(listed, "botSummaries") {
		if summary, _ := item.(map[string]any); lexm1Str(summary, "botName") == v2Name {
			existing = lexm1Str(summary, "botId")
		}
	}
	botID := existing
	switch lexm1Str(in, "migrationStrategy") {
	case "CREATE_NEW":
		if existing != "" {
			return "", nil, lexm1BadRequest("a Lex V2 bot named %s already exists; use UPDATE_EXISTING", v2Name)
		}
		ttl, ok := lexm1Int(bot, "idleSessionTTLInSeconds")
		if !ok {
			ttl = 300
		}
		created := s.lexv2.Handle("CreateBot", map[string]any{"botName": v2Name, "roleArn": in["v2BotRole"],
			"dataPrivacy": map[string]any{"childDirected": lexm1Bool(bot, "childDirected")}, "idleSessionTTLInSeconds": float64(ttl),
			"description": "Migrated from Lex V1 bot " + lexm1Str(bot, "name")}, nil, nil)
		botID = lexm1Str(created, "botId")
	default:
		if existing == "" {
			return "", nil, lexm1NotFound("no Lex V2 bot named %s exists to update", v2Name)
		}
	}
	locale := strings.ReplaceAll(lexm1Str(bot, "locale"), "-", "_")
	common := map[string]any{"botId": botID, "botVersion": "DRAFT", "localeId": locale}
	loc := lexm1Clone(common)
	if t, ok := bot["nluIntentConfidenceThreshold"].(float64); ok {
		loc["nluIntentConfidenceThreshold"] = t
	}
	s.lexv2.Handle("CreateBotLocale", loc, nil, nil)
	alerts := []any{}
	for _, intent := range intents {
		req := lexm1Clone(common)
		req["intentName"] = intent["name"]
		samples := []any{}
		for _, u := range lexm1List(intent, "sampleUtterances") {
			samples = append(samples, map[string]any{"utterance": u})
		}
		req["sampleUtterances"] = samples
		created := s.lexv2.Handle("CreateIntent", req, nil, nil)
		intentID := lexm1Str(created, "intentId")
		for _, item := range lexm1SortedSlots(lexm1List(intent, "slots")) {
			slot := lexm1Clone(common)
			slot["intentId"] = intentID
			slot["slotName"] = item["name"]
			prompt := lexm1FirstMessage(lexm1Map(item, "valueElicitationPrompt"))
			slot["valueElicitationSetting"] = map[string]any{"slotConstraint": item["slotConstraint"], "promptSpecification": map[string]any{
				"maxRetries": float64(2), "messageGroups": []any{map[string]any{"message": map[string]any{"plainTextMessage": map[string]any{"value": prompt}}}}}}
			s.lexv2.Handle("CreateSlot", slot, nil, nil)
		}
		if intent["dialogCodeHook"] != nil || lexm1Str(lexm1Map(intent, "fulfillmentActivity"), "type") == "CodeHook" {
			alerts = append(alerts, map[string]any{"type": "WARN", "message": "Code hooks are not migrated",
				"details":       []any{"Intent " + lexm1Str(intent, "name") + " uses a Lambda code hook; attach a Lambda function to the V2 bot alias."},
				"referenceURLs": []any{}})
		}
	}
	return botID, alerts, nil
}

// lexm1SortedSlots orders slots by priority (then name).
func lexm1SortedSlots(slots []any) []map[string]any {
	out := make([]map[string]any, 0, len(slots))
	for _, item := range slots {
		if slot, ok := item.(map[string]any); ok {
			out = append(out, slot)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		pi, oki := lexm1Int(out[i], "priority")
		pj, okj := lexm1Int(out[j], "priority")
		if oki != okj {
			return oki
		}
		if pi != pj {
			return pi < pj
		}
		return lexm1Str(out[i], "name") < lexm1Str(out[j], "name")
	})
	return out
}

// lexm1FirstMessage returns the content of a prompt's or statement's first message.
func lexm1FirstMessage(prompt map[string]any) string {
	for _, item := range lexm1List(prompt, "messages") {
		if m, ok := item.(map[string]any); ok {
			return lexm1Str(m, "content")
		}
	}
	return ""
}

func lexm1MigrationOut(rec map[string]any, now time.Time) map[string]any {
	out := lexm1Clone(rec)
	out["migrationStatus"] = "COMPLETED"
	if done, _ := rec["_done"].(float64); lexm1Epoch(now) < done {
		out["migrationStatus"] = "IN_PROGRESS"
	}
	return out
}

func (s *Server) lexm1GetMigration(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	st := s.lexm1
	st.mu.Lock()
	defer st.mu.Unlock()
	rec := st.migrations[lexm1Str(in, "migrationId")]
	if rec == nil {
		return nil, lexm1NotFound("migration %s not found", lexm1Str(in, "migrationId"))
	}
	return lexm1MigrationOut(rec, time.Now()), nil
}

func (s *Server) lexm1GetMigrations(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	st, now := s.lexm1, time.Now()
	st.mu.Lock()
	var items []map[string]any
	for _, rec := range st.migrations {
		out := lexm1MigrationOut(rec, now)
		if !lexm1Contains(lexm1Str(out, "v1BotName"), lexm1Str(in, "v1BotNameContains")) {
			continue
		}
		if want := lexm1Str(in, "migrationStatusEquals"); want != "" && lexm1Str(out, "migrationStatus") != want {
			continue
		}
		items = append(items, out)
	}
	st.mu.Unlock()
	byName := lexm1Str(in, "sortByAttribute") == "V1_BOT_NAME"
	desc := lexm1Str(in, "sortByOrder") != "ASCENDING"
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if desc {
			a, b = b, a
		}
		if byName && lexm1Str(a, "v1BotName") != lexm1Str(b, "v1BotName") {
			return lexm1Str(a, "v1BotName") < lexm1Str(b, "v1BotName")
		}
		ta, _ := a["migrationTimestamp"].(float64)
		tb, _ := b["migrationTimestamp"].(float64)
		if ta != tb {
			return ta < tb
		}
		return lexm1Str(a, "migrationId") < lexm1Str(b, "migrationId")
	})
	list := make([]any, len(items))
	for i, item := range items {
		list[i] = item
	}
	return lexm1Paged(in, "migrationSummaries", list)
}

// recordUtterance keeps what a runtime user said, for GetUtterancesView.
func (st *lexm1Store) recordUtterance(bot, version, user, text string, detected bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.utterances) >= lexm1MaxUtterances {
		st.utterances = append([]lexm1Utterance{}, st.utterances[len(st.utterances)-lexm1MaxUtterances+1:]...)
	}
	st.utterances = append(st.utterances, lexm1Utterance{bot: bot, version: version, user: user, text: text, detected: detected, at: time.Now()})
}

// dropUtterancesLocked removes a bot's utterances (one user's when user != "").
func (st *lexm1Store) dropUtterancesLocked(bot, user string) {
	kept := st.utterances[:0:0]
	for _, u := range st.utterances {
		if u.bot != bot || (user != "" && u.user != user) {
			kept = append(kept, u)
		}
	}
	st.utterances = kept
}

func (s *Server) lexm1GetUtterancesView(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	st, bot := s.lexm1, lexm1Str(in, "botName")
	detected := lexm1Str(in, "statusType") == "Detected"
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.bots[bot] == nil {
		return nil, lexm1BadRequest("bot %s not found", bot)
	}
	lists := []any{}
	for _, item := range lexm1List(in, "botVersions") {
		version, _ := item.(string)
		type agg struct {
			count       int
			users       map[string]bool
			first, last time.Time
		}
		stats := map[string]*agg{}
		for _, u := range st.utterances {
			if u.bot != bot || u.version != version || u.detected != detected {
				continue
			}
			a := stats[u.text]
			if a == nil {
				a = &agg{users: map[string]bool{}, first: u.at}
				stats[u.text] = a
			}
			a.count++
			a.users[u.user] = true
			a.last = u.at
		}
		utterances := []any{}
		for _, text := range lexm1SortedKeys(stats) {
			a := stats[text]
			utterances = append(utterances, map[string]any{"utteranceString": text, "count": float64(a.count),
				"distinctUsers": float64(len(a.users)), "firstUtteredDate": lexm1Epoch(a.first), "lastUtteredDate": lexm1Epoch(a.last)})
		}
		lists = append(lists, map[string]any{"botVersion": version, "utterances": utterances})
	}
	return map[string]any{"botName": bot, "utterances": lists}, nil
}

func (s *Server) lexm1DeleteUtterances(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	st, bot := s.lexm1, lexm1Str(in, "botName")
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.bots[bot] == nil {
		return nil, lexm1NotFound("bot %s not found", bot)
	}
	st.dropUtterancesLocked(bot, lexm1Str(in, "userId"))
	return nil, nil
}

// taggedLocked reports whether a V1 ARN names an existing bot, alias or channel.
func (st *lexm1Store) taggedLocked(arn string) bool {
	parts := strings.Split(arn, ":")
	if len(parts) < 7 {
		return false
	}
	switch {
	case parts[5] == "bot" && len(parts) == 7:
		return st.bots[parts[6]] != nil
	case parts[5] == "bot" && len(parts) == 8:
		return st.aliases[parts[6]][parts[7]] != nil
	case parts[5] == "bot-channel" && len(parts) == 9:
		return st.channels[[2]string{parts[6], parts[7]}][parts[8]] != nil
	}
	return false
}

func (s *Server) lexm1TagResource(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	st, arn := s.lexm1, lexm1Str(in, "resourceArn")
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.taggedLocked(arn) {
		return nil, lexm1NotFound("resource %s not found", arn)
	}
	merged, e := lexm1MergeTags(st.tags[arn], lexm1List(in, "tags"))
	if e != nil {
		return nil, e
	}
	st.tags[arn] = merged
	return nil, nil
}

func (s *Server) lexm1UntagResource(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	st, arn := s.lexm1, lexm1Str(in, "resourceArn")
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.taggedLocked(arn) {
		return nil, lexm1NotFound("resource %s not found", arn)
	}
	kept := map[string]string{}
	drop := lcoreStrings(lexm1List(in, "tagKeys"))
	for k, v := range st.tags[arn] {
		if !containsString(drop, k) {
			kept[k] = v
		}
	}
	st.tags[arn] = kept
	return nil, nil
}

func (s *Server) lexm1ListTags(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	st, arn := s.lexm1, lexm1Str(in, "resourceArn")
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.taggedLocked(arn) {
		return nil, lexm1NotFound("resource %s not found", arn)
	}
	return map[string]any{"tags": lexm1TagList(st.tags[arn])}, nil
}
