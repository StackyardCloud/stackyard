package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// A small REST JSON request decoder shared by Outbound Campaigns (v1 and v2),
// AppIntegrations and Connect Health: route by method and URI template, check
// the body against the slim model, then bind URI and query members after
// Conform so a body can never set them. Each service writes its own replies.

const (
	ccmpMaxBody  = 1 << 20
	ccmpAccount  = "123456789012"
	ccmpRegion   = "us-east-1"
	ccmpTimeForm = "2006-01-02T15:04:05.000Z"
	ccmpMaxTags  = 50
	ccmpMaxDoc   = 64 << 10 // stored settings per resource
	ccmpMaxBytes = 16 << 20 // stored settings per store
)

// ccmpRESTOp is one REST JSON operation. Status is the success code when it
// is not 200.
type ccmpRESTOp struct {
	Name, Method, URI string
	Status            int
}

type ccmpErr struct {
	status    int
	code, msg string
	extra     map[string]any
}

func ccmpNewErr(status int, code, format string, args ...any) *ccmpErr {
	return &ccmpErr{status: status, code: code, msg: fmt.Sprintf(format, args...)}
}

// ccmpAPI describes one service for ccmpDecode.
type ccmpAPI struct {
	signing    string // SigV4 signing name
	badRequest string // the service's 400 error code
	model      func() *awsmodels.Model
	ops        []ccmpRESTOp
}

func (api *ccmpAPI) invalid(format string, args ...any) *ccmpErr {
	return ccmpNewErr(http.StatusBadRequest, api.badRequest, format, args...)
}

// ccmpRoute finds the operation whose method and URI template match.
func ccmpRoute(ops []ccmpRESTOp, method, path string) (ccmpRESTOp, map[string]string, bool) {
	for _, op := range ops {
		if op.Method != method {
			continue
		}
		if params, ok := connectPathParams(op.URI, path); ok {
			return op, params, true
		}
	}
	return ccmpRESTOp{}, nil, false
}

// ccmpDecode authenticates, routes and decodes one request.
func (s *Server) ccmpDecode(r *http.Request, api *ccmpAPI) (ccmpRESTOp, map[string]any, *ccmpErr) {
	if r.ContentLength < 0 || r.ContentLength > ccmpMaxBody {
		return ccmpRESTOp{}, nil, api.invalid("request body must declare a Content-Length of at most 1 MiB")
	}
	if ok, status, code, msg, _ := s.validateSigV4WithService(r, api.signing); !ok {
		return ccmpRESTOp{}, nil, ccmpNewErr(status, code, "%s", msg)
	}
	op, params, ok := ccmpRoute(api.ops, r.Method, rawRequestPath(r))
	if !ok {
		return op, nil, ccmpNewErr(http.StatusNotFound, "UnknownOperationException", "unknown operation %s %s", r.Method, rawRequestPath(r))
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, ccmpMaxBody))
	in := map[string]any{}
	if err == nil && strings.TrimSpace(string(raw)) != "" {
		err = json.Unmarshal(raw, &in)
	}
	if err != nil {
		return op, nil, api.invalid("invalid JSON body")
	}
	model := api.model()
	shapes := model.Operations[op.Name]
	if problems := model.Validate(shapes.Input, in); len(problems) > 0 {
		return op, nil, api.invalid("%s", strings.Join(problems, "; "))
	}
	conformed, _ := model.Conform(shapes.Input, in).(map[string]any)
	if conformed == nil {
		conformed = map[string]any{}
	}
	if cerr := ccmpBind(r, api, model, shapes.Input, params, conformed); cerr != nil {
		return op, nil, cerr
	}
	return op, conformed, nil
}

// ccmpBind copies URI and query-string members into in, checked against
// their shapes.
func ccmpBind(r *http.Request, api *ccmpAPI, model *awsmodels.Model, input string, params map[string]string, in map[string]any) *ccmpErr {
	shape := model.Shapes[input]
	if shape == nil {
		return nil
	}
	q := r.URL.Query()
	for name, ref := range shape.Members {
		var v any
		switch ref.Location {
		case "uri":
			p, ok := params[ref.LocationName]
			if !ok {
				continue
			}
			v = p
		case "querystring":
			values := q[ref.LocationName]
			if len(values) == 0 {
				continue
			}
			target := model.Shapes[ref.Shape]
			if target == nil {
				continue
			}
			switch target.Type {
			case "list":
				if len(values) > 50 {
					return api.invalid("%s takes at most 50 values", name)
				}
				items := make([]any, len(values))
				for i, item := range values {
					items[i] = item
				}
				v = items
			case "integer", "long":
				n, err := strconv.ParseInt(values[0], 10, 32)
				if err != nil {
					return api.invalid("%s must be an integer", name)
				}
				v = float64(n)
			case "boolean":
				b, err := strconv.ParseBool(values[0])
				if err != nil {
					return api.invalid("%s must be true or false", name)
				}
				v = b
			default:
				v = values[0]
			}
		default:
			continue
		}
		if problems := model.Validate(ref.Shape, v); len(problems) > 0 {
			return api.invalid("%s: %s", name, strings.Join(problems, "; "))
		}
		in[name] = v
	}
	for _, req := range shape.Required {
		if ref := shape.Members[req]; ref.Location == "uri" || ref.Location == "querystring" {
			if s, ok := in[req].(string); in[req] == nil || (ok && s == "") {
				return api.invalid("missing required member %s", req)
			}
		}
	}
	return nil
}

