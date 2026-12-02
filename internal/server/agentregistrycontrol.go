package server

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// AWS Agent Registry: REST JSON. The control plane (agent-registry-control)
// and the data plane (agent-registry) both sign as agent-registry, so one
// router claims those requests and picks the plane by path: the data plane's
// discoverable-records paths never overlap the control plane's. The data
// plane serves the approved revision of each record the control plane holds.

const (
	agrcMaxBody       = 2 << 20
	agrcMaxArtifact   = 1 << 20
	agrcMaxStored     = 32 << 20
	agrcMaxRegistries = 50
	agrcMaxRecords    = 200
	agrcMaxPublishers = 20
	agrcMaxAssocs     = 100
	agrcMaxTags       = 50
	agrcAccount       = "123456789012"
	agrcRegion        = "us-east-1"
)

type agrcErr struct {
	status    int
	code, msg string
}

func agrcErrorf(status int, code, format string, args ...any) *agrcErr {
	return &agrcErr{status, code, fmt.Sprintf(format, args...)}
}

func agrcInvalid(format string, args ...any) *agrcErr {
	return agrcErrorf(http.StatusBadRequest, "ValidationException", format, args...)
}

func agrcNotFound(format string, args ...any) *agrcErr {
	return agrcErrorf(http.StatusNotFound, "ResourceNotFoundException", format, args...)
}

func agrcConflict(format string, args ...any) *agrcErr {
	return agrcErrorf(http.StatusConflict, "ConflictException", format, args...)
}

func agrcQuota(format string, args ...any) *agrcErr {
	return agrcErrorf(http.StatusPaymentRequired, "ServiceQuotaExceededException", format, args...)
}

type agrcStore struct {
	mu         sync.Mutex
	settle     time.Duration
	registries map[string]*agrcRegistry
	publishers map[string]*agrcPublisher
	assocs     map[string]*agrcAssoc // by record ARN
	tokens     map[string]string     // operation + clientToken -> resource ARN
	stored     int                   // approximate bytes held in records
}

func newAgentRegistryStore() *agrcStore {
	return &agrcStore{
		settle: time.Second, registries: map[string]*agrcRegistry{}, publishers: map[string]*agrcPublisher{},
		assocs: map[string]*agrcAssoc{}, tokens: map[string]string{},
	}
}

// agrcRequest is one decoded call.
type agrcRequest struct {
	op string
	in map[string]any
}

type agrcHandler func(s *Server, req agrcRequest) (map[string]any, *agrcErr)

var agrcHandlers map[string]agrcHandler

func init() {
	agrcHandlers = map[string]agrcHandler{
		"CreateRegistry": (*Server).agrcCreateRegistry, "GetRegistry": (*Server).agrcGetRegistry,
		"ListRegistries": (*Server).agrcListRegistries, "UpdateRegistry": (*Server).agrcUpdateRegistry,
		"DeleteRegistry": (*Server).agrcDeleteRegistry, "CreateRegistryRecord": (*Server).agrcCreateRecord,
		"GetRegistryRecord": (*Server).agrcGetRecord, "ListRegistryRecords": (*Server).agrcListRecords,
		"UpdateRegistryRecord": (*Server).agrcUpdateRecord, "DeleteRegistryRecord": (*Server).agrcDeleteRecord,
		"SubmitRegistryRecordForApproval": (*Server).agrcSubmitRecord, "UpdateRegistryRecordStatus": (*Server).agrcUpdateRecordStatus,
		"CreatePublisher": (*Server).agrcCreatePublisher, "GetPublisher": (*Server).agrcGetPublisher,
		"ListPublishers": (*Server).agrcListPublishers, "DeletePublisher": (*Server).agrcDeletePublisher,
		"ValidatePublisher": (*Server).agrcValidatePublisher, "AssociatePublisher": (*Server).agrcAssociate,
		"DisassociatePublisher": (*Server).agrcDisassociate, "ListPublisherAssociations": (*Server).agrcListAssociations,
		"UpdatePublisherAssociationApprovalStatus": (*Server).agrcDecideAssociation,
		"TagResource": (*Server).agrcTagResource, "UntagResource": (*Server).agrcUntagResource,
		"ListTagsForResource":                (*Server).agrcListTags,
		"BatchGetDiscoverableRegistryRecord": (*Server).agrBatchGet, "ListDiscoverableRegistryRecords": (*Server).agrList,
		"SearchDiscoverableRegistryRecords": (*Server).agrSearch,
	}
}

