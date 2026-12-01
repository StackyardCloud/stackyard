package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
	lambdasvc "github.com/stackyard/stackyard/internal/services/lambda"
)

// AWS Lambda Core (network connectors, custom runtimes), Lambda Web and
// Lambda MicroVMs are REST JSON APIs signed "lambda", exactly like Lambda.
// Their routers sit just ahead of Lambda's and claim a request only when it
// is signed for lambda (or unsigned to a lambda.* host) AND its path starts
// with a version prefix the Lambda API never uses (/2026-04-04/network-connectors,
// /2026-10-01/runtimes, /2025-03-07/..., /2025-09-09/...). The one shared
// path, Lambda's /2017-03-31/tags/{arn}, is claimed only for microvm-image
// and network-connector ARNs, which Lambda has no record of.

const (
	lcoreMaxBody = 256 << 10
	lcoreAccount = lambdasvc.DefaultAccountID
	lcoreRegion  = lambdasvc.DefaultRegion
	lcoreMaxTags = 50
)

type lcoreErr struct {
	status                    int
	code, msg, resID, resType string
}

func lcoreInvalid(format string, args ...any) *lcoreErr {
	return &lcoreErr{status: http.StatusBadRequest, code: "InvalidParameterValueException", msg: fmt.Sprintf(format, args...)}
}

func lcoreNotFound(format string, args ...any) *lcoreErr {
	return &lcoreErr{status: http.StatusNotFound, code: "ResourceNotFoundException", msg: fmt.Sprintf(format, args...)}
}

func lcoreConflict(format string, args ...any) *lcoreErr {
	return &lcoreErr{status: http.StatusConflict, code: "ResourceConflictException", msg: fmt.Sprintf(format, args...)}
}

func lcoreQuota(format string, args ...any) *lcoreErr {
	return &lcoreErr{status: http.StatusBadRequest, code: "ServiceQuotaExceededException", msg: fmt.Sprintf(format, args...)}
}

// lcoreOp is one REST operation: name, method, URI template, success status.
type lcoreOp struct {
	Name, Method, URI string
	Status            int
}

type lcoreHandler func(s *Server, in map[string]any) (map[string]any, *lcoreErr)

// lcoreAPI describes one of the three services for lcoreServe.
type lcoreAPI struct {
	ops      []lcoreOp
	model    func() *awsmodels.Model
	handlers map[string]lcoreHandler
	invalid  func(format string, args ...any) *lcoreErr
	fail     func(http.ResponseWriter, *lcoreErr)
}

var lcoreService = &lcoreAPI{
	ops:      lcoreOperations,
	model:    awsmodels.LambdaCoreModel,
	handlers: lcoreHandlers,
	invalid:  lcoreInvalid,
	fail:     respondLcoreError,
}

var lcoreHandlers = map[string]lcoreHandler{
	"CreateNetworkConnector":       (*Server).lcoreCreateConnector,
	"DeleteNetworkConnector":       (*Server).lcoreDeleteConnector,
	"GetNetworkConnector":          (*Server).lcoreGetConnector,
	"ListNetworkConnectorVersions": (*Server).lcoreListConnectorVersions,
	"ListNetworkConnectors":        (*Server).lcoreListConnectors,
	"UpdateNetworkConnector":       (*Server).lcoreUpdateConnector,
	"CreateRuntime":                (*Server).lcoreCreateRuntime,
	"CreateRuntimeAlias":           (*Server).lcoreCreateAlias,
	"CreateRuntimeVersion":         (*Server).lcoreCreateVersion,
	"DeleteRuntime":                (*Server).lcoreDeleteRuntime,
	"DeleteRuntimeAlias":           (*Server).lcoreDeleteAlias,
	"DeleteRuntimeVersion":         (*Server).lcoreDeleteVersion,
	"GetRuntime":                   (*Server).lcoreGetRuntime,
	"GetRuntimeAlias":              (*Server).lcoreGetAlias,
	"GetRuntimeVersion":            (*Server).lcoreGetVersion,
	"ListRuntimeAliases":           (*Server).lcoreListAliases,
	"ListRuntimeVersions":          (*Server).lcoreListVersions,
	"ListRuntimes":                 (*Server).lcoreListRuntimes,
	"RestoreRuntime":               (*Server).lcoreRestoreRuntime,
	"UpdateRuntime":                (*Server).lcoreUpdateRuntime,
	"UpdateRuntimeAlias":           (*Server).lcoreUpdateAlias,
	"UpdateRuntimeVersion":         (*Server).lcoreUpdateVersion,
}

