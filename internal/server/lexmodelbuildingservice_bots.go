package server

import (
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"sort"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// Bots, bot aliases and bot channel associations.

// putBotLocked validates and stores $LATEST of a bot. With BUILD (the
// default) the bot is BUILDING until the store delay passes, then READY; a
// bot without intents fails to build. SAVE leaves it NOT_BUILT.
func (st *lexm1Store) putBotLocked(in map[string]any, checksum string, now time.Time) (map[string]any, *lexm1Err) {
	name := lexm1Str(in, "name")
	seen := map[string]bool{}
	for _, item := range lexm1List(in, "intents") {
		ref, _ := item.(map[string]any)
		iname, iver := lexm1Str(ref, "intentName"), lexm1Str(ref, "intentVersion")
		if seen[iname] {
			return nil, lexm1BadRequest("intent %s is listed twice", iname)
		}
		seen[iname] = true
		if v := st.intents[iname]; v == nil || v.versions[iver] == nil {
			return nil, lexm1BadRequest("intent %s version %s does not exist", iname, iver)
		}
	}
	rec := lexm1Content(in)
	switch {
	case lexm1Str(in, "processBehavior") == "SAVE":
		rec["status"] = "NOT_BUILT"
	case len(seen) == 0:
		rec["status"] = "FAILED"
		rec["failureReason"] = "the bot must contain at least one intent to be built"
	default:
		rec["status"] = "BUILDING"
		rec["_readyAt"] = lexm1Epoch(now.Add(st.delay))
	}
	if _, e := st.putLatestLocked(st.bots, lexm1MaxBots, "bot", name, checksum, rec, now); e != nil {
		return nil, e
	}
	return rec, nil
}

func (s *Server) lexm1PutBot(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	st, now, name := s.lexm1, time.Now(), lexm1Str(in, "name")
	st.mu.Lock()
	defer st.mu.Unlock()
	created := st.bots[name] == nil
	rec, e := st.putBotLocked(in, lexm1Str(in, "checksum"), now)
	if e != nil {
		return nil, e
	}
	out := lexm1Clone(rec)
	if created {
		// Tags can only be set when the bot is created.
		if e := st.tagsOnCreateLocked(lexm1BotArn(name), lexm1List(in, "tags")); e != nil {
			delete(st.bots, name)
			return nil, e
		}
		out["tags"] = lexm1TagList(st.tags[lexm1BotArn(name)])
	}
	if lexm1Bool(in, "createVersion") {
		if _, e := newVersionLocked(st.bots[name], "", now); e != nil {
			return nil, e
		}
		out["createVersion"] = true
	}
	return out, nil
}

// botVersionLocked resolves a version or, when allowAlias, an alias name.
func (st *lexm1Store) botVersionLocked(name, versionOrAlias string, allowAlias bool, now time.Time) (map[string]any, *lexm1Err) {
	if st.bots[name] == nil {
		return nil, lexm1NotFound("bot %s not found", name)
	}
	version := versionOrAlias
	if alias := st.aliases[name][versionOrAlias]; allowAlias && alias != nil {
		version = lexm1Str(alias, "botVersion")
	}
	rec := st.settleBotLocked(name, version, now)
	if rec == nil {
		return nil, lexm1NotFound("bot %s has no version or alias %s", name, versionOrAlias)
	}
	return rec, nil
}

func (s *Server) lexm1GetBot(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	s.lexm1.mu.Lock()
	defer s.lexm1.mu.Unlock()
	return s.lexm1.botVersionLocked(lexm1Str(in, "name"), lexm1Str(in, "versionOrAlias"), true, time.Now())
}

func (s *Server) lexm1GetBots(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	s.lexm1.mu.Lock()
	defer s.lexm1.mu.Unlock()
	return lexm1Paged(in, "bots", s.lexm1.metadataLocked(s.lexm1.bots, "", lexm1Str(in, "nameContains"), true, time.Now()))
}

func (s *Server) lexm1GetBotVersions(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	st, name := s.lexm1, lexm1Str(in, "name")
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.bots[name] == nil {
		return nil, lexm1NotFound("bot %s not found", name)
	}
	return lexm1Paged(in, "bots", st.metadataLocked(st.bots, name, "", true, time.Now()))
}

func (s *Server) lexm1CreateBotVersion(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	st, name, now := s.lexm1, lexm1Str(in, "name"), time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	latest, e := st.botVersionLocked(name, lexm1Latest, false, now)
	if e != nil {
		return nil, e
	}
	if lexm1Str(latest, "status") == "BUILDING" {
		return nil, lexm1Conflict("bot %s is building; create the version once the build finishes", name)
	}
	return newVersionLocked(st.bots[name], lexm1Str(in, "checksum"), now)
}

func (s *Server) lexm1DeleteBot(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	st, name := s.lexm1, lexm1Str(in, "name")
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.bots[name] == nil {
		return nil, lexm1NotFound("bot %s not found", name)
	}
	for _, alias := range lexm1SortedKeys(st.aliases[name]) {
		return nil, lexm1InUse("BotAlias", alias, lexm1Str(st.aliases[name][alias], "botVersion"))
	}
	delete(st.bots, name)
	delete(st.aliases, name)
	delete(st.tags, lexm1BotArn(name))
	st.dropUtterancesLocked(name, "")
	return nil, nil
}

func (s *Server) lexm1DeleteBotVersion(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	st, name, version := s.lexm1, lexm1Str(in, "name"), lexm1Str(in, "version")
	st.mu.Lock()
	defer st.mu.Unlock()
	v := st.bots[name]
	if v == nil || v.versions[version] == nil || version == lexm1Latest {
		return nil, lexm1NotFound("bot %s has no version %s", name, version)
	}
	for _, alias := range lexm1SortedKeys(st.aliases[name]) {
		if lexm1Str(st.aliases[name][alias], "botVersion") == version {
			return nil, lexm1InUse("BotAlias", alias, version)
		}
	}
	delete(v.versions, version)
	return nil, nil
}

// lexm1LogSettings checks conversation log settings and adds each one's
// resource prefix. Audio logs go to S3, text logs to CloudWatch Logs.
func lexm1LogSettings(bot, alias, version string, logs map[string]any) (map[string]any, *lexm1Err) {
	if logs == nil {
		return nil, nil
	}
	settings := []any{}
	seen := map[string]bool{}
	for _, item := range lexm1List(logs, "logSettings") {
		ls, _ := item.(map[string]any)
		logType, dest := lexm1Str(ls, "logType"), lexm1Str(ls, "destination")
		if seen[logType] {
			return nil, lexm1BadRequest("only one %s log setting is allowed", logType)
		}
		seen[logType] = true
		if (logType == "AUDIO") != (dest == "S3") {
			return nil, lexm1BadRequest("AUDIO logs must go to S3 and TEXT logs to CLOUDWATCH_LOGS")
		}
		out := lexm1Clone(ls)
		out["resourcePrefix"] = "aws/lex/" + bot + "/" + alias + "/" + version
		settings = append(settings, out)
	}
	return map[string]any{"logSettings": settings, "iamRoleArn": lexm1Str(logs, "iamRoleArn")}, nil
}

func (s *Server) lexm1PutBotAlias(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	st, now := s.lexm1, time.Now()
	bot, name, version := lexm1Str(in, "botName"), lexm1Str(in, "name"), lexm1Str(in, "botVersion")
	logs, e := lexm1LogSettings(bot, name, version, lexm1Map(in, "conversationLogs"))
	if e != nil {
		return nil, e
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if v := st.bots[bot]; v == nil || v.versions[version] == nil {
		return nil, lexm1BadRequest("bot %s has no version %s", bot, version)
	}
	cur := st.aliases[bot][name]
	checksum := lexm1Str(in, "checksum")
	rec := lexm1Content(in)
	if logs != nil {
		rec["conversationLogs"] = logs
	}
	if cur == nil {
		if checksum != "" {
			return nil, lexm1Precondition("alias %s does not exist, so no checksum may be given", name)
		}
		if len(st.aliases[bot]) >= lexm1MaxAliases {
			return nil, lexm1Limit("a bot has at most %d aliases", lexm1MaxAliases)
		}
		rec["createdDate"] = lexm1Epoch(now)
	} else {
		if checksum != lexm1Str(cur, "checksum") {
			return nil, lexm1Precondition("checksum does not match alias %s", name)
		}
		rec["createdDate"] = cur["createdDate"]
	}
	rec["lastUpdatedDate"] = lexm1Epoch(now)
	rec["checksum"] = lexm1Checksum(rec)
	if cur == nil {
		if e := st.tagsOnCreateLocked(lexm1AliasArn(bot, name), lexm1List(in, "tags")); e != nil {
			return nil, e
		}
	}
	if st.aliases[bot] == nil {
		st.aliases[bot] = map[string]map[string]any{}
	}
	st.aliases[bot][name] = rec
	out := lexm1Clone(rec)
	out["tags"] = lexm1TagList(st.tags[lexm1AliasArn(bot, name)])
	return out, nil
}

func (s *Server) lexm1GetBotAlias(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	st, bot, name := s.lexm1, lexm1Str(in, "botName"), lexm1Str(in, "name")
	st.mu.Lock()
	defer st.mu.Unlock()
	rec := st.aliases[bot][name]
	if rec == nil {
		return nil, lexm1NotFound("bot %s has no alias %s", bot, name)
	}
	return rec, nil
}

func (s *Server) lexm1GetBotAliases(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	st, bot := s.lexm1, lexm1Str(in, "botName")
	st.mu.Lock()
	defer st.mu.Unlock()
	var items []any
	for _, name := range lexm1SortedKeys(st.aliases[bot]) {
		if lexm1Contains(name, lexm1Str(in, "nameContains")) {
			items = append(items, st.aliases[bot][name])
		}
	}
	out, e := lexm1Paged(in, "BotAliases", items)
	return out, e
}

func (s *Server) lexm1DeleteBotAlias(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	st, bot, name := s.lexm1, lexm1Str(in, "botName"), lexm1Str(in, "name")
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.aliases[bot][name] == nil {
		return nil, lexm1NotFound("bot %s has no alias %s", bot, name)
	}
	for _, ch := range lexm1SortedKeys(st.channels[[2]string{bot, name}]) {
		return nil, lexm1InUse("BotChannel", ch, lexm1Str(st.aliases[bot][name], "botVersion"))
	}
	delete(st.aliases[bot], name)
	delete(st.tags, lexm1AliasArn(bot, name))
	return nil, nil
}

// Bot channel associations are made in the Lex console, which the API has
// no operation for; Stackyard offers that step as a lex-signed
// PUT /_stackyard/lex-models/bots/{bot}/aliases/{alias}/channels/{name}
// taking {"type", "description", "botConfiguration"}.

var lexm1AdminChannel = regexp.MustCompile(`^bots/([^/]+)/aliases/([^/]+)/channels/([^/]+)$`)
var lexm1ChannelName = regexp.MustCompile(`^([A-Za-z]_?)+$`)

// lexm1SecretKey matches channel configuration keys whose values are never
// returned (tokens, secrets, keys).
var lexm1SecretKey = regexp.MustCompile(`(?i)(token|secret|password|accesskey|apikey)`)

func (s *Server) lexm1ServeAdmin(w http.ResponseWriter, r *http.Request, rest string) {
	if ok, status, code, msg, _ := s.validateSigV4WithService(r, "lex"); !ok {
		lexm1WriteError(w, &lexm1Err{status: status, code: code, msg: msg})
		return
	}
	m := lexm1AdminChannel.FindStringSubmatch(rest)
	if m == nil || r.Method != http.MethodPut {
		lexm1WriteError(w, lexm1NotFound("unknown Stackyard Lex models route"))
		return
	}
	if r.ContentLength < 0 || r.ContentLength > 64<<10 {
		lexm1WriteError(w, lexm1BadRequest("request body must declare a Content-Length of at most 65536 bytes"))
		return
	}
	var req struct {
		Type             string            `json:"type"`
		Description      string            `json:"description"`
		BotConfiguration map[string]string `json:"botConfiguration"`
	}
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err := json.Unmarshal(raw, &req); err != nil {
		lexm1WriteError(w, lexm1BadRequest("invalid JSON body"))
		return
	}
	bot, alias, name := lexm1PathUnescape(m[1]), lexm1PathUnescape(m[2]), lexm1PathUnescape(m[3])
	rec, e := s.lexm1.putChannel(bot, alias, name, req.Type, req.Description, req.BotConfiguration)
	if e != nil {
		lexm1WriteError(w, e)
		return
	}
	body, _ := json.Marshal(awsmodels.LexModelsModel().Conform("GetBotChannelAssociationResponse", lexm1ChannelOut(rec, time.Now(), s.lexm1.delay)))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (st *lexm1Store) putChannel(bot, alias, name, typ, desc string, cfg map[string]string) (map[string]any, *lexm1Err) {
	if !lexm1ChannelName.MatchString(name) || len(name) > 100 {
		return nil, lexm1BadRequest("channel name must be 1-100 letters, with single underscores between them")
	}
	switch typ {
	case "Facebook", "Slack", "Twilio-Sms", "Kik":
	default:
		return nil, lexm1BadRequest("type must be one of Facebook, Slack, Twilio-Sms, Kik")
	}
	if len(desc) > 200 || len(cfg) > 10 {
		return nil, lexm1BadRequest("description is at most 200 characters and botConfiguration at most 10 entries")
	}
	conf := map[string]any{}
	for k, v := range cfg {
		if len(k) > 64 || len(v) > 1024 {
			return nil, lexm1BadRequest("botConfiguration keys are at most 64 and values at most 1024 characters")
		}
		conf[k] = v
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.aliases[bot][alias] == nil {
		return nil, lexm1NotFound("bot %s has no alias %s", bot, alias)
	}
	key := [2]string{bot, alias}
	if st.channels[key][name] != nil {
		return nil, lexm1Conflict("channel %s already exists", name)
	}
	if len(st.channels[key]) >= lexm1MaxChannels {
		return nil, lexm1Limit("an alias has at most %d channels", lexm1MaxChannels)
	}
	if st.channels[key] == nil {
		st.channels[key] = map[string]map[string]any{}
	}
	rec := map[string]any{"name": name, "botName": bot, "botAlias": alias, "type": typ, "description": desc,
		"botConfiguration": conf, "createdDate": lexm1Epoch(time.Now())}
	st.channels[key][name] = rec
	return rec, nil
}

// lexm1ChannelOut shapes an association: IN_PROGRESS until the store delay
// has passed, then CREATED; secret configuration values are masked.
func lexm1ChannelOut(rec map[string]any, now time.Time, delay time.Duration) map[string]any {
	out := lexm1Clone(rec)
	created, _ := rec["createdDate"].(float64)
	out["status"] = "CREATED"
	if lexm1Epoch(now) < created+delay.Seconds() {
		out["status"] = "IN_PROGRESS"
	}
	conf := map[string]any{}
	for k, v := range lexm1Map(rec, "botConfiguration") {
		if lexm1SecretKey.MatchString(k) {
			v = "****"
		}
		conf[k] = v
	}
	out["botConfiguration"] = conf
	return out
}

func (s *Server) lexm1GetChannel(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	st := s.lexm1
	st.mu.Lock()
	defer st.mu.Unlock()
	rec := st.channels[[2]string{lexm1Str(in, "botName"), lexm1Str(in, "botAlias")}][lexm1Str(in, "name")]
	if rec == nil {
		return nil, lexm1NotFound("channel association %s not found", lexm1Str(in, "name"))
	}
	return lexm1ChannelOut(rec, time.Now(), st.delay), nil
}

func (s *Server) lexm1GetChannels(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	st, now := s.lexm1, time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	var items []any
	for key, chans := range st.channels {
		if key[0] != lexm1Str(in, "botName") || (lexm1Str(in, "botAlias") != "-" && key[1] != lexm1Str(in, "botAlias")) {
			continue
		}
		for _, name := range lexm1SortedKeys(chans) {
			if lexm1Contains(name, lexm1Str(in, "nameContains")) {
				items = append(items, lexm1ChannelOut(chans[name], now, st.delay))
			}
		}
	}
	sort.Slice(items, func(i, j int) bool {
		a, _ := items[i].(map[string]any)
		b, _ := items[j].(map[string]any)
		return lexm1Str(a, "botAlias")+"/"+lexm1Str(a, "name") < lexm1Str(b, "botAlias")+"/"+lexm1Str(b, "name")
	})
	return lexm1Paged(in, "botChannelAssociations", items)
}

func (s *Server) lexm1DeleteChannel(_ *http.Request, in map[string]any) (map[string]any, *lexm1Err) {
	st := s.lexm1
	bot, alias, name := lexm1Str(in, "botName"), lexm1Str(in, "botAlias"), lexm1Str(in, "name")
	st.mu.Lock()
	defer st.mu.Unlock()
	key := [2]string{bot, alias}
	if st.channels[key][name] == nil {
		return nil, lexm1NotFound("channel association %s not found", name)
	}
	delete(st.channels[key], name)
	if len(st.channels[key]) == 0 {
		delete(st.channels, key)
	}
	delete(st.tags, lexm1ChannelArn(bot, alias, name))
	return nil, nil
}