func (s *Server) handleAgentRegistryRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	hint := sigV4ServiceHint(r)
	host := strings.ToLower(r.Host)
	if hint != "agent-registry" && !(hint == "" && (strings.HasPrefix(host, "agent-registry.") || strings.HasPrefix(host, "agent-registry-control."))) {
		return false
	}
	if !rjdBodyOK(r, agrcMaxBody) {
		respondAgrcError(w, agrcInvalid("request body must declare a Content-Length of at most %d bytes", agrcMaxBody))
		return true
	}
	if ok, status, code, msg, _ := s.validateSigV4WithService(r, "agent-registry"); !ok {
		respondAgrcError(w, &agrcErr{status, code, msg})
		return true
	}
	path := rawRequestPath(r)
	model, status := awsmodels.AgentRegistryModel(), agrOperationsStatus
	op, params := rjdRoute(agrOperations, r.Method, path)
	if op == "" {
		model, status = awsmodels.AgentRegistryControlModel(), agrcOperationsStatus
		op, params = rjdRoute(agrcOperations, r.Method, path)
	}
	if op == "" {
		respondAgrcError(w, agrcErrorf(http.StatusNotFound, "UnknownOperationException", "unknown operation %s %s", r.Method, r.URL.Path))
		return true
	}
	in, derr := rjdDecode(r, model, op, params, agrcMaxBody)
	if derr != nil {
		respondAgrcError(w, &agrcErr{derr.status, derr.code, derr.msg})
		return true
	}
	out, aerr := agrcHandlers[op](s, agrcRequest{op: op, in: in})
	if aerr != nil {
		respondAgrcError(w, aerr)
		return true
	}
	// Stored documents are copy-on-write, so shaping after unlock is safe.
	body, _ := json.Marshal(model.Conform(model.Operations[op].Output, out))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status[op])
	if status[op] != http.StatusNoContent {
		_, _ = w.Write(body)
	}
	return true
}

func respondAgrcError(w http.ResponseWriter, e *agrcErr) {
	payload := map[string]any{"message": e.msg}
	if e.code == "ValidationException" {
		payload["reason"] = "FieldValidationFailed"
	}
	body, _ := json.Marshal(payload)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-ErrorType", e.code)
	w.WriteHeader(e.status)
	_, _ = w.Write(body)
}

// agrcID returns n random characters from alphabet.
func agrcID(n int, alphabet string) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}

const agrcAlnum = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

func agrcRegistryArn(id string) string {
	return fmt.Sprintf("arn:aws:agent-registry:%s:%s:registry/%s", agrcRegion, agrcAccount, id)
}

// agrcRegistryID accepts a registry ID or ARN.
func agrcRegistryID(v string) string {
	if i := strings.LastIndex(v, ":registry/"); i >= 0 {
		return v[i+len(":registry/"):]
	}
	return v
}

// agrcRecordRef splits a record ID or ARN; the ARN also names its registry.
func agrcRecordRef(v string) (registry, record string) {
	if i := strings.Index(v, ":registry/"); i >= 0 {
		rest := v[i+len(":registry/"):]
		if reg, rec, ok := strings.Cut(rest, "/record/"); ok {
			return reg, rec
		}
	}
	return "", v
}

// agrcCopy returns a shallow copy of a stored document (copy-on-write).
func agrcCopy(m map[string]any) map[string]any {
	out := make(map[string]any, len(m)+4)
	for k, v := range m {
		out[k] = v
	}
	return out
}

