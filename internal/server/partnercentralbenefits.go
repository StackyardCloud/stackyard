package server

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// AWS Partner Central Benefits: awsJson1_0, X-Amz-Target
// PartnerCentralBenefitsService.*, signed partnercentral-benefits. The awsJson
// plumbing here (pcbenJSONAPI, pcbenServe) also serves Partner Central Channel
// and Marketplace Commerce Analytics. Benefit applications and allocations live
// in partnercentralbenefits_store.go.

const (
	// ponytail: 64 KiB is far above any request these APIs take (the largest,
	// a benefit application with 30 files and a details document, is ~20 KiB).
	pcbenMaxBody = 64 << 10
	pcbenAccount = "123456789012"
	pcbenRegion  = "us-east-1"
)

type pcbenErr struct {
	status    int
	code, msg string
	extra     map[string]any
}

func pcbenErrorf(status int, code, format string, args ...any) *pcbenErr {
	return &pcbenErr{status: status, code: code, msg: fmt.Sprintf(format, args...)}
}

func pcbenInvalid(format string, args ...any) *pcbenErr {
	return pcbenErrorf(http.StatusBadRequest, "ValidationException", format, args...)
}

func pcbenNotFound(format string, args ...any) *pcbenErr {
	return pcbenErrorf(http.StatusNotFound, "ResourceNotFoundException", format, args...)
}

func pcbenConflict(format string, args ...any) *pcbenErr {
	return pcbenErrorf(http.StatusConflict, "ConflictException", format, args...)
}

func pcbenQuota(format string, args ...any) *pcbenErr {
	return pcbenErrorf(http.StatusPaymentRequired, "ServiceQuotaExceededException", format, args...)
}

// pcbenRequest is one decoded call: the model-conformed input, who made it
// (for work done on the caller's behalf in other services) and when.
type pcbenRequest struct {
	in     map[string]any
	caller s3Caller
	now    time.Time
}

type pcbenHandler func(s *Server, req pcbenRequest) (map[string]any, *pcbenErr)

// pcbenJSONAPI describes one awsJson service served by pcbenServe. msgKey is
// the error message member ("message" or "Message"); reasonKey, when set, is
// where a validation reason goes.
type pcbenJSONAPI struct {
	prefix, signing, host, contentType, invalidCode, msgKey, reasonKey, invalidReason string
	model                                                                             func() *awsmodels.Model
	handlers                                                                          map[string]pcbenHandler
}

var pcbenAPI = &pcbenJSONAPI{
	prefix: "PartnerCentralBenefitsService.", signing: "partnercentral-benefits", host: "partnercentral-benefits.",
	contentType: "application/x-amz-json-1.0", invalidCode: "ValidationException", msgKey: "Message",
	reasonKey: "Reason", invalidReason: "fieldValidationFailed", model: awsmodels.PartnerCentralBenefitsModel,
}

func init() {
	pcbenAPI.handlers = map[string]pcbenHandler{
		"AmendBenefitApplication":                (*Server).pcbenAmend,
		"AssociateBenefitApplicationResource":    (*Server).pcbenAssociate,
		"CancelBenefitApplication":               (*Server).pcbenCancel,
		"CreateBenefitApplication":               (*Server).pcbenCreate,
		"DisassociateBenefitApplicationResource": (*Server).pcbenDisassociate,
		"GetBenefit":                             (*Server).pcbenGetBenefit,
		"GetBenefitAllocation":                   (*Server).pcbenGetAllocation,
		"GetBenefitApplication":                  (*Server).pcbenGetApplication,
		"ListBenefitAllocations":                 (*Server).pcbenListAllocations,
		"ListBenefitApplications":                (*Server).pcbenListApplications,
		"ListBenefits":                           (*Server).pcbenListBenefits,
		"ListTagsForResource":                    (*Server).pcbenListTags,
		"RecallBenefitApplication":               (*Server).pcbenRecall,
		"SubmitBenefitApplication":               (*Server).pcbenSubmit,
		"TagResource":                            (*Server).pcbenTagResource,
		"UntagResource":                          (*Server).pcbenUntagResource,
		"UpdateBenefitApplication":               (*Server).pcbenUpdate,
	}
}

func (s *Server) handlePartnerCentralBenefitsJSONRouter(w http.ResponseWriter, r *http.Request) bool {
	return s.pcbenServe(w, r, pcbenAPI)
}

// pcbenClaims reports whether r is api's traffic: a POST whose X-Amz-Target
// has api.prefix, signed for api.signing (or unsigned to api's host). Requests
// signed for any other service are left to their own routers.
func pcbenClaims(r *http.Request, api *pcbenJSONAPI) (string, bool) {
	if r.Method != http.MethodPost {
		return "", false
	}
	op, ok := strings.CutPrefix(strings.TrimSpace(r.Header.Get("X-Amz-Target")), api.prefix)
	if !ok {
		return "", false
	}
	switch sigV4ServiceHint(r) {
	case api.signing:
		return op, true
	case "":
		return op, strings.HasPrefix(strings.ToLower(r.Host), api.host)
	}
	return "", false
}

