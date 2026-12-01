package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// Amazon Route 53 Global Resolver: REST JSON, signed route53globalresolver.
// Only requests signed for route53globalresolver (or unsigned to a
// route53globalresolver.* host) are claimed, so Route 53, Route 53 Resolver,
// Route 53 Profiles and Route 53 Domains keep their traffic even though some
// paths (/tag-resource, /tokens, ...) are generic. Resources move through
// CREATING/UPDATING/ENABLING/DISABLING/DELETING for the store delay, settled
// on the next call (no background timers).

const (
	r53grMaxBody     = 256 << 10
	r53grAccount     = lcoreAccount
	r53grDefaultPage = 50
	r53grMaxPage     = 100
	r53grSigningName = "route53globalresolver"
	r53grPrincipal   = "route53globalresolver.amazonaws.com"
)

// Per-kind record caps; together they bound the store.
var r53grCaps = map[string]int{
	r53grKindResolver: 50, r53grKindView: 500, r53grKindDomainList: 500, r53grKindRule: 5000,
	r53grKindAccessSource: 2000, r53grKindAccessToken: 2000, r53grKindHZA: 1000, r53grKindEndpoint: 200,
}

const (
	r53grKindResolver     = "global-resolver"
	r53grKindView         = "dns-view"
	r53grKindDomainList   = "firewall-domain-list"
	r53grKindRule         = "firewall-rule"
	r53grKindAccessSource = "access-source"
	r53grKindAccessToken  = "access-token"
	r53grKindHZA          = "hosted-zone-association"
	r53grKindEndpoint     = "core-network-endpoint"
)

func r53grValidation(format string, args ...any) *lcoreErr {
	return &lcoreErr{status: http.StatusBadRequest, code: "ValidationException", msg: fmt.Sprintf(format, args...)}
}

func r53grNotFound(kind, id string) *lcoreErr {
	return &lcoreErr{status: http.StatusNotFound, code: "ResourceNotFoundException", msg: fmt.Sprintf("%s %s not found", kind, id), resID: id, resType: kind}
}

func r53grConflict(kind, id, format string, args ...any) *lcoreErr {
	return &lcoreErr{status: http.StatusConflict, code: "ConflictException", msg: fmt.Sprintf(format, args...), resID: id, resType: kind}
}

func r53grQuota(kind string) *lcoreErr {
	return &lcoreErr{status: http.StatusPaymentRequired, code: "ServiceQuotaExceededException", msg: fmt.Sprintf("an account may have at most %d %s resources", r53grCaps[kind], kind), resType: kind}
}

func r53grDenied(format string, args ...any) *lcoreErr {
	return &lcoreErr{status: http.StatusForbidden, code: "AccessDeniedException", msg: fmt.Sprintf(format, args...)}
}

func respondR53grError(w http.ResponseWriter, e *lcoreErr) {
	payload := map[string]string{"message": e.msg}
	if e.resType != "" {
		payload["resourceType"] = e.resType
	}
	if e.resID != "" {
		payload["resourceId"] = e.resID
	}
	if e.code == "ValidationException" {
		payload["reason"] = "FIELD_VALIDATION_FAILED"
	}
	body, _ := json.Marshal(payload)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-ErrorType", e.code)
	w.WriteHeader(e.status)
	_, _ = w.Write(body)
}

type r53grHandler func(s *Server, in map[string]any) (map[string]any, *lcoreErr)

