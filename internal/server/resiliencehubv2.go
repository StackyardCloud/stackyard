package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/stackyard/stackyard/internal/awsmodels"
)

// AWS Resilience Hub V2: REST JSON under /v2/, signed with the resiliencehub
// signing name that Resilience Hub (v1) also uses. This router claims only
// requests signed for resiliencehub whose method and path match a v2
// operation exactly; everything else falls through to the v1 router.
//
// State: systems with user journeys, resilience policies, and services with
// service functions (and their resource ARNs), input sources, assertions,
// tests, test runs, failure-mode assessments with findings, discovered
// dependencies and dependency insights; plus generated reports. Assessments,
// test runs, insights and reports move through their statuses over time
// (evaluated lazily on each read). Findings, dependencies, topology edges and
// test targets are derived from the service's resources, resolved against the
// Stackyard EC2, RDS, Lambda and DynamoDB stores with this store's lock
// released.

const (
	rh2Signing          = "resiliencehub"
	rh2ServicePrincipal = "resiliencehub.amazonaws.com"
	rh2ArnPrefix        = "arn:aws:resiliencehub:" + aaccRegion + ":" + aaccAccount + ":"
	rh2TemplatePrefix   = "arn:aws:resiliencehub:" + aaccRegion + ":aws:test-template/"
	rh2Principal        = "AIDASTACKYARD0000USER"

	rh2MaxSystems          = 100
	rh2MaxJourneys         = 50 // per system
	rh2MaxPolicies         = 100
	rh2MaxServices         = 200
	rh2MaxFunctions        = 20  // per service
	rh2MaxFunctionRes      = 100 // resource ARNs per service function
	rh2MaxInputSources     = 20  // per service
	rh2MaxAssertions       = 50  // per service
	rh2MaxTests            = 20  // per service
	rh2MaxTestSources      = 25  // per test
	rh2MaxTestRuns         = 50  // per service (oldest finished runs are dropped)
	rh2MaxAssessments      = 20  // per service (oldest finished assessments are dropped)
	rh2MaxFindings         = 500 // per service
	rh2MaxReports          = 200
	rh2MaxPendingReports   = 5 // per service
	rh2MaxEvents           = 100
	rh2MaxIdempotency      = 1000
	rh2MaxResolve          = 200 // distinct resources resolved per service
	rh2MaxStopConditions   = 10
	rh2MaxFreeString       = 1024 // members the model leaves unbounded
	rh2MaxReportBytes      = 1 << 20
	rh2DefaultPageSize     = 100
	rh2AssessPendingFor    = 500 * time.Millisecond
	rh2AssessRunFor        = 2 * time.Second
	rh2RunInitFor          = time.Second
	rh2RunFor              = 2 * time.Second
	rh2StopFor             = 500 * time.Millisecond
	rh2InsightsFor         = 1500 * time.Millisecond
	rh2ReportFor           = time.Second
	rh2DiscoveryInitFor    = time.Second
	rh2AgentConnectFor     = time.Second
	rh2LambdaSlowTimeout   = 60
	rh2DefaultInvokerRole  = "AWSResilienceHubAssessmentRole"
	rh2DependencyNamespace = "6f1b6c44-6b1e-5c8e-9a52-7d3f2c1e0a00"
)

