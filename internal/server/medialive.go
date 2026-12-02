package server

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// AWS Elemental MediaLive: REST JSON under /prod/, signed medialive. Every
// resource is a document conformed to the model (wire names) plus a state
// machine that settles after st.settle. Cross-service checks (MediaConnect
// flows, EC2 subnets and security groups, MediaPackage channels, MediaStore
// containers, CloudWatch alarms) call those stores with the MediaLive lock
// released.

const (
	mlvMaxBody      = 1 << 20
	mlvMaxStored    = 64 << 20
	mlvMaxPerKind   = 100
	mlvMaxTags      = 50
	mlvMaxSchedule  = 500
	mlvMaxPrograms  = 20
	mlvMaxRefs      = 20 // input attachments, destinations, nodes and similar lists
	mlvMaxTagKey    = 128
	mlvMaxTagValue  = 256
	mlvMaxRequestID = 256
	mlvMaxTokens    = 10000
	mlvAccount      = "123456789012"
	mlvRegion       = "us-east-1"
)

type mlvErr struct {
	status    int
	code, msg string
	fields    []any // validationErrors for UnprocessableEntityException
}

func mlvErrorf(status int, code, format string, args ...any) *mlvErr {
	return &mlvErr{status: status, code: code, msg: fmt.Sprintf(format, args...)}
}

func mlvBad(format string, args ...any) *mlvErr {
	return mlvErrorf(http.StatusBadRequest, "BadRequestException", format, args...)
}

func mlvNotFound(format string, args ...any) *mlvErr {
	return mlvErrorf(http.StatusNotFound, "NotFoundException", format, args...)
}

func mlvConflict(format string, args ...any) *mlvErr {
	return mlvErrorf(http.StatusConflict, "ConflictException", format, args...)
}

// mlvInvalid is the 422 MediaLive returns when a resource fails validation;
// it names the offending element.
func mlvInvalid(path, format string, args ...any) *mlvErr {
	msg := fmt.Sprintf(format, args...)
	return &mlvErr{status: http.StatusUnprocessableEntity, code: "UnprocessableEntityException", msg: "Failed validation",
		fields: []any{map[string]any{"elementPath": path, "errorMessage": msg}}}
}

// mlvState is a status with an optional pending transition.
type mlvState struct {
	status, pending string
	at              time.Time
}

func (x *mlvState) settle(now time.Time) {
	if x.pending != "" && !now.Before(x.at) {
		x.status, x.pending = x.pending, ""
	}
}

// mlvRes is one stored resource. doc holds its conformed members (wire
// names) and is replaced, never mutated, so shaped output may share it.
type mlvRes struct {
	kind, parent, id, arn string
	doc                   map[string]any
	states                map[string]*mlvState // output member -> state ("state", "status", ...)
	seq                   int64
	size                  int
	tags                  map[string]string
	created, modified     time.Time
	gone                  time.Time // when it reached a deleted state
	started, stopped      time.Time // channels and multiplexes
	alarms                []string  // signal maps: CloudWatch alarms deployed
	dryRun                bool      // signal maps: last deployment was a dry run
	deployed              string    // signal maps: last successful deployment status
	changed               bool      // signal maps: monitor changes pending deployment
	tokens                []string  // request-token keys that name this resource
}

func (r *mlvRes) state() string {
	if x := r.states["state"]; x != nil {
		return x.status
	}
	return ""
}

func (r *mlvRes) begin(member, transient, final string, at time.Time) {
	r.states[member] = &mlvState{status: transient, pending: final, at: at}
}

func (r *mlvRes) set(member, status string) {
	r.states[member] = &mlvState{status: status}
}

// deleted reports a resource whose deletion has finished (kept a while for
// Describe and waiters, then purged).
func (r *mlvRes) deleted() bool {
	s := r.state()
	return s == "DELETED" || s == "DEREGISTERED"
}

type mlvStore struct {
	mu       sync.Mutex
	settle   time.Duration
	retain   time.Duration
	items    map[string]*mlvRes // kind/parent/id
	byArn    map[string]*mlvRes
	tokens   map[string]string // sha256(op, requestId) -> item key
	seq      int64
	stored   int // bytes held in documents, tags and schedules
	account  map[string]any
	schedule map[string][]any // channel id -> schedule actions
	schedSz  map[string]int   // channel id -> bytes its schedule holds
}

