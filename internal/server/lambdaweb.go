package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
	lambdasvc "github.com/stackyard/stackyard/internal/services/lambda"
)

// Lambda Web: web functions with immutable code revisions (built from an
// S3 object in the Stackyard S3 store) served through endpoints that split
// traffic across up to two revisions. Functions, revisions and endpoints are
// Pending for the store delay, then Active; deletes show Deleting, then the
// resource is gone. Web functions share the account's function namespace
// with Lambda, so a name already used by a Lambda function is refused.

const (
	lwebMaxFunctions     = 100
	lwebMaxRevisions     = 100
	lwebMaxEndpoints     = 10
	lwebMaxTotalRate     = 10000
	lwebMaxTotalArmVCpus = 1000
	lwebMaxPolicyBytes   = 20480
)

func lwebValidation(format string, args ...any) *lcoreErr {
	return &lcoreErr{status: http.StatusBadRequest, code: "ValidationException", msg: fmt.Sprintf(format, args...)}
}

func lwebNotFound(resType, id string) *lcoreErr {
	return &lcoreErr{status: http.StatusNotFound, code: "ResourceNotFoundException", msg: fmt.Sprintf("%s %s not found", resType, id), resID: id, resType: resType}
}

func lwebConflict(resType, id, format string, args ...any) *lcoreErr {
	return &lcoreErr{status: http.StatusConflict, code: "ConflictException", msg: fmt.Sprintf(format, args...), resID: id, resType: resType}
}

func lwebQuota(resType, format string, args ...any) *lcoreErr {
	return &lcoreErr{status: http.StatusPaymentRequired, code: "ServiceQuotaExceededException", msg: fmt.Sprintf(format, args...), resType: resType}
}

// lwebFrom maps a Lambda Core error (from a network connector lookup) onto
// Lambda Web's error codes.
func lwebFrom(e *lcoreErr) *lcoreErr {
	switch e.code {
	case "ResourceNotFoundException":
		return &lcoreErr{status: e.status, code: e.code, msg: e.msg, resType: "NetworkConnector"}
	case "ResourceConflictException":
		return &lcoreErr{status: http.StatusConflict, code: "ConflictException", msg: e.msg, resType: "NetworkConnector"}
	}
	return lwebValidation("%s", e.msg)
}

func respondLwebError(w http.ResponseWriter, e *lcoreErr) {
	payload := map[string]string{"message": e.msg}
	if e.resType != "" {
		payload["resourceType"] = e.resType
	}
	if e.resID != "" {
		payload["resourceId"] = e.resID
	}
	body, _ := json.Marshal(payload)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-ErrorType", e.code)
	w.WriteHeader(e.status)
	_, _ = w.Write(body)
}

var lwebService = &lcoreAPI{
	ops:   lwebOperations,
	model: awsmodels.LambdaWebModel,
	handlers: map[string]lcoreHandler{
		"CreateWebFunction":         (*Server).lwebCreateFunction,
		"CreateWebFunctionEndpoint": (*Server).lwebCreateEndpoint,
		"CreateWebFunctionRevision": (*Server).lwebCreateRevision,
		"DeleteResourcePolicy":      (*Server).lwebDeletePolicy,
		"DeleteWebFunction":         (*Server).lwebDeleteFunction,
		"DeleteWebFunctionEndpoint": (*Server).lwebDeleteEndpoint,
		"DeleteWebFunctionRevision": (*Server).lwebDeleteRevision,
		"GetResourcePolicy":         (*Server).lwebGetPolicy,
		"GetWebAccountSettings":     (*Server).lwebAccountSettings,
		"GetWebFunction":            (*Server).lwebGetFunction,
		"GetWebFunctionEndpoint":    (*Server).lwebGetEndpoint,
		"GetWebFunctionRevision":    (*Server).lwebGetRevision,
		"ListTags":                  (*Server).lwebListTags,
		"ListWebFunctionEndpoints":  (*Server).lwebListEndpoints,
		"ListWebFunctionRevisions":  (*Server).lwebListRevisions,
		"ListWebFunctions":          (*Server).lwebListFunctions,
		"PutResourcePolicy":         (*Server).lwebPutPolicy,
		"TagResource":               (*Server).lwebTagResource,
		"UntagResource":             (*Server).lwebUntagResource,
		"UpdateWebFunctionEndpoint": (*Server).lwebUpdateEndpoint,
	},
	invalid: lwebValidation,
	fail:    respondLwebError,
}