var rh2API = (&aaccAPI{
	signing: rh2Signing, model: awsmodels.ResilienceHubV2Model, routes: rh2Routes, writeError: aaccWriteError,
	handlers: map[string]aaccHandler{
		"CreateSystem": (*Server).rh2CreateSystem, "GetSystem": (*Server).rh2GetSystem, "UpdateSystem": (*Server).rh2UpdateSystem,
		"DeleteSystem": (*Server).rh2DeleteSystem, "ListSystems": (*Server).rh2ListSystems, "ListSystemEvents": (*Server).rh2ListSystemEvents,
		"CreateUserJourney": (*Server).rh2CreateUserJourney, "GetUserJourney": (*Server).rh2GetUserJourney,
		"UpdateUserJourney": (*Server).rh2UpdateUserJourney, "DeleteUserJourney": (*Server).rh2DeleteUserJourney,
		"ListUserJourneys": (*Server).rh2ListUserJourneys,
		"CreatePolicy":     (*Server).rh2CreatePolicy, "GetPolicy": (*Server).rh2GetPolicy, "UpdatePolicy": (*Server).rh2UpdatePolicy,
		"DeletePolicy": (*Server).rh2DeletePolicy, "ListPolicies": (*Server).rh2ListPolicies, "ListPolicyEvents": (*Server).rh2ListPolicyEvents,
		"ImportPolicy":  (*Server).rh2ImportPolicy,
		"CreateService": (*Server).rh2CreateService, "GetService": (*Server).rh2GetService, "UpdateService": (*Server).rh2UpdateService,
		"DeleteService": (*Server).rh2DeleteService, "ListServices": (*Server).rh2ListServices, "ListServiceEvents": (*Server).rh2ListServiceEvents,
		"ImportApp":             (*Server).rh2ImportApp,
		"CreateServiceFunction": (*Server).rh2CreateServiceFunction, "UpdateServiceFunction": (*Server).rh2UpdateServiceFunction,
		"DeleteServiceFunction": (*Server).rh2DeleteServiceFunction, "ListServiceFunctions": (*Server).rh2ListServiceFunctions,
		"CreateServiceFunctionResources": (*Server).rh2CreateServiceFunctionResources,
		"DeleteServiceFunctionResources": (*Server).rh2DeleteServiceFunctionResources,
		"ListResources":                  (*Server).rh2ListResources, "ListServiceTopologyEdges": (*Server).rh2ListServiceTopologyEdges,
		"CreateInputSource": (*Server).rh2CreateInputSource, "DeleteInputSource": (*Server).rh2DeleteInputSource,
		"ListInputSources": (*Server).rh2ListInputSources,
		"CreateAssertion":  (*Server).rh2CreateAssertion, "UpdateAssertion": (*Server).rh2UpdateAssertion,
		"DeleteAssertion": (*Server).rh2DeleteAssertion, "ListAssertions": (*Server).rh2ListAssertions,
		"StartFailureModeAssessment": (*Server).rh2StartAssessment, "ListFailureModeAssessments": (*Server).rh2ListAssessments,
		"ListFailureModeFindings": (*Server).rh2ListFindings, "GetFailureModeFinding": (*Server).rh2GetFinding,
		"UpdateFailureModeFinding": (*Server).rh2UpdateFinding,
		"ListDependencies":         (*Server).rh2ListDependencies, "UpdateDependency": (*Server).rh2UpdateDependency,
		"StartDependencyInsights": (*Server).rh2StartInsights, "GetDependencyInsights": (*Server).rh2GetInsights,
		"ListTestTemplates": (*Server).rh2ListTestTemplates, "GetTestTemplate": (*Server).rh2GetTestTemplate,
		"CreateTest": (*Server).rh2CreateTest, "GetTest": (*Server).rh2GetTest, "UpdateTest": (*Server).rh2UpdateTest,
		"DeleteTest": (*Server).rh2DeleteTest, "ListTests": (*Server).rh2ListTests,
		"PutTestSources": (*Server).rh2PutTestSources, "DeleteTestSources": (*Server).rh2DeleteTestSources,
		"ListTestSources": (*Server).rh2ListTestSources,
		"StartTestRun":    (*Server).rh2StartTestRun, "StopTestRun": (*Server).rh2StopTestRun, "GetTestRun": (*Server).rh2GetTestRun,
		"ListTestRuns": (*Server).rh2ListTestRuns, "ListTestRunEvents": (*Server).rh2ListTestRunEvents,
		"ListTestRunSources": (*Server).rh2ListTestRunSources, "ListTestRunSourceEvents": (*Server).rh2ListTestRunSourceEvents,
		"ListTestRunDependencies":            (*Server).rh2ListTestRunDependencies,
		"ListResolvedTestRunTargetResources": (*Server).rh2ListResolvedTargets,
		"CreateReport":                       (*Server).rh2CreateReport, "ListReports": (*Server).rh2ListReports,
		"TagResource": (*Server).rh2TagResource, "UntagResource": (*Server).rh2UntagResource,
		"ListTagsForResource": (*Server).rh2ListTagsForResource,
	},
}).init()

// handleResilienceHubV2RESTRouter answers requests signed for resiliencehub
// whose method and path are a v2 operation's.
func (s *Server) handleResilienceHubV2RESTRouter(w http.ResponseWriter, r *http.Request) bool {
	if sigV4ServiceHint(r) != rh2Signing {
		return false
	}
	path, ok := aaccSplitPath(r)
	if !ok {
		return false
	}
	rt, labels, routed := rh2API.match(r.Method, path, r.URL.Query())
	if !routed {
		return false
	}
	// A declared length bounds what is read; chunked bodies are refused.
	if r.ContentLength < 0 || r.ContentLength > aaccMaxBody {
		aaccWriteError(w, aaccInvalid("request body must declare a Content-Length of at most %d bytes", aaccMaxBody))
		return true
	}
	if ok, status, code, msg, _ := s.validateSigV4WithService(r, rh2Signing); !ok {
		aaccWriteError(w, &aaccErr{status: status, code: code, msg: msg})
		return true
	}
	m := rh2API.model()
	in, err := aaccDecode(r, m, rt.Name, labels, "")
	if err != nil {
		aaccWriteError(w, err)
		return true
	}
	if rt.Name == "CreateReport" {
		in = s.withS3Caller(in, r)
	}
	out, herr := rh2API.handlers[rt.Name](s, &aaccCall{in: in})
	if herr != nil {
		aaccWriteError(w, herr)
		return true
	}
	if out["nextToken"] == "" {
		delete(out, "nextToken")
	}
	body, _ := json.Marshal(m.Conform(m.Operations[rt.Name].Output, out))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(rt.successCode)
	_, _ = w.Write(body)
	return true
}