// pcbenServe checks the body length and signature, validates and conforms the
// input against the CLI model, runs the handler and writes its output
// conformed to the output shape.
func (s *Server) pcbenServe(w http.ResponseWriter, r *http.Request, api *pcbenJSONAPI) bool {
	op, ok := pcbenClaims(r, api)
	if !ok {
		return false
	}
	// A declared length bounds what is read; chunked bodies are refused.
	if r.ContentLength < 0 || r.ContentLength > pcbenMaxBody {
		pcbenRespondError(w, api, pcbenErrorf(http.StatusBadRequest, api.invalidCode, "request body must declare a Content-Length of at most %d bytes", pcbenMaxBody))
		return true
	}
	if ok, status, code, msg, _ := s.validateSigV4WithService(r, api.signing); !ok {
		pcbenRespondError(w, api, &pcbenErr{status: status, code: code, msg: msg})
		return true
	}
	h := api.handlers[op]
	if h == nil {
		pcbenRespondError(w, api, pcbenErrorf(http.StatusBadRequest, "UnknownOperationException", "unknown operation %s", op))
		return true
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, pcbenMaxBody))
	in := map[string]any{}
	if err == nil && strings.TrimSpace(string(raw)) != "" {
		err = json.Unmarshal(raw, &in)
	}
	if err != nil {
		pcbenRespondError(w, api, pcbenErrorf(http.StatusBadRequest, "SerializationException", "invalid JSON body"))
		return true
	}
	model := api.model()
	shapes := model.Operations[op]
	if problems := model.Validate(shapes.Input, in); len(problems) > 0 {
		pcbenRespondError(w, api, pcbenErrorf(http.StatusBadRequest, api.invalidCode, "%s", strings.Join(problems, "; ")))
		return true
	}
	// Conform drops members the input shape doesn't define, so callers can't
	// reach the store's own fields.
	conformed, _ := model.Conform(shapes.Input, in).(map[string]any)
	if conformed == nil {
		conformed = map[string]any{}
	}
	out, perr := h(s, pcbenRequest{in: conformed, caller: s.s3CallerOf(r), now: time.Now().UTC()})
	if perr != nil {
		pcbenRespondError(w, api, perr)
		return true
	}
	// Handlers build their output under their store lock; nothing in it is
	// shared with stored records.
	for _, k := range []string{"nextToken", "NextToken"} {
		if out[k] == "" {
			delete(out, k)
		}
	}
	body, _ := json.Marshal(model.Conform(shapes.Output, out))
	w.Header().Set("Content-Type", api.contentType)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
	return true
}

func pcbenRespondError(w http.ResponseWriter, api *pcbenJSONAPI, e *pcbenErr) {
	payload := map[string]any{"__type": e.code, api.msgKey: e.msg}
	if e.code == "ValidationException" && api.reasonKey != "" {
		payload[api.reasonKey] = api.invalidReason
	}
	for k, v := range e.extra {
		payload[k] = v
	}
	body, _ := json.Marshal(payload)
	w.Header().Set("Content-Type", api.contentType)
	w.Header().Set("X-Amzn-ErrorType", e.code)
	w.WriteHeader(e.status)
	_, _ = w.Write(body)
}

// ---- request helpers (shared with Partner Central Channel and MCA) ----

func pcbenStr(in map[string]any, key string) string {
	v, _ := in[key].(string)
	return v
}

func pcbenMap(in map[string]any, key string) map[string]any {
	v, _ := in[key].(map[string]any)
	return v
}

func pcbenList(in map[string]any, key string) []any {
	v, _ := in[key].([]any)
	return v
}

func pcbenStrings(in map[string]any, key string) []string {
	var out []string
	for _, v := range pcbenList(in, key) {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// pcbenInt reads an optional integer member; the model has checked its range.
func pcbenInt(in map[string]any, key string, def int) int {
	if v, ok := in[key].(float64); ok {
		return int(v)
	}
	return def
}

// pcbenTime reads a timestamp member sent as epoch seconds or RFC 3339.
func pcbenTime(in map[string]any, key string) (time.Time, bool, *pcbenErr) {
	switch v := in[key].(type) {
	case float64:
		sec := int64(v)
		return time.Unix(sec, int64((v-float64(sec))*1e9)).UTC(), true, nil
	case string:
		t, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			return time.Time{}, false, pcbenInvalid("%s is not a valid timestamp", key)
		}
		return t.UTC(), true, nil
	}
	return time.Time{}, false, nil
}

func pcbenEpoch(t time.Time) float64 { return float64(t.UnixMilli()) / 1000 }

// pcbenEpochOrNil leaves unset timestamps out of the output.
func pcbenEpochOrNil(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return pcbenEpoch(t)
}

// pcbenPage slices n items by an offset token and a page size.
func pcbenPage(token string, n, limit int) (int, int, string, *pcbenErr) {
	start := 0
	if token != "" {
		v, err := strconv.ParseInt(token, 10, 32)
		if err != nil || v < 0 || int(v) > n {
			return 0, 0, "", pcbenInvalid("the pagination token is not valid")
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

const pcbenIDChars = "0123456789abcdefghijklmnopqrstuvwxyz"

// pcbenID returns prefix followed by n random [0-9a-z] characters.
func pcbenID(prefix string, n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = pcbenIDChars[int(b[i])%len(pcbenIDChars)]
	}
	return prefix + string(b)
}

func pcbenAnyStrings(items []string) []any {
	out := make([]any, len(items))
	for i, v := range items {
		out[i] = v
	}
	return out
}

func pcbenContains(list []string, v string) bool {
	for _, item := range list {
		if item == v {
			return true
		}
	}
	return false
}

// pcbenCopyJSON deep-copies a decoded JSON value so stored documents never
// share maps or slices with a request or a response.
func pcbenCopyJSON(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, item := range t {
			out[k] = pcbenCopyJSON(item)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, item := range t {
			out[i] = pcbenCopyJSON(item)
		}
		return out
	}
	return v
}

// pcbenIdentifier resolves an ID-or-ARN identifier to its trailing ID.
func pcbenIdentifier(identifier string) string {
	if strings.HasPrefix(identifier, "arn:") {
		return identifier[strings.LastIndex(identifier, "/")+1:]
	}
	return identifier
}
