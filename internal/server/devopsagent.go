package server

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	"github.com/stackyard/stackyard/internal/awsmodels"
)

// AWS DevOps Agent: REST JSON, signed aidevops. The SDKs send control-plane
// calls to a cp. host and data-plane calls to a dp. host; only requests
// signed for aidevops (or unsigned to an aidevops host) are claimed, so the
// DevOps Guru, CodeGuru and other routers keep their /tags, /v1 and the rest
// of their paths. State lives in devopsagent_store.go and the per-area files.

const (
	dvoaMaxBody = 2 << 20 // asset files arrive base64 encoded in the JSON body
	dvoaAccount = "123456789012"
	dvoaRegion  = "us-east-1"
)

type dvoaErr struct {
	status            int
	code, msg, reason string
}

func dvoaValidation(format string, args ...any) *dvoaErr {
	return &dvoaErr{status: http.StatusBadRequest, code: "ValidationException", msg: fmt.Sprintf(format, args...)}
}

func dvoaNotFound(format string, args ...any) *dvoaErr {
	return &dvoaErr{status: http.StatusNotFound, code: "ResourceNotFoundException", msg: fmt.Sprintf(format, args...)}
}

func dvoaConflict(format string, args ...any) *dvoaErr {
	return &dvoaErr{status: http.StatusConflict, code: "ConflictException", msg: fmt.Sprintf(format, args...)}
}

func dvoaQuota(format string, args ...any) *dvoaErr {
	return &dvoaErr{status: http.StatusPaymentRequired, code: "ServiceQuotaExceededException", msg: fmt.Sprintf(format, args...)}
}

func dvoaTooLarge(format string, args ...any) *dvoaErr {
	return &dvoaErr{status: http.StatusRequestEntityTooLarge, code: "ContentSizeExceededException", msg: fmt.Sprintf(format, args...)}
}

// dvoaHandler serves one operation (SendMessage, which streams its reply,
// is served by dvoaSendMessageEvents) from its model-checked input (body, URI,
// query and header members). Handlers shape their output under the store lock.
type dvoaHandler func(s *Server, in map[string]any) (map[string]any, *dvoaErr)

