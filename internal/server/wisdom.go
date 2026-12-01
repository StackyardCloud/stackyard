package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// Amazon Connect Wisdom: REST JSON, signed "wisdom". Amazon Q in Connect
// (qconnect) signs as wisdom too and reuses most of Wisdom's paths, so this
// router claims a request only when it is signed for wisdom (or unsigned to a
// wisdom.* host) AND its method and path match one of Wisdom's own operations
// exactly; anything else falls through, leaving room for a qconnect router.
// The same small REST JSON server (wsdmServe) also runs Amazon Q Apps.

const (
	wsdmMaxBody = 256 << 10
	wsdmAccount = "123456789012"
	wsdmRegion  = "us-east-1"
)

type wsdmErr struct {
	status                    int
	code, msg, resID, resType string
}

func wsdmInvalid(format string, args ...any) *wsdmErr {
	return &wsdmErr{status: http.StatusBadRequest, code: "ValidationException", msg: fmt.Sprintf(format, args...)}
}

func wsdmNotFound(resType, id string) *wsdmErr {
	return &wsdmErr{status: http.StatusNotFound, code: "ResourceNotFoundException", msg: resType + " " + id + " not found", resID: id, resType: resType}
}

func wsdmConflict(format string, args ...any) *wsdmErr {
	return &wsdmErr{status: http.StatusConflict, code: "ConflictException", msg: fmt.Sprintf(format, args...)}
}

func wsdmQuota(format string, args ...any) *wsdmErr {
	return &wsdmErr{status: http.StatusPaymentRequired, code: "ServiceQuotaExceededException", msg: fmt.Sprintf(format, args...)}
}

// wsdmOp is one REST operation: name, method, URI template, success status.
type wsdmOp struct {
	Name, Method, URI string
	Status            int
}

// wsdmReq is one decoded call: the model-checked input (body, URI, query and
// header members) and this server's scheme://host.
type wsdmReq struct {
	in   map[string]any
	base string
}

type wsdmHandler func(s *Server, req wsdmReq) (map[string]any, *wsdmErr)

// wsdmAPI describes a service served by wsdmServe.
type wsdmAPI struct {
	signing  string
	ops      []wsdmOp
	model    func() *awsmodels.Model
	handlers map[string]wsdmHandler
	fail     func(http.ResponseWriter, *wsdmErr)
}

var wisdomAPI = &wsdmAPI{
	signing:  "wisdom",
	ops:      wsdmOperations,
	model:    awsmodels.WisdomModel,
	handlers: wsdmHandlers,
	fail:     respondWsdmError,
}

var wsdmHandlers = map[string]wsdmHandler{
	"CreateAssistant":                (*Server).wsdmCreateAssistant,
	"CreateAssistantAssociation":     (*Server).wsdmCreateAssociation,
	"CreateContent":                  (*Server).wsdmCreateContent,
	"CreateKnowledgeBase":            (*Server).wsdmCreateKnowledgeBase,
	"CreateQuickResponse":            (*Server).wsdmCreateQuickResponse,
	"CreateSession":                  (*Server).wsdmCreateSession,
	"DeleteAssistant":                (*Server).wsdmDeleteAssistant,
	"DeleteAssistantAssociation":     (*Server).wsdmDeleteAssociation,
	"DeleteContent":                  (*Server).wsdmDeleteContent,
	"DeleteImportJob":                (*Server).wsdmDeleteImportJob,
	"DeleteKnowledgeBase":            (*Server).wsdmDeleteKnowledgeBase,
	"DeleteQuickResponse":            (*Server).wsdmDeleteQuickResponse,
	"GetAssistant":                   (*Server).wsdmGetAssistant,
	"GetAssistantAssociation":        (*Server).wsdmGetAssociation,
	"GetContent":                     (*Server).wsdmGetContent,
	"GetContentSummary":              (*Server).wsdmGetContentSummary,
	"GetImportJob":                   (*Server).wsdmGetImportJob,
	"GetKnowledgeBase":               (*Server).wsdmGetKnowledgeBase,
	"GetQuickResponse":               (*Server).wsdmGetQuickResponse,
	"GetRecommendations":             (*Server).wsdmGetRecommendations,
	"GetSession":                     (*Server).wsdmGetSession,
	"ListAssistantAssociations":      (*Server).wsdmListAssociations,
	"ListAssistants":                 (*Server).wsdmListAssistants,
	"ListContents":                   (*Server).wsdmListContents,
	"ListImportJobs":                 (*Server).wsdmListImportJobs,
	"ListKnowledgeBases":             (*Server).wsdmListKnowledgeBases,
	"ListQuickResponses":             (*Server).wsdmListQuickResponses,
	"ListTagsForResource":            (*Server).wsdmListTags,
	"NotifyRecommendationsReceived":  (*Server).wsdmNotifyRecommendations,
	"QueryAssistant":                 (*Server).wsdmQueryAssistant,
	"RemoveKnowledgeBaseTemplateUri": (*Server).wsdmRemoveTemplateURI,
	"SearchContent":                  (*Server).wsdmSearchContent,
	"SearchQuickResponses":           (*Server).wsdmSearchQuickResponses,
	"SearchSessions":                 (*Server).wsdmSearchSessions,
	"StartContentUpload":             (*Server).wsdmStartContentUpload,
	"StartImportJob":                 (*Server).wsdmStartImportJob,
	"TagResource":                    (*Server).wsdmTagResource,
	"UntagResource":                  (*Server).wsdmUntagResource,
	"UpdateContent":                  (*Server).wsdmUpdateContent,
	"UpdateKnowledgeBaseTemplateUri": (*Server).wsdmUpdateTemplateURI,
	"UpdateQuickResponse":            (*Server).wsdmUpdateQuickResponse,
}

