package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// AWS Network Security Manager: REST JSON, signed network-security-manager
// (Network Firewall signs network-firewall and sends X-Amz-Target to /,
// Firewall Manager signs fms, EC2 signs ec2; none of them is claimed here).
// Rules, templates, policies, scopes and deployments share one versioned
// entity model: writes are drafts or published versions guarded by an
// updateToken, snapshots are immutable copies of the published version
// (addressed as <arn>:<version>), and an entity can't be deleted while
// another one refers to it. Published deployments are applied to Stackyard
// resources (networksecuritymanager_coverage.go).

const (
	nsmMaxEntities  = 500 // per kind
	nsmMaxSnapshots = 100 // per entity
	nsmMaxTags      = 50
	nsmMaxAdmins    = 100
	nsmMaxBytes     = 64 << 20 // stored version bytes across the store
	nsmSyncDelay    = 300 * time.Millisecond
	nsmArnPrefix    = "arn:aws:network-security-manager:" + ctmRegion + ":" + ctmAccount + ":"
)

func nsmValidation(format string, args ...any) *ctmErr {
	return &ctmErr{status: http.StatusBadRequest, code: "ValidationException", msg: fmt.Sprintf(format, args...), resType: "FIELD_VALIDATION_FAILED"}
}

func nsmNotFound(resType, id string) *ctmErr {
	return &ctmErr{status: http.StatusNotFound, code: "ResourceNotFoundException", msg: fmt.Sprintf("%s %s does not exist", resType, id), resID: id, resType: resType}
}

func nsmConflict(resType, id, format string, args ...any) *ctmErr {
	return &ctmErr{status: http.StatusConflict, code: "ConflictException", msg: fmt.Sprintf(format, args...), resID: id, resType: resType}
}

func nsmQuota(resType, format string, args ...any) *ctmErr {
	return &ctmErr{status: http.StatusPaymentRequired, code: "ServiceQuotaExceededException", msg: fmt.Sprintf(format, args...), resType: resType}
}

func respondNsmError(w http.ResponseWriter, e *ctmErr) {
	payload := map[string]any{"message": e.msg}
	switch e.code {
	case "ValidationException":
		payload["reason"] = e.resType
		if e.resType == "" {
			payload["reason"] = "OTHER"
		}
	case "ResourceNotFoundException", "ConflictException":
		payload["resourceId"], payload["resourceType"] = e.resID, e.resType
	case "ServiceQuotaExceededException":
		payload["serviceCode"], payload["quotaCode"], payload["resourceType"] = "network-security-manager", e.resType, e.resType
	}
	body, _ := json.Marshal(payload)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-ErrorType", e.code)
	w.WriteHeader(e.status)
	_, _ = w.Write(body)
}

var nsmService = &ctmAPI{
	signing:  "network-security-manager",
	host:     "network-security-manager.",
	ops:      nsmOperations,
	model:    awsmodels.NetworkSecurityManagerModel,
	handlers: nsmHandlers,
	invalid:  nsmValidation,
	fail:     respondNsmError,
}

func (s *Server) handleNetworkSecurityManagerRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	return s.ctmServe(w, r, nsmService)
}

// nsmKind names one entity kind; its members are <key>Id, <key>Arn,
// <key>Name, and its identifier parameter <key>Identifier.
type nsmKind struct {
	key, resType, path string
	build              func(st *nsmStore, in, base map[string]any, inv *nsmInventory) (map[string]any, *ctmErr)
}

var (
	nsmRule       = &nsmKind{key: "rule", resType: "Rule", path: "rule"}
	nsmTemplate   = &nsmKind{key: "template", resType: "Template", path: "template"}
	nsmPolicy     = &nsmKind{key: "policy", resType: "Policy", path: "policy"}
	nsmScope      = &nsmKind{key: "scope", resType: "Scope", path: "scope"}
	nsmDeployment = &nsmKind{key: "deployment", resType: "Deployment", path: "deployment"}
	nsmKinds      = []*nsmKind{nsmRule, nsmTemplate, nsmPolicy, nsmScope, nsmDeployment}
)

