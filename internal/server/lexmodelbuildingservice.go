package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// Amazon Lex Model Building Service (V1, CLI lex-models) is REST JSON signed
// "lex", like Lex V2 models (lexv2) and Lex V2 runtime (lexruntimev2). The
// V1 router runs before Lex V2's (which claims every lex-signed request) and
// claims a request only when its method and path match a V1 operation shape
// V2 never uses (/bots/{name}/versions/..., /bots/{bot}/aliases/..., /intents,
// /slottypes, /builtins/intents, /exports/, /migrations, ...). Six V1 shapes
// collide with V2 and are claimed only on positive evidence:
//
//   - DELETE /bots/{x} and GET /imports/{x}: a V1 user agent, or x names a V1
//     bot (that is not a V2 bot ID) or V1 import;
//   - POST /imports/: a V1 user agent, or a StartImport body (payload and
//     mergeStrategy), which V2's ListImports never sends;
//   - /tags/{arn}: V1 ARNs (bot:..., bot-channel:...); V2 uses bot/..., bot-alias/....

const (
	lexm1MaxBody    = 4 << 20 // StartImport carries a base64 zip
	lexm1Account    = lexV2DefaultAccountID
	lexm1Region     = lexV2DefaultRegion
	lexm1AdminPath  = "/_stackyard/lex-models/"
	lexm1ExportPath = "/_stackyard/lex-models/exports/"
)

type lexm1Err struct {
	status    int
	code, msg string
	extra     map[string]any
}

func (e *lexm1Err) Error() string { return e.code + ": " + e.msg }

func lexm1BadRequest(format string, args ...any) *lexm1Err {
	return &lexm1Err{status: http.StatusBadRequest, code: "BadRequestException", msg: fmt.Sprintf(format, args...)}
}

func lexm1NotFound(format string, args ...any) *lexm1Err {
	return &lexm1Err{status: http.StatusNotFound, code: "NotFoundException", msg: fmt.Sprintf(format, args...)}
}

func lexm1Conflict(format string, args ...any) *lexm1Err {
	return &lexm1Err{status: http.StatusConflict, code: "ConflictException", msg: fmt.Sprintf(format, args...)}
}

func lexm1Precondition(format string, args ...any) *lexm1Err {
	return &lexm1Err{status: http.StatusPreconditionFailed, code: "PreconditionFailedException", msg: fmt.Sprintf(format, args...)}
}

func lexm1Limit(format string, args ...any) *lexm1Err {
	return &lexm1Err{status: http.StatusTooManyRequests, code: "LimitExceededException", msg: fmt.Sprintf(format, args...)}
}

// lexm1InUse is ResourceInUseException naming one resource that still
// refers to the one being deleted.
func lexm1InUse(refType, name, version string) *lexm1Err {
	return &lexm1Err{status: http.StatusBadRequest, code: "ResourceInUseException",
		msg:   fmt.Sprintf("the resource is referred to by %s %s:%s", refType, name, version),
		extra: map[string]any{"referenceType": refType, "exampleReference": map[string]any{"name": name, "version": version}}}
}

// lexm1Op is one REST operation: name, method, URI template, success status.
type lexm1Op struct {
	Name, Method, URI string
	Status            int
}

type lexm1Handler func(s *Server, r *http.Request, in map[string]any) (map[string]any, *lexm1Err)

