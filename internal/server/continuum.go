package server

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// AWS Continuum: REST JSON, signed continuum. Only requests signed for
// continuum (or unsigned to a continuum.* host) are claimed. Code scans read
// the environment's sources from Stackyard S3 (S3 integrations) and
// CodeCommit (repository sources) and run CodeGuru Security's built-in rules
// over them (continuum_scan.go).
//
// ctmServe is the small REST JSON server this file and
// networksecuritymanager.go share: body limits, SigV4, routing, model
// validation, URI/query binding and the per-operation success status.

const (
	ctmMaxBody   = 256 << 10
	ctmAccount   = "123456789012"
	ctmRegion    = "us-east-1"
	ctmMaxPage   = 100
	ctmMaxTokens = 1000 // remembered client tokens per store
)

// ctmOp is one REST operation: name, method, URI template, success status.
type ctmOp struct {
	Name, Method, URI string
	Status            int
}

type ctmErr struct {
	status                    int
	code, msg, resID, resType string
}

type ctmHandler func(s *Server, in map[string]any) (map[string]any, *ctmErr)

// ctmAPI describes one service served by ctmServe.
type ctmAPI struct {
	signing, host string // SigV4 signing name; host prefix for unsigned requests
	ops           []ctmOp
	model         func() *awsmodels.Model
	handlers      map[string]ctmHandler
	invalid       func(format string, args ...any) *ctmErr
	fail          func(http.ResponseWriter, *ctmErr)
}

func ctmValidation(format string, args ...any) *ctmErr {
	return &ctmErr{status: http.StatusBadRequest, code: "ValidationException", msg: fmt.Sprintf(format, args...)}
}

func ctmNotFound(resType, id, format string, args ...any) *ctmErr {
	return &ctmErr{status: http.StatusNotFound, code: "ResourceNotFoundException", msg: fmt.Sprintf(format, args...), resID: id, resType: resType}
}

func ctmConflict(resType, id, format string, args ...any) *ctmErr {
	return &ctmErr{status: http.StatusConflict, code: "ConflictException", msg: fmt.Sprintf(format, args...), resID: id, resType: resType}
}

func ctmQuota(resType, format string, args ...any) *ctmErr {
	return &ctmErr{status: http.StatusPaymentRequired, code: "ServiceQuotaExceededException", msg: fmt.Sprintf(format, args...), resType: resType}
}

func ctmDenied(format string, args ...any) *ctmErr {
	return &ctmErr{status: http.StatusForbidden, code: "AccessDeniedException", msg: fmt.Sprintf(format, args...)}
}

var ctmService = &ctmAPI{
	signing:  "continuum",
	host:     "continuum.",
	ops:      ctmOperations,
	model:    awsmodels.ContinuumModel,
	handlers: ctmHandlers,
	invalid:  ctmValidation,
	fail:     respondCtmError,
}

var ctmHandlers = map[string]ctmHandler{
	"AssociateCollector":                  (*Server).ctmAssociateCollector,
	"CreateCodeFinding":                   (*Server).ctmCreateCodeFinding,
	"CreateCodeScan":                      (*Server).ctmCreateCodeScan,
	"CreateCollector":                     (*Server).ctmCreateCollector,
	"CreateEnvironment":                   (*Server).ctmCreateEnvironment,
	"CreateIntegration":                   (*Server).ctmCreateIntegration,
	"DeleteCollector":                     (*Server).ctmDeleteCollector,
	"DeleteEnvironment":                   (*Server).ctmDeleteEnvironment,
	"DeleteIntegration":                   (*Server).ctmDeleteIntegration,
	"DisassociateCollector":               (*Server).ctmDisassociateCollector,
	"GetCodeFinding":                      (*Server).ctmGetCodeFinding,
	"GetCodeIssue":                        (*Server).ctmGetCodeIssue,
	"GetCodeIssueArtifact":                (*Server).ctmGetCodeIssueArtifact,
	"GetCodeScan":                         (*Server).ctmGetCodeScan,
	"GetCollector":                        (*Server).ctmGetCollector,
	"GetCollectorDataAccessAuthorization": (*Server).ctmGetDataAccessAuthorization,
	"GetEnvironment":                      (*Server).ctmGetEnvironment,
	"GetIntegration":                      (*Server).ctmGetIntegration,
	"GetResourcePolicy":                   (*Server).ctmGetResourcePolicy,
	"ListAssociatedCollectors":            (*Server).ctmListAssociatedCollectors,
	"ListAssociatedEnvironments":          (*Server).ctmListAssociatedEnvironments,
	"ListCodeFindings":                    (*Server).ctmListCodeFindings,
	"ListCodeIssueArtifacts":              (*Server).ctmListCodeIssueArtifacts,
	"ListCodeIssues":                      (*Server).ctmListCodeIssues,
	"ListCodeScans":                       (*Server).ctmListCodeScans,
	"ListCollectors":                      (*Server).ctmListCollectors,
	"ListEnvironments":                    (*Server).ctmListEnvironments,
	"ListIntegrations":                    (*Server).ctmListIntegrations,
	"PutResourcePolicy":                   (*Server).ctmPutResourcePolicy,
	"StartIntegrationAuthorization":       (*Server).ctmStartIntegrationAuthorization,
	"UpdateCollector":                     (*Server).ctmUpdateCollector,
	"UpdateEnvironment":                   (*Server).ctmUpdateEnvironment,
	"UpdateIntegration":                   (*Server).ctmUpdateIntegration,
}

func (s *Server) handleContinuumRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	return s.ctmServe(w, r, ctmService)
}

