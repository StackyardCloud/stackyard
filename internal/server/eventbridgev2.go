package server

import (
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// Amazon EventBridge V2: rpc-v2-cbor (and awsJson1_0) through cbor_rpc.go,
// service AWSEventsV2, signed events. EventBridge, Pipes, Scheduler and
// Schemas keep their traffic: only this service's exact /service/... paths
// and the "AWSEventsV2." target prefix are claimed.
//
// Buses (event-busv2/<name>/<id>) move CREATING -> ACTIVE, UPDATING ->
// ACTIVE and DELETING -> gone. Event sources forward AWS service, partner
// (an EventBridge partner event source) or webhook events to a bus;
// subscribers deliver a bus's matching events to a target. PutEvents and
// PutRawEvents publish to a bus and deliver to RUNNING subscribers: SQS
// queues get the event as a message, EventBridge event buses receive it
// through EventBridge's PutEvents, and V2 buses retain it.

const (
	ebv2Account = "123456789012"
	ebv2Region  = "us-east-1"
	// ponytail: flat per-account caps; real quotas are per bus.
	ebv2MaxBuses       = 100
	ebv2MaxSources     = 200
	ebv2MaxSubscribers = 300
	ebv2MaxTags        = 50
	ebv2MaxPolicyBytes = 20 << 10
	// Each bus retains its latest events and remembers dedup IDs this long.
	ebv2Retained   = 1000
	ebv2DedupFor   = 5 * time.Minute
	ebv2MaxDedups  = 10000
	ebv2MaxRotates = 5 // webhook credential rotations per source per 24 hours
)

var ebv2API = &cborAPI{
	service: "AWSEventsV2", namespace: "com.amazonaws.eventbridgev2", signing: "events", host: "eventsv2.",
	messageKey: "Message", invalid: ebv2Invalid, model: awsmodels.EventBridgeV2Model,
}

func init() {
	ebv2API.handlers = map[string]cborHandler{
		"CreateEventBus":           (*Server).ebv2CreateEventBus,
		"CreateEventSource":        (*Server).ebv2CreateEventSource,
		"CreateSubscriber":         (*Server).ebv2CreateSubscriber,
		"DeleteEventBus":           (*Server).ebv2DeleteEventBus,
		"DeleteEventSource":        (*Server).ebv2DeleteEventSource,
		"DeleteResourcePolicy":     (*Server).ebv2DeleteResourcePolicy,
		"DeleteSubscriber":         (*Server).ebv2DeleteSubscriber,
		"DescribeEventBus":         (*Server).ebv2DescribeEventBus,
		"DescribeEventSource":      (*Server).ebv2DescribeEventSource,
		"DescribeSubscriber":       (*Server).ebv2DescribeSubscriber,
		"GetResourcePolicy":        (*Server).ebv2GetResourcePolicy,
		"ListEventBuses":           (*Server).ebv2ListEventBuses,
		"ListEventSources":         (*Server).ebv2ListEventSources,
		"ListResourcePolicies":     (*Server).ebv2ListResourcePolicies,
		"ListSubscribers":          (*Server).ebv2ListSubscribers,
		"ListTagsForResource":      (*Server).ebv2ListTags,
		"PutEvents":                (*Server).ebv2PutEvents,
		"PutRawEvents":             (*Server).ebv2PutRawEvents,
		"PutResourcePolicy":        (*Server).ebv2PutResourcePolicy,
		"RevokeResource":           (*Server).ebv2RevokeResource,
		"RotateWebhookCredentials": (*Server).ebv2RotateWebhookCredentials,
		"TagResource":              (*Server).ebv2TagResource,
		"UntagResource":            (*Server).ebv2UntagResource,
		"UpdateEventBus":           (*Server).ebv2UpdateEventBus,
		"UpdateEventSource":        (*Server).ebv2UpdateEventSource,
		"UpdateSubscriber":         (*Server).ebv2UpdateSubscriber,
	}
}

func (s *Server) handleEventBridgeV2Router(w http.ResponseWriter, r *http.Request) bool {
	return s.cborServe(w, r, ebv2API)
}

// ---- errors ----

func ebv2Invalid(msg string) *cborErr {
	return cborErrorf(http.StatusBadRequest, "InvalidInputException", "%s", msg)
}

func ebv2NotFound(kind, id string) *cborErr {
	return cborErrorf(http.StatusNotFound, "ResourceNotFoundException", "%s %s was not found", kind, id)
}

func ebv2State(format string, args ...any) *cborErr {
	return cborErrorf(http.StatusConflict, "InvalidStateException", format, args...)
}

func ebv2Limit(format string, args ...any) *cborErr {
	return cborErrorf(http.StatusBadRequest, "LimitExceededException", format, args...)
}

// ---- store ----

type ebv2Step struct {
	state string
	at    time.Time
}

// ebv2Lifecycle is a resource's state and the states queued after it.
type ebv2Lifecycle struct {
	state string
	steps []ebv2Step
}

func (l *ebv2Lifecycle) schedule(now time.Time, step time.Duration, state string, next ...string) {
	l.state, l.steps = state, nil
	for _, n := range next {
		now = now.Add(step)
		l.steps = append(l.steps, ebv2Step{n, now})
	}
}

func (l *ebv2Lifecycle) settle(now time.Time) {
	for len(l.steps) > 0 && !now.Before(l.steps[0].at) {
		l.state, l.steps = l.steps[0].state, l.steps[1:]
	}
}

type ebv2Event struct {
	id, seq  string
	envelope map[string]any // the event as delivered (WITH_METADATA)
}

type ebv2Policy struct {
	doc string
	rev int
}

type ebv2Bus struct {
	ebv2Lifecycle
	name, arn, description, kms string
	retention                   int
	created, modified           time.Time
	tags                        map[string]string
	policies                    map[string]ebv2Policy
	policyRev                   int
	seq                         int64
	events                      []ebv2Event
	dedup                       map[string]ebv2Dedup
}

type ebv2Dedup struct {
	id, seq string
	at      time.Time
}

type ebv2Store struct {
	mu      sync.Mutex
	now     func() time.Time
	step    time.Duration
	buses   map[string]*ebv2Bus // by ARN
	sources map[string]*ebv2Source
	subs    map[string]*ebv2Sub
	tokens  cborTokens
}

func newEventBridgeV2Store() *ebv2Store {
	return &ebv2Store{now: time.Now, step: time.Second, buses: map[string]*ebv2Bus{}, sources: map[string]*ebv2Source{}, subs: map[string]*ebv2Sub{}}
}

func ebv2ARN(kind, name string) string {
	return "arn:aws:events:" + ebv2Region + ":" + ebv2Account + ":" + kind + "/" + name + "/" + cborRandomID(25)
}

// settleLocked applies due transitions; finished deletions disappear.
func (st *ebv2Store) settleLocked() {
	now := st.now()
	for arn, b := range st.buses {
		if b.settle(now); b.state == "DELETED" {
			delete(st.buses, arn)
		}
	}
	for arn, src := range st.sources {
		if src.settle(now); src.state == "DELETED" {
			delete(st.sources, arn)
		}
	}
}

func (st *ebv2Store) busLocked(arn string) (*ebv2Bus, *cborErr) {
	b := st.buses[arn]
	if b == nil {
		return nil, ebv2NotFound("event bus", arn)
	}
	return b, nil
}

// replayLocked returns the ARN an earlier call with the same ClientToken
// made, or IdempotentParameterMismatchException for different input.
func (st *ebv2Store) replayLocked(op string, in map[string]any) (string, *cborErr) {
	arn, hit, mismatch := st.tokens.lookup(op, cborStr(in, "ClientToken"), in)
	if mismatch {
		return "", cborErrorf(http.StatusConflict, "IdempotentParameterMismatchException", "ClientToken was already used with different parameters")
	}
	if !hit {
		return "", nil
	}
	return arn, nil
}

func ebv2Tags(raw map[string]any) (map[string]string, *cborErr) {
	if len(raw) > ebv2MaxTags {
		return nil, ebv2Limit("a resource can have at most %d tags", ebv2MaxTags)
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		s, _ := v.(string)
		out[k] = s
	}
	return out, nil
}

// ebv2Page slices sorted items by NextToken and MaxResults.
func ebv2Page[T any](in map[string]any, items []T) ([]T, string, *cborErr) {
	start, end, next, err := cborPage(cborStr(in, "NextToken"), len(items), cborNum(in, "MaxResults", 100), ebv2Invalid)
	if err != nil {
		return nil, "", err
	}
	return items[start:end], next, nil
}

// ---- buses ----

func (b *ebv2Bus) payload() map[string]any {
	out := map[string]any{
		"EventBusArn": b.arn, "Name": b.name, "Description": b.description, "State": b.state,
		"CreationTime": cborEpoch(b.created), "LastModifiedTime": cborEpoch(b.modified),
		"StorageConfiguration": map[string]any{"RetentionPeriodInDays": float64(b.retention), "RetentionWindowStartTime": cborEpoch(b.created)},
		"EventBusAccountId":    ebv2Account,
	}
	if b.kms != "" {
		out["EncryptionConfiguration"] = map[string]any{"KmsKeyIdentifier": b.kms}
	}
	return out
}

func ebv2Retention(in map[string]any, def int) int {
	return cborNum(cborObj(in, "StorageConfiguration"), "RetentionPeriodInDays", def)
}

func (s *Server) ebv2CreateEventBus(req cborRequest) (map[string]any, *cborErr) {
	st := s.eventBridgeV2
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	if arn, err := st.replayLocked("CreateEventBus", req.in); err != nil {
		return nil, err
	} else if b := st.buses[arn]; arn != "" && b != nil {
		return b.payload(), nil
	}
	name := cborStr(req.in, "Name")
	for _, b := range st.buses {
		if b.name == name {
			return nil, cborErrorf(http.StatusConflict, "ResourceAlreadyExistsException", "event bus %s already exists", name)
		}
	}
	tags, err := ebv2Tags(cborObj(req.in, "Tags"))
	if err != nil {
		return nil, err
	}
	if len(st.buses) >= ebv2MaxBuses {
		return nil, ebv2Limit("an account can have at most %d event buses", ebv2MaxBuses)
	}
	now := st.now()
	b := &ebv2Bus{
		name: name, arn: ebv2ARN("event-busv2", name), description: cborStr(req.in, "Description"),
		kms: cborStr(cborObj(req.in, "EncryptionConfiguration"), "KmsKeyIdentifier"), retention: ebv2Retention(req.in, 1),
		created: now, modified: now, tags: tags, policies: map[string]ebv2Policy{}, dedup: map[string]ebv2Dedup{},
	}
	b.schedule(now, st.step, "CREATING", "ACTIVE")
	st.buses[b.arn] = b
	st.tokens.remember("CreateEventBus", cborStr(req.in, "ClientToken"), req.in, b.arn)
	return b.payload(), nil
}

func (s *Server) ebv2DescribeEventBus(req cborRequest) (map[string]any, *cborErr) {
	st := s.eventBridgeV2
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	b, err := st.busLocked(cborStr(req.in, "EventBusArn"))
	if err != nil {
		return nil, err
	}
	return b.payload(), nil
}

func (s *Server) ebv2UpdateEventBus(req cborRequest) (map[string]any, *cborErr) {
	st := s.eventBridgeV2
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	b, err := st.busLocked(cborStr(req.in, "EventBusArn"))
	if err != nil {
		return nil, err
	}
	if b.state != "ACTIVE" && b.state != "UPDATE_FAILED" {
		return nil, ebv2State("event bus %s is %s", b.name, b.state)
	}
	if d, ok := req.in["Description"].(string); ok {
		b.description = d
	}
	if enc, ok := req.in["EncryptionConfiguration"].(map[string]any); ok {
		b.kms = cborStr(enc, "KmsKeyIdentifier")
	}
	b.retention = ebv2Retention(req.in, b.retention)
	b.modified = st.now()
	b.schedule(b.modified, st.step, "UPDATING", "ACTIVE")
	return b.payload(), nil
}

// ebv2DeleteEventBus refuses while subscribers or event sources use the bus.
func (s *Server) ebv2DeleteEventBus(req cborRequest) (map[string]any, *cborErr) {
	st := s.eventBridgeV2
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	b, err := st.busLocked(cborStr(req.in, "EventBusArn"))
	if err != nil {
		return nil, err
	}
	if b.state == "CREATING" || b.state == "UPDATING" || b.state == "DELETING" {
		return nil, ebv2State("event bus %s is %s", b.name, b.state)
	}
	for _, sub := range st.subs {
		if sub.bus == b.arn {
			return nil, cborErrorf(http.StatusConflict, "ResourceInUseException", "event bus %s still has subscriber %s", b.name, sub.name)
		}
	}
	for _, src := range st.sources {
		if src.bus == b.arn {
			return nil, cborErrorf(http.StatusConflict, "ResourceInUseException", "event bus %s still has event source %s", b.name, src.name)
		}
	}
	b.schedule(st.now(), st.step, "DELETING", "DELETED")
	return map[string]any{}, nil
}

func (s *Server) ebv2ListEventBuses(req cborRequest) (map[string]any, *cborErr) {
	prefix, account := cborStr(req.in, "NamePrefix"), cborStr(req.in, "EventBusAccountId")
	st := s.eventBridgeV2
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	matched := []*ebv2Bus{}
	for _, b := range st.buses {
		if strings.HasPrefix(b.name, prefix) && (account == "" || account == ebv2Account) {
			matched = append(matched, b)
		}
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].name < matched[j].name })
	page, next, err := ebv2Page(req.in, matched)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, len(page))
	for _, b := range page {
		items = append(items, b.payload())
	}
	return map[string]any{"EventBuses": items, "NextToken": next}, nil
}