// ---- small helpers ----

func ccmpStr(in map[string]any, key string) string {
	v, _ := in[key].(string)
	return v
}

func ccmpMap(in map[string]any, key string) map[string]any {
	v, _ := in[key].(map[string]any)
	return v
}

func ccmpList(in map[string]any, key string) []any {
	v, _ := in[key].([]any)
	return v
}

func ccmpInt(in map[string]any, key string, def int) int {
	if v, ok := in[key].(float64); ok {
		// Clamp before converting: a caller can send any JSON number.
		return int(max(min(v, 1<<30), -1))
	}
	return def
}

func ccmpTime(t time.Time) string { return t.UTC().Format(ccmpTimeForm) }

// ccmpCopy deep-copies decoded JSON for storage or output.
func ccmpCopy(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, item := range t {
			out[k] = ccmpCopy(item)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, item := range t {
			out[i] = ccmpCopy(item)
		}
		return out
	}
	return v
}

func ccmpCopyMap(m map[string]any) map[string]any {
	out, _ := ccmpCopy(m).(map[string]any)
	if out == nil {
		out = map[string]any{}
	}
	return out
}

// ccmpJSONSize is the encoded size of a stored document.
func ccmpJSONSize(v any) int {
	raw, _ := json.Marshal(v)
	return len(raw)
}

// ccmpBudget checks that replacing a document of old bytes with one of size
// bytes keeps it and the store's total within bounds.
func ccmpBudget(api *ccmpAPI, total, old, size int) *ccmpErr {
	if size > ccmpMaxDoc {
		return api.invalid("the stored settings must be at most %d bytes", ccmpMaxDoc)
	}
	if total-old+size > ccmpMaxBytes {
		return ccmpNewErr(http.StatusPaymentRequired, "ServiceQuotaExceededException", "the store holds at most %d bytes of settings", ccmpMaxBytes)
	}
	return nil
}

// ccmpUnion returns the single member set in a union value.
func ccmpUnion(v map[string]any) (string, map[string]any, bool) {
	if len(v) != 1 {
		return "", nil, false
	}
	for k, val := range v {
		m, _ := val.(map[string]any)
		return k, m, true
	}
	return "", nil, false
}

// ccmpPage slices n items by an offset token and a page size.
func ccmpPage(api *ccmpAPI, token string, limit, n int) (int, int, string, *ccmpErr) {
	start := 0
	if token != "" {
		v, err := strconv.ParseInt(token, 10, 32)
		if err != nil || v < 0 || int(v) > n {
			return 0, 0, "", api.invalid("the next token is not valid")
		}
		start = int(v)
	}
	if limit < 1 {
		return 0, 0, "", api.invalid("the page size must be positive")
	}
	end := start + min(limit, n-start)
	next := ""
	if end < n {
		next = strconv.Itoa(end)
	}
	return start, end, next, nil
}

func ccmpSortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ccmpTagsFrom reads a tag map from conformed input, refusing reserved keys.
func ccmpTagsFrom(api *ccmpAPI, raw map[string]any) (map[string]string, *ccmpErr) {
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		if strings.HasPrefix(strings.ToLower(k), "aws:") {
			return nil, api.invalid("tag keys starting with aws: are reserved")
		}
		s, _ := v.(string)
		out[k] = s
	}
	if len(out) > ccmpMaxTags {
		return nil, api.invalid("a resource can have at most %d tags", ccmpMaxTags)
	}
	return out, nil
}

// ccmpMergeTags returns a new tag map holding cur plus add, or an error when
// the result passes the cap.
func ccmpMergeTags(api *ccmpAPI, cur map[string]string, add map[string]string) (map[string]string, *ccmpErr) {
	out := make(map[string]string, len(cur)+len(add))
	for k, v := range cur {
		out[k] = v
	}
	for k, v := range add {
		out[k] = v
	}
	if len(out) > ccmpMaxTags {
		return nil, api.invalid("a resource can have at most %d tags", ccmpMaxTags)
	}
	return out, nil
}

func ccmpWithoutTags(cur map[string]string, keys []any) map[string]string {
	out := make(map[string]string, len(cur))
	for k, v := range cur {
		out[k] = v
	}
	for _, k := range keys {
		if s, ok := k.(string); ok {
			delete(out, s)
		}
	}
	return out
}

func ccmpTagsOut(tags map[string]string) map[string]any {
	out := make(map[string]any, len(tags))
	for k, v := range tags {
		out[k] = v
	}
	return out
}