func init() {
	nsmRule.build = nsmBuildRule
	nsmTemplate.build = nsmBuildTemplate
	nsmPolicy.build = nsmBuildPolicy
	nsmScope.build = nsmBuildScope
	nsmDeployment.build = nsmBuildDeployment
}

func (k *nsmKind) arn(id string) string { return nsmArnPrefix + k.path + "/" + id }

// nsmVersion is one stored version of an entity; it is never modified once
// stored, so snapshots can share it.
type nsmVersion struct {
	version int
	status  string // DRAFT | ACTIVE
	fields  map[string]any
	updated time.Time
	size    int // encoded bytes of fields
}

type nsmEntity struct {
	id                 string
	current, published *nsmVersion
	snapshots          []*nsmVersion
	token              string
	created            time.Time
	// Deployments only: what nsmApply created and when.
	applied   []string
	appliedAt time.Time
}

type nsmAdmin struct {
	accountID string
	priority  int
	scope     map[string]any
}

type nsmStore struct {
	mu       sync.Mutex
	bytes    int           // footprints of all entities
	delay    time.Duration // before an applied deployment reports IN_SYNC; tests set 0
	entities map[string]map[string]*nsmEntity
	tags     map[string]map[string]string // by (possibly qualified) ARN
	admins   map[string]*nsmAdmin
	tokens   map[string]string
}

func newNetworkSecurityManagerStore() *nsmStore {
	st := &nsmStore{delay: nsmSyncDelay, entities: map[string]map[string]*nsmEntity{}, tags: map[string]map[string]string{},
		admins: map[string]*nsmAdmin{}, tokens: map[string]string{}}
	for _, k := range nsmKinds {
		st.entities[k.key] = map[string]*nsmEntity{}
	}
	return st
}