var r53grHandlers = map[string]r53grHandler{
	"AssociateHostedZone":            (*Server).r53grAssociateHostedZone,
	"BatchCreateFirewallRule":        (*Server).r53grBatchCreateRules,
	"BatchDeleteFirewallRule":        (*Server).r53grBatchDeleteRules,
	"BatchUpdateFirewallRule":        (*Server).r53grBatchUpdateRules,
	"CreateAccessSource":             (*Server).r53grCreateAccessSource,
	"CreateAccessToken":              (*Server).r53grCreateAccessToken,
	"CreateCoreNetworkEndpoint":      (*Server).r53grCreateEndpoint,
	"CreateDNSView":                  (*Server).r53grCreateView,
	"CreateFirewallDomainList":       (*Server).r53grCreateDomainList,
	"CreateFirewallRule":             (*Server).r53grCreateRule,
	"CreateGlobalResolver":           (*Server).r53grCreateResolver,
	"DeleteAccessSource":             (*Server).r53grDeleteAccessSource,
	"DeleteAccessToken":              (*Server).r53grDeleteAccessToken,
	"DeleteCoreNetworkEndpoint":      (*Server).r53grDeleteEndpoint,
	"DeleteDNSView":                  (*Server).r53grDeleteView,
	"DeleteFirewallDomainList":       (*Server).r53grDeleteDomainList,
	"DeleteFirewallRule":             (*Server).r53grDeleteRule,
	"DeleteGlobalResolver":           (*Server).r53grDeleteResolver,
	"DisableDNSView":                 (*Server).r53grDisableView,
	"DisassociateHostedZone":         (*Server).r53grDisassociateHostedZone,
	"EnableDNSView":                  (*Server).r53grEnableView,
	"GetAccessSource":                (*Server).r53grGetAccessSource,
	"GetAccessToken":                 (*Server).r53grGetAccessToken,
	"GetCoreNetworkEndpoint":         (*Server).r53grGetEndpoint,
	"GetDNSView":                     (*Server).r53grGetView,
	"GetFirewallDomainList":          (*Server).r53grGetDomainList,
	"GetFirewallRule":                (*Server).r53grGetRule,
	"GetGlobalResolver":              (*Server).r53grGetResolver,
	"GetHostedZoneAssociation":       (*Server).r53grGetHostedZoneAssociation,
	"GetManagedFirewallDomainList":   (*Server).r53grGetManagedList,
	"ImportFirewallDomains":          (*Server).r53grImportDomains,
	"ListAccessSources":              (*Server).r53grListAccessSources,
	"ListAccessTokens":               (*Server).r53grListAccessTokens,
	"ListCoreNetworkEndpoints":       (*Server).r53grListEndpoints,
	"ListDNSViews":                   (*Server).r53grListViews,
	"ListFirewallDomainLists":        (*Server).r53grListDomainLists,
	"ListFirewallDomains":            (*Server).r53grListDomains,
	"ListFirewallRules":              (*Server).r53grListRules,
	"ListGlobalResolvers":            (*Server).r53grListResolvers,
	"ListHostedZoneAssociations":     (*Server).r53grListHostedZoneAssociations,
	"ListManagedFirewallDomainLists": (*Server).r53grListManagedLists,
	"ListSharedDNSViews":             (*Server).r53grListSharedViews,
	"ListTagsForResource":            (*Server).r53grListTags,
	"TagResource":                    (*Server).r53grTagResource,
	"UntagResource":                  (*Server).r53grUntagResource,
	"UpdateAccessSource":             (*Server).r53grUpdateAccessSource,
	"UpdateAccessToken":              (*Server).r53grUpdateAccessToken,
	"UpdateCoreNetworkEndpoint":      (*Server).r53grUpdateEndpoint,
	"UpdateDNSView":                  (*Server).r53grUpdateView,
	"UpdateFirewallDomains":          (*Server).r53grUpdateDomains,
	"UpdateFirewallRule":             (*Server).r53grUpdateRule,
	"UpdateGlobalResolver":           (*Server).r53grUpdateResolver,
	"UpdateHostedZoneAssociation":    (*Server).r53grUpdateHostedZoneAssociation,
}

// r53grMatch finds the operation for method and path. A trailing {name+}
// label is greedy: it takes the rest of the path (an ARN with slashes).
func r53grMatch(method, path string) (*lcoreOp, map[string]string) {
	for i := range r53grOperations {
		op := &r53grOperations[i]
		if op.Method != method {
			continue
		}
		head, isGreedy := strings.CutSuffix(op.URI, "+}")
		if !isGreedy {
			if params, ok := connectPathParams(op.URI, path); ok {
				return op, params
			}
			continue
		}
		brace := strings.LastIndex(head, "{")
		prefix, name := strings.TrimSuffix(head[:brace], "/"), head[brace+1:]
		// Match the fixed part segment by segment, then take the remainder.
		n := strings.Count(strings.Trim(prefix, "/"), "/") + 1
		segs := strings.SplitN(strings.TrimPrefix(path, "/"), "/", n+1)
		if len(segs) != n+1 || segs[n] == "" {
			continue
		}
		params, ok := connectPathParams(prefix, "/"+strings.Join(segs[:n], "/"))
		if !ok {
			continue
		}
		params[name] = lcoreUnescape(segs[n])
		return op, params
	}
	return nil, nil
}