var dvoaHandlers = map[string]dvoaHandler{
	"AssociateService":                   (*Server).dvoaAssociateService,
	"CreateAgentSpace":                   (*Server).dvoaCreateAgentSpace,
	"CreateAsset":                        (*Server).dvoaCreateAsset,
	"CreateAssetFile":                    (*Server).dvoaCreateAssetFile,
	"CreateBacklogTask":                  (*Server).dvoaCreateBacklogTask,
	"CreateChat":                         (*Server).dvoaCreateChat,
	"CreatePrivateConnection":            (*Server).dvoaCreatePrivateConnection,
	"CreateTrigger":                      (*Server).dvoaCreateTrigger,
	"DeleteAgentSpace":                   (*Server).dvoaDeleteAgentSpace,
	"DeleteAsset":                        (*Server).dvoaDeleteAsset,
	"DeleteAssetFile":                    (*Server).dvoaDeleteAssetFile,
	"DeletePrivateConnection":            (*Server).dvoaDeletePrivateConnection,
	"DeleteTrigger":                      (*Server).dvoaDeleteTrigger,
	"DeregisterService":                  (*Server).dvoaDeregisterService,
	"DescribePrivateConnection":          (*Server).dvoaDescribePrivateConnection,
	"DisableOperatorApp":                 (*Server).dvoaDisableOperatorApp,
	"DisassociateService":                (*Server).dvoaDisassociateService,
	"EnableOperatorApp":                  (*Server).dvoaEnableOperatorApp,
	"GetAccountUsage":                    (*Server).dvoaGetAccountUsage,
	"GetAgentSpace":                      (*Server).dvoaGetAgentSpace,
	"GetAsset":                           (*Server).dvoaGetAsset,
	"GetAssetContent":                    (*Server).dvoaGetAssetContent,
	"GetAssetFile":                       (*Server).dvoaGetAssetFile,
	"GetAssociation":                     (*Server).dvoaGetAssociation,
	"GetBacklogTask":                     (*Server).dvoaGetBacklogTask,
	"GetChat":                            (*Server).dvoaGetChat,
	"GetOperatorApp":                     (*Server).dvoaGetOperatorApp,
	"GetRecommendation":                  (*Server).dvoaGetRecommendation,
	"GetService":                         (*Server).dvoaGetService,
	"GetTrigger":                         (*Server).dvoaGetTrigger,
	"ListAgentSpaces":                    (*Server).dvoaListAgentSpaces,
	"ListAssetFiles":                     (*Server).dvoaListAssetFiles,
	"ListAssetTypes":                     (*Server).dvoaListAssetTypes,
	"ListAssetVersions":                  (*Server).dvoaListAssetVersions,
	"ListAssets":                         (*Server).dvoaListAssets,
	"ListAssociations":                   (*Server).dvoaListAssociations,
	"ListBacklogTasks":                   (*Server).dvoaListBacklogTasks,
	"ListChats":                          (*Server).dvoaListChats,
	"ListExecutions":                     (*Server).dvoaListExecutions,
	"ListGoals":                          (*Server).dvoaListGoals,
	"ListJournalRecords":                 (*Server).dvoaListJournalRecords,
	"ListPendingMessages":                (*Server).dvoaListPendingMessages,
	"ListPrivateConnections":             (*Server).dvoaListPrivateConnections,
	"ListRecommendations":                (*Server).dvoaListRecommendations,
	"ListServices":                       (*Server).dvoaListServices,
	"ListTagsForResource":                (*Server).dvoaListTags,
	"ListTriggers":                       (*Server).dvoaListTriggers,
	"ListWebhooks":                       (*Server).dvoaListWebhooks,
	"RegisterService":                    (*Server).dvoaRegisterService,
	"TagResource":                        (*Server).dvoaTagResource,
	"UntagResource":                      (*Server).dvoaUntagResource,
	"UpdateAgentSpace":                   (*Server).dvoaUpdateAgentSpace,
	"UpdateApprovalAction":               (*Server).dvoaUpdateApprovalAction,
	"UpdateAsset":                        (*Server).dvoaUpdateAsset,
	"UpdateAssetFile":                    (*Server).dvoaUpdateAssetFile,
	"UpdateAssociation":                  (*Server).dvoaUpdateAssociation,
	"UpdateBacklogTask":                  (*Server).dvoaUpdateBacklogTask,
	"UpdateChat":                         (*Server).dvoaUpdateChat,
	"UpdateGoal":                         (*Server).dvoaUpdateGoal,
	"UpdateOperatorAppIdpConfig":         (*Server).dvoaUpdateOperatorAppIdpConfig,
	"UpdatePrivateConnectionCertificate": (*Server).dvoaUpdatePrivateConnectionCertificate,
	"UpdateRecommendation":               (*Server).dvoaUpdateRecommendation,
	"UpdateTrigger":                      (*Server).dvoaUpdateTrigger,
	"ValidateAwsAssociations":            (*Server).dvoaValidateAwsAssociations,
}

// dvoaMatch matches a request path against a URI template; a trailing
// {name+} label takes the rest of the path, slashes included.
func dvoaMatch(template, path string) (map[string]string, bool) {
	tSegs := strings.Split(strings.Trim(template, "/"), "/")
	aSegs := strings.Split(strings.Trim(path, "/"), "/")
	params := map[string]string{}
	for i, t := range tSegs {
		if i >= len(aSegs) || aSegs[i] == "" {
			return nil, false
		}
		if !strings.HasPrefix(t, "{") {
			if t != aSegs[i] {
				return nil, false
			}
			continue
		}
		name := strings.Trim(t, "{}")
		raw := aSegs[i]
		if greedy := strings.HasSuffix(name, "+"); greedy {
			name = strings.TrimSuffix(name, "+")
			raw = strings.Join(aSegs[i:], "/")
			aSegs = aSegs[:i+1]
		}
		v, err := url.PathUnescape(raw)
		if err != nil {
			return nil, false
		}
		params[name] = v
	}
	if len(aSegs) != len(tSegs) {
		return nil, false
	}
	return params, true
}

func dvoaRoute(method, path string) (dvoaOperation, map[string]string, bool) {
	for _, op := range dvoaOperations {
		if op.Method != method {
			continue
		}
		if params, ok := dvoaMatch(op.URI, path); ok {
			return op, params, true
		}
	}
	return dvoaOperation{}, nil, false
}

