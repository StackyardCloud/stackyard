package server

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// REST JSON plumbing for the identity batch: Account Access and its runtime,
// IAM Toolbox, Sign-In, SupportAuthZ and Signer Data. Each API routes by
// method, path template and (for Sign-In's /v1/token family) a fixed query
// parameter; checks the declared body length and the caller's SigV4
// signature or bearer token; validates and conforms the input against the
// CLI model; and writes the handler's output conformed to the output shape.

// ponytail: 64 KiB covers every request in these models (the largest, a
// support permit with ten actions and five resources, is ~4 KiB).
const (
	aaccMaxBody       = 64 << 10
	aaccMaxQueryItems = 100
	aaccAccount       = "123456789012"
	aaccRegion        = "us-east-1"
	// ponytail: Stackyard accepts one access key, so every SigV4-verified
	// request is this identity; map access keys to principals if that changes.
	aaccCaller = "arn:aws:iam::" + aaccAccount + ":user/stackyard"
)

type aaccErr struct {
	status    int
	code, msg string
	extra     map[string]any
}

func aaccErrorf(status int, code, format string, args ...any) *aaccErr {
	return &aaccErr{status: status, code: code, msg: fmt.Sprintf(format, args...)}
}

func aaccInvalid(format string, args ...any) *aaccErr {
	return aaccErrorf(http.StatusBadRequest, "ValidationException", format, args...)
}

func aaccNotFound(format string, args ...any) *aaccErr {
	return aaccErrorf(http.StatusNotFound, "ResourceNotFoundException", format, args...)
}

func aaccConflict(format string, args ...any) *aaccErr {
	return aaccErrorf(http.StatusConflict, "ConflictException", format, args...)
}

func aaccDenied(format string, args ...any) *aaccErr {
	return aaccErrorf(http.StatusForbidden, "AccessDeniedException", format, args...)
}

func aaccQuota(format string, args ...any) *aaccErr {
	return aaccErrorf(http.StatusPaymentRequired, "ServiceQuotaExceededException", format, args...)
}

// aaccRoute is one operation's HTTP binding as the model declares it. A
// requestUri with a query part ("/v1/token?x-amz-client-auth-method=iam")
// matches only requests carrying that parameter.
type aaccRoute struct {
	Name, Method, URI string
	Status            int
}

type aaccCompiled struct {
	aaccRoute
	segments    []string
	queryKey    string
	queryValue  string
	successCode int
}

// aaccCall is one decoded request: the conformed input (body, URI and query
// members), the bearer token for bearer-authenticated APIs, and request
// facts handlers may record (caller IP, user agent).
type aaccCall struct {
	in        map[string]any
	bearer    string
	caller    string // ARN of the SigV4-verified caller; empty when unauthenticated
	sourceIP  string
	userAgent string
	base      string
}

type aaccHandler func(s *Server, c *aaccCall) (map[string]any, *aaccErr)

type aaccAPI struct {
	signing     string // SigV4 signing name
	hostPrefix  string // the service's own endpoint host ("signin.")
	ownsSigning bool   // every request signed for signing belongs here (else only matching routes)
	hostOnly    bool   // claim only requests sent to hostPrefix (a signing name shared path-for-path)
	bearer      bool   // authenticated by an Authorization: Bearer token instead of SigV4
	noAuth      map[string]bool
	payloadIn   map[string]string // operation -> input member bound to the whole request body
	payloadOut  map[string]string // operation -> output member written as the whole response body
	model       func() *awsmodels.Model
	routes      []aaccRoute
	handlers    map[string]aaccHandler
	writeError  func(w http.ResponseWriter, e *aaccErr)
	compiled    func() []aaccCompiled
}

func (api *aaccAPI) init() *aaccAPI {
	api.compiled = sync.OnceValue(func() []aaccCompiled {
		out := make([]aaccCompiled, 0, len(api.routes))
		for _, rt := range api.routes {
			c := aaccCompiled{aaccRoute: rt, successCode: rt.Status}
			path, query, _ := strings.Cut(rt.URI, "?")
			c.segments = splitPathSegments(path)
			c.queryKey, c.queryValue, _ = strings.Cut(query, "=")
			if c.successCode == 0 {
				c.successCode = http.StatusOK
			}
			out = append(out, c)
		}
		// Routes pinned by a query parameter are tried before the bare path.
		sort.SliceStable(out, func(i, j int) bool { return out[i].queryKey != "" && out[j].queryKey == "" })
		return out
	})
	return api
}