// lcoreSignedForLambda reports whether r is signed for lambda, or unsigned
// and sent to a lambda.* host.
func lcoreSignedForLambda(r *http.Request) bool {
	hint := sigV4ServiceHint(r)
	return hint == "lambda" || (hint == "" && strings.HasPrefix(strings.ToLower(r.Host), "lambda."))
}

// lcoreHasPrefix reports whether path is one of prefixes or below one.
func lcoreHasPrefix(path string, prefixes ...string) bool {
	for _, p := range prefixes {
		if path == p || strings.HasPrefix(path, p+"/") {
			return true
		}
	}
	return false
}

func (s *Server) handleLambdaCoreRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	if !lcoreSignedForLambda(r) || !lcoreHasPrefix(rawRequestPath(r), "/2026-04-04/network-connectors", "/2026-10-01/runtimes") {
		return false
	}
	return s.lcoreServe(w, r, lcoreService)
}

func respondLcoreError(w http.ResponseWriter, e *lcoreErr) {
	body, _ := json.Marshal(map[string]string{"Type": "User", "message": e.msg})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-ErrorType", e.code)
	w.WriteHeader(e.status)
	_, _ = w.Write(body)
}

func lcoreMatch(ops []lcoreOp, method, path string) (*lcoreOp, map[string]string) {
	for i := range ops {
		if ops[i].Method != method {
			continue
		}
		if params, ok := connectPathParams(ops[i].URI, path); ok {
			return &ops[i], params
		}
	}
	return nil, nil
}

// lcoreServe validates, routes and answers one request for api.
func (s *Server) lcoreServe(w http.ResponseWriter, r *http.Request, api *lcoreAPI) bool {
	if r.ContentLength < 0 || r.ContentLength > lcoreMaxBody {
		api.fail(w, api.invalid("request body must declare a Content-Length of at most %d bytes", lcoreMaxBody))
		return true
	}
	if ok, status, code, msg, _ := s.validateSigV4WithService(r, "lambda"); !ok {
		api.fail(w, &lcoreErr{status: status, code: code, msg: msg})
		return true
	}
	op, params := lcoreMatch(api.ops, r.Method, rawRequestPath(r))
	if op == nil {
		e := api.invalid("unknown operation %s %s", r.Method, r.URL.Path)
		e.status = http.StatusNotFound
		e.code = "UnknownOperationException"
		api.fail(w, e)
		return true
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, lcoreMaxBody))
	in := map[string]any{}
	if err == nil && len(bytes.TrimSpace(raw)) > 0 {
		err = json.Unmarshal(raw, &in)
	}
	if err != nil {
		api.fail(w, api.invalid("invalid JSON body"))
		return true
	}
	model := api.model()
	shapes := model.Operations[op.Name]
	if problems := model.Validate(shapes.Input, in); len(problems) > 0 {
		api.fail(w, api.invalid("%s", strings.Join(problems, "; ")))
		return true
	}
	conformed, _ := model.Conform(shapes.Input, in).(map[string]any)
	if conformed == nil {
		conformed = map[string]any{}
	}
	// URI, query and header members are bound after Conform so a body can't set them.
	if e := lcoreBindLocated(r, model, shapes.Input, params, conformed, api.invalid); e != nil {
		api.fail(w, e)
		return true
	}
	out, e := api.handlers[op.Name](s, conformed)
	if e != nil {
		api.fail(w, e)
		return true
	}
	if shapes.Output == "" {
		w.WriteHeader(op.Status)
		return true
	}
	// Handlers build out under their store lock from copy-on-write records.
	body, _ := json.Marshal(model.Conform(shapes.Output, out))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(op.Status)
	_, _ = w.Write(body)
	return true
}

