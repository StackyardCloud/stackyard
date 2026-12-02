package server

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// AWS Elemental MediaConvert: REST JSON under /2017-08-29/, signed
// "mediaconvert". The router claims a request only when it is signed for
// mediaconvert (or unsigned to a mediaconvert.* host) and its path is under
// the API version prefix, so MediaConnect, MediaPackage, MediaStore,
// MediaTailor, IVS and Elemental Inference keep their traffic. Requests are
// validated and conformed against the slim model (bdaDecodeREST) and every
// response is conformed to the operation's output shape. Queues, presets,
// templates and account settings live in mediaconvert_store.go, jobs in
// mediaconvert_jobs.go and the S3 side of transcoding in
// mediaconvert_media.go.

const (
	mcvSigningName = "mediaconvert"
	mcvHost        = "mediaconvert."
	mcvPathPrefix  = "/2017-08-29/"
	// ponytail: 1 MiB covers any job or template; real ones are a few KiB.
	mcvMaxBody = 1 << 20
)

func mcvBad(format string, args ...any) *bdaErr {
	return bdaError(http.StatusBadRequest, "BadRequestException", format, args...)
}

func mcvNotFound(format string, args ...any) *bdaErr {
	return bdaError(http.StatusNotFound, "NotFoundException", format, args...)
}

func mcvConflict(format string, args ...any) *bdaErr {
	return bdaError(http.StatusConflict, "ConflictException", format, args...)
}

func mcvQuota(format string, args ...any) *bdaErr {
	return bdaError(http.StatusPaymentRequired, "ServiceQuotaExceededException", format, args...)
}

// mcvClaims reports whether r is a MediaConvert request.
func mcvClaims(r *http.Request) bool {
	if !strings.HasPrefix(rawRequestPath(r), mcvPathPrefix) {
		return false
	}
	hint := strings.TrimSpace(sigV4ServiceHint(r))
	return hint == mcvSigningName || (hint == "" && strings.HasPrefix(strings.ToLower(strings.TrimSpace(r.Host)), mcvHost))
}

func (s *Server) handleMediaConvertRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	if !mcvClaims(r) {
		return false
	}
	op, params, ok := bdaRoute(mcvOperations, r.Method, rawRequestPath(r))
	if !ok {
		mcvRespondError(w, mcvNotFound("no MediaConvert operation matches %s %s", r.Method, rawRequestPath(r)))
		return true
	}
	model := awsmodels.MediaConvertModel()
	req, derr := s.bdaDecodeREST(r, model, op, params, mcvMaxBody, mcvSigningName, "")
	if derr != nil {
		mcvRespondError(w, derr)
		return true
	}
	out, derr := s.mcvRun(op.Name, s.withS3Caller(req.in, r), r)
	if derr != nil {
		mcvRespondError(w, derr)
		return true
	}
	body, _ := json.Marshal(model.Conform(model.Operations[op.Name].Output, out))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(op.Code)
	_, _ = w.Write(body)
	return true
}

// mcvRespondError writes a MediaConvert error. The shared decoder reports
// model violations as ValidationException; MediaConvert calls them
// BadRequestException.
func mcvRespondError(w http.ResponseWriter, e *bdaErr) {
	code := e.code
	if code == "ValidationException" {
		code = "BadRequestException"
	}
	body, _ := json.Marshal(map[string]string{"message": e.msg})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-ErrorType", code)
	w.WriteHeader(e.status)
	_, _ = w.Write(body)
}

func (s *Server) mcvRun(op string, in map[string]any, r *http.Request) (map[string]any, *bdaErr) {
	st := s.mediaConvert
	switch op {
	case "CreateJob":
		return s.mcvCreateJob(in)
	case "GetJob":
		return s.mcvGetJob(fcStr(in, "Id"))
	case "ListJobs", "SearchJobs":
		return s.mcvListJobs(op, in)
	case "CancelJob":
		return s.mcvCancelJob(fcStr(in, "Id"))
	case "StartJobsQuery":
		return st.startQuery(in)
	case "GetJobsQueryResults":
		return st.queryResults(fcStr(in, "Id"))
	case "CreateResourceShare":
		return st.shareJob(fcStr(in, "jobId"), fcStr(in, "supportCaseId"))
	case "Probe":
		return s.mcvProbe(in)
	case "DescribeEndpoints":
		return mcvEndpoints(r), nil
	case "ListVersions":
		return mcvListVersions(in)
	case "AssociateCertificate":
		if _, err := s.acm.DescribeCertificate(fcStr(in, "arn")); err != nil {
			return nil, mcvNotFound("certificate %s does not exist in ACM", fcStr(in, "arn"))
		}
		return st.associateCertificate(fcStr(in, "arn"))
	case "DisassociateCertificate":
		return st.disassociateCertificate(fcStr(in, "Arn"))
	case "GetPolicy", "PutPolicy", "DeletePolicy":
		return st.policyOp(op, fcObj(in, "policy"))
	case "TagResource":
		return st.tagResource(fcStr(in, "arn"), in["tags"], nil)
	case "UntagResource":
		return st.tagResource(fcStr(in, "Arn"), nil, fcStrs(in, "tagKeys"))
	case "ListTagsForResource":
		return st.listTags(fcStr(in, "Arn"))
	}
	return st.resourceOp(op, in)
}

// mcvEndpoints answers DescribeEndpoints with Stackyard itself: the
// account-specific endpoint clients should use is the one they called.
func mcvEndpoints(r *http.Request) map[string]any {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return map[string]any{"endpoints": []any{map[string]any{"url": scheme + "://" + r.Host}}}
}