func (s *Server) handleLambdaWebRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	if !lcoreSignedForLambda(r) || !lcoreHasPrefix(rawRequestPath(r), "/2025-03-07/web-functions", "/2025-03-07/web-account-settings", "/2025-03-07/resource-policy", "/2025-03-07/tags") {
		return false
	}
	return s.lcoreServe(w, r, lwebService)
}

type lwebRevision struct {
	id, desc, kms  string
	build, service any // conformed BuildConfig / ServiceConfig; never mutated
	created, ready time.Time
}

type lwebEndpoint struct {
	name, desc, typ, auth, mode string
	weights                     []any // [{revisionId, weight}]; replaced, never mutated
	regions                     []string
	scaling, throttle           any
	domain                      string
	created, updated, ready     time.Time
	updating                    bool
	deleting                    time.Time
}

type lwebFunction struct {
	name                     string
	tags                     map[string]string
	created, updated, ready  time.Time
	deleting                 time.Time
	revisions                map[string]*lwebRevision
	order                    []string // revision IDs, oldest first
	endpoints                map[string]*lwebEndpoint
	policy, policyRevisionID string
}

type lwebStore struct {
	mu        sync.Mutex
	delay     time.Duration
	functions map[string]*lwebFunction
}

func newLwebStore() *lwebStore {
	return &lwebStore{delay: lcoreDefaultDelay, functions: map[string]*lwebFunction{}}
}

func lwebFunctionArn(name string) string {
	return fmt.Sprintf("arn:aws:lambda:%s:%s:web-function/%s", lcoreRegion, lcoreAccount, name)
}

// lwebUUID returns a random version-4 UUID.
func lwebUUID() string {
	h := randomHex(16)
	return h[0:8] + "-" + h[8:12] + "-4" + h[13:16] + "-a" + h[17:20] + "-" + h[20:32]
}

// lwebToken encodes a page offset in the UUID form nextToken requires.
func lwebToken(offset string) string {
	if offset == "" {
		return ""
	}
	n, _ := strconv.Atoi(offset)
	return fmt.Sprintf("00000000-0000-4000-8000-%012x", n)
}

func lwebPage(token string, n, limit int) (int, int, string, *lcoreErr) {
	offset := ""
	if token != "" {
		rest, ok := strings.CutPrefix(token, "00000000-0000-4000-8000-")
		v, err := strconv.ParseInt(rest, 16, 32)
		if !ok || err != nil {
			return 0, 0, "", lwebValidation("invalid nextToken")
		}
		offset = strconv.FormatInt(v, 10)
	}
	start, end, next, ok := lcorePage(offset, n, limit, 50)
	if !ok {
		return 0, 0, "", lwebValidation("invalid nextToken")
	}
	return start, end, lwebToken(next), nil
}

// lwebFilter reads list filters, allowing only the given names.
func lwebFilter(in map[string]any, allowed ...string) (map[string][]string, *lcoreErr) {
	out := map[string][]string{}
	for _, item := range lcoreList(in, "filters") {
		f, _ := item.(map[string]any)
		name := lcoreStr(f, "name")
		if !containsString(allowed, name) {
			return nil, lwebValidation("unsupported filter %q; supported filters: %s", name, strings.Join(allowed, ", "))
		}
		out[name] = append(out[name], lcoreStrings(lcoreList(f, "values"))...)
	}
	return out, nil
}

