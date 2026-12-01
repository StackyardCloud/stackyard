package server

import (
	"bytes"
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

// Amazon Voice ID (CLI voice-id) is JSON 1.0 with X-Amz-Target VoiceID.<Op>,
// signed "voiceid". The router claims only that target prefix, so no other
// service's traffic reaches it.

const vidMaxBody = 256 << 10

type vidOp struct{ Name string }

type vidErr struct {
	status    int
	code, msg string
	extra     map[string]any
}

func vidValidation(format string, args ...any) *vidErr {
	return &vidErr{status: http.StatusBadRequest, code: "ValidationException", msg: fmt.Sprintf(format, args...)}
}

func vidNotFound(resourceType, format string, args ...any) *vidErr {
	return &vidErr{status: http.StatusNotFound, code: "ResourceNotFoundException", msg: fmt.Sprintf(format, args...),
		extra: map[string]any{"ResourceType": resourceType}}
}

func vidConflict(conflictType, format string, args ...any) *vidErr {
	return &vidErr{status: http.StatusConflict, code: "ConflictException", msg: fmt.Sprintf(format, args...),
		extra: map[string]any{"ConflictType": conflictType}}
}

func vidQuota(format string, args ...any) *vidErr {
	return &vidErr{status: http.StatusPaymentRequired, code: "ServiceQuotaExceededException", msg: fmt.Sprintf(format, args...)}
}

type vidHandler func(s *Server, in map[string]any) (map[string]any, *vidErr)

var vidHandlers = map[string]vidHandler{
	"CreateDomain":                     (*Server).vidCreateDomain,
	"DescribeDomain":                   (*Server).vidDescribeDomain,
	"UpdateDomain":                     (*Server).vidUpdateDomain,
	"DeleteDomain":                     (*Server).vidDeleteDomain,
	"ListDomains":                      (*Server).vidListDomains,
	"CreateWatchlist":                  (*Server).vidCreateWatchlist,
	"DescribeWatchlist":                (*Server).vidDescribeWatchlist,
	"UpdateWatchlist":                  (*Server).vidUpdateWatchlist,
	"DeleteWatchlist":                  (*Server).vidDeleteWatchlist,
	"ListWatchlists":                   (*Server).vidListWatchlists,
	"DescribeSpeaker":                  (*Server).vidDescribeSpeaker,
	"DeleteSpeaker":                    (*Server).vidDeleteSpeaker,
	"ListSpeakers":                     (*Server).vidListSpeakers,
	"OptOutSpeaker":                    (*Server).vidOptOutSpeaker,
	"DescribeFraudster":                (*Server).vidDescribeFraudster,
	"DeleteFraudster":                  (*Server).vidDeleteFraudster,
	"ListFraudsters":                   (*Server).vidListFraudsters,
	"AssociateFraudster":               (*Server).vidAssociateFraudster,
	"DisassociateFraudster":            (*Server).vidDisassociateFraudster,
	"StartSpeakerEnrollmentJob":        (*Server).vidStartEnrollmentJob,
	"DescribeSpeakerEnrollmentJob":     (*Server).vidDescribeEnrollmentJob,
	"ListSpeakerEnrollmentJobs":        (*Server).vidListEnrollmentJobs,
	"StartFraudsterRegistrationJob":    (*Server).vidStartRegistrationJob,
	"DescribeFraudsterRegistrationJob": (*Server).vidDescribeRegistrationJob,
	"ListFraudsterRegistrationJobs":    (*Server).vidListRegistrationJobs,
	"EvaluateSession":                  (*Server).vidEvaluateSession,
	"TagResource":                      (*Server).vidTagResource,
	"UntagResource":                    (*Server).vidUntagResource,
	"ListTagsForResource":              (*Server).vidListTags,
}

func vidWriteError(w http.ResponseWriter, e *vidErr) {
	body := map[string]any{"__type": e.code, "Message": e.msg}
	for k, v := range e.extra {
		body[k] = v
	}
	raw, _ := json.Marshal(body)
	w.Header().Set("Content-Type", "application/x-amz-json-1.0")
	w.WriteHeader(e.status)
	_, _ = w.Write(raw)
}

func (s *Server) handleVoiceIDJSONRouter(w http.ResponseWriter, r *http.Request) bool {
	op, found := strings.CutPrefix(r.Header.Get("X-Amz-Target"), "VoiceID.")
	if !found || r.Method != http.MethodPost {
		return false
	}
	if hint := sigV4ServiceHint(r); hint != "" && hint != "voiceid" {
		return false
	}
	if r.ContentLength < 0 || r.ContentLength > vidMaxBody {
		vidWriteError(w, vidValidation("request body must declare a Content-Length of at most %d bytes", vidMaxBody))
		return true
	}
	if ok, status, code, msg, _ := s.validateSigV4WithService(r, "voiceid"); !ok {
		vidWriteError(w, &vidErr{status: status, code: code, msg: msg})
		return true
	}
	handler := vidHandlers[op]
	if handler == nil {
		vidWriteError(w, &vidErr{status: http.StatusBadRequest, code: "UnknownOperationException", msg: "unknown operation " + op})
		return true
	}
	model := awsmodels.VoiceIDModel()
	shapes := model.Operations[op]
	raw, err := io.ReadAll(io.LimitReader(r.Body, vidMaxBody))
	in := map[string]any{}
	if err == nil && len(bytes.TrimSpace(raw)) > 0 {
		err = json.Unmarshal(raw, &in)
	}
	if err != nil || in == nil {
		vidWriteError(w, vidValidation("invalid JSON body"))
		return true
	}
	if problems := model.Validate(shapes.Input, in); len(problems) > 0 {
		vidWriteError(w, vidValidation("%s", strings.Join(problems, "; ")))
		return true
	}
	conformed, _ := model.Conform(shapes.Input, in).(map[string]any)
	if conformed == nil {
		conformed = map[string]any{}
	}
	// The caller rides along for jobs that read S3 on its behalf.
	out, e := handler(s, s.withS3Caller(conformed, r))
	if e != nil {
		vidWriteError(w, e)
		return true
	}
	// Handlers build out under the store lock from fresh maps.
	body := []byte("{}")
	if shapes.Output != "" {
		body, _ = json.Marshal(model.Conform(shapes.Output, out))
	}
	w.Header().Set("Content-Type", "application/x-amz-json-1.0")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
	return true
}

const vidAlphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

// vidID returns a random 22-character alphanumeric ID.
func vidID() string {
	b := make([]byte, 22)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = vidAlphabet[int(b[i])%len(vidAlphabet)]
	}
	return string(b)
}