var lexm1Handlers = map[string]lexm1Handler{
	"PutBot":                      (*Server).lexm1PutBot,
	"GetBot":                      (*Server).lexm1GetBot,
	"GetBots":                     (*Server).lexm1GetBots,
	"GetBotVersions":              (*Server).lexm1GetBotVersions,
	"CreateBotVersion":            (*Server).lexm1CreateBotVersion,
	"DeleteBot":                   (*Server).lexm1DeleteBot,
	"DeleteBotVersion":            (*Server).lexm1DeleteBotVersion,
	"PutBotAlias":                 (*Server).lexm1PutBotAlias,
	"GetBotAlias":                 (*Server).lexm1GetBotAlias,
	"GetBotAliases":               (*Server).lexm1GetBotAliases,
	"DeleteBotAlias":              (*Server).lexm1DeleteBotAlias,
	"GetBotChannelAssociation":    (*Server).lexm1GetChannel,
	"GetBotChannelAssociations":   (*Server).lexm1GetChannels,
	"DeleteBotChannelAssociation": (*Server).lexm1DeleteChannel,
	"PutIntent":                   (*Server).lexm1PutIntent,
	"GetIntent":                   (*Server).lexm1GetIntent,
	"GetIntents":                  (*Server).lexm1GetIntents,
	"GetIntentVersions":           (*Server).lexm1GetIntentVersions,
	"CreateIntentVersion":         (*Server).lexm1CreateIntentVersion,
	"DeleteIntent":                (*Server).lexm1DeleteIntent,
	"DeleteIntentVersion":         (*Server).lexm1DeleteIntentVersion,
	"PutSlotType":                 (*Server).lexm1PutSlotType,
	"GetSlotType":                 (*Server).lexm1GetSlotType,
	"GetSlotTypes":                (*Server).lexm1GetSlotTypes,
	"GetSlotTypeVersions":         (*Server).lexm1GetSlotTypeVersions,
	"CreateSlotTypeVersion":       (*Server).lexm1CreateSlotTypeVersion,
	"DeleteSlotType":              (*Server).lexm1DeleteSlotType,
	"DeleteSlotTypeVersion":       (*Server).lexm1DeleteSlotTypeVersion,
	"GetBuiltinIntent":            (*Server).lexm1GetBuiltinIntent,
	"GetBuiltinIntents":           (*Server).lexm1GetBuiltinIntents,
	"GetBuiltinSlotTypes":         (*Server).lexm1GetBuiltinSlotTypes,
	"GetUtterancesView":           (*Server).lexm1GetUtterancesView,
	"DeleteUtterances":            (*Server).lexm1DeleteUtterances,
	"GetExport":                   (*Server).lexm1GetExport,
	"StartImport":                 (*Server).lexm1StartImport,
	"GetImport":                   (*Server).lexm1GetImport,
	"StartMigration":              (*Server).lexm1StartMigration,
	"GetMigration":                (*Server).lexm1GetMigration,
	"GetMigrations":               (*Server).lexm1GetMigrations,
	"TagResource":                 (*Server).lexm1TagResource,
	"UntagResource":               (*Server).lexm1UntagResource,
	"ListTagsForResource":         (*Server).lexm1ListTags,
}

// lexm1V1Arn matches the ARNs of V1 bots, bot aliases and bot channels.
var lexm1V1Arn = regexp.MustCompile(`^arn:aws[a-z-]*:lex:[^:]*:[0-9]*:(bot|bot-channel):[^/]+$`)

// lexm1SignedFor reports whether r is signed for lex, or unsigned and sent to
// a host whose name starts with hostPrefix (models.lex. / runtime.lex.).
func lexm1SignedFor(r *http.Request, hostPrefix string) bool {
	hint := sigV4ServiceHint(r)
	return hint == "lex" || (hint == "" && strings.HasPrefix(strings.ToLower(r.Host), hostPrefix))
}

// lexm1UserAgent tells V1 and V2 models clients apart by the operation name
// the AWS CLI records (md/command#...) or the SDK API identifier.
func lexm1UserAgent(r *http.Request) (v1, v2 bool) {
	ua := strings.ToLower(r.Header.Get("User-Agent"))
	v2 = strings.Contains(ua, "command#lexv2-models") || strings.Contains(ua, "api/lexmodelsv2") || strings.Contains(ua, "api/lex-models-v2")
	v1 = !v2 && (strings.Contains(ua, "command#lex-models.") || strings.Contains(ua, "api/lexmodelbuildingservice") || strings.Contains(ua, "api/lex-model-building-service"))
	return v1, v2
}

func (s *Server) handleLexModelsV1RESTRouter(w http.ResponseWriter, r *http.Request) bool {
	if !lexm1SignedFor(r, "models.lex.") {
		return false
	}
	path := rawRequestPath(r)
	if strings.HasPrefix(path, lexm1AdminPath) && !strings.HasPrefix(path, lexm1ExportPath) {
		s.lexm1ServeAdmin(w, r, strings.TrimPrefix(path, lexm1AdminPath))
		return true
	}
	op, params := lexm1Match(lexm1Operations, r.Method, path)
	if op == nil || !s.lexm1Claims(r, op, params) {
		return false
	}
	s.lexm1Serve(w, r, op, params)
	return true
}