func newMediaLiveStore() *mlvStore {
	return &mlvStore{settle: time.Second, retain: time.Minute, items: map[string]*mlvRes{}, byArn: map[string]*mlvRes{},
		tokens: map[string]string{}, account: map[string]any{}, schedule: map[string][]any{}, schedSz: map[string]int{}}
}

func mlvKey(kind, parent, id string) string { return kind + "/" + parent + "/" + id }

// lock takes the store lock after settling every pending transition and
// purging resources deleted longer than st.retain ago.
// ponytail: O(n) sweep per request over at most a few thousand resources.
func (st *mlvStore) lock() func() {
	st.mu.Lock()
	now := time.Now().UTC()
	for key, r := range st.items {
		for _, x := range r.states {
			x.settle(now)
		}
		if !r.deleted() {
			continue
		}
		if r.gone.IsZero() {
			r.gone = now
		} else if now.Sub(r.gone) > st.retain {
			st.drop(key, r)
		}
	}
	return st.mu.Unlock
}

func (st *mlvStore) drop(key string, r *mlvRes) {
	delete(st.items, key)
	delete(st.byArn, r.arn)
	st.stored -= r.size
	for _, t := range r.tokens {
		delete(st.tokens, t)
	}
	if r.kind == "channel" {
		st.setSchedule(r.id, nil, 0)
	}
}

// setSchedule stores a channel's schedule and moves its bytes in st.stored.
func (st *mlvStore) setSchedule(id string, actions []any, size int) {
	st.stored += size - st.schedSz[id]
	if len(actions) == 0 {
		delete(st.schedule, id)
		delete(st.schedSz, id)
		return
	}
	st.schedule[id], st.schedSz[id] = actions, size
}

// get finds a resource of kind (deleted ones too: Describe still shows them).
func (st *mlvStore) get(kind, parent, id string) (*mlvRes, *mlvErr) {
	if r := st.items[mlvKey(kind, parent, id)]; r != nil {
		return r, nil
	}
	return nil, mlvNotFound("%s %s does not exist", mlvKindNames[kind], id)
}

// live finds a resource that is not deleted.
func (st *mlvStore) live(kind, parent, id string) (*mlvRes, *mlvErr) {
	r, err := st.get(kind, parent, id)
	if err == nil && r.deleted() {
		return nil, mlvNotFound("%s %s has been deleted", mlvKindNames[kind], id)
	}
	return r, err
}

var mlvKindNames = map[string]string{
	"channel": "Channel", "input": "Input", "isg": "Input security group", "multiplex": "Multiplex",
	"program": "Multiplex program", "reservation": "Reservation", "device": "Input device", "cluster": "Cluster",
	"node": "Node", "network": "Network", "cpg": "Channel placement group", "sdi": "SDI source",
	"cwgroup": "CloudWatch alarm template group", "cwtemplate": "CloudWatch alarm template",
	"ebgroup": "EventBridge rule template group", "ebtemplate": "EventBridge rule template", "signalmap": "Signal map",
}

// list returns live resources of kind under parent, oldest first.
func (st *mlvStore) list(kind, parent string) []*mlvRes {
	var out []*mlvRes
	for _, r := range st.items {
		if r.kind == kind && r.parent == parent && !r.deleted() {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].seq < out[j].seq })
	return out
}

func (st *mlvStore) count(kind string) int {
	n := 0
	for _, r := range st.items {
		if r.kind == kind && !r.deleted() {
			n++
		}
	}
	return n
}