func nsmUUID() string {
	h := ctmNewID(16)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

func (st *nsmStore) remember(key, id string) {
	if key == "" {
		return
	}
	if len(st.tokens) >= ctmMaxTokens {
		for k := range st.tokens {
			delete(st.tokens, k)
			break
		}
	}
	st.tokens[key] = id
}

// lookup resolves an id, ARN, ARN:DRAFT or ARN:<version> identifier.
func (st *nsmStore) lookup(k *nsmKind, ident string) (*nsmEntity, string) {
	id, qualifier := ident, ""
	if strings.HasPrefix(ident, "arn:") {
		rest, ok := strings.CutPrefix(ident, nsmArnPrefix+k.path+"/")
		if !ok {
			return nil, ""
		}
		id, qualifier, _ = strings.Cut(rest, ":")
	}
	return st.entities[k.key][id], qualifier
}

func (st *nsmStore) mustGet(k *nsmKind, ident string) (*nsmEntity, string, *ctmErr) {
	e, q := st.lookup(k, ident)
	if e == nil {
		return nil, "", nsmNotFound(k.resType, ident)
	}
	return e, q, nil
}

// write stores fields as the entity's new current version: a published
// version moves the version number on; editing a draft keeps it.
func (e *nsmEntity) write(fields map[string]any, publish bool, now time.Time) {
	ver := 1
	if e.current != nil {
		ver = e.current.version
		if e.current.status == "ACTIVE" {
			ver++
		}
	}
	v := &nsmVersion{version: ver, status: "DRAFT", fields: fields, updated: now, size: nsmSize(fields)}
	if publish {
		v.status = "ACTIVE"
		e.published = v
	}
	e.current, e.token = v, nsmUUID()
}

func nsmSize(fields map[string]any) int {
	raw, _ := json.Marshal(fields)
	return len(raw)
}

// footprint is the bytes of the distinct versions the entity holds.
func (e *nsmEntity) footprint() int {
	n := 0
	if e.current != nil {
		n += e.current.size
	}
	if e.published != nil && e.published != e.current {
		n += e.published.size
	}
	for _, v := range e.snapshots {
		n += v.size
	}
	return n
}

// fits refuses a write that would grow the store past nsmMaxBytes.
func (st *nsmStore) fits(resType string, add int) *ctmErr {
	if st.bytes+add > nsmMaxBytes {
		return nsmQuota(resType, "the store holds at most %d bytes of definitions", nsmMaxBytes)
	}
	return nil
}

func (e *nsmEntity) view(k *nsmKind, v *nsmVersion, snapshot bool) map[string]any {
	out := make(map[string]any, len(v.fields)+10)
	for key, val := range v.fields {
		out[key] = val
	}
	arn := k.arn(e.id)
	if snapshot {
		arn += ":" + strconv.Itoa(v.version)
	} else {
		out["updateToken"] = e.token
	}
	out[k.key+"Id"], out[k.key+"Arn"] = e.id, arn
	out["status"], out["version"], out["isSnapshot"] = v.status, strconv.Itoa(v.version), snapshot
	out["hasPublishedVersion"], out["updatedAt"] = e.published != nil, ctmEpoch(v.updated)
	if k == nsmTemplate {
		out["templateOwner"] = "CUSTOMER"
	}
	return out
}

// nsmRefs lists the entity ARNs a version refers to.
func nsmRefs(fields map[string]any) []string {
	var out []string
	for _, key := range []string{"associatedRuleList", "associatedTemplateAndRuleList", "associatedPolicyList", "associatedScopeList"} {
		for _, raw := range ctmList(fields, key) {
			item, _ := raw.(map[string]any)
			for _, m := range []string{"ruleArn", "templateArn", "policyArn", "scopeArn"} {
				if v := ctmStr(item, m); v != "" {
					out = append(out, v)
				}
			}
		}
	}
	igw := ctmObj(ctmObj(fields, "policyConfiguration"), "igwFirewallConfig")
	for _, raw := range ctmList(igw, "subnetConnectivityOverrides") {
		item, _ := raw.(map[string]any)
		out = append(out, c9Strings(item, "scopes")...)
	}
	return out
}

// referrers lists the entities whose current or published version refers
// to arn, as kind/id pairs.
func (st *nsmStore) referrers(arn string) []map[string]any {
	var out []map[string]any
	for _, k := range nsmKinds {
		for _, e := range st.entities[k.key] {
			for _, v := range []*nsmVersion{e.current, e.published} {
				if v != nil && containsString(nsmRefs(v.fields), arn) {
					out = append(out, map[string]any{"arn": k.arn(e.id), "resourceType": k.resType})
					break
				}
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return ctmStr(out[i], "arn") < ctmStr(out[j], "arn") })
	return out
}

// kindOfArn returns the kind and entity an unqualified or qualified ARN names.
func (st *nsmStore) kindOfArn(arn string) (*nsmKind, *nsmEntity, string) {
	for _, k := range nsmKinds {
		if strings.HasPrefix(arn, nsmArnPrefix+k.path+"/") {
			e, q := st.lookup(k, arn)
			return k, e, q
		}
	}
	return nil, nil, ""
}

// checkPublishable requires every entity a version refers to to have a
// published version.
func (st *nsmStore) checkPublishable(fields map[string]any) *ctmErr {
	for _, ref := range nsmRefs(fields) {
		if _, e, _ := st.kindOfArn(ref); e == nil || e.published == nil {
			return nsmValidation("%s has no published version; publish it first", ref)
		}
	}
	return nil
}

func nsmTags(in map[string]any) (map[string]string, *ctmErr) {
	raw := ctmObj(in, "tags")
	if len(raw) > nsmMaxTags {
		return nil, nsmValidation("at most %d tags are allowed", nsmMaxTags)
	}
	out := map[string]string{}
	for k, v := range raw {
		out[k], _ = v.(string)
	}
	return out, nil
}

// ---- generic entity operations ----

func (s *Server) nsmCreate(k *nsmKind, in map[string]any) (map[string]any, *ctmErr) {
	var inv *nsmInventory
	if k == nsmScope {
		inv = s.nsmInventory() // EC2 is read before taking the NSM lock
	}
	st := s.networkSecurityManager
	st.mu.Lock()
	key := ""
	if tok := ctmStr(in, "clientToken"); tok != "" {
		key = "Create" + k.resType + "|" + tok
	}
	if e := st.entities[k.key][st.tokens[key]]; key != "" && e != nil {
		out := st.fullView(k, e)
		st.mu.Unlock()
		return out, nil
	}
	name := ctmStr(in, k.key+"Name")
	for _, e := range st.entities[k.key] {
		if ctmStr(e.current.fields, k.key+"Name") == name {
			st.mu.Unlock()
			return nil, nsmConflict(k.resType, e.id, "a %s named %s already exists", k.key, name)
		}
	}
	if len(st.entities[k.key]) >= nsmMaxEntities {
		st.mu.Unlock()
		return nil, nsmQuota(k.resType, "an account has at most %d %ss", nsmMaxEntities, k.key)
	}
	tags, err := nsmTags(in)
	if err == nil {
		var fields map[string]any
		fields, err = k.build(st, in, map[string]any{k.key + "Name": name}, inv)
		publish := ctmBool(in, "isPublished", true)
		if err == nil && publish {
			err = st.checkPublishable(fields)
		}
		if err == nil {
			err = st.fits(k.resType, nsmSize(fields))
		}
		if err == nil {
			now := time.Now().UTC()
			e := &nsmEntity{id: ctmNewID(8), created: now}
			e.write(fields, publish, now)
			st.bytes += e.footprint()
			st.entities[k.key][e.id] = e
			st.tags[k.arn(e.id)] = tags
			st.remember(key, e.id)
			out := st.fullView(k, e)
			st.mu.Unlock()
			if k == nsmDeployment && publish {
				s.nsmApply(e.id)
			}
			return out, nil
		}
	}
	st.mu.Unlock()
	return nil, err
}

func (st *nsmStore) fullView(k *nsmKind, e *nsmEntity) map[string]any {
	out := e.view(k, e.current, false)
	if k == nsmDeployment {
		st.addCoverage(out, e.current.fields)
	}
	return out
}

func (s *Server) nsmUpdate(k *nsmKind, in map[string]any) (map[string]any, *ctmErr) {
	var inv *nsmInventory
	if k == nsmScope {
		inv = s.nsmInventory()
	}
	st := s.networkSecurityManager
	st.mu.Lock()
	out, publish, id, err := st.update(k, in, inv)
	st.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if k == nsmDeployment && publish {
		s.nsmApply(id)
	}
	return out, nil
}

func (st *nsmStore) update(k *nsmKind, in map[string]any, inv *nsmInventory) (map[string]any, bool, string, *ctmErr) {
	e, q, err := st.mustGet(k, ctmStr(in, k.key+"Identifier"))
	if err != nil {
		return nil, false, "", err
	}
	if q != "" && q != "DRAFT" {
		return nil, false, "", nsmValidation("snapshot %s:%s can't be updated", k.arn(e.id), q)
	}
	key := ""
	if tok := ctmStr(in, "clientToken"); tok != "" {
		key = "Update" + k.resType + "|" + tok
		if st.tokens[key] == e.id+"/"+e.token {
			return st.fullView(k, e), false, e.id, nil
		}
	}
	if ctmStr(in, "updateToken") != e.token {
		return nil, false, "", nsmConflict(k.resType, e.id, "updateToken does not match the current version of %s; read it again", e.id)
	}
	fields, err := k.build(st, in, e.current.fields, inv)
	if err != nil {
		return nil, false, "", err
	}
	publish := ctmBool(in, "isPublished", true)
	if publish {
		if err := st.checkPublishable(fields); err != nil {
			return nil, false, "", err
		}
	}
	if err := st.fits(k.resType, nsmSize(fields)); err != nil {
		return nil, false, "", err
	}
	before := e.footprint()
	e.write(fields, publish, time.Now().UTC())
	st.bytes += e.footprint() - before
	st.remember(key, e.id+"/"+e.token)
	return st.fullView(k, e), publish, e.id, nil
}

func (s *Server) nsmGet(k *nsmKind, in map[string]any) (map[string]any, *ctmErr) {
	st := s.networkSecurityManager
	st.mu.Lock()
	defer st.mu.Unlock()
	ident := ctmStr(in, k.key+"Identifier")
	e, q, err := st.mustGet(k, ident)
	if err != nil {
		return nil, err
	}
	switch q {
	case "":
		return st.fullView(k, e), nil
	case "DRAFT":
		if e.current.status != "DRAFT" {
			return nil, nsmNotFound(k.resType, ident)
		}
		return st.fullView(k, e), nil
	}
	for _, v := range e.snapshots {
		if strconv.Itoa(v.version) == q {
			out := e.view(k, v, true)
			if k == nsmDeployment {
				st.addCoverage(out, v.fields)
			}
			return out, nil
		}
	}
	return nil, nsmNotFound(k.resType, ident)
}

func (s *Server) nsmList(k *nsmKind, in map[string]any, listKey string) (map[string]any, *ctmErr) {
	st := s.networkSecurityManager
	st.mu.Lock()
	defer st.mu.Unlock()
	var all []*nsmEntity
	if k != nsmTemplate || ctmStr(in, "templateOwner") != "AWS" {
		for _, e := range ctmSorted(st.entities[k.key], func(e *nsmEntity) time.Time { return e.created }) {
			if f := ctmStr(in, "status"); f == "" || f == e.current.status {
				all = append(all, e)
			}
		}
	}
	start, end, next, err := ctmPage(in, len(all), nsmValidation)
	if err != nil {
		return nil, err
	}
	items := []any{}
	for _, e := range all[start:end] {
		items = append(items, e.view(k, e.current, false))
	}
	return map[string]any{listKey: items, "nextToken": next}, nil
}

func (s *Server) nsmDelete(k *nsmKind, in map[string]any) (map[string]any, *ctmErr) {
	st := s.networkSecurityManager
	st.mu.Lock()
	ident := ctmStr(in, k.key+"Identifier")
	e, q := st.lookup(k, ident)
	if e == nil || q != "" {
		st.mu.Unlock()
		// The model lists no ResourceNotFoundException for deletes.
		return nil, nsmValidation("%s %s does not exist", k.key, ident)
	}
	arn := k.arn(e.id)
	if refs := st.referrers(arn); len(refs) > 0 {
		st.mu.Unlock()
		return nil, nsmConflict(k.resType, e.id, "%s is used by %s", arn, ctmStr(refs[0], "arn"))
	}
	delete(st.entities[k.key], e.id)
	st.bytes -= e.footprint()
	for tagged := range st.tags {
		if tagged == arn || strings.HasPrefix(tagged, arn+":") {
			delete(st.tags, tagged)
		}
	}
	applied := e.applied
	st.mu.Unlock()
	s.nsmRemoveApplied(applied)
	return map[string]any{}, nil
}

func (s *Server) nsmSnapshot(k *nsmKind, in map[string]any) (map[string]any, *ctmErr) {
	st := s.networkSecurityManager
	st.mu.Lock()
	defer st.mu.Unlock()
	e, _, err := st.mustGet(k, ctmStr(in, k.key+"Identifier"))
	if err != nil {
		return nil, err
	}
	key := ""
	if tok := ctmStr(in, "clientToken"); tok != "" {
		key = "Snapshot" + k.resType + "|" + e.id + "|" + tok
	}
	pub := e.published
	if pub == nil {
		return nil, nsmConflict(k.resType, e.id, "%s has no published version to snapshot", k.arn(e.id))
	}
	for _, v := range e.snapshots {
		if v.version == pub.version {
			if key != "" && st.tokens[key] == strconv.Itoa(v.version) {
				return e.view(k, v, true), nil
			}
			return nil, nsmConflict(k.resType, e.id, "version %d of %s already has a snapshot", v.version, e.id)
		}
	}
	if len(e.snapshots) >= nsmMaxSnapshots {
		return nil, nsmQuota(k.resType, "an entity has at most %d snapshots", nsmMaxSnapshots)
	}
	tags, terr := nsmTags(in)
	if terr != nil {
		return nil, terr
	}
	// Versions are never modified once stored; the snapshot keeps its own
	// deep copy anyway so no later code path can reach it through e.current.
	if err := st.fits(k.resType, pub.size); err != nil {
		return nil, err
	}
	snap := &nsmVersion{version: pub.version, status: pub.status, fields: ctmCloneMap(pub.fields), updated: pub.updated, size: pub.size}
	e.snapshots = append(e.snapshots, snap)
	st.bytes += snap.size
	st.tags[k.arn(e.id)+":"+strconv.Itoa(snap.version)] = tags
	st.remember(key, strconv.Itoa(snap.version))
	out := e.view(k, snap, true)
	if k == nsmDeployment {
		st.addCoverage(out, snap.fields)
	}
	return out, nil
}

func (s *Server) nsmListSnapshots(k *nsmKind, in map[string]any) (map[string]any, *ctmErr) {
	st := s.networkSecurityManager
	st.mu.Lock()
	defer st.mu.Unlock()
	e, _, err := st.mustGet(k, ctmStr(in, k.key+"Identifier"))
	if err != nil {
		return nil, err
	}
	start, end, next, perr := ctmPage(in, len(e.snapshots), nsmValidation)
	if perr != nil {
		return nil, perr
	}
	items := []any{}
	for _, v := range e.snapshots[start:end] {
		items = append(items, e.view(k, v, true))
	}
	return map[string]any{"snapshots": items, "nextToken": next}, nil
}

func nsmEntityHandlers(k *nsmKind, plural string) map[string]ctmHandler {
	name := strings.ToUpper(k.key[:1]) + k.key[1:]
	listName := strings.ToUpper(plural[:1]) + plural[1:]
	return map[string]ctmHandler{
		"Create" + name:              func(s *Server, in map[string]any) (map[string]any, *ctmErr) { return s.nsmCreate(k, in) },
		"Update" + name:              func(s *Server, in map[string]any) (map[string]any, *ctmErr) { return s.nsmUpdate(k, in) },
		"Get" + name:                 func(s *Server, in map[string]any) (map[string]any, *ctmErr) { return s.nsmGet(k, in) },
		"Delete" + name:              func(s *Server, in map[string]any) (map[string]any, *ctmErr) { return s.nsmDelete(k, in) },
		"List" + listName:            func(s *Server, in map[string]any) (map[string]any, *ctmErr) { return s.nsmList(k, in, plural) },
		"Create" + name + "Snapshot": func(s *Server, in map[string]any) (map[string]any, *ctmErr) { return s.nsmSnapshot(k, in) },
		"List" + name + "Snapshots":  func(s *Server, in map[string]any) (map[string]any, *ctmErr) { return s.nsmListSnapshots(k, in) },
	}
}

var nsmHandlers = func() map[string]ctmHandler {
	out := map[string]ctmHandler{
		"DeleteAdminAccount":                           (*Server).nsmDeleteAdminAccount,
		"GetAdminAccount":                              (*Server).nsmGetAdminAccount,
		"ListAdminAccounts":                            (*Server).nsmListAdminAccounts,
		"PutAdminAccount":                              (*Server).nsmPutAdminAccount,
		"GenerateRuleConfiguration":                    (*Server).nsmGenerateRuleConfiguration,
		"ListAggregateResourceSynchronizationStatuses": (*Server).nsmListAggregateSync,
		"ListResourceSynchronizationStatuses":          (*Server).nsmListSync,
		"ListEntityCoverages":                          (*Server).nsmListEntityCoverages,
		"ListProtectedResourceCoverages":               (*Server).nsmListProtectedResourceCoverages,
		"ListResourceAssociations":                     (*Server).nsmListResourceAssociations,
		"ListTagsForResource":                          (*Server).nsmListTags,
		"TagResource":                                  (*Server).nsmTagResource,
		"UntagResource":                                (*Server).nsmUntagResource,
	}
	for k, plural := range map[*nsmKind]string{nsmRule: "rules", nsmTemplate: "templates", nsmPolicy: "policies", nsmScope: "scopes", nsmDeployment: "deployments"} {
		for op, h := range nsmEntityHandlers(k, plural) {
			out[op] = h
		}
	}
	return out
}()
