package server

import (
	"encoding/json"
	"net/http"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// Amazon S3 Files: REST JSON, signed s3files. Only requests signed for
// s3files (or unsigned to an s3files.* host) are claimed, so S3 (path-style
// buckets named like /file-systems), S3 Control, EFS and FSx keep their
// traffic. File systems are backed by buckets in the S3 store; mount targets
// sit in EC2 subnets and security groups (s3files_store.go).

const s3fMaxBody = 128 << 10

type s3fHandler func(s *Server, c slrCall) (map[string]any, *slrErr)

var s3fHandlers = map[string]s3fHandler{
	"CreateAccessPoint":               (*Server).s3fCreateAccessPoint,
	"CreateFileSystem":                (*Server).s3fCreateFileSystem,
	"CreateMountTarget":               (*Server).s3fCreateMountTarget,
	"DeleteAccessPoint":               (*Server).s3fDeleteAccessPoint,
	"DeleteFileSystem":                (*Server).s3fDeleteFileSystem,
	"DeleteFileSystemPolicy":          (*Server).s3fDeletePolicy,
	"DeleteMountTarget":               (*Server).s3fDeleteMountTarget,
	"GetAccessPoint":                  (*Server).s3fGetAccessPoint,
	"GetFileSystem":                   (*Server).s3fGetFileSystem,
	"GetFileSystemPolicy":             (*Server).s3fGetPolicy,
	"GetMountTarget":                  (*Server).s3fGetMountTarget,
	"GetSynchronizationConfiguration": (*Server).s3fGetSync,
	"ListAccessPoints":                (*Server).s3fListAccessPoints,
	"ListFileSystems":                 (*Server).s3fListFileSystems,
	"ListMountTargets":                (*Server).s3fListMountTargets,
	"ListTagsForResource":             (*Server).s3fListTags,
	"PutFileSystemPolicy":             (*Server).s3fPutPolicy,
	"PutSynchronizationConfiguration": (*Server).s3fPutSync,
	"TagResource":                     (*Server).s3fTagResource,
	"UntagResource":                   (*Server).s3fUntagResource,
	"UpdateMountTarget":               (*Server).s3fUpdateMountTarget,
}

func (s *Server) handleS3FilesRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	if !slrClaims(r, "s3files", "s3files.") {
		return false
	}
	if r.ContentLength < 0 || r.ContentLength > s3fMaxBody {
		respondS3fError(w, s3fInvalid("request body must declare a Content-Length of at most %d bytes", s3fMaxBody))
		return true
	}
	if ok, status, code, msg, _ := s.validateSigV4WithService(r, "s3files"); !ok {
		respondS3fError(w, &slrErr{status: status, code: code, msg: msg})
		return true
	}
	op, params := slrMatch(s3fOperations, r.Method, rawRequestPath(r))
	if op == nil {
		respondS3fError(w, slrError(http.StatusNotFound, "UnknownOperationException", "no S3 Files operation matches %s %s", r.Method, r.URL.Path))
		return true
	}
	model := awsmodels.S3FilesModel()
	in, e := slrDecode(r, model, op, params, s3fMaxBody)
	if e != nil {
		respondS3fError(w, e)
		return true
	}
	out, e := s3fHandlers[op.Name](s, slrCall{op: op.Name, in: in, r: r, base: slrBase(r)})
	if e != nil {
		respondS3fError(w, e)
		return true
	}
	status := op.Status
	if status == 0 {
		status = http.StatusOK
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if status != http.StatusNoContent {
		_, _ = w.Write(slrEncode(model, op.Name, out))
	}
	return true
}

func respondS3fError(w http.ResponseWriter, e *slrErr) {
	payload := map[string]any{"message": e.msg, "errorCode": e.code}
	for k, v := range e.extra {
		payload[k] = v
	}
	body, _ := json.Marshal(payload)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-ErrorType", e.code)
	w.WriteHeader(e.status)
	_, _ = w.Write(body)
}

func s3fInvalid(format string, args ...any) *slrErr {
	return slrError(http.StatusBadRequest, "ValidationException", format, args...)
}

func s3fNotFound(kind, id string) *slrErr {
	return slrError(http.StatusNotFound, "ResourceNotFoundException", "%s %s does not exist", kind, id)
}

func s3fConflict(kind, id, format string, args ...any) *slrErr {
	e := slrError(http.StatusConflict, "ConflictException", format, args...)
	e.extra = map[string]any{"resourceId": id, "resourceType": kind}
	return e
}

func s3fQuota(format string, args ...any) *slrErr {
	return slrError(http.StatusPaymentRequired, "ServiceQuotaExceededException", format, args...)
}