// ---- resource policies (event buses only) ----

// ebv2CheckPolicy requires an IAM policy document and refuses public grants:
// an Allow to every principal with no condition.
func ebv2CheckPolicy(doc string) *cborErr {
	if len(doc) > ebv2MaxPolicyBytes {
		return cborErrorf(http.StatusBadRequest, "PolicyLengthExceededException", "the policy document is longer than %d bytes", ebv2MaxPolicyBytes)
	}
	var policy struct {
		Statement json.RawMessage `json:"Statement"`
	}
	if json.Unmarshal([]byte(doc), &policy) != nil || len(policy.Statement) == 0 {
		return ebv2Invalid("PolicyDocument must be a JSON policy with a Statement")
	}
	var statements []map[string]any
	if json.Unmarshal(policy.Statement, &statements) != nil {
		var one map[string]any
		if json.Unmarshal(policy.Statement, &one) != nil {
			return ebv2Invalid("PolicyDocument.Statement must be an object or a list of objects")
		}
		statements = []map[string]any{one}
	}
	for _, stmt := range statements {
		if stmt["Effect"] != "Allow" || stmt["Condition"] != nil {
			continue
		}
		p := stmt["Principal"]
		if obj, ok := p.(map[string]any); ok {
			p = obj["AWS"]
		}
		if p == "*" {
			return cborErrorf(http.StatusBadRequest, "PublicPolicyException", "the policy would grant public access to the event bus")
		}
	}
	return nil
}