// ---- errors ----

func rh2NotFound(typ, id string) *aaccErr {
	e := aaccNotFound("%s %s was not found", typ, id)
	e.extra = map[string]any{"resourceId": id, "resourceType": typ}
	return e
}

func rh2Invalid(field, format string, args ...any) *aaccErr {
	msg := fmt.Sprintf(format, args...)
	e := aaccInvalid("%s", msg)
	e.extra = map[string]any{"reason": "INVALID_FIELD_VALUE", "fieldList": []any{map[string]any{"name": field, "message": msg}}}
	return e
}

func rh2Throttled(format string, args ...any) *aaccErr {
	e := aaccErrorf(http.StatusTooManyRequests, "ThrottlingException", format, args...)
	e.extra = map[string]any{"retryAfterSeconds": 1}
	return e
}

// ---- store ----

type rh2Store struct {
	mu       sync.Mutex
	systems  map[string]*rh2System
	policies map[string]*rh2Policy
	services map[string]*rh2Service
	reports  []*rh2Report
	idem     map[string]string // operation|clientToken -> created resource
	idemFIFO []string
}

func newResilienceHubV2Store() *rh2Store {
	return &rh2Store{
		systems: map[string]*rh2System{}, policies: map[string]*rh2Policy{}, services: map[string]*rh2Service{},
		idem: map[string]string{},
	}
}

// idempotent returns what an earlier call with this client token created.
func (st *rh2Store) idempotent(op string, in map[string]any) (string, bool) {
	tok := aaccStr(in, "clientToken")
	if tok == "" {
		return "", false
	}
	id, ok := st.idem[op+"|"+tok]
	return id, ok
}

func (st *rh2Store) remember(op string, in map[string]any, id string) {
	tok := aaccStr(in, "clientToken")
	if tok == "" {
		return
	}
	key := op + "|" + tok
	if _, ok := st.idem[key]; !ok {
		if len(st.idemFIFO) >= rh2MaxIdempotency {
			delete(st.idem, st.idemFIFO[0])
			st.idemFIFO = append([]string(nil), st.idemFIFO[1:]...)
		}
		st.idemFIFO = append(st.idemFIFO, key)
	}
	st.idem[key] = id
}

// ---- events ----

type rh2Event struct {
	id, typ, title, desc string
	at                   time.Time
	system               bool           // raised by the service rather than a user
	meta                 map[string]any // eventMetadata, built here (never from input)
}

func rh2AddEvent(list []rh2Event, ev rh2Event) []rh2Event {
	ev.id = uuid.NewString()
	if ev.at.IsZero() {
		ev.at = time.Now().UTC()
	}
	out := append(make([]rh2Event, 0, len(list)+1), list...)
	out = append(out, ev)
	if len(out) > rh2MaxEvents {
		out = out[len(out)-rh2MaxEvents:]
	}
	return out
}

func (e rh2Event) out(arnKey, arn string) map[string]any {
	actor := map[string]any{"type": "USER", "principalId": rh2Principal, "accountId": aaccAccount, "userName": "stackyard"}
	if e.system {
		actor = map[string]any{"type": "SYSTEM", "principalId": rh2ServicePrincipal}
	}
	details := map[string]any{"title": e.title, "description": e.desc}
	if e.meta != nil {
		details["eventMetadata"] = rh2Clone(e.meta)
	}
	return map[string]any{"eventId": e.id, "timestamp": c9Epoch(e.at), "eventType": e.typ, arnKey: arn, "actor": actor, "eventDetails": details}
}

