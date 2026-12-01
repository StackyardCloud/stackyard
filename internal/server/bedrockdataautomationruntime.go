package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// Runtime for Amazon Bedrock Data Automation: awsJson1_1 with X-Amz-Target
// AmazonBedrockKeystoneRuntimeService.*, signed "bedrock". The router sits
// ahead of the Bedrock router (which claims any target containing
// "Bedrock") and claims only this target prefix. Invocations run a project
// (bedrockdataautomation_store.go) or a list of blueprints over one input
// object read from Stackyard S3, and write deterministic results back to S3
// (bedrockdataautomationruntime_extract.go). S3 and the Data Automation store
// are used with this store's lock released.

const (
	bdarTargetPrefix = "AmazonBedrockKeystoneRuntimeService."
	bdarHost         = "bedrock-data-automation-runtime."
	// ponytail: 8 MiB covers a sync request carrying its input inline as
	// base64; everything else is small.
	bdarMaxBody        = 8 << 20
	bdarMaxInvocations = 1000
	bdarMaxTokens      = 5000
)

type bdarInvocation struct {
	arn, status, final       string
	errType, errMsg          string
	outputURI, metadataURI   string
	submitted, completed     time.Time
	tags                     map[string]string
	notificationsRequested   bool
	encryptionKey, profile   string
	semanticModality, source string
}

type bdarStore struct {
	mu          sync.Mutex
	invocations map[string]*bdarInvocation
	tokens      map[string]string
}

func newBedrockDataAutomationRuntimeStore() *bdarStore {
	return &bdarStore{invocations: map[string]*bdarInvocation{}, tokens: map[string]string{}}
}

func bdarClaims(r *http.Request) (string, bool) {
	if r.Method != http.MethodPost {
		return "", false
	}
	op, ok := strings.CutPrefix(strings.TrimSpace(r.Header.Get("X-Amz-Target")), bdarTargetPrefix)
	if !ok {
		return "", false
	}
	switch strings.TrimSpace(sigV4ServiceHint(r)) {
	case bdaSigningName:
		return op, true
	case "":
		return op, strings.HasPrefix(strings.ToLower(strings.TrimSpace(r.Host)), bdarHost)
	}
	return "", false
}

func respondBDARError(w http.ResponseWriter, e *bdaErr) {
	body, _ := json.Marshal(map[string]string{"__type": e.code, "message": e.msg})
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	w.Header().Set("X-Amzn-ErrorType", e.code)
	w.WriteHeader(e.status)
	_, _ = w.Write(body)
}

func (s *Server) handleBedrockDataAutomationRuntimeJSONRouter(w http.ResponseWriter, r *http.Request) bool {
	op, ok := bdarClaims(r)
	if !ok {
		return false
	}
	if r.ContentLength < 0 || r.ContentLength > bdarMaxBody {
		respondBDARError(w, bdaInvalid("request body must declare a Content-Length of at most %d bytes", bdarMaxBody))
		return true
	}
	if ok, status, code, msg, _ := s.validateSigV4WithService(r, bdaSigningName); !ok {
		respondBDARError(w, bdaError(status, code, "%s", msg))
		return true
	}
	m := awsmodels.BedrockDataAutomationRuntimeModel()
	shapes, known := m.Operations[op]
	if !known {
		respondBDARError(w, bdaError(http.StatusBadRequest, "UnknownOperationException", "unknown operation %s", op))
		return true
	}
	raw, err := readBodyBytes(r)
	in := map[string]any{}
	if err == nil && len(bytes.TrimSpace(raw)) > 0 {
		err = json.Unmarshal(raw, &in)
	}
	if err != nil || in == nil || int64(len(raw)) > bdarMaxBody {
		respondBDARError(w, bdaInvalid("request body is not a JSON object"))
		return true
	}
	if problems := m.Validate(shapes.Input, in); len(problems) > 0 {
		respondBDARError(w, bdaInvalid("%d validation error(s) detected: %s", len(problems), strings.Join(problems, "; ")))
		return true
	}
	in, _ = m.Conform(shapes.Input, in).(map[string]any)
	if in == nil {
		in = map[string]any{}
	}
	out, derr := s.bdarRun(op, s.withS3Caller(in, r))
	if derr != nil {
		respondBDARError(w, derr)
		return true
	}
	body, _ := json.Marshal(m.Conform(shapes.Output, out))
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
	return true
}