func (s *Server) handleRoute53GlobalResolverRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	hint := sigV4ServiceHint(r)
	if hint != r53grSigningName && !(hint == "" && strings.HasPrefix(strings.ToLower(r.Host), r53grSigningName+".")) {
		return false
	}
	// A declared length bounds what is read, so require one.
	if r.ContentLength < 0 || r.ContentLength > r53grMaxBody {
		respondR53grError(w, r53grValidation("request body must declare a Content-Length of at most %d bytes", r53grMaxBody))
		return true
	}
	if ok, status, code, msg, _ := s.validateSigV4WithService(r, r53grSigningName); !ok {
		respondR53grError(w, &lcoreErr{status: status, code: code, msg: msg})
		return true
	}
	op, params := r53grMatch(r.Method, rawRequestPath(r))
	if op == nil {
		respondR53grError(w, &lcoreErr{status: http.StatusNotFound, code: "UnknownOperationException", msg: fmt.Sprintf("unknown operation %s %s", r.Method, r.URL.Path)})
		return true
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, r53grMaxBody))
	in := map[string]any{}
	if err == nil && len(bytes.TrimSpace(raw)) > 0 {
		err = json.Unmarshal(raw, &in)
	}
	if err != nil {
		respondR53grError(w, r53grValidation("invalid JSON body"))
		return true
	}
	model := awsmodels.Route53GlobalResolverModel()
	shapes := model.Operations[op.Name]
	if problems := model.Validate(shapes.Input, in); len(problems) > 0 {
		respondR53grError(w, r53grValidation("%s", strings.Join(problems, "; ")))
		return true
	}
	conformed, _ := model.Conform(shapes.Input, in).(map[string]any)
	if conformed == nil {
		conformed = map[string]any{}
	}
	// URI and query members are bound after Conform so a body can't set them.
	if e := lcoreBindLocated(r, model, shapes.Input, params, conformed, r53grValidation); e != nil {
		respondR53grError(w, e)
		return true
	}
	if e := r53grBindFilters(r, model, shapes.Input, conformed); e != nil {
		respondR53grError(w, e)
		return true
	}
	if op.Name == "ImportFirewallDomains" {
		conformed = s.withS3Caller(conformed, r)
	}
	out, e := r53grHandlers[op.Name](s, conformed)
	if e != nil {
		respondR53grError(w, e)
		return true
	}
	// Handlers build out under the store lock from copy-on-write records.
	body, _ := json.Marshal(model.Conform(shapes.Output, out))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(op.Status)
	_, _ = w.Write(body)
	return true
}

// r53grBindFilters binds the Filters query map: every query parameter that
// no other member names, as name -> values.
func r53grBindFilters(r *http.Request, model *awsmodels.Model, input string, in map[string]any) *lcoreErr {
	shape := model.Shapes[input]
	if shape == nil {
		return nil
	}
	ref, ok := shape.Members["filters"]
	if !ok || ref.Location != "querystring" {
		return nil
	}
	named := map[string]bool{}
	for _, m := range shape.Members {
		if m.Location == "querystring" && m.LocationName != "" {
			named[m.LocationName] = true
		}
	}
	filters := map[string]any{}
	for key, values := range r.URL.Query() {
		if named[key] {
			continue
		}
		if len(filters) >= 20 || len(values) > 50 {
			return r53grValidation("filters take at most 20 names of at most 50 values each")
		}
		filters[key] = c9AnyStrings(values)
	}
	if len(filters) > 0 {
		in["filters"] = filters
	}
	return nil
}

// r53grRec is one stored resource. out holds output-shaped members owned by
// the record; it is replaced on update, never mutated, so a rendered copy
// stays valid after the lock is released.
type r53grRec struct {
	kind, id, arn, parent string
	token                 string // clientToken
	out                   map[string]any
	status, next          string // next: status reached at until; "" removes a DELETING record
	until                 time.Time
	tags                  map[string]string
	created, updated      time.Time
	domains               []string // firewall domain lists; replaced, never mutated
	value                 string   // access token secret; returned only by CreateAccessToken
}

type r53grStore struct {
	mu    sync.Mutex
	delay time.Duration
	recs  map[string]*r53grRec // by id
	arns  map[string]string    // arn -> id
	total int                  // stored domains across all lists
}

func newR53grStore() *r53grStore {
	return &r53grStore{delay: time.Second, recs: map[string]*r53grRec{}, arns: map[string]string{}}
}

func r53grArn(kind, id string) string {
	return fmt.Sprintf("arn:aws:route53globalresolver::%s:%s/%s", r53grAccount, kind, id)
}

var r53grIDPrefix = map[string]string{
	r53grKindResolver: "gr", r53grKindView: "dv", r53grKindDomainList: "fdl", r53grKindRule: "fr",
	r53grKindAccessSource: "as", r53grKindAccessToken: "at", r53grKindHZA: "hza", r53grKindEndpoint: "cne",
}