// wsdmSignedFor reports whether r is signed for service, or unsigned and
// sent to one of hosts (host prefixes such as "wisdom.").
func wsdmSignedFor(r *http.Request, service string, hosts ...string) bool {
	hint := sigV4ServiceHint(r)
	if hint != "" {
		return hint == service
	}
	host := strings.ToLower(r.Host)
	for _, h := range hosts {
		if strings.HasPrefix(host, h) {
			return true
		}
	}
	return false
}

func wsdmMatch(ops []wsdmOp, method, path string) (*wsdmOp, map[string]string) {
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

func (s *Server) handleWisdomRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	if !wsdmSignedFor(r, "wisdom", "wisdom.") {
		return false
	}
	op, params := wsdmMatch(wsdmOperations, r.Method, rawRequestPath(r))
	if op == nil {
		return false
	}
	s.wsdmServe(w, r, wisdomAPI, op, params)
	return true
}

func respondWsdmError(w http.ResponseWriter, e *wsdmErr) {
	payload := map[string]string{"message": e.msg}
	if e.code == "ResourceNotFoundException" || e.code == "TooManyTagsException" {
		payload["resourceName"] = e.resID
	}
	body, _ := json.Marshal(payload)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-ErrorType", e.code)
	w.WriteHeader(e.status)
	_, _ = w.Write(body)
}

// wsdmServe validates and answers one request for op of api.
func (s *Server) wsdmServe(w http.ResponseWriter, r *http.Request, api *wsdmAPI, op *wsdmOp, params map[string]string) {
	if r.ContentLength < 0 || r.ContentLength > wsdmMaxBody {
		api.fail(w, wsdmInvalid("request body must declare a Content-Length of at most %d bytes", wsdmMaxBody))
		return
	}
	if ok, status, code, msg, _ := s.validateSigV4WithService(r, api.signing); !ok {
		api.fail(w, &wsdmErr{status: status, code: code, msg: msg})
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, wsdmMaxBody))
	in := map[string]any{}
	if err == nil && len(bytes.TrimSpace(raw)) > 0 {
		err = json.Unmarshal(raw, &in)
	}
	if err != nil {
		api.fail(w, wsdmInvalid("invalid JSON body"))
		return
	}
	model := api.model()
	shapes := model.Operations[op.Name]
	if problems := model.Validate(shapes.Input, in); len(problems) > 0 {
		api.fail(w, wsdmInvalid("%s", strings.Join(problems, "; ")))
		return
	}
	conformed, _ := model.Conform(shapes.Input, in).(map[string]any)
	if conformed == nil {
		conformed = map[string]any{}
	}
	// URI, query and header members are bound after Conform so a body can't set them.
	if e := lcoreBindLocated(r, model, shapes.Input, params, conformed, lcoreInvalid); e != nil {
		api.fail(w, wsdmInvalid("%s", e.msg))
		return
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	out, e := api.handlers[op.Name](s, wsdmReq{in: conformed, base: scheme + "://" + r.Host})
	if e != nil {
		api.fail(w, e)
		return
	}
	if op.Status == http.StatusNoContent || shapes.Output == "" {
		w.WriteHeader(op.Status)
		return
	}
	if out["nextToken"] == "" {
		delete(out, "nextToken")
	}
	// Handlers build out under their store lock from fresh maps.
	body, _ := json.Marshal(model.Conform(shapes.Output, out))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(op.Status)
	_, _ = w.Write(body)
}

// wsdmUUID derives a stable UUID-shaped ID from parts.
func wsdmUUID(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	h := hex.EncodeToString(sum[:16])
	return h[0:8] + "-" + h[8:12] + "-4" + h[13:16] + "-a" + h[17:20] + "-" + h[20:32]
}

// wsdmRef reduces a UuidOrArn reference to its last UUID.
func wsdmRef(ref string) string {
	if i := strings.LastIndexByte(ref, '/'); strings.HasPrefix(ref, "arn:") && i >= 0 {
		return ref[i+1:]
	}
	return ref
}

func wsdmArn(kind string, ids ...string) string {
	return "arn:aws:wisdom:" + wsdmRegion + ":" + wsdmAccount + ":" + kind + "/" + strings.Join(ids, "/")
}

func wsdmStrMap(v any) map[string]string {
	m, _ := v.(map[string]any)
	out := make(map[string]string, len(m))
	for k, item := range m {
		if s, ok := item.(string); ok {
			out[k] = s
		}
	}
	return out
}

func wsdmAnyMap(m map[string]string) map[string]any {
	return lcoreTagsOut(m)
}