func vidEpoch(t time.Time) float64 { return float64(t.UnixMilli()) / 1000 }

func vidStr(in map[string]any, key string) string {
	v, _ := in[key].(string)
	return v
}

func vidMap(in map[string]any, key string) map[string]any {
	v, _ := in[key].(map[string]any)
	return v
}

// vidPage slices n items by an offset token and MaxResults (default 100).
func vidPage(in map[string]any, n int) (int, int, string, *vidErr) {
	start := 0
	if token := vidStr(in, "NextToken"); token != "" {
		v, err := strconv.ParseInt(token, 10, 32)
		if err != nil || v < 0 || int(v) > n {
			return 0, 0, "", vidValidation("invalid NextToken")
		}
		start = int(v)
	}
	limit, ok := lexm1Int(in, "MaxResults")
	if !ok || limit <= 0 || limit > 100 {
		limit = 100
	}
	end := min(n, start+limit)
	next := ""
	if end < n {
		next = strconv.Itoa(end)
	}
	return start, end, next, nil
}

func vidPaged(in map[string]any, key string, items []any) (map[string]any, *vidErr) {
	start, end, next, e := vidPage(in, len(items))
	if e != nil {
		return nil, e
	}
	out := map[string]any{key: append([]any{}, items[start:end]...)}
	if next != "" {
		out["NextToken"] = next
	}
	return out, nil
}