// lexm1Claims settles the six V1 shapes V2 also uses (see the file comment).
func (s *Server) lexm1Claims(r *http.Request, op *lexm1Op, params map[string]string) bool {
	switch op.Name {
	case "ListTagsForResource", "TagResource", "UntagResource":
		return lexm1V1Arn.MatchString(params["resourceArn"])
	case "DeleteBot", "GetImport", "StartImport":
	default:
		return true
	}
	if v1, v2 := lexm1UserAgent(r); v1 || v2 {
		return v1
	}
	switch op.Name {
	case "DeleteBot":
		if !s.lexm1.hasBot(params["name"]) {
			return false
		}
		s.lexv2.mu.Lock()
		_, isV2 := s.lexv2.bots[params["name"]]
		s.lexv2.mu.Unlock()
		return !isV2
	case "GetImport":
		return s.lexm1.hasImport(params["importId"])
	}
	// StartImport: peek at the (bounded) body; readBodyBytes re-buffers it
	// for Lex V2 when the request turns out to be ListImports.
	if r.ContentLength < 0 || r.ContentLength > lexm1MaxBody {
		return false
	}
	body, err := readBodyBytes(r)
	if err != nil {
		return false
	}
	var probe struct {
		Payload       *string `json:"payload"`
		MergeStrategy *string `json:"mergeStrategy"`
	}
	return json.Unmarshal(body, &probe) == nil && probe.Payload != nil && probe.MergeStrategy != nil
}

func lexm1WriteError(w http.ResponseWriter, e *lexm1Err) {
	body := map[string]any{"message": e.msg}
	for k, v := range e.extra {
		body[k] = v
	}
	raw, _ := json.Marshal(body)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-ErrorType", e.code)
	w.WriteHeader(e.status)
	_, _ = w.Write(raw)
}

// lexm1Match finds the operation whose method and URI template match path.
// Literal segments are compared unescaped, so /versions/%24LATEST matches
// /versions/$LATEST.
func lexm1Match(ops []lexm1Op, method, path string) (*lexm1Op, map[string]string) {
	segs := lexm1Segments(path)
	for i := range ops {
		if ops[i].Method != method {
			continue
		}
		tmpl := lexm1Segments(strings.SplitN(ops[i].URI, "?", 2)[0])
		if len(tmpl) != len(segs) {
			continue
		}
		params := map[string]string{}
		ok := true
		for j, t := range tmpl {
			v := lcoreUnescape(segs[j])
			if strings.HasPrefix(t, "{") && strings.HasSuffix(t, "}") {
				params[t[1:len(t)-1]] = v
			} else if t != v {
				ok = false
				break
			}
		}
		if ok {
			return &ops[i], params
		}
	}
	return nil, nil
}

func lexm1Segments(path string) []string {
	path = strings.Trim(strings.SplitN(path, "?", 2)[0], "/")
	if path == "" {
		return nil
	}
	return strings.Split(path, "/")
}

// lexm1Serve validates, routes and answers one Lex models request.
func (s *Server) lexm1Serve(w http.ResponseWriter, r *http.Request, op *lexm1Op, params map[string]string) {
	if ok, status, code, msg, _ := s.validateSigV4WithService(r, "lex"); !ok {
		lexm1WriteError(w, &lexm1Err{status: status, code: code, msg: msg})
		return
	}
	model := awsmodels.LexModelsModel()
	in, e := lexm1Decode(r, model, op, params)
	if e != nil {
		lexm1WriteError(w, e)
		return
	}
	out, e := lexm1Handlers[op.Name](s, r, in)
	if e != nil {
		lexm1WriteError(w, e)
		return
	}
	shapes := model.Operations[op.Name]
	if shapes.Output == "" || op.Status == http.StatusNoContent {
		w.WriteHeader(op.Status)
		return
	}
	// Handlers return records that are never mutated once stored
	// (copy-on-write), so shaping them here, unlocked, is safe.
	body, _ := json.Marshal(model.Conform(shapes.Output, out))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(op.Status)
	_, _ = w.Write(body)
}