// add stores a new resource; it checks the per-kind and byte caps.
func (st *mlvStore) add(kind, parent, id, arn string, doc map[string]any, tags map[string]string) (*mlvRes, *mlvErr) {
	if st.count(kind) >= mlvMaxPerKind {
		return nil, mlvBad("limit exceeded: an account can have at most %d %ss", mlvMaxPerKind, strings.ToLower(mlvKindNames[kind]))
	}
	size := mlvSize(doc) + mlvTagsSize(tags)
	if st.stored+size > mlvMaxStored {
		return nil, mlvBad("limit exceeded: MediaLive storage is full")
	}
	now := time.Now().UTC()
	st.seq++
	r := &mlvRes{kind: kind, parent: parent, id: id, arn: arn, doc: doc, states: map[string]*mlvState{}, seq: st.seq,
		size: size, tags: tags, created: now, modified: now}
	st.items[mlvKey(kind, parent, id)] = r
	st.byArn[arn] = r
	st.stored += size
	return r, nil
}

// replace swaps a resource's document, re-checking the byte cap.
func (st *mlvStore) replace(r *mlvRes, doc map[string]any) *mlvErr {
	if err := st.resize(r, mlvSize(doc)+mlvTagsSize(r.tags)); err != nil {
		return err
	}
	r.doc, r.modified = doc, time.Now().UTC()
	return nil
}

// setTags swaps a resource's tags, re-checking the byte cap.
func (st *mlvStore) setTags(r *mlvRes, tags map[string]string) *mlvErr {
	if err := st.resize(r, mlvSize(r.doc)+mlvTagsSize(tags)); err != nil {
		return err
	}
	r.tags = tags
	return nil
}

func (st *mlvStore) resize(r *mlvRes, size int) *mlvErr {
	if st.stored-r.size+size > mlvMaxStored {
		return mlvBad("limit exceeded: MediaLive storage is full")
	}
	st.stored += size - r.size
	r.size = size
	return nil
}

func mlvSize(v any) int {
	raw, _ := json.Marshal(v)
	return len(raw) + 256
}

func mlvTagsSize(tags map[string]string) int {
	n := 0
	for k, v := range tags {
		n += len(k) + len(v) + 8
	}
	return n
}

// mlvTokenKey hashes an operation and requestId into a token key, so stored
// keys stay a fixed size whatever the caller sends.
func mlvTokenKey(op, requestID string) string {
	sum := sha256.Sum256([]byte(op + "\x00" + requestID))
	return hex.EncodeToString(sum[:])
}

// token returns the resource an earlier create with this requestId made.
func (st *mlvStore) token(op, requestID string) *mlvRes {
	if requestID == "" {
		return nil
	}
	return st.items[st.tokens[mlvTokenKey(op, requestID)]]
}

func (st *mlvStore) remember(op, requestID string, r *mlvRes) {
	if requestID != "" && len(st.tokens) < mlvMaxTokens {
		key := mlvTokenKey(op, requestID)
		st.tokens[key] = mlvKey(r.kind, r.parent, r.id)
		r.tokens = append(r.tokens, key)
	}
}

// newID returns a free 7-digit identifier for kind.
func (st *mlvStore) newID(kind, parent string) string {
	for {
		id := mlvDigits(7)
		if st.items[mlvKey(kind, parent, id)] == nil {
			return id
		}
	}
}

func mlvDigits(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = '0' + b[i]%10
	}
	if b[0] == '0' {
		b[0] = '1'
	}
	return string(b)
}

func mlvArn(resource string) string {
	return fmt.Sprintf("arn:aws:medialive:%s:%s:%s", mlvRegion, mlvAccount, resource)
}

func mlvTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// mlvCopy returns a shallow copy (copy-on-write).
func mlvCopy(m map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range m {
		out[k] = v
	}
	return out
}

// mlvPick copies the named members that are present in in.
func mlvPick(in map[string]any, keys ...string) map[string]any {
	out := map[string]any{}
	for _, k := range keys {
		if v, ok := in[k]; ok && v != nil {
			out[k] = v
		}
	}
	return out
}

// mlvMerge applies the members present in upd over cur (copy-on-write).
func mlvMerge(cur, upd map[string]any, keys ...string) map[string]any {
	out := mlvCopy(cur)
	for _, k := range keys {
		if v, ok := upd[k]; ok && v != nil {
			out[k] = v
		}
	}
	return out
}