func lwebMatch(filters map[string][]string, name, value string) bool {
	values, ok := filters[name]
	return !ok || containsString(values, value)
}

func (st *lwebStore) settleLocked(now time.Time) {
	for name, fn := range st.functions {
		if !fn.deleting.IsZero() && now.Sub(fn.deleting) >= st.delay {
			delete(st.functions, name)
			continue
		}
		for en, ep := range fn.endpoints {
			if !ep.deleting.IsZero() && now.Sub(ep.deleting) >= st.delay {
				delete(fn.endpoints, en)
				continue
			}
			if ep.updating && !now.Before(ep.ready) {
				ep.updating = false
			}
		}
	}
}

func (st *lwebStore) functionLocked(name string) (*lwebFunction, *lcoreErr) {
	if fn := st.functions[name]; fn != nil {
		return fn, nil
	}
	return nil, lwebNotFound("WebFunction", name)
}

// liveFunctionLocked is functionLocked for calls that change the function.
func (st *lwebStore) liveFunctionLocked(name string) (*lwebFunction, *lcoreErr) {
	fn, e := st.functionLocked(name)
	if e == nil && !fn.deleting.IsZero() {
		return nil, lwebConflict("WebFunction", name, "web function %s is being deleted", name)
	}
	return fn, e
}

func (fn *lwebFunction) state(now time.Time) (string, string) {
	switch {
	case !fn.deleting.IsZero():
		return "Deleting", "The web function is being deleted."
	case now.Before(fn.ready):
		return "Pending", "The web function is being created."
	}
	return "Active", "The web function is ready."
}

func (fn *lwebFunction) summary(now time.Time) map[string]any {
	state, reason := fn.state(now)
	return map[string]any{
		"functionName": fn.name, "functionArn": lwebFunctionArn(fn.name), "state": state, "stateReason": reason,
		"createdAt": lcoreISO(fn.created), "updatedAt": lcoreISO(fn.updated),
	}
}

func (r *lwebRevision) state(now time.Time) (string, string) {
	if now.Before(r.ready) {
		return "Pending", "The revision is being built."
	}
	return "Active", "The revision is ready."
}

func (fn *lwebFunction) revisionOut(r *lwebRevision, now time.Time) map[string]any {
	state, reason := r.state(now)
	out := map[string]any{
		"functionArn": lwebFunctionArn(fn.name), "revisionArn": lwebFunctionArn(fn.name) + "/revision/" + r.id,
		"revisionId": r.id, "buildConfig": r.build, "serviceConfig": r.service,
		"state": state, "stateReason": reason, "createdAt": lcoreISO(r.created),
	}
	if r.desc != "" {
		out["description"] = r.desc
	}
	if r.kms != "" {
		out["kmsKeyArn"] = r.kms
	}
	return out
}

func (fn *lwebFunction) revisionSummary(r *lwebRevision, now time.Time) map[string]any {
	full := fn.revisionOut(r, now)
	out := map[string]any{}
	for _, k := range []string{"revisionArn", "revisionId", "description", "state", "stateReason", "createdAt"} {
		if v, ok := full[k]; ok {
			out[k] = v
		}
	}
	return out
}

// lwebRevisionInput is a checked revision request, prepared before the lock.
type lwebRevisionInput struct {
	desc, kms      string
	build, service any
}