// lcoreBindLocated binds the URI, query-string and header members of the
// input shape, each decoded to its JSON type and checked against its shape.
func lcoreBindLocated(r *http.Request, model *awsmodels.Model, input string, params map[string]string, in map[string]any, invalid func(string, ...any) *lcoreErr) *lcoreErr {
	shape := model.Shapes[input]
	if shape == nil {
		return nil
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
			values = r.Header.Values(ref.LocationName)
		default:
			continue
		}
		if len(values) == 0 {
			if containsString(shape.Required, name) {
				return invalid("missing required parameter %s", name)
			}
			continue
		}
		member := model.Shapes[ref.Shape]
		if member == nil {
			continue
		}
		var v any = values[0]
		switch member.Type {
		case "list":
			if len(values) > 200 {
				return invalid("%s takes at most 200 values", name)
			}
			v = c9AnyStrings(values)
		case "integer", "long":
			n, err := strconv.ParseInt(strings.TrimSpace(values[0]), 10, 32)
			if err != nil {
				return invalid("%s must be an integer", name)
			}
			v = float64(n)
		case "boolean":
			b, err := strconv.ParseBool(values[0])
			if err != nil {
				return invalid("%s must be a boolean", name)
			}
			v = b
		}
		if problems := model.Validate(ref.Shape, v); len(problems) > 0 {
			return invalid("%s: %s", name, strings.Join(problems, "; "))
		}
		in[name] = v
	}
	return nil
}

func lcoreStr(in map[string]any, key string) string {
	v, _ := in[key].(string)
	return v
}

// lcoreInt reads an integer member, clamped to the int32 range.
func lcoreInt(in map[string]any, key string) (int, bool) {
	v, ok := in[key].(float64)
	if !ok {
		return 0, false
	}
	return int(math.Max(math.MinInt32, math.Min(math.MaxInt32, v))), true
}

func lcoreObj(in map[string]any, key string) map[string]any {
	v, _ := in[key].(map[string]any)
	return v
}

func lcoreList(in map[string]any, key string) []any {
	v, _ := in[key].([]any)
	return v
}

func lcoreStrings(items []any) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		if v, ok := item.(string); ok {
			out = append(out, v)
		}
	}
	return out
}

func lcoreISO(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// lcorePage slices n items by an offset token and a page size.
func lcorePage(token string, n, limit, def int) (int, int, string, bool) {
	start := 0
	if token != "" {
		v, err := strconv.ParseInt(token, 10, 32)
		if err != nil || v < 0 || int(v) > n {
			return 0, 0, "", false
		}
		start = int(v)
	}
	if limit <= 0 {
		limit = def
	}
	end := start + limit
	if end > n {
		end = n
	}
	next := ""
	if end < n {
		next = strconv.Itoa(end)
	}
	return start, end, next, true
}

// lcoreMergeTags returns a copy of current with add applied, refusing
// reserved keys and more than lcoreMaxTags tags.
func lcoreMergeTags(current map[string]string, add map[string]any) (map[string]string, bool) {
	out := make(map[string]string, len(current)+len(add))
	for k, v := range current {
		out[k] = v
	}
	for k, v := range add {
		s, _ := v.(string)
		if strings.HasPrefix(strings.ToLower(k), "aws:") {
			return nil, false
		}
		out[k] = s
	}
	return out, len(out) <= lcoreMaxTags
}

func lcoreDropTags(current map[string]string, keys []string) map[string]string {
	out := make(map[string]string, len(current))
	for k, v := range current {
		if !containsString(keys, k) {
			out[k] = v
		}
	}
	return out
}

func lcoreTagsOut(tags map[string]string) map[string]any {
	out := make(map[string]any, len(tags))
	for k, v := range tags {
		out[k] = v
	}
	return out
}

func lcoreSortedKeys[T any](m map[string]T) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// lcoreArnTail returns the part of an ARN after "<resourceType>:" or
// "<resourceType>/" when the ARN names that type, else ref unchanged.
func lcoreArnTail(ref, resourceType string) string {
	if !strings.HasPrefix(ref, "arn:") {
		return ref
	}
	for _, sep := range []string{":" + resourceType + ":", ":" + resourceType + "/"} {
		if i := strings.Index(ref, sep); i >= 0 {
			return ref[i+len(sep):]
		}
	}
	return ref
}

// lcoreUnescape decodes a path segment, keeping it when it is malformed.
func lcoreUnescape(v string) string {
	if out, err := url.PathUnescape(v); err == nil {
		return out
	}
	return v
}
