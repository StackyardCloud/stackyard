package server

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// Shared request plumbing for REST JSON services validated against a slim
// model (Backup Search, S3 Files, End User Messaging): route matching with
// greedy labels, body decoding, model validation and conforming, and binding
// of URI and query-string members. Each service keeps its own router,
// claiming rule and response/error writer.

// slrOp is one REST JSON operation; Status 0 means 200.
type slrOp struct {
	Name, Method, URI string
	Status            int
}

// slrErr is an API error: HTTP status, error code and message, plus extra
// members the service's error shapes carry.
type slrErr struct {
	status int
	code   string
	msg    string
	extra  map[string]any
}

func slrError(status int, code, format string, args ...any) *slrErr {
	return &slrErr{status: status, code: code, msg: fmt.Sprintf(format, args...)}
}

// slrCall is one decoded request.
type slrCall struct {
	op   string
	in   map[string]any
	r    *http.Request
	base string // scheme://host of this server
}

// slrMatch finds the operation whose URI template matches the raw path. A
// template with more literal segments wins, so /v1/brand-profiles/{id}/attributes
// beats the greedy /v1/brand-profiles/{id+}.
func slrMatch(ops []slrOp, method, rawPath string) (*slrOp, map[string]string) {
	var best *slrOp
	var bestParams map[string]string
	bestScore := -1
	for i := range ops {
		op := &ops[i]
		if op.Method != method {
			continue
		}
		params, score, ok := slrPathParams(op.URI, rawPath)
		if ok && score > bestScore {
			best, bestParams, bestScore = op, params, score
		}
	}
	return best, bestParams
}

// slrPathParams matches one template; score counts literal segments.
func slrPathParams(template, rawPath string) (map[string]string, int, bool) {
	tSegs := slrSplit(strings.SplitN(template, "?", 2)[0])
	aSegs := slrSplit(strings.SplitN(rawPath, "?", 2)[0])
	params := map[string]string{}
	score := 0
	for i, t := range tSegs {
		if i >= len(aSegs) {
			return nil, 0, false
		}
		if strings.HasPrefix(t, "{") && strings.HasSuffix(t, "}") {
			name := t[1 : len(t)-1]
			if greedy, ok := strings.CutSuffix(name, "+"); ok {
				if i != len(tSegs)-1 {
					return nil, 0, false
				}
				parts := make([]string, 0, len(aSegs)-i)
				for _, seg := range aSegs[i:] {
					v, err := url.PathUnescape(seg)
					if err != nil {
						return nil, 0, false
					}
					parts = append(parts, v)
				}
				params[greedy] = strings.Join(parts, "/")
				return params, score, true
			}
			v, err := url.PathUnescape(aSegs[i])
			if err != nil {
				return nil, 0, false
			}
			params[name] = v
			continue
		}
		if t != aSegs[i] {
			return nil, 0, false
		}
		score++
	}
	if len(tSegs) != len(aSegs) {
		return nil, 0, false
	}
	return params, score, true
}

func slrSplit(path string) []string {
	path = strings.Trim(path, "/")
	if path == "" {
		return nil
	}
	return strings.Split(path, "/")
}

// slrDecode reads the body (the caller has already bounded Content-Length),
// validates it against the operation's input shape, conforms it (dropping
// unknown members) and binds URI and query-string members after conforming,
// so a body can't set them.
func slrDecode(r *http.Request, model *awsmodels.Model, op *slrOp, params map[string]string, maxBody int64) (map[string]any, *slrErr) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil || int64(len(raw)) > maxBody {
		return nil, slrError(http.StatusBadRequest, "ValidationException", "request body is unreadable or larger than %d bytes", maxBody)
	}
	in := map[string]any{}
	if strings.TrimSpace(string(raw)) != "" {
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, slrError(http.StatusBadRequest, "ValidationException", "request body is not a valid JSON object")
		}
	}
	shapes := model.Operations[op.Name]
	if problems := model.Validate(shapes.Input, in); len(problems) > 0 {
		return nil, slrError(http.StatusBadRequest, "ValidationException", "%s", strings.Join(problems, "; "))
	}
	conformed, _ := model.Conform(shapes.Input, in).(map[string]any)
	if conformed == nil {
		conformed = map[string]any{}
	}
	if e := slrBind(r, model, shapes.Input, params, conformed); e != nil {
		return nil, e
	}
	return conformed, nil
}

// slrBind binds the URI, query-string and header members of the input shape,
// each decoded to its JSON type and checked against its model shape.
func slrBind(r *http.Request, model *awsmodels.Model, input string, params map[string]string, in map[string]any) *slrErr {
	shape := model.Shapes[input]
	if shape == nil {
		return nil
	}
	required := map[string]bool{}
	for _, name := range shape.Required {
		required[name] = true
	}
	q := r.URL.Query()
	for name, ref := range shape.Members {
		var values []string
		switch ref.Location {
		case "uri":
			if v, ok := params[ref.LocationName]; ok {
				values = []string{v}
			}
		case "querystring":
			values = q[ref.LocationName]
		case "header":
			if v := r.Header.Get(ref.LocationName); v != "" {
				values = []string{v}
			}
		default:
			continue
		}
		if len(values) == 0 {
			if required[name] {
				return slrError(http.StatusBadRequest, "ValidationException", "missing required parameter %s", name)
			}
			continue
		}
		member := model.Shapes[ref.Shape]
		if member == nil {
			continue
		}
		v, e := slrScalar(member, name, values)
		if e != nil {
			return e
		}
		if problems := model.Validate(ref.Shape, v); len(problems) > 0 {
			return slrError(http.StatusBadRequest, "ValidationException", "%s: %s", name, strings.Join(problems, "; "))
		}
		in[name] = v
	}
	return nil
}