// lwebCheckRevision checks a revision config against S3 and Lambda Core.
// It takes the S3 and Lambda Core locks, never the Lambda Web lock.
func (s *Server) lwebCheckRevision(cfg map[string]any) (lwebRevisionInput, *lcoreErr) {
	build, service := lcoreObj(cfg, "buildConfig"), lcoreObj(cfg, "serviceConfig")
	obj := lcoreObj(lcoreObj(build, "codeConfig"), "s3Object")
	bucket, key, version := lcoreStr(obj, "bucket"), lcoreStr(obj, "key"), lcoreStr(obj, "versionId")
	var err error
	if version != "" {
		_, err = s.s3.GetObjectVersion(bucket, key, version)
	} else {
		_, err = s.s3.GetObject(bucket, key)
	}
	if err != nil {
		return lwebRevisionInput{}, lwebValidation("buildConfig.codeConfig.s3Object s3://%s/%s is not readable: %v", bucket, key, err)
	}
	if arn := lcoreStr(service, "egressNetworkConnectorArn"); arn != "" {
		if _, e := s.lcore.usable(arn, "WebFunction"); e != nil {
			return lwebRevisionInput{}, lwebFrom(e)
		}
	}
	return lwebRevisionInput{desc: lcoreStr(cfg, "description"), kms: lcoreStr(cfg, "kmsKeyArn"), build: build, service: service}, nil
}

// addRevisionLocked stores a revision and moves LatestRevision endpoints to it.
func (st *lwebStore) addRevisionLocked(fn *lwebFunction, rev lwebRevisionInput, now time.Time) (*lwebRevision, *lcoreErr) {
	if len(fn.revisions) >= lwebMaxRevisions {
		return nil, lwebQuota("WebFunctionRevision", "a web function may have at most %d revisions", lwebMaxRevisions)
	}
	r := &lwebRevision{id: lwebUUID(), desc: rev.desc, kms: rev.kms, build: rev.build, service: rev.service, created: now, ready: now.Add(st.delay)}
	fn.revisions[r.id] = r
	fn.order = append(fn.order, r.id)
	fn.updated = now
	for _, ep := range fn.endpoints {
		if ep.mode == "LatestRevision" && ep.deleting.IsZero() {
			ep.weights = []any{map[string]any{"revisionId": r.id, "weight": float64(100)}}
			ep.updated, ep.updating, ep.ready = now, true, now.Add(st.delay)
		}
	}
	return r, nil
}

func (s *Server) lwebCreateFunction(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lweb
	name := lcoreStr(in, "functionName")
	tags, ok := lcoreMergeTags(nil, lcoreObj(in, "tags"))
	if !ok {
		return nil, lwebValidation("at most %d tags are allowed and keys may not start with aws:", lcoreMaxTags)
	}
	// Lambda's lock is taken (and released) before this store's.
	if _, _, err := s.lambda.GetFunction(name, ""); err == nil {
		return nil, lwebConflict("WebFunction", name, "a Lambda function named %s already exists", name)
	} else if !errors.Is(err, lambdasvc.ErrNotFound) {
		return nil, lwebValidation("functionName %q: %v", name, err)
	}
	var rev *lwebRevisionInput
	if cfg := lcoreObj(in, "revisionConfig"); cfg != nil {
		checked, e := s.lwebCheckRevision(cfg)
		if e != nil {
			return nil, e
		}
		rev = &checked
	}
	epCfg := lcoreObj(in, "endpointConfig")
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	if st.functions[name] != nil {
		return nil, lwebConflict("WebFunction", name, "web function %s already exists", name)
	}
	if len(st.functions) >= lwebMaxFunctions {
		return nil, lwebQuota("WebFunction", "an account may have at most %d web functions", lwebMaxFunctions)
	}
	fn := &lwebFunction{name: name, tags: tags, created: now, updated: now, ready: now.Add(st.delay), revisions: map[string]*lwebRevision{}, endpoints: map[string]*lwebEndpoint{}}
	out := fn.summary(now)
	if rev != nil {
		r, _ := st.addRevisionLocked(fn, *rev, now)
		out["revision"] = fn.revisionSummary(r, now)
	}
	if epCfg != nil {
		ep, e := st.newEndpointLocked(fn, epCfg, now)
		if e != nil {
			return nil, e
		}
		out["endpoint"] = fn.endpointOut(ep, now, false)
	}
	st.functions[name] = fn
	out["tags"] = lcoreTagsOut(tags)
	return out, nil
}

func (s *Server) lwebGetFunction(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lweb
	now := time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	fn, e := st.functionLocked(lcoreStr(in, "functionName"))
	if e != nil {
		return nil, e
	}
	return fn.summary(now), nil
}