func dvoaClaims(r *http.Request) bool {
	switch hint := sigV4ServiceHint(r); hint {
	case "aidevops":
		return true
	case "":
		host := strings.ToLower(r.Host)
		return strings.HasPrefix(host, "aidevops.") || strings.HasPrefix(host, "cp.aidevops.") || strings.HasPrefix(host, "dp.aidevops.")
	}
	return false
}

func (s *Server) handleDevOpsAgentRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	if !dvoaClaims(r) {
		return false
	}
	if r.ContentLength < 0 {
		respondDvoaError(w, dvoaValidation("request body must declare a Content-Length"))
		return true
	}
	if r.ContentLength > dvoaMaxBody {
		respondDvoaError(w, dvoaTooLarge("request body exceeds %d bytes", dvoaMaxBody))
		return true
	}
	if ok, status, code, msg, _ := s.validateSigV4WithService(r, "aidevops"); !ok {
		respondDvoaError(w, &dvoaErr{status: status, code: code, msg: msg})
		return true
	}
	op, params, found := dvoaRoute(r.Method, rawRequestPath(r))
	if !found {
		respondDvoaError(w, dvoaValidation("unknown operation %s %s", r.Method, r.URL.Path))
		return true
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, dvoaMaxBody))
	in := map[string]any{}
	if err == nil && strings.TrimSpace(string(raw)) != "" {
		err = json.Unmarshal(raw, &in)
	}
	if err != nil {
		respondDvoaError(w, dvoaValidation("invalid JSON body"))
		return true
	}
	model := awsmodels.DevOpsAgentModel()
	shapes := model.Operations[op.Name]
	if problems := model.Validate(shapes.Input, in); len(problems) > 0 {
		respondDvoaError(w, dvoaValidation("%s", strings.Join(problems, "; ")))
		return true
	}
	conformed, _ := model.Conform(shapes.Input, in).(map[string]any)
	if conformed == nil {
		conformed = map[string]any{}
	}
	// URI, query and header members are bound after Conform so a body can't set them.
	if derr := dvoaBindLocated(r, model, shapes.Input, params, conformed); derr != nil {
		respondDvoaError(w, derr)
		return true
	}
	if op.Name == "SendMessage" {
		events, derr := s.dvoaSendMessageEvents(conformed)
		if derr != nil {
			respondDvoaError(w, derr)
			return true
		}
		writeDvoaEvents(w, events)
		return true
	}
	out, derr := dvoaHandlers[op.Name](s, conformed)
	if derr != nil {
		respondDvoaError(w, derr)
		return true
	}
	if op.Code == http.StatusNoContent {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusNoContent)
		return true
	}
	if shapes.Output != "" {
		out, _ = model.Conform(shapes.Output, out).(map[string]any)
	}
	if out == nil {
		out = map[string]any{}
	}
	body, _ := json.Marshal(out)
	// One constant content type for every reply, asset content included.
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(op.Code)
	_, _ = w.Write(body)
	return true
}

// dvoaBindLocated binds the URI, query-string and header members of the
// input shape, each decoded to its JSON type and checked against its shape.
func dvoaBindLocated(r *http.Request, model *awsmodels.Model, input string, params map[string]string, in map[string]any) *dvoaErr {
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
				return dvoaValidation("missing required parameter %s", name)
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
			if len(values) == 1 && strings.Contains(values[0], ",") && ref.Location == "header" {
				values = strings.Split(values[0], ",")
			}
			if len(values) > 50 {
				return dvoaValidation("%s takes at most 50 values", name)
			}
			items := make([]any, len(values))
			for i, item := range values {
				items[i] = item
			}
			v = items
		case "integer", "long":
			n, err := strconv.ParseInt(values[0], 10, 32)
			if err != nil {
				return dvoaValidation("%s must be an integer", name)
			}
			v = float64(n)
		case "timestamp":
			t, err := dvoaParseTime(values[0])
			if err != nil {
				return dvoaValidation("%s must be an ISO 8601 timestamp or epoch seconds", name)
			}
			v = dvoaEpoch(t)
		}
		if problems := model.Validate(ref.Shape, v); len(problems) > 0 {
			return dvoaValidation("%s: %s", name, strings.Join(problems, "; "))
		}
		in[name] = v
	}
	return nil
}