func (s *Server) bdarRun(op string, in map[string]any) (map[string]any, *bdaErr) {
	st := s.bedrockDataAutomationRuntime
	switch op {
	case "InvokeDataAutomationAsync":
		return s.bdarInvokeAsync(in)
	case "InvokeDataAutomation":
		return s.bdarInvokeSync(in)
	case "GetDataAutomationStatus":
		return st.status(fcStr(in, "invocationArn"))
	case "ListTagsForResource", "TagResource", "UntagResource":
		return st.tagOp(op, in)
	}
	return nil, bdaError(http.StatusBadRequest, "UnknownOperationException", "unknown operation %s", op)
}

// bdarResolve finds the blueprints (and project configuration) an
// invocation uses, from the Data Automation store.
func (s *Server) bdarResolve(in map[string]any, wantType string) (bdarJob, *bdaErr) {
	job := bdarJob{}
	if dac := fcObj(in, "dataAutomationConfiguration"); dac != nil {
		snap, ok := s.bedrockDataAutomation.snapshotProject(fcStr(dac, "dataAutomationProjectArn"), fcStr(dac, "stage"))
		if !ok {
			return job, bdaInvalid("project %s does not exist", fcStr(dac, "dataAutomationProjectArn"))
		}
		if snap.ptype != wantType {
			return job, bdaInvalid("project %s is a %s project; this operation needs a %s project", fcStr(dac, "dataAutomationProjectArn"), snap.ptype, wantType)
		}
		_ = json.Unmarshal(snap.config, &job.config)
		job.blueprints = snap.blueprints
	}
	if items := fcObjList(in["blueprints"]); len(items) > 0 {
		refs, missing := s.bedrockDataAutomation.snapshotBlueprints(items)
		if missing != "" {
			return job, bdaInvalid("blueprint %s does not exist", missing)
		}
		job.blueprints = refs
	}
	if fcObj(in, "dataAutomationConfiguration") == nil && len(job.blueprints) == 0 {
		return job, bdaInvalid("one of dataAutomationConfiguration and blueprints is required")
	}
	return job, nil
}

func (s *Server) bdarInvokeAsync(in map[string]any) (map[string]any, *bdaErr) {
	st := s.bedrockDataAutomationRuntime
	if arn := st.tokenARN(fcStr(in, "clientToken")); arn != "" {
		return map[string]any{"invocationArn": arn}, nil
	}
	job, err := s.bdarResolve(in, "ASYNC")
	if err != nil {
		return nil, err
	}
	id := bdaNewID()
	inv := &bdarInvocation{arn: "arn:aws:bedrock:" + bdaRegion + ":" + bdaAccount + ":data-automation-invocation/" + id,
		status: "Created", submitted: time.Now().UTC(), profile: fcStr(in, "dataAutomationProfileArn"),
		source:                 fcStr(fcObj(in, "inputConfiguration"), "s3Uri"),
		notificationsRequested: fcBool(fcObj(fcObj(in, "notificationConfiguration"), "eventBridgeConfiguration"), "eventBridgeEnabled"),
		encryptionKey:          fcStr(fcObj(in, "encryptionConfiguration"), "kmsKeyId"), tags: map[string]string{}}
	for _, t := range fcObjList(in["tags"]) {
		inv.tags[fcStr(t, "key")] = fcStr(t, "value")
	}
	c := s3CallerIn(in)
	data, ctype, rerr := s.bdaReadObject(c, inv.source, "", bdaMaxObjectBytes)
	var writes []bdaWrite
	if rerr != nil {
		inv.final, inv.errType, inv.errMsg = "ClientError", "S3ReadException", rerr.Error()
	} else {
		res, xerr := bdarExtract(data, inv.source, ctype, job)
		if xerr != "" {
			inv.final, inv.errType, inv.errMsg = "ClientError", "UnsupportedInput", xerr
		} else {
			inv.semanticModality = res.modality
			writes, inv.metadataURI, err = bdarOutputWrites(fcStr(fcObj(in, "outputConfiguration"), "s3Uri"), id, inv.source, res)
			if err != nil {
				return nil, err
			}
			if why := s.bdaAuthorizeWrites(c, writes); why != "" {
				inv.final, inv.errType, inv.errMsg, writes = "ClientError", "S3WriteException", why, nil
			} else {
				inv.final = "Success"
			}
		}
	}
	inv.outputURI = fcStr(fcObj(in, "outputConfiguration"), "s3Uri")
	if err := st.add(inv, fcStr(in, "clientToken")); err != nil {
		return nil, err
	}
	s.bdaPutAll(writes)
	return map[string]any{"invocationArn": inv.arn}, nil
}