// ebv2PolicyTarget resolves a policy request to its bus and policy name.
func (st *ebv2Store) policyTargetLocked(in map[string]any, write bool) (*ebv2Bus, string, *cborErr) {
	arn := cborStr(in, "ResourceArn")
	if !strings.Contains(arn, ":event-busv2/") {
		return nil, "", ebv2Invalid("resource policies attach only to event buses")
	}
	b, err := st.busLocked(arn)
	if err != nil {
		return nil, "", err
	}
	name := cborStr(in, "PolicyName")
	if name == "" {
		name = "default"
	}
	if write && name == "AWS_RAM" {
		return nil, "", cborErrorf(http.StatusForbidden, "AccessDeniedException", "the AWS_RAM policy is managed by AWS Resource Access Manager")
	}
	if want := cborStr(in, "ExpectedRevisionId"); write && want != "" {
		if p, ok := b.policies[name]; !ok || strconv.Itoa(p.rev) != want {
			return nil, "", cborErrorf(http.StatusConflict, "ConflictException", "policy %s isn't at revision %s", name, want)
		}
	}
	return b, name, nil
}

func (s *Server) ebv2PutResourcePolicy(req cborRequest) (map[string]any, *cborErr) {
	doc := cborStr(req.in, "PolicyDocument")
	if err := ebv2CheckPolicy(doc); err != nil {
		return nil, err
	}
	st := s.eventBridgeV2
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	b, name, err := st.policyTargetLocked(req.in, true)
	if err != nil {
		return nil, err
	}
	b.policyRev++
	b.policies[name] = ebv2Policy{doc: doc, rev: b.policyRev}
	return map[string]any{"ResourceArn": b.arn, "PolicyName": name, "RevisionId": strconv.Itoa(b.policyRev)}, nil
}

