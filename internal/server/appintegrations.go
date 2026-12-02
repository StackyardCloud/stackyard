package server

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// Amazon AppIntegrations: REST JSON signed "app-integrations". Only requests
// signed for it (or unsigned to an app-integrations.* host) are claimed, so the
// services sharing /applications and /tags/{arn} keep their traffic. Requests
// are decoded by ccmpDecode (connectcampaigns_rest.go); state lives in
// appintegrations_store.go.

var apintAPI = &ccmpAPI{
	signing: "app-integrations", badRequest: "InvalidRequestException",
	model: awsmodels.AppIntegrationsModel, ops: appIntegrationsOperations,
}

type apintHandler func(st *apintStore, in map[string]any) (map[string]any, *ccmpErr)

var apintHandlers = map[string]apintHandler{
	"CreateApplication":                (*apintStore).createApplication,
	"CreateDataIntegration":            (*apintStore).createDataIntegration,
	"CreateDataIntegrationAssociation": (*apintStore).createAssociation,
	"CreateEventIntegration":           (*apintStore).createEventIntegration,
	"DeleteApplication":                (*apintStore).deleteApplication,
	"DeleteDataIntegration":            (*apintStore).deleteDataIntegration,
	"DeleteEventIntegration":           (*apintStore).deleteEventIntegration,
	"GetApplication":                   (*apintStore).getApplication,
	"GetDataIntegration":               (*apintStore).getDataIntegration,
	"GetEventIntegration":              (*apintStore).getEventIntegration,
	"ListApplicationAssociations":      (*apintStore).listApplicationAssociations,
	"ListApplications":                 (*apintStore).listApplications,
	"ListDataIntegrationAssociations":  (*apintStore).listAssociations,
	"ListDataIntegrations":             (*apintStore).listDataIntegrations,
	"ListEventIntegrationAssociations": (*apintStore).listEventIntegrationAssociations,
	"ListEventIntegrations":            (*apintStore).listEventIntegrations,
	"ListTagsForResource":              (*apintStore).listTags,
	"TagResource":                      (*apintStore).tagResource,
	"UntagResource":                    (*apintStore).untagResource,
	"UpdateApplication":                (*apintStore).updateApplication,
	"UpdateDataIntegration":            (*apintStore).updateDataIntegration,
	"UpdateDataIntegrationAssociation": (*apintStore).updateAssociation,
	"UpdateEventIntegration":           (*apintStore).updateEventIntegration,
}

func (s *Server) handleAppIntegrationsRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	hint := sigV4ServiceHint(r)
	if hint != "app-integrations" && !(hint == "" && strings.HasPrefix(strings.ToLower(r.Host), "app-integrations.")) {
		return false
	}
	op, in, cerr := s.ccmpDecode(r, apintAPI)
	var out map[string]any
	if cerr == nil {
		// EventBridge is asked about the bus before the store's lock is taken.
		if op.Name == "CreateEventIntegration" {
			if _, err := s.eventbridge.DescribeEventBus(ccmpStr(in, "EventBridgeBus")); err != nil {
				cerr = apintNotFound("event bus %s not found", ccmpStr(in, "EventBridgeBus"))
			}
		}
		if cerr == nil {
			out, cerr = apintHandlers[op.Name](s.appIntegrations, in)
		}
	}
	if cerr != nil {
		respondApintError(w, cerr)
		return true
	}
	model := apintAPI.model()
	body, _ := json.Marshal(model.Conform(model.Operations[op.Name].Output, out))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
	return true
}

func respondApintError(w http.ResponseWriter, e *ccmpErr) {
	body, _ := json.Marshal(map[string]string{"Message": e.msg})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-ErrorType", e.code)
	w.WriteHeader(e.status)
	_, _ = w.Write(body)
}

func apintInvalid(format string, args ...any) *ccmpErr {
	return ccmpNewErr(http.StatusBadRequest, "InvalidRequestException", format, args...)
}

func apintNotFound(format string, args ...any) *ccmpErr {
	return ccmpNewErr(http.StatusNotFound, "ResourceNotFoundException", format, args...)
}

func apintDuplicate(format string, args ...any) *ccmpErr {
	return ccmpNewErr(http.StatusConflict, "DuplicateResourceException", format, args...)
}

func apintQuota(format string, args ...any) *ccmpErr {
	return ccmpNewErr(http.StatusTooManyRequests, "ResourceQuotaExceededException", format, args...)
}
