package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/stackyard/stackyard/internal/awsmodels"
	"github.com/stackyard/stackyard/internal/services/s3"
)

// Amazon SimpleDB v2: REST JSON, signed sdb, paths under /v2/. Stackyard has
// no SimpleDB v1 (query API) service, so only /v2/ paths are claimed and any
// other sdb-signed request is left alone. StartDomainExport writes the export
// to the Stackyard S3 store when it starts (with the export's caller and the
// sdb.amazonaws.com principal checked against the bucket policy); the export
// then reports PENDING, IN_PROGRESS and finally SUCCEEDED or FAILED.
// ponytail: without SimpleDB v1 there are no stored items, so every export
// holds zero items; read v1 domains here once Stackyard emulates them.

const (
	sdb2MaxBody    = 64 << 10
	sdb2MaxExports = 1000
	sdb2Account    = "123456789012"
	sdb2Principal  = "sdb.amazonaws.com"
)

var (
	sdb2DomainName = regexp.MustCompile(`^[a-zA-Z0-9_.-]{3,255}$`)
	sdb2Pending    = 500 * time.Millisecond
	sdb2Running    = 1500 * time.Millisecond
)

type sdb2Export struct {
	arn, token, domain, bucket, prefix, sse, kmsKey, owner string
	requested                                              time.Time
	failureCode, failureMessage, manifest                  string
}

type sdb2Store struct {
	mu      sync.Mutex
	exports map[string]*sdb2Export
	order   []string
	tokens  map[string]string
}

func newSimpleDBV2Store() *sdb2Store {
	return &sdb2Store{exports: map[string]*sdb2Export{}, tokens: map[string]string{}}
}

func (s *Server) handleSimpleDBV2RESTRouter(w http.ResponseWriter, r *http.Request) bool {
	hint := sigV4ServiceHint(r)
	if hint != "sdb" && !(hint == "" && strings.HasPrefix(strings.ToLower(r.Host), "sdb.")) {
		return false
	}
	if !strings.HasPrefix(r.URL.Path, "/v2/") {
		return false
	}
	if !rjdBodyOK(r, sdb2MaxBody) {
		respondSdb2Error(w, sdb2Invalid("request body must declare a Content-Length of at most %d bytes", sdb2MaxBody))
		return true
	}
	if ok, status, code, msg, _ := s.validateSigV4WithService(r, "sdb"); !ok {
		respondSdb2Error(w, &rjdErr{status, code, msg})
		return true
	}
	op, params := rjdRoute(sdb2Operations, r.Method, rawRequestPath(r))
	if op == "" {
		respondSdb2Error(w, &rjdErr{http.StatusNotFound, "UnknownOperationException", "unknown operation " + r.Method + " " + r.URL.Path})
		return true
	}
	model := awsmodels.SimpleDBV2Model()
	in, derr := rjdDecode(r, model, op, params, sdb2MaxBody)
	if derr != nil {
		respondSdb2Error(w, sdb2Invalid("%s", derr.msg))
		return true
	}
	var out map[string]any
	switch op {
	case "StartDomainExport":
		out, derr = s.sdb2Start(in, s.s3CallerOf(r))
	case "GetExport":
		out, derr = s.simpleDBV2.get(rjdStr(in, "exportArn"))
	case "ListExports":
		out, derr = s.simpleDBV2.list(rjdStr(in, "domainName"), rjdStr(in, "nextToken"), rjdInt(in, "maxResults"))
	}
	if derr != nil {
		respondSdb2Error(w, derr)
		return true
	}
	body, _ := json.Marshal(model.Conform(model.Operations[op].Output, out))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
	return true
}

func respondSdb2Error(w http.ResponseWriter, e *rjdErr) {
	body, _ := json.Marshal(map[string]string{"message": e.msg})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-ErrorType", e.code)
	w.WriteHeader(e.status)
	_, _ = w.Write(body)
}

