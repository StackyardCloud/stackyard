package server

import (
	"encoding/json"
	"net/http"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// AWS Backup Search: REST JSON, signed backup-search. Only requests signed
// for backup-search (or unsigned to a backup-search.* host) are claimed, so
// AWS Backup and Backup gateway keep their traffic. Search jobs read the
// indexed recovery points of the Backup store (backupsearch_store.go).

const bksMaxBody = 256 << 10

type bksHandler func(s *Server, c slrCall) (map[string]any, *slrErr)

var bksHandlers = map[string]bksHandler{
	"GetSearchJob":               (*Server).bksGetSearchJob,
	"GetSearchResultExportJob":   (*Server).bksGetExportJob,
	"ListSearchJobBackups":       (*Server).bksListSearchJobBackups,
	"ListSearchJobResults":       (*Server).bksListSearchJobResults,
	"ListSearchJobs":             (*Server).bksListSearchJobs,
	"ListSearchResultExportJobs": (*Server).bksListExportJobs,
	"ListTagsForResource":        (*Server).bksListTags,
	"StartSearchJob":             (*Server).bksStartSearchJob,
	"StartSearchResultExportJob": (*Server).bksStartExportJob,
	"StopSearchJob":              (*Server).bksStopSearchJob,
	"TagResource":                (*Server).bksTagResource,
	"UntagResource":              (*Server).bksUntagResource,
}

func (s *Server) handleBackupSearchRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	if !slrClaims(r, "backup-search", "backup-search.") {
		return false
	}
	if r.ContentLength < 0 || r.ContentLength > bksMaxBody {
		respondBksError(w, slrError(http.StatusBadRequest, "ValidationException", "request body must declare a Content-Length of at most %d bytes", bksMaxBody))
		return true
	}
	if ok, status, code, msg, _ := s.validateSigV4WithService(r, "backup-search"); !ok {
		respondBksError(w, &slrErr{status: status, code: code, msg: msg})
		return true
	}
	op, params := slrMatch(bksOperations, r.Method, rawRequestPath(r))
	if op == nil {
		respondBksError(w, slrError(http.StatusNotFound, "UnknownOperationException", "no AWS Backup Search operation matches %s %s", r.Method, r.URL.Path))
		return true
	}
	model := awsmodels.BackupSearchModel()
	in, e := slrDecode(r, model, op, params, bksMaxBody)
	if e != nil {
		respondBksError(w, e)
		return true
	}
	out, e := bksHandlers[op.Name](s, slrCall{op: op.Name, in: in, r: r, base: slrBase(r)})
	if e != nil {
		respondBksError(w, e)
		return true
	}
	body := slrEncode(model, op.Name, out)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
	return true
}

func respondBksError(w http.ResponseWriter, e *slrErr) {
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

func bksInvalid(format string, args ...any) *slrErr {
	return slrError(http.StatusBadRequest, "ValidationException", format, args...)
}

func bksNotFound(kind, id string) *slrErr {
	e := slrError(http.StatusNotFound, "ResourceNotFoundException", "%s %s was not found", kind, id)
	e.extra = map[string]any{"resourceId": id, "resourceType": kind}
	return e
}

func bksConflict(kind, id, format string, args ...any) *slrErr {
	e := slrError(http.StatusConflict, "ConflictException", format, args...)
	e.extra = map[string]any{"resourceId": id, "resourceType": kind}
	return e
}

func bksQuota(kind, format string, args ...any) *slrErr {
	e := slrError(http.StatusPaymentRequired, "ServiceQuotaExceededException", format, args...)
	e.extra = map[string]any{"resourceId": "", "resourceType": kind, "serviceCode": "backup-search", "quotaCode": "L-" + kind}
	return e
}