// agrcTagsIn validates a tag map (no aws: keys) and returns it as strings.
func agrcTagsIn(raw map[string]any) (map[string]string, *agrcErr) {
	out := map[string]string{}
	for k, v := range raw {
		if strings.HasPrefix(strings.ToLower(k), "aws:") {
			return nil, agrcInvalid("tag keys may not start with aws:")
		}
		s, _ := v.(string)
		out[k] = s
	}
	return out, nil
}

func agrcTagsOut(tags map[string]string) map[string]any {
	out := make(map[string]any, len(tags))
	for k, v := range tags {
		out[k] = v
	}
	return out
}

// agrcToken returns the resource an earlier request with this clientToken
// created ("" when the token is new or absent). Called with the lock held.
func (st *agrcStore) agrcToken(op, token string) string {
	if token == "" {
		return ""
	}
	return st.tokens[op+"\x00"+token]
}

func (st *agrcStore) remember(op, token, arn string) {
	if token != "" && len(st.tokens) < 10000 {
		st.tokens[op+"\x00"+token] = arn
	}
}

// agrcPatch applies an Update* request to a stored document. Members whose
// shape is an optionalValue wrapper are set from optionalValue, or cleared
// when the wrapper is sent without one; wrappers around structures of further
// wrappers are applied member by member. Returns a new map (copy-on-write).
func agrcPatch(model *awsmodels.Model, shapeName string, cur, upd map[string]any, skip map[string]bool) map[string]any {
	out := agrcCopy(cur)
	shape := model.Shapes[shapeName]
	if shape == nil {
		return out
	}
	for k, v := range upd {
		ref, ok := shape.Members[k]
		if !ok || skip[k] || ref.Location != "" {
			continue
		}
		vm, _ := v.(map[string]any)
		switch {
		case agrcIsWrapper(model, ref.Shape):
			inner, has := vm["optionalValue"]
			if !has {
				delete(out, k)
				continue
			}
			innerShape := model.Shapes[ref.Shape].Members["optionalValue"].Shape
			if innerMap, ok := inner.(map[string]any); ok && agrcHasWrappers(model, innerShape) {
				curMap, _ := out[k].(map[string]any)
				out[k] = agrcPatch(model, innerShape, curMap, innerMap, nil)
			} else {
				out[k] = inner
			}
		case vm != nil && agrcHasWrappers(model, ref.Shape):
			curMap, _ := out[k].(map[string]any)
			out[k] = agrcPatch(model, ref.Shape, curMap, vm, nil)
		default:
			out[k] = v
		}
	}
	return out
}

func agrcIsWrapper(model *awsmodels.Model, name string) bool {
	s := model.Shapes[name]
	if s == nil || s.Type != "structure" || len(s.Members) != 1 {
		return false
	}
	_, ok := s.Members["optionalValue"]
	return ok
}

func agrcHasWrappers(model *awsmodels.Model, name string) bool {
	s := model.Shapes[name]
	if s == nil || s.Type != "structure" {
		return false
	}
	for _, ref := range s.Members {
		if agrcIsWrapper(model, ref.Shape) {
			return true
		}
	}
	return false
}

// agrcFilters reads a filters list of {name, values} into name -> values.
func agrcFilters(in map[string]any) map[string][]string {
	out := map[string][]string{}
	for _, raw := range rjdList(in, "filters") {
		f, _ := raw.(map[string]any)
		name := rjdStr(f, "name")
		out[name] = append(out[name], rjdStrings(f, "values")...)
	}
	return out
}

func agrcMatches(filters map[string][]string, name, value string) bool {
	values, ok := filters[name]
	if !ok {
		return true
	}
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}

// agrcPageOut slices items into out[key] with nextToken.
func agrcPageOut(items []any, key string, in map[string]any, def int) (map[string]any, *agrcErr) {
	start, end, next, ok := rjdPage(rjdStr(in, "nextToken"), len(items), rjdInt(in, "maxResults"), def)
	if !ok {
		return nil, agrcInvalid("invalid nextToken")
	}
	out := map[string]any{key: append([]any{}, items[start:end]...)}
	if next != "" {
		out["nextToken"] = next
	}
	return out, nil
}