func (s *Server) bdarInvokeSync(in map[string]any) (map[string]any, *bdaErr) {
	job, err := s.bdarResolve(in, "SYNC")
	if err != nil {
		return nil, err
	}
	input := fcObj(in, "inputConfiguration")
	b64, uri := fcStr(input, "bytes"), fcStr(input, "s3Uri")
	if (b64 == "") == (uri == "") {
		return nil, bdaInvalid("inputConfiguration needs exactly one of bytes and s3Uri")
	}
	var data []byte
	ctype, name := "", uri
	if b64 != "" {
		decoded, derr := base64.StdEncoding.DecodeString(b64)
		if derr != nil {
			return nil, bdaInvalid("inputConfiguration.bytes is not base64")
		}
		data, name = decoded, "inline"
	} else {
		var rerr error
		if data, ctype, rerr = s.bdaReadObject(s3CallerIn(in), uri, "", bdaMaxObjectBytes); rerr != nil {
			return nil, bdaInvalid("%s", rerr.Error())
		}
	}
	res, xerr := bdarExtract(data, name, ctype, job)
	if xerr != "" {
		return nil, bdaInvalid("%s", xerr)
	}
	segment := map[string]any{"standardOutput": string(res.standard)}
	if res.custom != nil {
		segment["customOutput"], segment["customOutputStatus"] = string(res.custom), res.customStatus
	}
	out := map[string]any{"semanticModality": res.modality, "outputSegments": []any{segment}}
	if prefix := fcStr(fcObj(in, "outputConfiguration"), "s3Uri"); prefix != "" {
		writes, metadata, werr := bdarOutputWrites(prefix, bdaNewID(), name, res)
		if werr != nil {
			return nil, werr
		}
		if why := s.bdaAuthorizeWrites(s3CallerIn(in), writes); why != "" {
			return nil, bdaError(http.StatusForbidden, "AccessDeniedException", "%s", why)
		}
		s.bdaPutAll(writes)
		out["outputConfiguration"] = map[string]any{"s3Uri": metadata}
	}
	return out, nil
}

func (st *bdarStore) tokenARN(token string) string {
	if token == "" {
		return ""
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.tokens[token]
}

func (st *bdarStore) add(inv *bdarInvocation, token string) *bdaErr {
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.invocations) >= bdarMaxInvocations {
		return bdaError(http.StatusBadRequest, "ServiceQuotaExceededException", "Stackyard keeps at most %d invocations", bdarMaxInvocations)
	}
	if len(inv.tags) > bdaMaxTags {
		return bdaInvalid("an invocation can have at most %d tags", bdaMaxTags)
	}
	st.invocations[inv.arn] = inv
	if token != "" && len(st.tokens) < bdarMaxTokens {
		st.tokens[token] = inv.arn
	}
	return nil
}

// status moves an invocation one step each time it is read:
// Created -> InProgress -> Success (or ClientError).
func (st *bdarStore) status(arn string) (map[string]any, *bdaErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	inv := st.invocations[arn]
	if inv == nil {
		return nil, bdaError(http.StatusBadRequest, "ResourceNotFoundException", "invocation %s does not exist", arn)
	}
	switch inv.status {
	case "Created":
		inv.status = "InProgress"
	case "InProgress":
		inv.status, inv.completed = inv.final, time.Now().UTC()
	}
	out := map[string]any{"status": inv.status, "jobSubmissionTime": bdaEpoch(inv.submitted)}
	switch inv.status {
	case "Success":
		out["outputConfiguration"] = map[string]any{"s3Uri": inv.metadataURI}
	case "ClientError":
		out["errorType"], out["errorMessage"] = inv.errType, inv.errMsg
	}
	if !inv.completed.IsZero() {
		out["jobCompletionTime"] = bdaEpoch(inv.completed)
		out["jobDurationInSeconds"] = int(inv.completed.Sub(inv.submitted).Seconds())
	}
	return out, nil
}

func (st *bdarStore) tagOp(op string, in map[string]any) (map[string]any, *bdaErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	arn := fcStr(in, "resourceARN")
	inv := st.invocations[arn]
	if inv == nil {
		return nil, bdaError(http.StatusBadRequest, "ResourceNotFoundException", "invocation %s does not exist", arn)
	}
	next := make(map[string]string, len(inv.tags))
	for k, v := range inv.tags {
		next[k] = v
	}
	switch op {
	case "ListTagsForResource":
		return map[string]any{"tags": bdaTagList(next)}, nil
	case "TagResource":
		for _, t := range fcObjList(in["tags"]) {
			next[fcStr(t, "key")] = fcStr(t, "value")
		}
		if len(next) > bdaMaxTags {
			return nil, bdaError(http.StatusBadRequest, "ServiceQuotaExceededException", "an invocation can have at most %d tags", bdaMaxTags)
		}
	case "UntagResource":
		for _, k := range fcStrs(in, "tagKeys") {
			delete(next, k)
		}
	}
	inv.tags = next
	return map[string]any{}, nil
}