func (s *Server) ebv2GetResourcePolicy(req cborRequest) (map[string]any, *cborErr) {
	st := s.eventBridgeV2
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	b, name, err := st.policyTargetLocked(req.in, false)
	if err != nil {
		return nil, err
	}
	p, ok := b.policies[name]
	if !ok {
		return nil, ebv2NotFound("resource policy", name)
	}
	return map[string]any{"ResourceArn": b.arn, "PolicyName": name, "PolicyDocument": p.doc, "RevisionId": strconv.Itoa(p.rev)}, nil
}

func (s *Server) ebv2DeleteResourcePolicy(req cborRequest) (map[string]any, *cborErr) {
	st := s.eventBridgeV2
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	b, name, err := st.policyTargetLocked(req.in, true)
	if err != nil {
		return nil, err
	}
	if _, ok := b.policies[name]; !ok {
		return nil, ebv2NotFound("resource policy", name)
	}
	delete(b.policies, name)
	b.policyRev++
	return map[string]any{"RevisionId": strconv.Itoa(b.policyRev)}, nil
}

func (s *Server) ebv2ListResourcePolicies(req cborRequest) (map[string]any, *cborErr) {
	st := s.eventBridgeV2
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	b, err := st.busLocked(cborStr(req.in, "ResourceArn"))
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(b.policies))
	for n := range b.policies {
		names = append(names, n)
	}
	sort.Strings(names)
	page, next, err := ebv2Page(req.in, names)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, len(page))
	for _, n := range page {
		items = append(items, map[string]any{"PolicyName": n, "RevisionId": strconv.Itoa(b.policies[n].rev)})
	}
	return map[string]any{"PolicySummaries": items, "NextToken": next}, nil
}