func (api *aaccAPI) match(method string, path []string, q url.Values) (aaccCompiled, map[string]string, bool) {
	for _, greedy := range []bool{false, true} {
		for _, rt := range api.compiled() {
			if rt.Method != method {
				continue
			}
			if rt.queryKey != "" && q.Get(rt.queryKey) != rt.queryValue {
				continue
			}
			labels := map[string]string{}
			if nmMatchSegments(rt.segments, path, labels, greedy) {
				return rt, labels, true
			}
		}
	}
	return aaccCompiled{}, nil, false
}

func aaccBearerToken(r *http.Request) (string, bool) {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) < 7 || !strings.EqualFold(auth[:7], "Bearer ") {
		return "", false
	}
	tok := strings.TrimSpace(auth[7:])
	return tok, tok != ""
}

// aaccSplitPath decodes the raw path into segments (labels sent with %2F stay
// in one segment).
func aaccSplitPath(r *http.Request) ([]string, bool) {
	raw := splitPathSegments(rawRequestPath(r))
	if len(raw) > nmMaxPathSegments {
		return nil, false
	}
	out := make([]string, len(raw))
	for i, v := range raw {
		u, err := url.PathUnescape(v)
		if err != nil {
			return nil, false
		}
		out[i] = u
	}
	return out, true
}

// aaccServe claims r if it is api's traffic and answers it.
func (s *Server) aaccServe(w http.ResponseWriter, r *http.Request, api *aaccAPI) bool {
	hint := sigV4ServiceHint(r)
	hostMatch := api.hostPrefix != "" && strings.HasPrefix(strings.ToLower(strings.TrimSpace(r.Host)), api.hostPrefix)
	path, pathOK := aaccSplitPath(r)
	rt, labels, routed := aaccCompiled{}, map[string]string(nil), false
	if pathOK {
		rt, labels, routed = api.match(r.Method, path, r.URL.Query())
	}
	_, hasBearer := aaccBearerToken(r)
	switch {
	case api.hostOnly:
		if !hostMatch || (hint != "" && hint != api.signing) {
			return false
		}
	case hostMatch:
		if hint != "" && hint != api.signing {
			return false
		}
	case hint != "":
		if hint != api.signing || (!api.ownsSigning && !routed) {
			return false
		}
	case routed && api.bearer && hasBearer:
	case routed && api.noAuth[rt.Name]:
	default:
		return false
	}
	if !routed {
		api.writeError(w, aaccErrorf(http.StatusNotFound, "UnknownOperationException", "no operation matches %s %s", r.Method, rawRequestPath(r)))
		return true
	}
	// A declared length bounds what is read; chunked bodies are refused.
	if r.ContentLength < 0 || r.ContentLength > aaccMaxBody {
		api.writeError(w, aaccInvalid("request body must declare a Content-Length of at most %d bytes", aaccMaxBody))
		return true
	}
	call := &aaccCall{sourceIP: aaccRemoteIP(r), userAgent: aaccClip(r.Header.Get("User-Agent"), 256)}
	switch {
	case api.bearer:
		tok, ok := aaccBearerToken(r)
		if !ok {
			api.writeError(w, aaccErrorf(http.StatusUnauthorized, "UnauthorizedException", "a bearer token is required"))
			return true
		}
		call.bearer = tok
	case api.noAuth[rt.Name] && hint == "":
	default:
		if ok, status, code, msg, _ := s.validateSigV4WithService(r, api.signing); !ok {
			api.writeError(w, &aaccErr{status: status, code: code, msg: msg})
			return true
		}
		call.caller = aaccCaller
	}
	in, err := aaccDecode(r, api.model(), rt.Name, labels, api.payloadIn[rt.Name])
	if err != nil {
		api.writeError(w, err)
		return true
	}
	call.in = in
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	call.base = scheme + "://" + r.Host
	out, herr := api.handlers[rt.Name](s, call)
	if herr != nil {
		api.writeError(w, herr)
		return true
	}
	if rt.successCode == http.StatusNoContent {
		w.WriteHeader(http.StatusNoContent)
		return true
	}
	if out["nextToken"] == "" {
		delete(out, "nextToken")
	}
	// Handlers build their output under their store lock; nothing in it is
	// shared with stored records.
	m := api.model()
	var shaped any
	if member := api.payloadOut[rt.Name]; member != "" {
		ref := m.Shapes[m.Operations[rt.Name].Output].Members[member]
		shaped = m.Conform(ref.Shape, out[member])
	} else {
		shaped = m.Conform(m.Operations[rt.Name].Output, out)
	}
	body, _ := json.Marshal(shaped)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(rt.successCode)
	_, _ = w.Write(body)
	return true
}