// lexm1Decode checks the body size and signature, then decodes, validates
// and conforms the JSON body and binds the URI, query and header members.
func lexm1Decode(r *http.Request, model *awsmodels.Model, op *lexm1Op, params map[string]string) (map[string]any, *lexm1Err) {
	if r.ContentLength < 0 || r.ContentLength > lexm1MaxBody {
		return nil, lexm1BadRequest("request body must declare a Content-Length of at most %d bytes", lexm1MaxBody)
	}
	shapes := model.Operations[op.Name]
	raw, err := io.ReadAll(io.LimitReader(r.Body, lexm1MaxBody))
	in := map[string]any{}
	if err == nil && len(bytes.TrimSpace(raw)) > 0 && lexm1HasBody(model, shapes.Input) {
		err = json.Unmarshal(raw, &in)
	}
	if err != nil || in == nil {
		return nil, lexm1BadRequest("invalid JSON body")
	}
	if problems := model.Validate(shapes.Input, in); len(problems) > 0 {
		return nil, lexm1BadRequest("%s", strings.Join(problems, "; "))
	}
	conformed, _ := model.Conform(shapes.Input, in).(map[string]any)
	if conformed == nil {
		conformed = map[string]any{}
	}
	if e := lcoreBindLocated(r, model, shapes.Input, params, conformed, lcoreInvalid); e != nil {
		return nil, lexm1BadRequest("%s", e.msg)
	}
	return conformed, nil
}

// lexm1HasBody reports whether the input shape has members that travel in
// the JSON body (the rest are bound from the URI, query and headers).
func lexm1HasBody(model *awsmodels.Model, input string) bool {
	shape := model.Shapes[input]
	if shape == nil {
		return false
	}
	for _, ref := range shape.Members {
		if ref.Location == "" {
			return true
		}
	}
	return false
}

func lexm1Str(in map[string]any, key string) string {
	v, _ := in[key].(string)
	return v
}

func lexm1Bool(in map[string]any, key string) bool {
	v, _ := in[key].(bool)
	return v
}

// lexm1Int reads an integer member, clamped to the int32 range.
func lexm1Int(in map[string]any, key string) (int, bool) {
	v, ok := in[key].(float64)
	if !ok {
		return 0, false
	}
	return int(math.Max(math.MinInt32, math.Min(math.MaxInt32, v))), true
}

func lexm1List(in map[string]any, key string) []any {
	v, _ := in[key].([]any)
	return v
}

func lexm1Map(in map[string]any, key string) map[string]any {
	v, _ := in[key].(map[string]any)
	return v
}

// lexm1Clone returns a shallow copy of rec; nested values are shared and,
// like every stored record, never mutated.
func lexm1Clone(rec map[string]any) map[string]any {
	out := make(map[string]any, len(rec)+4)
	for k, v := range rec {
		out[k] = v
	}
	return out
}

func lexm1Epoch(t time.Time) float64 { return float64(t.UnixMilli()) / 1000 }

// lexm1Page slices n items by an offset token and a page size (default def,
// at most 50).
func lexm1Page(in map[string]any, n, def int) (int, int, string, *lexm1Err) {
	start := 0
	if token := lexm1Str(in, "nextToken"); token != "" {
		v, err := strconv.ParseInt(token, 10, 32)
		if err != nil || v < 0 || int(v) > n {
			return 0, 0, "", lexm1BadRequest("invalid nextToken")
		}
		start = int(v)
	}
	limit, ok := lexm1Int(in, "maxResults")
	if !ok || limit <= 0 {
		limit = def
	}
	end := start + min(limit, 50)
	if end > n {
		end = n
	}
	next := ""
	if end < n {
		next = strconv.Itoa(end)
	}
	return start, end, next, nil
}

func lexm1SortedKeys[T any](m map[string]T) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// lexm1Contains is the case-insensitive nameContains / signatureContains filter.
func lexm1Contains(name, sub string) bool {
	return sub == "" || strings.Contains(strings.ToLower(name), strings.ToLower(sub))
}

func lexm1BotArn(name string) string {
	return fmt.Sprintf("arn:aws:lex:%s:%s:bot:%s", lexm1Region, lexm1Account, name)
}

func lexm1AliasArn(bot, alias string) string { return lexm1BotArn(bot) + ":" + alias }

func lexm1ChannelArn(bot, alias, channel string) string {
	return fmt.Sprintf("arn:aws:lex:%s:%s:bot-channel:%s:%s:%s", lexm1Region, lexm1Account, bot, alias, channel)
}

// lexm1PathUnescape decodes a path segment, keeping it when it is malformed.
func lexm1PathUnescape(v string) string {
	if out, err := url.PathUnescape(v); err == nil {
		return out
	}
	return v
}