// mlvTagsIn validates a tag map: at most 50 tags, keys of 1 to 128 and
// values of at most 256 characters, no aws: keys.
func mlvTagsIn(raw map[string]any) (map[string]string, *mlvErr) {
	if len(raw) > mlvMaxTags {
		return nil, mlvBad("a resource can have at most %d tags", mlvMaxTags)
	}
	out := map[string]string{}
	for k, v := range raw {
		if strings.HasPrefix(strings.ToLower(k), "aws:") {
			return nil, mlvBad("tag keys may not start with aws:")
		}
		s, _ := v.(string)
		if n := utf8.RuneCountInString(k); n < 1 || n > mlvMaxTagKey {
			return nil, mlvBad("tag keys are 1 to %d characters", mlvMaxTagKey)
		}
		if utf8.RuneCountInString(s) > mlvMaxTagValue {
			return nil, mlvBad("tag values are at most %d characters", mlvMaxTagValue)
		}
		out[k] = s
	}
	return out, nil
}

func mlvTagsOut(tags map[string]string) map[string]any {
	out := map[string]any{}
	for k, v := range tags {
		out[k] = v
	}
	return out
}

// shape returns a resource's document with its identity, states and tags.
func (r *mlvRes) shape() map[string]any {
	out := mlvCopy(r.doc)
	out["id"], out["arn"], out["tags"] = r.id, r.arn, mlvTagsOut(r.tags)
	for member, x := range r.states {
		if !strings.Contains(member, ".") {
			out[member] = x.status
		}
	}
	return out
}

// mlvPage slices items into out[key] by the NextToken and MaxResults query members.
func mlvPage(in map[string]any, items []any, key string) (map[string]any, *mlvErr) {
	start, end, next, ok := rjdPage(rjdStr(in, "NextToken"), len(items), rjdInt(in, "MaxResults"), 100)
	if !ok {
		return nil, mlvBad("invalid nextToken")
	}
	out := map[string]any{key: append([]any{}, items[start:end]...)}
	if next != "" {
		out["nextToken"] = next
	}
	return out, nil
}

// mlvRequest is one decoded call: conformed body members (wire names) plus
// URI and query members (model member names).
type mlvRequest struct {
	op string
	in map[string]any
}

type mlvHandler func(s *Server, req mlvRequest) (map[string]any, *mlvErr)

var mlvHandlers map[string]mlvHandler

func init() {
	mlvHandlers = map[string]mlvHandler{}
	for _, group := range []map[string]mlvHandler{mlvChannelHandlers, mlvInputHandlers, mlvDeviceHandlers,
		mlvMultiplexHandlers, mlvMonitorHandlers, mlvAnywhereHandlers} {
		for op, h := range group {
			mlvHandlers[op] = h
		}
	}
	mlvHandlers["CreateTags"] = (*Server).mlvCreateTags
	mlvHandlers["DeleteTags"] = (*Server).mlvDeleteTags
	mlvHandlers["ListTagsForResource"] = (*Server).mlvListTags
}