// rh2ListEvents filters and pages an entity's events.
func rh2ListEvents(in map[string]any, events []rh2Event, arnKey, arn string) (map[string]any, *aaccErr) {
	types := map[string]bool{}
	for _, t := range aaccStrings(in, "eventTypes") {
		types[t] = true
	}
	from, hasFrom := aaccTime(in, "startTime")
	to, hasTo := aaccTime(in, "endTime")
	var picked []any
	for i := len(events) - 1; i >= 0; i-- {
		e := events[i]
		if (len(types) > 0 && !types[e.typ]) || (hasFrom && e.at.Before(from)) || (hasTo && e.at.After(to)) {
			continue
		}
		picked = append(picked, e.out(arnKey, arn))
	}
	start, end, next, err := rh2Page(in, len(picked))
	if err != nil {
		return nil, err
	}
	return map[string]any{"events": rh2Slice(picked, start, end), "nextToken": next}, nil
}

// ---- small helpers ----

func rh2Page(in map[string]any, n int) (int, int, string, *aaccErr) {
	return aaccPage(aaccStr(in, "nextToken"), n, aaccInt(in, "maxResults", rh2DefaultPageSize))
}

func rh2Slice(items []any, start, end int) []any {
	if items == nil {
		return []any{}
	}
	out, _ := rh2Clone(items[start:end]).([]any)
	return out
}

// rh2Clone deep-copies a decoded JSON value so output never shares maps or
// slices with stored records.
func rh2Clone(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, item := range t {
			out[k] = rh2Clone(item)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, item := range t {
			out[i] = rh2Clone(item)
		}
		return out
	case []string:
		out := make([]any, len(t))
		for i, item := range t {
			out[i] = item
		}
		return out
	}
	return v
}

func rh2CloneMap(in map[string]any, key string) map[string]any {
	m, _ := rh2Clone(aaccMap(in, key)).(map[string]any)
	if len(m) == 0 {
		return nil
	}
	return m
}

func rh2Put(out map[string]any, key string, v any) {
	switch t := v.(type) {
	case nil:
		return
	case string:
		if t == "" {
			return
		}
	case map[string]any:
		if t == nil {
			return
		}
		v = rh2Clone(t)
	case []any:
		if t == nil {
			return
		}
		v = rh2Clone(t)
	}
	out[key] = v
}

func rh2Bool(in map[string]any, key string) (bool, bool) {
	b, ok := in[key].(bool)
	return b, ok
}

func rh2Num(in map[string]any, key string) (float64, bool) {
	f, ok := in[key].(float64)
	return f, ok
}

// rh2Clip refuses strings past the model's (or, where the model sets none,
// this emulator's) bound.
func rh2Clip(field, v string) *aaccErr {
	if len(v) > rh2MaxFreeString {
		return rh2Invalid(field, "%s must be at most %d characters", field, rh2MaxFreeString)
	}
	return nil
}

func rh2NewID() string { return uuid.NewString() }

// rh2StableID derives a model-valid UUID (version 5) from parts, so derived
// findings and dependencies keep their IDs across reassessments.
func rh2StableID(parts ...string) string {
	return uuid.NewSHA1(uuid.MustParse(rh2DependencyNamespace), []byte(strings.Join(parts, "\x00"))).String()
}

func rh2Tail(arn, sep string) string {
	if i := strings.LastIndex(arn, sep); i >= 0 {
		return arn[i+len(sep):]
	}
	return arn
}

func rh2SortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ---- tags ----

func (st *rh2Store) tagsLocked(arn string) (*map[string]string, *aaccErr) {
	if sys := st.systems[arn]; sys != nil {
		return &sys.tags, nil
	}
	if svc := st.services[arn]; svc != nil {
		return &svc.tags, nil
	}
	if p := st.policies[arn]; p != nil {
		return &p.tags, nil
	}
	return nil, rh2NotFound("Resource", arn)
}

func (s *Server) rh2TagResource(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	tags, err := st.tagsLocked(aaccStr(c.in, "resourceArn"))
	if err != nil {
		return nil, err
	}
	merged, err := aaccMergeTags(*tags, aaccTags(c.in, "tags"), 50)
	if err != nil {
		return nil, err
	}
	*tags = merged
	return map[string]any{}, nil
}

func (s *Server) rh2UntagResource(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	tags, err := st.tagsLocked(aaccStr(c.in, "resourceArn"))
	if err != nil {
		return nil, err
	}
	*tags = aaccWithoutTags(*tags, aaccStrings(c.in, "tagKeys"))
	return map[string]any{}, nil
}

func (s *Server) rh2ListTagsForResource(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	tags, err := st.tagsLocked(aaccStr(c.in, "resourceArn"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"tags": aaccTagsOut(*tags)}, nil
}

func rh2CreateTags(in map[string]any) (map[string]string, *aaccErr) {
	return aaccMergeTags(nil, aaccTags(in, "tags"), 50)
}
