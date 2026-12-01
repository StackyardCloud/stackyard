package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// AWS Pricing Plan Manager: REST JSON (POST /v1/<Operation>), signed
// pricingplanmanager. Only requests signed for pricingplanmanager (or
// unsigned to a pricingplanmanager.* host) are claimed, so other /v1 REST
// services keep their paths. Every change to a subscription needs the
// caller's If-Match to equal its current ETag. Subscriptions live in
// pricingplanmanager_store.go.

const ppmMaxBody = 64 << 10

type ppmErr struct {
	status    int
	code, msg string
}

func ppmErrorf(status int, code, format string, args ...any) *ppmErr {
	return &ppmErr{status: status, code: code, msg: fmt.Sprintf(format, args...)}
}

func ppmInvalid(format string, args ...any) *ppmErr {
	return ppmErrorf(http.StatusBadRequest, "ValidationException", format, args...)
}

func ppmNotFound(format string, args ...any) *ppmErr {
	return ppmErrorf(http.StatusNotFound, "ResourceNotFoundException", format, args...)
}

func ppmConflict(format string, args ...any) *ppmErr {
	return ppmErrorf(http.StatusConflict, "ConflictException", format, args...)
}

type ppmHandler func(s *Server, in map[string]any) (map[string]any, *ppmErr)

var ppmHandlers = map[string]ppmHandler{
	"ApprovePaidSubscription":               (*Server).ppmApprove,
	"AssociateResourcesToSubscription":      (*Server).ppmAssociate,
	"CancelSubscription":                    (*Server).ppmCancel,
	"CancelSubscriptionChange":              (*Server).ppmCancelChange,
	"CreateSubscription":                    (*Server).ppmCreate,
	"DisassociateResourcesFromSubscription": (*Server).ppmDisassociate,
	"GetSubscription":                       (*Server).ppmGet,
	"ListSubscriptions":                     (*Server).ppmList,
	"UpdateSubscription":                    (*Server).ppmUpdate,
}

func ppmRoute(method, path string) string {
	for _, op := range ppmOperations {
		if op.Method == method && op.URI == path {
			return op.Name
		}
	}
	return ""
}

func (s *Server) handlePricingPlanManagerRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	hint := sigV4ServiceHint(r)
	if hint != "pricingplanmanager" && !(hint == "" && strings.HasPrefix(strings.ToLower(r.Host), "pricingplanmanager.")) {
		return false
	}
	if r.ContentLength < 0 || r.ContentLength > ppmMaxBody {
		ppmRespondError(w, ppmInvalid("request body must declare a Content-Length of at most %d bytes", ppmMaxBody))
		return true
	}
	if ok, status, code, msg, _ := s.validateSigV4WithService(r, "pricingplanmanager"); !ok {
		ppmRespondError(w, &ppmErr{status: status, code: code, msg: msg})
		return true
	}
	op := ppmRoute(r.Method, rawRequestPath(r))
	if op == "" || !ppmOperationByName[op] {
		ppmRespondError(w, ppmErrorf(http.StatusNotFound, "UnknownOperationException", "unknown operation %s %s", r.Method, r.URL.Path))
		return true
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, ppmMaxBody))
	in := map[string]any{}
	if err == nil && strings.TrimSpace(string(raw)) != "" {
		err = json.Unmarshal(raw, &in)
	}
	if err != nil {
		ppmRespondError(w, ppmInvalid("invalid JSON body"))
		return true
	}
	model := awsmodels.PricingPlanManagerModel()
	shapes := model.Operations[op]
	if problems := model.Validate(shapes.Input, in); len(problems) > 0 {
		ppmRespondError(w, ppmInvalid("%s", strings.Join(problems, "; ")))
		return true
	}
	conformed, _ := model.Conform(shapes.Input, in).(map[string]any)
	if conformed == nil {
		conformed = map[string]any{}
	}
	// If-Match is bound after Conform so a body can't set it.
	delete(conformed, "ifMatch")
	if ref, ok := model.Shapes[shapes.Input].Members["ifMatch"]; ok && ref.Location == "header" {
		match := strings.TrimSpace(r.Header.Get("If-Match"))
		if match == "" {
			ppmRespondError(w, ppmInvalid("missing required header If-Match"))
			return true
		}
		conformed["ifMatch"] = match
	}
	out, perr := ppmHandlers[op](s, conformed)
	if perr != nil {
		ppmRespondError(w, perr)
		return true
	}
	// A single subscription's ETag travels as a header, not in the body.
	etag, _ := out["eTag"].(string)
	delete(out, "eTag")
	if out["nextToken"] == "" {
		delete(out, "nextToken")
	}
	conformedOut, _ := model.Conform(shapes.Output, out).(map[string]any)
	var payload any = conformedOut
	if sub, ok := conformedOut["subscription"]; ok && op != "ListSubscriptions" {
		// Single-subscription outputs carry the subscription as the payload.
		payload = sub
	}
	body, _ := json.Marshal(payload)
	w.Header().Set("Content-Type", "application/json")
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
	return true
}

func ppmRespondError(w http.ResponseWriter, e *ppmErr) {
	body, _ := json.Marshal(map[string]string{"message": e.msg})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-ErrorType", e.code)
	w.WriteHeader(e.status)
	_, _ = w.Write(body)
}