func dvoaParseTime(v string) (time.Time, error) {
	if f, err := strconv.ParseFloat(v, 64); err == nil {
		return time.Unix(int64(f), 0).UTC(), nil
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, v); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid timestamp %q", v)
}

// dvoaTimeIn reads a timestamp member (epoch seconds or ISO 8601).
func dvoaTimeIn(in map[string]any, key string) (time.Time, bool) {
	switch v := in[key].(type) {
	case float64:
		return time.Unix(int64(v), 0).UTC(), true
	case string:
		t, err := dvoaParseTime(v)
		return t, err == nil
	}
	return time.Time{}, false
}

// Output timestamps follow their model shapes: the control-plane shapes and
// backlog shapes are ISO 8601, the rest epoch seconds.
func dvoaISO(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func dvoaEpoch(t time.Time) float64 { return float64(t.UnixMilli()) / 1000 }

func respondDvoaError(w http.ResponseWriter, e *dvoaErr) {
	payload := map[string]string{"message": e.msg}
	if e.reason != "" {
		payload["reason"] = e.reason
	}
	body, _ := json.Marshal(payload)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Amzn-ErrorType", e.code)
	w.WriteHeader(e.status)
	_, _ = w.Write(body)
}

// dvoaEvent is one SendMessage stream event: its member name and payload.
type dvoaEvent struct {
	kind    string
	payload map[string]any
}

func writeDvoaEvents(w http.ResponseWriter, events []dvoaEvent) {
	w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	enc := eventstream.NewEncoder()
	for _, ev := range events {
		payload, _ := json.Marshal(ev.payload)
		msg := eventstream.Message{Payload: payload}
		msg.Headers.Set(":message-type", eventstream.StringValue("event"))
		msg.Headers.Set(":event-type", eventstream.StringValue(ev.kind))
		msg.Headers.Set(":content-type", eventstream.StringValue("application/json"))
		if err := enc.Encode(w, msg); err != nil {
			return
		}
	}
}

// Helpers for reading conformed input.

func dvoaStr(in map[string]any, key string) string {
	v, _ := in[key].(string)
	return v
}

func dvoaObj(in map[string]any, key string) map[string]any {
	v, _ := in[key].(map[string]any)
	return v
}

func dvoaInt(in map[string]any, key string, def int) int {
	if v, ok := in[key].(float64); ok {
		return int(v)
	}
	return def
}

func dvoaBool(in map[string]any, key string) (bool, bool) {
	v, ok := in[key].(bool)
	return v, ok
}

func dvoaStrings(in map[string]any, key string) []string {
	items, _ := in[key].([]any)
	out := make([]string, 0, len(items))
	for _, item := range items {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// dvoaUnion returns the single member set on a union structure.
func dvoaUnion(in map[string]any, key string) (string, map[string]any, *dvoaErr) {
	u := dvoaObj(in, key)
	if len(u) != 1 {
		return "", nil, dvoaValidation("%s must set exactly one member", key)
	}
	for k, v := range u {
		obj, _ := v.(map[string]any)
		if obj == nil {
			obj = map[string]any{}
		}
		return k, obj, nil
	}
	return "", nil, nil
}

// dvoaDocSize bounds a free-form JSON document member.
func dvoaDocSize(v any, field string, limit int) *dvoaErr {
	if v == nil {
		return nil
	}
	raw, _ := json.Marshal(v)
	if len(raw) > limit {
		return dvoaValidation("%s must be at most %d bytes of JSON", field, limit)
	}
	return nil
}

// dvoaPage pages n sorted items: the token is the base64 offset of the next page.
func dvoaPage(n int, token string, limit int) (int, int, string, *dvoaErr) {
	if limit < 1 || limit > 1000 { // some limits have no modelled range
		limit = dvoaPageDefault
	}
	start := 0
	if token != "" {
		raw, err := base64.RawURLEncoding.DecodeString(token)
		off, perr := strconv.ParseInt(string(raw), 10, 32)
		if err != nil || perr != nil || off < 0 || int(off) > n {
			return 0, 0, "", dvoaValidation("invalid nextToken")
		}
		start = int(off)
	}
	end := start + limit
	if end > n {
		end = n
	}
	next := ""
	if end < n {
		next = base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(end)))
	}
	return start, end, next, nil
}

func dvoaWithNext(out map[string]any, next string) map[string]any {
	if next != "" {
		out["nextToken"] = next
	}
	return out
}