// ---- tags (buses, event sources, subscribers) ----

// tagsLocked returns the tag map a resource ARN holds, by reference.
func (st *ebv2Store) tagsLocked(arn string) (*map[string]string, *cborErr) {
	if b := st.buses[arn]; b != nil {
		return &b.tags, nil
	}
	if src := st.sources[arn]; src != nil {
		return &src.tags, nil
	}
	if sub := st.subs[arn]; sub != nil {
		return &sub.tags, nil
	}
	return nil, ebv2NotFound("resource", arn)
}

func (s *Server) ebv2TagResource(req cborRequest) (map[string]any, *cborErr) {
	st := s.eventBridgeV2
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	tags, err := st.tagsLocked(cborStr(req.in, "ResourceArn"))
	if err != nil {
		return nil, err
	}
	merged := make(map[string]any, len(*tags))
	for k, v := range *tags {
		merged[k] = v
	}
	for k, v := range cborObj(req.in, "Tags") {
		merged[k] = v
	}
	out, err := ebv2Tags(merged)
	if err != nil {
		return nil, err
	}
	*tags = out
	return map[string]any{}, nil
}

func (s *Server) ebv2UntagResource(req cborRequest) (map[string]any, *cborErr) {
	st := s.eventBridgeV2
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	tags, err := st.tagsLocked(cborStr(req.in, "ResourceArn"))
	if err != nil {
		return nil, err
	}
	kept := make(map[string]string, len(*tags))
	for k, v := range *tags {
		kept[k] = v
	}
	for _, k := range cborStrings(req.in, "TagKeys") {
		delete(kept, k)
	}
	*tags = kept
	return map[string]any{}, nil
}

func (s *Server) ebv2ListTags(req cborRequest) (map[string]any, *cborErr) {
	st := s.eventBridgeV2
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	tags, err := st.tagsLocked(cborStr(req.in, "ResourceArn"))
	if err != nil {
		return nil, err
	}
	out := make(map[string]any, len(*tags))
	for k, v := range *tags {
		out[k] = v
	}
	return map[string]any{"Tags": out}, nil
}