func (s *Server) lwebDeleteFunction(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lweb
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	fn, e := st.functionLocked(lcoreStr(in, "functionName"))
	if e != nil {
		return nil, e
	}
	if fn.deleting.IsZero() {
		fn.deleting, fn.updated = now, now
	}
	return nil, nil
}

func (s *Server) lwebListFunctions(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lweb
	filters, e := lwebFilter(in, "state")
	if e != nil {
		return nil, e
	}
	limit, _ := lcoreInt(in, "maxResults")
	now := time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	items := []any{}
	for _, name := range lcoreSortedKeys(st.functions) {
		fn := st.functions[name]
		if state, _ := fn.state(now); lwebMatch(filters, "state", state) {
			items = append(items, fn.summary(now))
		}
	}
	start, end, next, e := lwebPage(lcoreStr(in, "nextToken"), len(items), limit)
	if e != nil {
		return nil, e
	}
	out := map[string]any{"functions": items[start:end]}
	if next != "" {
		out["nextToken"] = next
	}
	return out, nil
}

func (s *Server) lwebCreateRevision(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lweb
	rev, e := s.lwebCheckRevision(in)
	if e != nil {
		return nil, e
	}
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	fn, e := st.liveFunctionLocked(lcoreStr(in, "functionName"))
	if e != nil {
		return nil, e
	}
	r, e := st.addRevisionLocked(fn, rev, now)
	if e != nil {
		return nil, e
	}
	return fn.revisionOut(r, now), nil
}

func (st *lwebStore) revisionLocked(in map[string]any) (*lwebFunction, *lwebRevision, *lcoreErr) {
	fn, e := st.functionLocked(lcoreStr(in, "functionName"))
	if e != nil {
		return nil, nil, e
	}
	id := lcoreStr(in, "revisionId")
	r := fn.revisions[id]
	if r == nil {
		return nil, nil, lwebNotFound("WebFunctionRevision", id)
	}
	return fn, r, nil
}

func (s *Server) lwebGetRevision(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lweb
	now := time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	fn, r, e := st.revisionLocked(in)
	if e != nil {
		return nil, e
	}
	return fn.revisionOut(r, now), nil
}

func (s *Server) lwebDeleteRevision(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lweb
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(time.Now())
	fn, r, e := st.revisionLocked(in)
	if e != nil {
		return nil, e
	}
	for _, ep := range fn.endpoints {
		for _, w := range ep.weights {
			if m, _ := w.(map[string]any); lcoreStr(m, "revisionId") == r.id && ep.deleting.IsZero() {
				return nil, lwebConflict("WebFunctionRevision", r.id, "revision %s receives traffic from endpoint %s", r.id, ep.name)
			}
		}
	}
	delete(fn.revisions, r.id)
	order := make([]string, 0, len(fn.order))
	for _, id := range fn.order {
		if id != r.id {
			order = append(order, id)
		}
	}
	fn.order = order
	return nil, nil
}

func (s *Server) lwebListRevisions(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lweb
	filters, e := lwebFilter(in, "state")
	if e != nil {
		return nil, e
	}
	limit, _ := lcoreInt(in, "maxResults")
	now := time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	fn, e := st.functionLocked(lcoreStr(in, "functionName"))
	if e != nil {
		return nil, e
	}
	items := []any{}
	for i := len(fn.order) - 1; i >= 0; i-- {
		r := fn.revisions[fn.order[i]]
		if state, _ := r.state(now); lwebMatch(filters, "state", state) {
			items = append(items, fn.revisionSummary(r, now))
		}
	}
	start, end, next, e := lwebPage(lcoreStr(in, "nextToken"), len(items), limit)
	if e != nil {
		return nil, e
	}
	out := map[string]any{"revisions": items[start:end]}
	if next != "" {
		out["nextToken"] = next
	}
	return out, nil
}