func sdb2Invalid(format string, args ...any) *rjdErr {
	return &rjdErr{http.StatusBadRequest, "InvalidParameterValueException", fmt.Sprintf(format, args...)}
}

// sameRequest reports whether a retried clientToken carries the same export.
func (e *sdb2Export) sameRequest(o *sdb2Export) bool {
	return e.domain == o.domain && e.bucket == o.bucket && e.prefix == o.prefix && e.sse == o.sse && e.kmsKey == o.kmsKey && e.owner == o.owner
}

func (s *Server) sdb2Start(in map[string]any, caller s3Caller) (map[string]any, *rjdErr) {
	e := &sdb2Export{
		token: rjdStr(in, "clientToken"), domain: rjdStr(in, "domainName"), bucket: rjdStr(in, "s3Bucket"),
		prefix: rjdStr(in, "s3KeyPrefix"), sse: rjdStr(in, "s3SseAlgorithm"), kmsKey: rjdStr(in, "s3SseKmsKeyId"),
		owner: rjdStr(in, "s3BucketOwner"), requested: time.Now().UTC(),
	}
	if !sdb2DomainName.MatchString(e.domain) {
		return nil, sdb2Invalid("invalid domain name %q: use 3-255 letters, digits, '_', '-' and '.'", e.domain)
	}
	if e.kmsKey != "" && e.sse != "KMS" {
		return nil, &rjdErr{http.StatusBadRequest, "InvalidParameterCombinationException", "s3SseKmsKeyId requires s3SseAlgorithm KMS"}
	}
	if e.token == "" {
		e.token = uuid.NewString()
	}
	st := s.simpleDBV2
	st.mu.Lock()
	if arn, ok := st.tokens[e.token]; ok {
		prev := st.exports[arn]
		defer st.mu.Unlock()
		if !prev.sameRequest(e) {
			return nil, &rjdErr{http.StatusBadRequest, "ConflictException", "clientToken " + e.token + " was already used for a different export"}
		}
		return map[string]any{"clientToken": prev.token, "exportArn": prev.arn, "requestedAt": c9Epoch(prev.requested)}, nil
	}
	if len(st.exports) >= sdb2MaxExports {
		st.mu.Unlock()
		return nil, &rjdErr{http.StatusConflict, "NumberExportsLimitExceeded", fmt.Sprintf("at most %d exports are kept", sdb2MaxExports)}
	}
	st.mu.Unlock()

	id := uuid.NewString()
	e.arn = fmt.Sprintf("arn:aws:sdb:us-east-1:%s:domain/%s/export/%s", sdb2Account, e.domain, id)
	// S3 is written before the SimpleDB lock is taken again.
	e.failureCode, e.failureMessage, e.manifest = s.sdb2Write(e, id, caller)

	st.mu.Lock()
	defer st.mu.Unlock()
	if arn, ok := st.tokens[e.token]; ok { // a concurrent retry won
		prev := st.exports[arn]
		return map[string]any{"clientToken": prev.token, "exportArn": prev.arn, "requestedAt": c9Epoch(prev.requested)}, nil
	}
	if len(st.exports) >= sdb2MaxExports {
		return nil, &rjdErr{http.StatusConflict, "NumberExportsLimitExceeded", fmt.Sprintf("at most %d exports are kept", sdb2MaxExports)}
	}
	st.exports[e.arn] = e
	st.order = append(st.order, e.arn)
	st.tokens[e.token] = e.arn
	return map[string]any{"clientToken": e.token, "exportArn": e.arn, "requestedAt": c9Epoch(e.requested)}, nil
}

