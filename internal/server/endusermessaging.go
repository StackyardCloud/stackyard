package server

import (
	"encoding/json"
	"net/http"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// AWS End User Messaging (brand profiles and notify codes): REST JSON,
// signed end-user-messaging. Only requests signed for end-user-messaging (or
// unsigned to an end-user-messaging.* host) are claimed, so SMS Voice v2,
// Social Messaging, Pinpoint and Pinpoint SMS Voice keep their traffic.
// Registrations, origination identities and configuration sets are those of
// the SMS Voice v2 store; WhatsApp senders and templates are Social
// Messaging's.

// eumMaxBody admits one 5 MiB attachment, base64-encoded.
const eumMaxBody = 8 << 20

type eumHandler func(s *Server, c slrCall) (map[string]any, *slrErr)

var eumHandlers = map[string]eumHandler{
	"CreateBrandProfile":                  (*Server).eumCreateBrandProfile,
	"CreateBrandProfileAttributes":        (*Server).eumCreateAttributes,
	"CreateBrandProfileFromRegistration":  (*Server).eumCreateFromRegistration,
	"CreateNotifyCodeConfiguration":       (*Server).eumCreateConfig,
	"CreateRegistrationsFromBrandProfile": (*Server).eumCreateRegistrations,
	"DeleteBrandProfile":                  (*Server).eumDeleteBrandProfile,
	"DeleteBrandProfileAttribute":         (*Server).eumDeleteAttribute,
	"DeleteNotifyCodeConfiguration":       (*Server).eumDeleteConfig,
	"GetBrandProfile":                     (*Server).eumGetBrandProfile,
	"GetBrandProfileAttribute":            (*Server).eumGetAttribute,
	"GetJob":                              (*Server).eumGetJob,
	"GetNotifyCodeConfiguration":          (*Server).eumGetConfig,
	"ListBrandProfileAttributes":          (*Server).eumListAttributes,
	"ListBrandProfiles":                   (*Server).eumListBrandProfiles,
	"ListJobs":                            (*Server).eumListJobs,
	"ListNotifyCodeConfigurations":        (*Server).eumListConfigs,
	"ListRegistrationsFromBrandProfile":   (*Server).eumListRegistrations,
	"ListTagsForResource":                 (*Server).eumListTags,
	"SendNotifyCodeVerification":          (*Server).eumSendVerification,
	"TagResource":                         (*Server).eumTagResource,
	"UntagResource":                       (*Server).eumUntagResource,
	"UpdateBrandProfile":                  (*Server).eumUpdateBrandProfile,
	"UpdateBrandProfileAttribute":         (*Server).eumUpdateAttribute,
	"UpdateBrandProfileFromRegistration":  (*Server).eumUpdateFromRegistration,
	"UpdateNotifyCodeConfiguration":       (*Server).eumUpdateConfig,
	"UpdateRegistrationsFromBrandProfile": (*Server).eumUpdateRegistrations,
	"ValidateNotifyCodeVerification":      (*Server).eumValidateVerification,
}

func (s *Server) handleEndUserMessagingRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	if !slrClaims(r, "end-user-messaging", "end-user-messaging.") {
		return false
	}
	if r.ContentLength < 0 || r.ContentLength > eumMaxBody {
		respondEumError(w, eumInvalid("request body must declare a Content-Length of at most %d bytes", eumMaxBody))
		return true
	}
	if ok, status, code, msg, _ := s.validateSigV4WithService(r, "end-user-messaging"); !ok {
		respondEumError(w, &slrErr{status: status, code: code, msg: msg})
		return true
	}
	op, params := slrMatch(eumOperations, r.Method, rawRequestPath(r))
	if op == nil {
		respondEumError(w, slrError(http.StatusNotFound, "UnknownOperationException", "no End User Messaging operation matches %s %s", r.Method, r.URL.Path))
		return true
	}
	model := awsmodels.EndUserMessagingModel()
	in, e := slrDecode(r, model, op, params, eumMaxBody)
	if e != nil {
		respondEumError(w, e)
		return true
	}
	out, e := eumHandlers[op.Name](s, slrCall{op: op.Name, in: in, r: r, base: slrBase(r)})
	if e != nil {
		respondEumError(w, e)
		return true
	}
	body := slrEncode(model, op.Name, out)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
	return true
}

func respondEumError(w http.ResponseWriter, e *slrErr) {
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

// handleEndUserMessagingMedia serves a brand profile attachment by the
// unguessable token in its mediaDownloadUrl.
func (s *Server) handleEndUserMessagingMedia(w http.ResponseWriter, r *http.Request) {
	body, contentType, ok := s.endUserMessaging.media(r.PathValue("token"))
	if !ok {
		respondEumError(w, slrError(http.StatusNotFound, "ResourceNotFoundException", "media not found"))
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	switch contentType {
	case "image/png":
		w.Header().Set("Content-Type", "image/png")
	case "image/jpeg":
		w.Header().Set("Content-Type", "image/jpeg")
	case "image/gif":
		w.Header().Set("Content-Type", "image/gif")
	case "application/pdf":
		w.Header().Set("Content-Type", "application/pdf")
	default:
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func eumInvalid(format string, args ...any) *slrErr {
	return slrError(http.StatusBadRequest, "ValidationException", format, args...)
}

func eumNotFound(kind, id string) *slrErr {
	e := slrError(http.StatusNotFound, "ResourceNotFoundException", "%s %s does not exist", kind, id)
	e.extra = map[string]any{"resourceId": id, "resourceType": kind}
	return e
}

func eumConflict(kind, id, format string, args ...any) *slrErr {
	e := slrError(http.StatusConflict, "ConflictException", format, args...)
	e.extra = map[string]any{"resourceId": id, "resourceType": kind}
	return e
}

func eumQuota(format string, args ...any) *slrErr {
	return slrError(http.StatusBadRequest, "ServiceQuotaExceededException", format, args...)
}