// aaccDecode builds the operation input from the JSON body (validated against
// the input shape, which refuses unknown members) plus URI labels and query
// parameters converted to their member shapes.
func aaccDecode(r *http.Request, m *awsmodels.Model, op string, labels map[string]string, payload string) (map[string]any, *aaccErr) {
	shapeName := m.Operations[op].Input
	in := map[string]any{}
	if r.ContentLength > 0 {
		raw, err := io.ReadAll(io.LimitReader(r.Body, aaccMaxBody+1))
		if err != nil || len(raw) > aaccMaxBody {
			return nil, aaccInvalid("unable to read request body")
		}
		if len(bytes.TrimSpace(raw)) > 0 {
			if err := json.Unmarshal(raw, &in); err != nil || in == nil {
				return nil, aaccInvalid("request body is not a JSON object")
			}
			if payload != "" {
				in = map[string]any{payload: in}
			}
		}
	}
	if problems := m.Validate(shapeName, in); len(problems) > 0 {
		return nil, aaccInvalid("%s", strings.Join(problems, "; "))
	}
	in, _ = m.Conform(shapeName, in).(map[string]any)
	if in == nil {
		in = map[string]any{}
	}
	shape := m.Shapes[shapeName]
	if shape == nil {
		return in, nil
	}
	q := r.URL.Query()
	for member, ref := range shape.Members {
		var values []string
		switch ref.Location {
		case "uri":
			v, ok := labels[ref.LocationName]
			if !ok {
				continue
			}
			values = []string{v}
		case "querystring":
			values = q[ref.LocationName]
			if len(values) == 0 {
				continue
			}
		default:
			continue
		}
		conv, err := aaccConvert(m, ref.Shape, values)
		if err != nil {
			return nil, aaccInvalid("%s %s", member, err.Error())
		}
		if problems := m.Validate(ref.Shape, conv); len(problems) > 0 {
			_, reason, _ := strings.Cut(problems[0], ": ")
			return nil, aaccInvalid("%s %s", member, reason)
		}
		in[member] = conv
	}
	for _, req := range shape.Required {
		if _, ok := in[req]; !ok {
			return nil, aaccInvalid("missing required member %s", req)
		}
	}
	return in, nil
}

// aaccConvert turns URI or query values into the JSON-decoded form of
// shapeName so the model can validate them.
func aaccConvert(m *awsmodels.Model, shapeName string, values []string) (any, error) {
	shape := m.Shapes[shapeName]
	if shape == nil {
		return values[0], nil
	}
	switch shape.Type {
	case "list":
		if len(values) > aaccMaxQueryItems {
			return nil, fmt.Errorf("takes at most %d values", aaccMaxQueryItems)
		}
		out := make([]any, len(values))
		for i, v := range values {
			out[i] = v
		}
		return out, nil
	case "integer", "long":
		n, err := strconv.ParseInt(values[0], 10, 32)
		if err != nil {
			return nil, fmt.Errorf("must be an integer")
		}
		return float64(n), nil
	case "boolean":
		b, err := strconv.ParseBool(values[0])
		if err != nil {
			return nil, fmt.Errorf("must be a boolean")
		}
		return b, nil
	case "timestamp":
		t, ok := aaccParseTime(values[0])
		if !ok {
			return nil, fmt.Errorf("must be an ISO 8601 timestamp or epoch seconds")
		}
		return float64(t.UnixMilli()) / 1000, nil
	}
	return values[0], nil
}