func (s *Server) handleMediaLiveRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	hint := sigV4ServiceHint(r)
	if hint != "medialive" && !(hint == "" && strings.HasPrefix(strings.ToLower(r.Host), "medialive.")) {
		return false
	}
	if !rjdBodyOK(r, mlvMaxBody) {
		respondMlvError(w, mlvBad("request body must declare a Content-Length of at most %d bytes", mlvMaxBody))
		return true
	}
	if ok, status, code, msg, _ := s.validateSigV4WithService(r, "medialive"); !ok {
		respondMlvError(w, &mlvErr{status: status, code: code, msg: msg})
		return true
	}
	model := awsmodels.MediaLiveModel()
	op, params := rjdRoute(mlvOperations, r.Method, rawRequestPath(r))
	if op == "" {
		respondMlvError(w, mlvErrorf(http.StatusNotFound, "NotFoundException", "no MediaLive operation matches %s %s", r.Method, r.URL.Path))
		return true
	}
	in, derr := rjdDecode(r, model, op, params, mlvMaxBody)
	if derr != nil {
		respondMlvError(w, &mlvErr{status: derr.status, code: "BadRequestException", msg: derr.msg})
		return true
	}
	if len(rjdStr(in, "requestId")) > mlvMaxRequestID {
		respondMlvError(w, mlvBad("requestId is at most %d characters", mlvMaxRequestID))
		return true
	}
	if op == "DescribeInputDeviceThumbnail" {
		if accept := r.Header.Get("Accept"); accept != "" && !strings.Contains(accept, "image/jpeg") && !strings.Contains(accept, "*/*") {
			respondMlvError(w, mlvBad("thumbnails are only available as image/jpeg"))
			return true
		}
		body, etag, modified, err := s.mlvDeviceThumbnail(rjdStr(in, "InputDeviceId"))
		if err != nil {
			respondMlvError(w, err)
			return true
		}
		mlvWriteThumbnail(w, body, etag, modified)
		return true
	}
	out, aerr := mlvHandlers[op](s, mlvRequest{op: op, in: in})
	if aerr != nil {
		respondMlvError(w, aerr)
		return true
	}
	// Stored documents are copy-on-write, so shaping after unlock is safe.
	// A JSON round trip gives Conform plain JSON values ([]string -> []any).
	raw, _ := json.Marshal(out)
	var plain any
	_ = json.Unmarshal(raw, &plain)
	body, _ := json.Marshal(model.Conform(model.Operations[op].Output, plain))
	status := mlvOperationsStatus[op]
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	if status != http.StatusNoContent {
		_, _ = w.Write(body)
	}
	return true
}

// mlvWriteThumbnail writes a device thumbnail: a constant image type, never
// sniffed.
func mlvWriteThumbnail(w http.ResponseWriter, body []byte, etag string, modified time.Time) {
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("ETag", etag)
	w.Header().Set("Last-Modified", modified.UTC().Format(http.TimeFormat))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func respondMlvError(w http.ResponseWriter, e *mlvErr) {
	payload := map[string]any{"message": e.msg}
	if e.fields != nil {
		payload["validationErrors"] = e.fields
	}
	body, _ := json.Marshal(payload)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Amzn-ErrorType", e.code)
	w.WriteHeader(e.status)
	_, _ = w.Write(body)
}

func (s *Server) mlvCreateTags(req mlvRequest) (map[string]any, *mlvErr) {
	tags, err := mlvTagsIn(rjdMap(req.in, "tags"))
	if err != nil {
		return nil, err
	}
	st := s.mediaLive
	defer st.lock()()
	r := st.byArn[rjdStr(req.in, "ResourceArn")]
	if r == nil || r.deleted() {
		return nil, mlvNotFound("resource %s does not exist", rjdStr(req.in, "ResourceArn"))
	}
	merged := map[string]string{}
	for k, v := range r.tags {
		merged[k] = v
	}
	for k, v := range tags {
		merged[k] = v
	}
	if len(merged) > mlvMaxTags {
		return nil, mlvBad("a resource can have at most %d tags", mlvMaxTags)
	}
	if err := st.setTags(r, merged); err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (s *Server) mlvDeleteTags(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r := st.byArn[rjdStr(req.in, "ResourceArn")]
	if r == nil || r.deleted() {
		return nil, mlvNotFound("resource %s does not exist", rjdStr(req.in, "ResourceArn"))
	}
	kept := map[string]string{}
	drop := map[string]bool{}
	for _, k := range rjdStrings(req.in, "TagKeys") {
		drop[k] = true
	}
	for k, v := range r.tags {
		if !drop[k] {
			kept[k] = v
		}
	}
	_ = st.setTags(r, kept) // fewer tags never exceed the cap
	return map[string]any{}, nil
}

func (s *Server) mlvListTags(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r := st.byArn[rjdStr(req.in, "ResourceArn")]
	if r == nil || r.deleted() {
		return nil, mlvNotFound("resource %s does not exist", rjdStr(req.in, "ResourceArn"))
	}
	return map[string]any{"tags": mlvTagsOut(r.tags)}, nil
}

// mlvStrs reads a string list from a request ([]any) or a stored document
// (either form).
func mlvStrs(m map[string]any, k string) []string {
	if v, ok := m[k].([]string); ok {
		return v
	}
	return rjdStrings(m, k)
}