func respondCtmError(w http.ResponseWriter, e *ctmErr) {
	payload := map[string]string{"message": e.msg}
	if e.code == "ServiceQuotaExceededException" {
		payload["serviceCode"], payload["quotaCode"] = "continuum", e.resType
	}
	body, _ := json.Marshal(payload)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-ErrorType", e.code)
	w.WriteHeader(e.status)
	_, _ = w.Write(body)
}

// ctmClaims reports whether r is signed for api's service, or unsigned and
// sent to its host.
func ctmClaims(r *http.Request, api *ctmAPI) bool {
	hint := sigV4ServiceHint(r)
	return hint == api.signing || (hint == "" && strings.HasPrefix(strings.ToLower(r.Host), api.host))
}

func ctmMatch(ops []ctmOp, method, path string) (*ctmOp, map[string]string) {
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

// ctmServe validates, routes and answers one request for api. It returns
// false (leaving the request to later routers) unless r is api's traffic.
func (s *Server) ctmServe(w http.ResponseWriter, r *http.Request, api *ctmAPI) bool {
	if !ctmClaims(r, api) {
		return false
	}
	if r.ContentLength < 0 || r.ContentLength > ctmMaxBody {
		api.fail(w, api.invalid("request body must declare a Content-Length of at most %d bytes", ctmMaxBody))
		return true
	}
	if ok, status, code, msg, _ := s.validateSigV4WithService(r, api.signing); !ok {
		api.fail(w, &ctmErr{status: status, code: code, msg: msg})
		return true
	}
	op, params := ctmMatch(api.ops, r.Method, rawRequestPath(r))
	if op == nil {
		e := api.invalid("unknown operation %s %s", r.Method, r.URL.Path)
		e.status, e.code = http.StatusNotFound, "UnknownOperationException"
		api.fail(w, e)
		return true
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, ctmMaxBody))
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
	// URI and query members are bound after Conform so a body can't set them.
	if e := ctmBindLocated(r, model, shapes.Input, params, conformed, api.invalid); e != nil {
		api.fail(w, e)
		return true
	}
	// Handlers that touch S3 for the caller authorize as that caller.
	out, e := api.handlers[op.Name](s, s.withS3Caller(conformed, r))
	if e != nil {
		api.fail(w, e)
		return true
	}
	if shapes.Output == "" || op.Status == http.StatusNoContent {
		w.WriteHeader(op.Status)
		return true
	}
	if out["nextToken"] == "" {
		delete(out, "nextToken")
	}
	// Handlers build out under their store lock from copy-on-write records.
	body, _ := json.Marshal(model.Conform(shapes.Output, out))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(op.Status)
	_, _ = w.Write(body)
	return true
}

// ctmBindLocated binds the URI and query-string members of the input shape,
// each decoded to its JSON type and checked against its shape.
func ctmBindLocated(r *http.Request, model *awsmodels.Model, input string, params map[string]string, in map[string]any, invalid func(string, ...any) *ctmErr) *ctmErr {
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
		}
		if problems := model.Validate(ref.Shape, v); len(problems) > 0 {
			return invalid("%s: %s", name, strings.Join(problems, "; "))
		}
		in[name] = v
	}
	return nil
}

// ctmPage slices n items by an offset token and maxResults (default and
// ceiling ctmMaxPage). The returned token is "" on the last page.
func ctmPage(in map[string]any, n int, invalid func(string, ...any) *ctmErr) (int, int, string, *ctmErr) {
	start := 0
	if tok := ctmStr(in, "nextToken"); tok != "" {
		v, err := strconv.ParseInt(tok, 10, 32)
		if err != nil || v < 0 || int(v) > n {
			return 0, 0, "", invalid("invalid nextToken")
		}
		start = int(v)
	}
	limit := ctmMaxPage
	if v, ok := ctmInt(in, "maxResults"); ok && v > 0 && v < limit {
		limit = v
	}
	end := min(start+limit, n)
	next := ""
	if end < n {
		next = strconv.Itoa(end)
	}
	return start, end, next, nil
}

func ctmStr(in map[string]any, key string) string {
	v, _ := in[key].(string)
	return v
}

func ctmObj(in map[string]any, key string) map[string]any {
	v, _ := in[key].(map[string]any)
	return v
}

func ctmList(in map[string]any, key string) []any {
	v, _ := in[key].([]any)
	return v
}

func ctmBool(in map[string]any, key string, def bool) bool {
	if v, ok := in[key].(bool); ok {
		return v
	}
	return def
}

// ctmInt reads an integer member, clamped to the int32 range.
func ctmInt(in map[string]any, key string) (int, bool) {
	v, ok := in[key].(float64)
	if !ok || math.IsNaN(v) {
		return 0, false
	}
	return int(math.Max(math.MinInt32, math.Min(math.MaxInt32, v))), true
}

// ctmUnionMember returns the one member set in a union value, or "".
func ctmUnionMember(u map[string]any) (string, int) {
	name, n := "", 0
	for k, v := range u {
		if v != nil {
			name, n = k, n+1
		}
	}
	return name, n
}

func ctmEpoch(t time.Time) float64 { return float64(t.UnixMilli()) / 1000 }

// ctmNewID returns a random lowercase hex id of n bytes.
func ctmNewID(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// ctmClone deep-copies a decoded JSON value so stored records never share
// maps with a request or a response.
func ctmClone(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, item := range t {
			out[k] = ctmClone(item)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, item := range t {
			out[i] = ctmClone(item)
		}
		return out
	}
	return v
}

func ctmCloneMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out, _ := ctmClone(m).(map[string]any)
	return out
}