// newRecLocked stores a record in transit to OPERATIONAL, enforcing the kind's cap.
func (st *r53grStore) newRecLocked(kind, parent, token string, out map[string]any, tags map[string]string, now time.Time) (*r53grRec, *lcoreErr) {
	n := 0
	for _, rec := range st.recs {
		if rec.kind == kind {
			n++
		}
	}
	if n >= r53grCaps[kind] {
		return nil, r53grQuota(kind)
	}
	id := r53grIDPrefix[kind] + "-" + randomHex(8)
	rec := &r53grRec{kind: kind, id: id, parent: parent, token: token, out: out, tags: tags, created: now, updated: now}
	if kind != r53grKindRule && kind != r53grKindHZA {
		rec.arn = r53grArn(kind, id)
		st.arns[rec.arn] = id
	}
	rec.transit("CREATING", "OPERATIONAL", now.Add(st.delay))
	st.recs[id] = rec
	return rec, nil
}

func (rec *r53grRec) transit(status, next string, until time.Time) {
	rec.status, rec.next, rec.until = status, next, until
}

// settleLocked moves every due record to its next status and removes
// deleted ones with everything that belongs to them.
func (st *r53grStore) settleLocked(now time.Time) {
	for _, id := range lcoreSortedKeys(st.recs) {
		rec := st.recs[id]
		if rec == nil || rec.next == rec.status || now.Before(rec.until) {
			continue
		}
		if rec.status == "DELETING" {
			st.removeLocked(rec)
			continue
		}
		rec.status = rec.next
	}
}

// ponytail: each removal scans the store for children, O(n^2) for a resolver
// holding thousands of rules (bounded by r53grCaps); index children by parent
// if cascades ever show up in profiles.
func (st *r53grStore) removeLocked(rec *r53grRec) {
	if st.recs[rec.id] != rec {
		return
	}
	delete(st.recs, rec.id)
	delete(st.arns, rec.arn)
	st.total -= len(rec.domains)
	for _, id := range lcoreSortedKeys(st.recs) {
		child := st.recs[id]
		if child == nil {
			continue
		}
		if child.parent == rec.id || (rec.arn != "" && child.kind == r53grKindHZA && child.out["resourceArn"] == rec.arn) {
			st.removeLocked(child)
		}
	}
}

// getLocked returns a record of kind by id.
func (st *r53grStore) getLocked(kind, id string) (*r53grRec, *lcoreErr) {
	if rec := st.recs[id]; rec != nil && rec.kind == kind {
		return rec, nil
	}
	return nil, r53grNotFound(kind, id)
}

// liveLocked is getLocked for calls that change or build on the record.
func (st *r53grStore) liveLocked(kind, id string) (*r53grRec, *lcoreErr) {
	rec, e := st.getLocked(kind, id)
	if e == nil && rec.status == "DELETING" {
		return nil, r53grConflict(kind, id, "%s %s is being deleted", kind, id)
	}
	return rec, e
}

// byTokenLocked returns the record of kind created with clientToken.
func (st *r53grStore) byTokenLocked(kind, token string) *r53grRec {
	if token == "" {
		return nil
	}
	for _, rec := range st.recs {
		if rec.kind == kind && rec.token == token {
			return rec
		}
	}
	return nil
}

// nameTakenLocked reports whether a live record of kind under parent has name.
func (st *r53grStore) nameTakenLocked(kind, parent, name, except string) bool {
	for _, rec := range st.recs {
		if rec.kind == kind && rec.parent == parent && rec.id != except && rec.status != "DELETING" && rec.out["name"] == name {
			return true
		}
	}
	return false
}

func (st *r53grStore) childrenLocked(kind, parent string) []*r53grRec {
	var out []*r53grRec
	for _, rec := range st.recs {
		if rec.kind == kind && (parent == "" || rec.parent == parent) {
			out = append(out, rec)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].created.Equal(out[j].created) {
			return out[i].created.Before(out[j].created)
		}
		return out[i].id < out[j].id
	})
	return out
}

// render returns the record's output: its members plus id, arn, status,
// clientToken and timestamps. The output conformer drops what a shape lacks.
func (rec *r53grRec) render() map[string]any {
	out := make(map[string]any, len(rec.out)+8)
	for k, v := range rec.out {
		out[k] = v
	}
	out["id"], out["status"] = rec.id, rec.status
	out["createdAt"], out["updatedAt"] = lcoreISO(rec.created), lcoreISO(rec.updated)
	if rec.arn != "" {
		out["arn"] = rec.arn
	}
	if rec.token != "" {
		out["clientToken"] = rec.token
	}
	return out
}