func slrScalar(member *awsmodels.ModelShape, name string, values []string) (any, *slrErr) {
	switch member.Type {
	case "list":
		if len(values) > 200 {
			return nil, slrError(http.StatusBadRequest, "ValidationException", "%s takes at most 200 values", name)
		}
		out := make([]any, len(values))
		for i, v := range values {
			out[i] = v
		}
		return out, nil
	case "integer":
		n, err := strconv.ParseInt(values[0], 10, 32)
		if err != nil {
			return nil, slrError(http.StatusBadRequest, "ValidationException", "%s must be an integer", name)
		}
		return float64(n), nil
	case "long":
		n, err := strconv.ParseInt(values[0], 10, 64)
		if err != nil {
			return nil, slrError(http.StatusBadRequest, "ValidationException", "%s must be an integer", name)
		}
		return float64(n), nil
	case "boolean":
		b, err := strconv.ParseBool(values[0])
		if err != nil {
			return nil, slrError(http.StatusBadRequest, "ValidationException", "%s must be true or false", name)
		}
		return b, nil
	}
	return values[0], nil
}

// slrEncode shapes a handler's output to the operation's output shape. The
// round trip through JSON gives Conform plain JSON values; handlers build
// outputs under their store lock and never hand out stored maps.
func slrEncode(model *awsmodels.Model, op string, out map[string]any) []byte {
	raw, err := json.Marshal(out)
	if err != nil {
		return []byte("{}")
	}
	var generic any
	if json.Unmarshal(raw, &generic) != nil {
		return []byte("{}")
	}
	shaped := model.Conform(model.Operations[op].Output, generic)
	if m, ok := shaped.(map[string]any); ok {
		for k, v := range m {
			if s, isStr := v.(string); isStr && s == "" && strings.EqualFold(k, "nextToken") {
				delete(m, k)
			}
		}
	}
	body, err := json.Marshal(shaped)
	if err != nil || string(body) == "null" {
		return []byte("{}")
	}
	return body
}

// slrClaims reports whether r is signed for signing (or unsigned to a host
// that starts with hostPrefix).
func slrClaims(r *http.Request, signing, hostPrefix string) bool {
	hint := sigV4ServiceHint(r)
	if hint != "" {
		return hint == signing
	}
	return strings.HasPrefix(strings.ToLower(r.Host), hostPrefix)
}

func slrBase(r *http.Request) string {
	if r.TLS != nil {
		return "https://" + r.Host
	}
	return "http://" + r.Host
}

// slrPage slices n sorted items by an offset token. Tokens are decimal
// offsets; anything else is a ValidationException.
func slrPage(n int, token string, limit, defaultLimit int) (int, int, string, *slrErr) {
	start := 0
	if token != "" {
		v, err := strconv.ParseInt(token, 10, 32)
		if err != nil || v < 0 || int(v) > n {
			return 0, 0, "", slrError(http.StatusBadRequest, "ValidationException", "invalid pagination token")
		}
		start = int(v)
	}
	if limit <= 0 {
		limit = defaultLimit
	}
	end := start + limit
	if end > n {
		end = n
	}
	next := ""
	if end < n {
		next = strconv.Itoa(end)
	}
	return start, end, next, nil
}

func slrStr(in map[string]any, key string) string {
	s, _ := in[key].(string)
	return s
}

func slrInt(in map[string]any, key string) (int64, bool) {
	f, ok := in[key].(float64)
	return int64(f), ok
}

func slrBool(in map[string]any, key string) bool {
	b, _ := in[key].(bool)
	return b
}

func slrList(in map[string]any, key string) []any {
	l, _ := in[key].([]any)
	return l
}

func slrMap(in map[string]any, key string) map[string]any {
	m, _ := in[key].(map[string]any)
	return m
}

func slrStrings(items []any) []string {
	out := make([]string, 0, len(items))
	for _, v := range items {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// slrClone deep-copies a JSON-like value so outputs never share maps or
// slices with stored records.
func slrClone(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, item := range t {
			out[k] = slrClone(item)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, item := range t {
			out[i] = slrClone(item)
		}
		return out
	case map[string]string:
		out := make(map[string]any, len(t))
		for k, item := range t {
			out[k] = item
		}
		return out
	}
	return v
}

func slrCloneMap(m map[string]any) map[string]any {
	out, _ := slrClone(m).(map[string]any)
	return out
}

func slrEpoch(t time.Time) float64 { return float64(t.UnixMilli()) / 1000 }

// slrTime reads a timestamp member: epoch seconds or an ISO 8601 string.
func slrTime(v any) (time.Time, bool) {
	switch t := v.(type) {
	case float64:
		return time.UnixMilli(int64(t * 1000)).UTC(), true
	case string:
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02"} {
			if parsed, err := time.Parse(layout, t); err == nil {
				return parsed.UTC(), true
			}
		}
		if f, err := strconv.ParseFloat(t, 64); err == nil {
			return time.UnixMilli(int64(f * 1000)).UTC(), true
		}
	}
	return time.Time{}, false
}

// slrHex returns n random bytes as lowercase hex.
func slrHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// slrSortedKeys returns m's keys in order.
func slrSortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