func aaccParseTime(v string) (time.Time, bool) {
	if f, err := strconv.ParseFloat(v, 64); err == nil && f >= 0 && f < 1e11 {
		sec := int64(f)
		return time.Unix(sec, int64((f-float64(sec))*1e9)).UTC(), true
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, v); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// aaccTime reads a timestamp member (epoch seconds or ISO 8601).
func aaccTime(in map[string]any, key string) (time.Time, bool) {
	switch v := in[key].(type) {
	case float64:
		sec := int64(v)
		return time.Unix(sec, int64((v-float64(sec))*1e9)).UTC(), true
	case string:
		return aaccParseTime(v)
	}
	return time.Time{}, false
}

func aaccRemoteIP(r *http.Request) string {
	host := r.RemoteAddr
	if i := strings.LastIndexByte(host, ':'); i >= 0 {
		host = host[:i]
	}
	return strings.Trim(host, "[]")
}

func aaccClip(v string, n int) string {
	if len(v) > n {
		return v[:n]
	}
	return v
}

// ---- request helpers ----

func aaccStr(in map[string]any, key string) string {
	v, _ := in[key].(string)
	return v
}

func aaccMap(in map[string]any, key string) map[string]any {
	v, _ := in[key].(map[string]any)
	return v
}

func aaccStrings(in map[string]any, key string) []string {
	list, _ := in[key].([]any)
	out := make([]string, 0, len(list))
	for _, v := range list {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func aaccInt(in map[string]any, key string, def int) int {
	if v, ok := in[key].(float64); ok {
		return int(v)
	}
	return def
}

func aaccTags(in map[string]any, key string) map[string]string {
	out := map[string]string{}
	for k, v := range aaccMap(in, key) {
		if s, ok := v.(string); ok {
			out[k] = s
		}
	}
	return out
}

func aaccTagsOut(tags map[string]string) map[string]any {
	out := make(map[string]any, len(tags))
	for k, v := range tags {
		out[k] = v
	}
	return out
}

// aaccMergeTags returns tags with add applied, or an error past limit keys.
func aaccMergeTags(tags, add map[string]string, limit int) (map[string]string, *aaccErr) {
	out := make(map[string]string, len(tags)+len(add))
	for k, v := range tags {
		out[k] = v
	}
	for k, v := range add {
		if strings.HasPrefix(strings.ToLower(k), "aws:") {
			return nil, aaccInvalid("tag keys may not start with aws:")
		}
		out[k] = v
	}
	if len(out) > limit {
		return nil, aaccInvalid("a resource can have at most %d tags", limit)
	}
	return out, nil
}

func aaccWithoutTags(tags map[string]string, keys []string) map[string]string {
	out := make(map[string]string, len(tags))
	for k, v := range tags {
		out[k] = v
	}
	for _, k := range keys {
		delete(out, k)
	}
	return out
}

// aaccPage slices n items by an offset token and a page size.
func aaccPage(token string, n, limit int) (int, int, string, *aaccErr) {
	start := 0
	if token != "" {
		v, err := strconv.ParseInt(token, 10, 32)
		if err != nil || v < 0 || int(v) > n {
			return 0, 0, "", aaccInvalid("the pagination token is not valid")
		}
		start = int(v)
	}
	end := min(start+max(limit, 1), n)
	next := ""
	if end < n {
		next = strconv.Itoa(end)
	}
	return start, end, next, nil
}

// aaccRandom returns n random bytes in unpadded base64url.
func aaccRandom(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

const aaccAlnum = "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

// aaccRandomFrom returns n random characters drawn from alphabet.
func aaccRandomFrom(alphabet string, n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}

// aaccWriteError writes the {"message"} error shape most of these APIs use.
func aaccWriteError(w http.ResponseWriter, e *aaccErr) {
	payload := map[string]any{"message": e.msg}
	for k, v := range e.extra {
		payload[k] = v
	}
	body, _ := json.Marshal(payload)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-ErrorType", e.code)
	w.WriteHeader(e.status)
	_, _ = w.Write(body)
}