// update returns a copy of the record's members with changes applied.
func (rec *r53grRec) update(changes map[string]any) map[string]any {
	out := make(map[string]any, len(rec.out)+len(changes))
	for k, v := range rec.out {
		out[k] = v
	}
	for k, v := range changes {
		if v == nil {
			delete(out, k)
		} else {
			out[k] = v
		}
	}
	return out
}

// r53grPick copies the given members of in that are set.
func r53grPick(in map[string]any, keys ...string) map[string]any {
	out := map[string]any{}
	for _, k := range keys {
		if v, ok := in[k]; ok && v != nil {
			out[k] = v
		}
	}
	return out
}

// r53grPage pages items by the nextToken offset and maxResults.
func r53grPage(in map[string]any, items []any, key string) (map[string]any, *lcoreErr) {
	limit, _ := lcoreInt(in, "maxResults")
	if limit > r53grMaxPage {
		limit = r53grMaxPage
	}
	start, end, next, ok := lcorePage(lcoreStr(in, "nextToken"), len(items), limit, r53grDefaultPage)
	if !ok {
		return nil, r53grValidation("invalid nextToken")
	}
	out := map[string]any{key: items[start:end]}
	if next != "" {
		out["nextToken"] = next
	}
	return out, nil
}

// r53grFilter keeps the rendered items whose members match every filter.
// A filter must name a member of the item shape.
func r53grFilter(in map[string]any, items []map[string]any, itemShape string) ([]any, *lcoreErr) {
	filters := lcoreObj(in, "filters")
	shape := awsmodels.Route53GlobalResolverModel().Shapes[itemShape]
	for name := range filters {
		if shape == nil || shape.Members[name].Shape == "" {
			return nil, r53grValidation("unsupported filter %q", name)
		}
	}
	out := make([]any, 0, len(items))
	for _, item := range items {
		keep := true
		for name, values := range filters {
			list, _ := values.([]any)
			if !containsString(lcoreStrings(list), fmt.Sprint(item[name])) {
				keep = false
				break
			}
		}
		if keep {
			out = append(out, item)
		}
	}
	return out, nil
}

// r53grTags checks request tags: at most 50, no aws: keys.
func r53grTags(current map[string]string, add map[string]any) (map[string]string, *lcoreErr) {
	tags, ok := lcoreMergeTags(current, add)
	if !ok {
		return nil, r53grValidation("at most %d tags are allowed and keys may not start with aws:", lcoreMaxTags)
	}
	return tags, nil
}

func (s *Server) r53grTaggedLocked(arn string) (*r53grRec, *lcoreErr) {
	rec := s.r53gr.recs[s.r53gr.arns[arn]]
	if rec == nil {
		return nil, &lcoreErr{status: http.StatusNotFound, code: "ResourceNotFoundException", msg: fmt.Sprintf("resource %s not found", arn), resID: arn, resType: "Resource"}
	}
	return rec, nil
}

func (s *Server) r53grTagResource(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.r53gr
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(time.Now())
	rec, e := s.r53grTaggedLocked(lcoreStr(in, "resourceArn"))
	if e != nil {
		return nil, e
	}
	tags, e := r53grTags(rec.tags, lcoreObj(in, "tags"))
	if e != nil {
		return nil, e
	}
	rec.tags = tags
	return map[string]any{}, nil
}

func (s *Server) r53grUntagResource(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.r53gr
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(time.Now())
	rec, e := s.r53grTaggedLocked(lcoreStr(in, "resourceArn"))
	if e != nil {
		return nil, e
	}
	rec.tags = lcoreDropTags(rec.tags, lcoreStrings(lcoreList(in, "tagKeys")))
	return map[string]any{}, nil
}

func (s *Server) r53grListTags(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.r53gr
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(time.Now())
	rec, e := s.r53grTaggedLocked(lcoreStr(in, "resourceArn"))
	if e != nil {
		return nil, e
	}
	return map[string]any{"tags": lcoreTagsOut(rec.tags)}, nil
}

// r53grS3Location splits an s3://bucket/key or https S3 URL.
func r53grS3Location(raw string) (string, string, bool) {
	if rest, ok := strings.CutPrefix(raw, "s3://"); ok {
		bucket, key, ok := strings.Cut(rest, "/")
		return bucket, key, ok && bucket != "" && key != ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return "", "", false
	}
	path := strings.TrimPrefix(u.Path, "/")
	host := strings.ToLower(u.Host)
	if i := strings.Index(host, ".s3."); i > 0 {
		return host[:i], path, path != ""
	}
	if strings.HasPrefix(host, "s3.") || strings.HasPrefix(host, "s3-") {
		bucket, key, ok := strings.Cut(path, "/")
		return bucket, key, ok && bucket != "" && key != ""
	}
	return "", "", false
}