// sdb2Write delivers the export's data and manifest objects; it returns a
// failure code and message, or the manifest key.
func (s *Server) sdb2Write(e *sdb2Export, id string, caller s3Caller) (string, string, string) {
	if e.owner != "" && e.owner != sdb2Account {
		return "S3BucketOwnerMismatch", fmt.Sprintf("bucket %s is not owned by account %s", e.bucket, e.owner), ""
	}
	if _, err := s.s3.GetBucket(e.bucket); err != nil {
		return "S3BucketNotFound", fmt.Sprintf("bucket %s does not exist", e.bucket), ""
	}
	base := strings.TrimSuffix(e.prefix, "/")
	if base != "" {
		base += "/"
	}
	base += "AWSSimpleDB/" + id + "/" + e.domain + "/"
	dataKey, manifestKey := base+"data/items-00000.json", base+"manifest-summary.json"
	for _, key := range []string{dataKey, manifestKey} {
		if !s.authorizeServiceS3As(caller, sdb2Principal, e.bucket, key, "s3:PutObject") {
			return "S3AccessDenied", fmt.Sprintf("access denied writing s3://%s/%s", e.bucket, key), ""
		}
	}
	manifest, _ := json.Marshal(map[string]any{
		"version": "2025-09-26", "exportArn": e.arn, "domainName": e.domain, "itemsCount": 0,
		"exportDataCutoffTime": e.requested.Format(time.RFC3339), "dataFiles": []string{dataKey},
	})
	for _, obj := range []struct {
		key  string
		body []byte
	}{{dataKey, []byte{}}, {manifestKey, manifest}} {
		if _, err := s.s3.PutObject(e.bucket, obj.key, "application/json", obj.body, nil, "", ""); err != nil {
			if errors.Is(err, s3.ErrBucketNotFound) {
				return "S3BucketNotFound", fmt.Sprintf("bucket %s does not exist", e.bucket), ""
			}
			return "S3WriteFailed", "unable to write the export to S3", ""
		}
	}
	return "", "", manifestKey
}

// status follows the export's age: PENDING, IN_PROGRESS, then its outcome.
func (e *sdb2Export) status(now time.Time) string {
	switch age := now.Sub(e.requested); {
	case age < sdb2Pending:
		return "PENDING"
	case age < sdb2Running:
		return "IN_PROGRESS"
	case e.failureCode != "":
		return "FAILED"
	}
	return "SUCCEEDED"
}

func (st *sdb2Store) get(arn string) (map[string]any, *rjdErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	e := st.exports[arn]
	if e == nil {
		return nil, &rjdErr{http.StatusBadRequest, "NoSuchExportException", "export " + arn + " does not exist"}
	}
	status := e.status(time.Now().UTC())
	out := map[string]any{
		"exportArn": e.arn, "clientToken": e.token, "exportStatus": status, "domainName": e.domain,
		"requestedAt": c9Epoch(e.requested), "s3Bucket": e.bucket, "s3KeyPrefix": e.prefix,
		"s3SseAlgorithm": e.sse, "s3SseKmsKeyId": e.kmsKey, "s3BucketOwner": e.owner,
	}
	for k, v := range out {
		if v == "" {
			delete(out, k)
		}
	}
	switch status {
	case "FAILED":
		out["failureCode"], out["failureMessage"] = e.failureCode, e.failureMessage
	case "SUCCEEDED":
		out["exportManifest"], out["itemsCount"], out["exportDataCutoffTime"] = e.manifest, 0, c9Epoch(e.requested)
	}
	return out, nil
}

func (st *sdb2Store) list(domain, token string, limit int) (map[string]any, *rjdErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now().UTC()
	var items []any
	for _, arn := range st.order {
		e := st.exports[arn]
		if domain == "" || e.domain == domain {
			items = append(items, map[string]any{"exportArn": e.arn, "exportStatus": e.status(now), "requestedAt": c9Epoch(e.requested), "domainName": e.domain})
		}
	}
	start, end, next, ok := rjdPage(token, len(items), limit, 100)
	if !ok {
		return nil, &rjdErr{http.StatusBadRequest, "InvalidNextTokenException", "the nextToken is not valid"}
	}
	out := map[string]any{"exportSummaries": append([]any{}, items[start:end]...)}
	if next != "" {
		out["nextToken"] = next
	}
	return out, nil
}
