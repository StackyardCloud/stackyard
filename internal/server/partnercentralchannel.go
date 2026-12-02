package server

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// AWS Partner Central Channel: awsJson1_0, X-Amz-Target PartnerCentralChannel.*,
// signed partnercentral-channel, served through pcbenServe
// (partnercentralbenefits.go). Program management accounts (PMAs) start
// PENDING with a PROGRAM_MANAGEMENT_ACCOUNT handshake to the PMA's account and
// turn ACTIVE when it is accepted (INACTIVE when rejected or canceled).
// Relationships hang off active PMAs; service-period handshakes and channel
// contracts are in partnercentralchannel_handshakes.go. This account is
// pcbenAccount: it may accept or reject only handshakes it receives.

const (
	pcchanMaxPMAs       = 100
	pcchanMaxRelations  = 1000
	pcchanMaxHandshakes = 1000
	pcchanMaxContracts  = 1000
	pcchanMaxTags       = 50
	pcchanContractDelay = time.Second         // PENDING -> ACCEPTED (the end customer countersigns)
	pcchanHandshakeTTL  = 15 * 24 * time.Hour // PENDING handshakes then expire
)

var pcchanAPI = &pcbenJSONAPI{
	prefix: "PartnerCentralChannel.", signing: "partnercentral-channel", host: "partnercentral-channel.",
	contentType: "application/x-amz-json-1.0", invalidCode: "ValidationException", msgKey: "message",
	reasonKey: "reason", invalidReason: "REQUEST_VALIDATION_FAILED", model: awsmodels.PartnerCentralChannelModel,
}

func init() {
	pcchanAPI.handlers = map[string]pcbenHandler{
		"AcceptChannelHandshake":         (*Server).pcchanAcceptHandshake,
		"CancelChannelContract":          (*Server).pcchanCancelContract,
		"CancelChannelHandshake":         (*Server).pcchanCancelHandshake,
		"CreateChannelContract":          (*Server).pcchanCreateContract,
		"CreateChannelHandshake":         (*Server).pcchanCreateHandshake,
		"CreateProgramManagementAccount": (*Server).pcchanCreatePMA,
		"CreateRelationship":             (*Server).pcchanCreateRelationship,
		"DeleteProgramManagementAccount": (*Server).pcchanDeletePMA,
		"DeleteRelationship":             (*Server).pcchanDeleteRelationship,
		"GetChannelContract":             (*Server).pcchanGetContract,
		"GetRelationship":                (*Server).pcchanGetRelationship,
		"ListChannelContracts":           (*Server).pcchanListContracts,
		"ListChannelHandshakes":          (*Server).pcchanListHandshakes,
		"ListProgramManagementAccounts":  (*Server).pcchanListPMAs,
		"ListRelationships":              (*Server).pcchanListRelationships,
		"ListTagsForResource":            (*Server).pcchanListTags,
		"RejectChannelHandshake":         (*Server).pcchanRejectHandshake,
		"TagResource":                    (*Server).pcchanTagResource,
		"UntagResource":                  (*Server).pcchanUntagResource,
		"UpdateProgramManagementAccount": (*Server).pcchanUpdatePMA,
		"UpdateRelationship":             (*Server).pcchanUpdateRelationship,
	}
}

func (s *Server) handlePartnerCentralChannelJSONRouter(w http.ResponseWriter, r *http.Request) bool {
	return s.pcbenServe(w, r, pcchanAPI)
}

type pcchanPMA struct {
	id, arn, catalog, program, displayName, accountID, typ, status string
	revision                                                       int
	created, updated, start                                        time.Time
}

type pcchanRel struct {
	id, arn, catalog, pmaID, assocType, accountID, displayName, resale, sector, scope, contractID string
	revision                                                                                      int
	supportPlan                                                                                   map[string]any
	created, updated, start, end                                                                  time.Time
}

type pcchanStore struct {
	mu         sync.Mutex
	pmas       map[string]*pcchanPMA
	rels       map[string]*pcchanRel
	handshakes map[string]*pcchanHandshake
	contracts  map[string]*pcchanContract
	tags       map[string]map[string]string // resource ARN -> tags
	tokens     map[string]string            // kind|catalog|clientToken -> resource ID
}

func newPartnerCentralChannelStore() *pcchanStore {
	return &pcchanStore{pmas: map[string]*pcchanPMA{}, rels: map[string]*pcchanRel{},
		handshakes: map[string]*pcchanHandshake{}, contracts: map[string]*pcchanContract{},
		tags: map[string]map[string]string{}, tokens: map[string]string{}}
}

func pcchanArn(catalog, path string) string {
	return fmt.Sprintf("arn:aws:partnercentral:%s:%s:catalog/%s/%s", pcbenRegion, pcbenAccount, catalog, path)
}

func pcchanNotFound(kind, id string) *pcbenErr {
	e := pcbenNotFound("%s %s not found", kind, id)
	e.extra = map[string]any{"resourceId": id, "resourceType": kind}
	return e
}

func pcchanConflictOn(kind, id, format string, args ...any) *pcbenErr {
	e := pcbenConflict(format, args...)
	e.extra = map[string]any{"resourceId": id, "resourceType": kind}
	return e
}

// pcchanBusiness is a ValidationException for a request that is well formed
// but not allowed in the resource's current state.
func pcchanBusiness(format string, args ...any) *pcbenErr {
	e := pcbenInvalid(format, args...)
	e.extra = map[string]any{"reason": "BUSINESS_VALIDATION_FAILED"}
	return e
}

func pcchanCatalog(in map[string]any) (string, *pcbenErr) {
	c := pcbenStr(in, "catalog")
	if c != "AWS" && c != "Sandbox" {
		return "", pcbenInvalid("catalog must be AWS or Sandbox")
	}
	return c, nil
}

func pcchanTags(in map[string]any) (map[string]string, *pcbenErr) {
	out := map[string]string{}
	for _, t := range pcbenList(in, "tags") {
		tm, _ := t.(map[string]any)
		k := pcbenStr(tm, "key")
		if strings.HasPrefix(strings.ToLower(k), "aws:") {
			return nil, pcbenInvalid("tag keys can't start with aws:")
		}
		out[k] = pcbenStr(tm, "value")
	}
	if len(out) > pcchanMaxTags {
		return nil, pcbenQuota("a resource can have at most %d tags", pcchanMaxTags)
	}
	return out, nil
}

// lock takes the store lock and settles time-based transitions.
func (st *pcchanStore) lock(now time.Time) {
	st.mu.Lock()
	for _, h := range st.handshakes {
		if h.status == "PENDING" && !now.Before(h.created.Add(pcchanHandshakeTTL)) {
			h.status, h.updated = "EXPIRED", h.created.Add(pcchanHandshakeTTL)
			if p := st.pmas[h.resourceID]; p != nil && h.typ == "PROGRAM_MANAGEMENT_ACCOUNT" && p.status == "PENDING" {
				p.status, p.updated = "INACTIVE", h.updated
			}
		}
	}
	for _, c := range st.contracts {
		if c.status == "PENDING" && !now.Before(c.acceptAt) {
			c.status, c.updated, c.responded = "ACCEPTED", c.acceptAt, c.acceptAt
			if r := st.rels[c.relID]; r != nil {
				r.contractID = c.id
			}
		}
		if c.status == "ACCEPTED" && !now.Before(c.end) {
			c.status, c.updated = "EXPIRED", c.end
		}
	}
}

// tokenLocked returns the resource a clientToken already created, if any.
func (st *pcchanStore) tokenLocked(kind, catalog string, in map[string]any) (string, string) {
	tok := pcbenStr(in, "clientToken")
	if tok == "" {
		return "", ""
	}
	key := kind + "|" + catalog + "|" + tok
	return key, st.tokens[key]
}

func (st *pcchanStore) forgetTokensLocked(id string) {
	for k, v := range st.tokens {
		if v == id {
			delete(st.tokens, k)
		}
	}
}

func (st *pcchanStore) pmaLocked(catalog, identifier string) (*pcchanPMA, *pcbenErr) {
	p := st.pmas[pcbenIdentifier(identifier)]
	if p == nil || p.catalog != catalog || (strings.HasPrefix(identifier, "arn:") && identifier != p.arn) {
		return nil, pcchanNotFound("ProgramManagementAccount", identifier)
	}
	return p, nil
}

func (st *pcchanStore) relLocked(catalog, pmaIdentifier, identifier string) (*pcchanRel, *pcbenErr) {
	p, err := st.pmaLocked(catalog, pmaIdentifier)
	if err != nil {
		return nil, err
	}
	r := st.rels[pcbenIdentifier(identifier)]
	if r == nil || r.pmaID != p.id || (strings.HasPrefix(identifier, "arn:") && identifier != r.arn) {
		return nil, pcchanNotFound("Relationship", identifier)
	}
	return r, nil
}

func pcchanRevision(current int, in map[string]any) *pcbenErr {
	if rev := pcbenStr(in, "revision"); rev != "" && rev != fmt.Sprint(current) {
		return pcbenConflict("revision %s is not the current revision %d", rev, current)
	}
	return nil
}

// ---- program management accounts ----

func (s *Server) pcchanCreatePMA(req pcbenRequest) (map[string]any, *pcbenErr) {
	in := req.in
	catalog, err := pcchanCatalog(in)
	if err != nil {
		return nil, err
	}
	tags, err := pcchanTags(in)
	if err != nil {
		return nil, err
	}
	st := s.partnerCentralChannel
	st.lock(req.now)
	defer st.mu.Unlock()
	key, prior := st.tokenLocked("pma", catalog, in)
	if p := st.pmas[prior]; p != nil {
		return map[string]any{"programManagementAccountDetail": map[string]any{"id": p.id, "arn": p.arn}}, nil
	}
	program, account, name := pcbenStr(in, "program"), pcbenStr(in, "accountId"), pcbenStr(in, "displayName")
	for _, p := range st.pmas {
		if p.catalog == catalog && p.displayName == name && p.status != "INACTIVE" {
			return nil, pcchanConflictOn("ProgramManagementAccount", p.id, "a program management account named %q already exists", name)
		}
	}
	if len(st.pmas) >= pcchanMaxPMAs || len(st.handshakes) >= pcchanMaxHandshakes {
		return nil, pcbenQuota("at most %d program management accounts are allowed", pcchanMaxPMAs)
	}
	id := pcbenID("pma-", 13)
	p := &pcchanPMA{id: id, arn: pcchanArn(catalog, "program-management-account/"+id), catalog: catalog, program: program,
		displayName: name, accountID: account, typ: pcbenStr(in, "type"), status: "PENDING",
		revision: 1, created: req.now, updated: req.now}
	st.pmas[id] = p
	hid := pcbenID("ch-", 13)
	st.handshakes[hid] = &pcchanHandshake{id: hid, arn: pcchanArn(catalog, "channel-handshake/"+hid), catalog: catalog,
		typ: "PROGRAM_MANAGEMENT_ACCOUNT", resourceID: id, sender: pcbenAccount, receiver: account, status: "PENDING",
		program: program, created: req.now, updated: req.now}
	if key != "" {
		st.tokens[key] = id
	}
	if len(tags) > 0 {
		st.tags[p.arn] = tags
	}
	return map[string]any{"programManagementAccountDetail": map[string]any{"id": id, "arn": p.arn}}, nil
}

func (s *Server) pcchanUpdatePMA(req pcbenRequest) (map[string]any, *pcbenErr) {
	catalog, err := pcchanCatalog(req.in)
	if err != nil {
		return nil, err
	}
	st := s.partnerCentralChannel
	st.lock(req.now)
	defer st.mu.Unlock()
	p, err := st.pmaLocked(catalog, pcbenStr(req.in, "identifier"))
	if err != nil {
		return nil, err
	}
	if err := pcchanRevision(p.revision, req.in); err != nil {
		return nil, err
	}
	if p.status == "INACTIVE" {
		return nil, pcchanConflictOn("ProgramManagementAccount", p.id, "program management account %s is INACTIVE", p.id)
	}
	if v := pcbenStr(req.in, "displayName"); v != "" && v != p.displayName {
		for _, o := range st.pmas {
			if o.catalog == catalog && o.displayName == v && o.status != "INACTIVE" {
				return nil, pcchanConflictOn("ProgramManagementAccount", o.id, "a program management account named %q already exists", v)
			}
		}
		p.displayName = v
	}
	p.revision++
	p.updated = req.now
	return map[string]any{"programManagementAccountDetail": map[string]any{"id": p.id, "arn": p.arn,
		"revision": fmt.Sprint(p.revision), "displayName": p.displayName}}, nil
}

func (s *Server) pcchanDeletePMA(req pcbenRequest) (map[string]any, *pcbenErr) {
	catalog, err := pcchanCatalog(req.in)
	if err != nil {
		return nil, err
	}
	st := s.partnerCentralChannel
	st.lock(req.now)
	defer st.mu.Unlock()
	p, err := st.pmaLocked(catalog, pcbenStr(req.in, "identifier"))
	if err != nil {
		return nil, err
	}
	for _, r := range st.rels {
		if r.pmaID == p.id {
			return nil, pcchanConflictOn("ProgramManagementAccount", p.id, "program management account %s still has relationships", p.id)
		}
	}
	for _, h := range st.handshakes {
		if h.resourceID == p.id && h.status == "PENDING" {
			h.status, h.updated = "CANCELED", req.now
		}
	}
	delete(st.pmas, p.id)
	delete(st.tags, p.arn)
	st.forgetTokensLocked(p.id)
	return map[string]any{}, nil
}

func pcchanPMAOut(p *pcchanPMA) map[string]any {
	out := map[string]any{"id": p.id, "revision": fmt.Sprint(p.revision), "catalog": p.catalog, "program": p.program,
		"displayName": p.displayName, "accountId": p.accountID, "arn": p.arn, "createdAt": pcbenEpoch(p.created),
		"updatedAt": pcbenEpoch(p.updated), "startDate": pcbenEpochOrNil(p.start), "status": p.status}
	if p.typ != "" {
		out["type"] = p.typ
	}
	return out
}

func (s *Server) pcchanListPMAs(req pcbenRequest) (map[string]any, *pcbenErr) {
	in := req.in
	catalog, err := pcchanCatalog(in)
	if err != nil {
		return nil, err
	}
	st := s.partnerCentralChannel
	st.lock(req.now)
	defer st.mu.Unlock()
	var rows []pcchanRow
	for _, p := range st.pmas {
		if p.catalog != catalog || !pcchanIn(in, "displayNames", p.displayName) || !pcchanIn(in, "programs", p.program) ||
			!pcchanIn(in, "accountIds", p.accountID) || !pcchanIn(in, "statuses", p.status) ||
			(pcbenStr(in, "type") != "" && pcbenStr(in, "type") != p.typ) {
			continue
		}
		rows = append(rows, pcchanRow{p.id, p.updated, pcchanPMAOut(p)})
	}
	return pcchanPageOut(in, rows, pcbenMap(in, "sort"))
}

// pcchanIn reports whether the list filter key is absent or holds v.
func pcchanIn(in map[string]any, key, v string) bool {
	want := pcbenStrings(in, key)
	return len(want) == 0 || pcbenContains(want, v)
}

type pcchanRow struct {
	id      string
	updated time.Time
	out     map[string]any
}

// pcchanPageOut sorts rows by updatedAt (descending unless sort asks for
// Ascending; ties by ID) and pages them.
func pcchanPageOut(in map[string]any, rows []pcchanRow, sortSpec map[string]any) (map[string]any, *pcbenErr) {
	asc := pcbenStr(sortSpec, "sortOrder") == "Ascending"
	sort.Slice(rows, func(i, j int) bool {
		if !rows[i].updated.Equal(rows[j].updated) {
			return rows[i].updated.Before(rows[j].updated) == asc
		}
		return rows[i].id < rows[j].id
	})
	start, end, next, err := pcbenPage(pcbenStr(in, "nextToken"), len(rows), pcbenInt(in, "maxResults", 50))
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, end-start)
	for _, r := range rows[start:end] {
		items = append(items, r.out)
	}
	return map[string]any{"items": items, "nextToken": next}, nil
}

// ---- relationships ----

func (s *Server) pcchanCreateRelationship(req pcbenRequest) (map[string]any, *pcbenErr) {
	in := req.in
	catalog, err := pcchanCatalog(in)
	if err != nil {
		return nil, err
	}
	tags, err := pcchanTags(in)
	if err != nil {
		return nil, err
	}
	start, _, err := pcbenTime(in, "startDate")
	if err != nil {
		return nil, err
	}
	st := s.partnerCentralChannel
	st.lock(req.now)
	defer st.mu.Unlock()
	key, prior := st.tokenLocked("rel", catalog, in)
	if r := st.rels[prior]; r != nil {
		return map[string]any{"relationshipDetail": map[string]any{"id": r.id, "arn": r.arn}}, nil
	}
	p, err := st.pmaLocked(catalog, pcbenStr(in, "programManagementAccountIdentifier"))
	if err != nil {
		return nil, err
	}
	if p.status != "ACTIVE" {
		return nil, pcchanConflictOn("ProgramManagementAccount", p.id, "program management account %s is %s; its handshake must be accepted first", p.id, p.status)
	}
	assoc, account := pcbenStr(in, "associationType"), pcbenStr(in, "associatedAccountId")
	if assoc != "INTERNAL" && account == "" {
		return nil, pcbenInvalid("associatedAccountId is required for %s relationships", assoc)
	}
	for _, r := range st.rels {
		if r.pmaID == p.id && r.assocType == assoc && r.accountID == account {
			return nil, pcchanConflictOn("Relationship", r.id, "a %s relationship with account %s already exists", assoc, account)
		}
	}
	if len(st.rels) >= pcchanMaxRelations {
		return nil, pcbenQuota("at most %d relationships are allowed", pcchanMaxRelations)
	}
	id := pcbenID("rs-", 13)
	plan, _ := pcbenCopyJSON(pcbenMap(in, "requestedSupportPlan")).(map[string]any)
	r := &pcchanRel{id: id, arn: pcchanArn(catalog, "program-management-account/"+p.id+"/relationship/"+id), catalog: catalog,
		pmaID: p.id, assocType: assoc, accountID: account, displayName: pcbenStr(in, "displayName"),
		resale: pcbenStr(in, "resaleAccountModel"), sector: pcbenStr(in, "sector"), scope: pcbenStr(in, "accountScope"),
		revision: 1, supportPlan: plan, created: req.now, updated: req.now, start: start}
	st.rels[id] = r
	if key != "" {
		st.tokens[key] = id
	}
	if len(tags) > 0 {
		st.tags[r.arn] = tags
	}
	return map[string]any{"relationshipDetail": map[string]any{"id": id, "arn": r.arn}}, nil
}

func pcchanRelOut(r *pcchanRel) map[string]any {
	out := map[string]any{"arn": r.arn, "id": r.id, "revision": fmt.Sprint(r.revision), "catalog": r.catalog,
		"associationType": r.assocType, "programManagementAccountId": r.pmaID, "displayName": r.displayName,
		"sector": r.sector, "createdAt": pcbenEpoch(r.created), "updatedAt": pcbenEpoch(r.updated),
		"startDate": pcbenEpochOrNil(r.start), "endDate": pcbenEpochOrNil(r.end)}
	for k, v := range map[string]string{"associatedAccountId": r.accountID, "resaleAccountModel": r.resale,
		"accountScope": r.scope, "channelContractId": r.contractID} {
		if v != "" {
			out[k] = v
		}
	}
	return out
}

func (s *Server) pcchanGetRelationship(req pcbenRequest) (map[string]any, *pcbenErr) {
	catalog, err := pcchanCatalog(req.in)
	if err != nil {
		return nil, err
	}
	st := s.partnerCentralChannel
	st.lock(req.now)
	defer st.mu.Unlock()
	r, err := st.relLocked(catalog, pcbenStr(req.in, "programManagementAccountIdentifier"), pcbenStr(req.in, "identifier"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"relationshipDetail": pcchanRelOut(r)}, nil
}

func (s *Server) pcchanUpdateRelationship(req pcbenRequest) (map[string]any, *pcbenErr) {
	catalog, err := pcchanCatalog(req.in)
	if err != nil {
		return nil, err
	}
	st := s.partnerCentralChannel
	st.lock(req.now)
	defer st.mu.Unlock()
	r, err := st.relLocked(catalog, pcbenStr(req.in, "programManagementAccountIdentifier"), pcbenStr(req.in, "identifier"))
	if err != nil {
		return nil, err
	}
	if err := pcchanRevision(r.revision, req.in); err != nil {
		return nil, err
	}
	if v := pcbenStr(req.in, "displayName"); v != "" {
		r.displayName = v
	}
	if plan := pcbenMap(req.in, "requestedSupportPlan"); plan != nil {
		r.supportPlan, _ = pcbenCopyJSON(plan).(map[string]any)
	}
	r.revision++
	r.updated = req.now
	return map[string]any{"relationshipDetail": map[string]any{"arn": r.arn, "id": r.id,
		"revision": fmt.Sprint(r.revision), "displayName": r.displayName}}, nil
}

func (s *Server) pcchanDeleteRelationship(req pcbenRequest) (map[string]any, *pcbenErr) {
	catalog, err := pcchanCatalog(req.in)
	if err != nil {
		return nil, err
	}
	st := s.partnerCentralChannel
	st.lock(req.now)
	defer st.mu.Unlock()
	r, err := st.relLocked(catalog, pcbenStr(req.in, "programManagementAccountIdentifier"), pcbenStr(req.in, "identifier"))
	if err != nil {
		return nil, err
	}
	for _, c := range st.contracts {
		if c.relID == r.id && (c.status == "PENDING" || c.status == "ACCEPTED") {
			return nil, pcchanConflictOn("Relationship", r.id, "relationship %s has %s channel contract %s", r.id, c.status, c.id)
		}
	}
	for _, h := range st.handshakes {
		if h.resourceID == r.id && h.status == "PENDING" {
			h.status, h.updated = "CANCELED", req.now
		}
	}
	delete(st.rels, r.id)
	delete(st.tags, r.arn)
	st.forgetTokensLocked(r.id)
	return map[string]any{}, nil
}

func (s *Server) pcchanListRelationships(req pcbenRequest) (map[string]any, *pcbenErr) {
	in := req.in
	catalog, err := pcchanCatalog(in)
	if err != nil {
		return nil, err
	}
	var pmas []string
	for _, p := range pcbenStrings(in, "programManagementAccountIdentifiers") {
		pmas = append(pmas, pcbenIdentifier(p))
	}
	st := s.partnerCentralChannel
	st.lock(req.now)
	defer st.mu.Unlock()
	var rows []pcchanRow
	for _, r := range st.rels {
		if r.catalog != catalog || !pcchanIn(in, "associatedAccountIds", r.accountID) ||
			!pcchanIn(in, "associationTypes", r.assocType) || !pcchanIn(in, "displayNames", r.displayName) ||
			(len(pmas) > 0 && !pcbenContains(pmas, r.pmaID)) {
			continue
		}
		rows = append(rows, pcchanRow{r.id, r.updated, pcchanRelOut(r)})
	}
	return pcchanPageOut(in, rows, pcbenMap(in, "sort"))
}

// ---- tags ----

// taggedLocked returns the ARN of the stored resource arn names, if any.
func (st *pcchanStore) taggedLocked(arn string) bool {
	id := arn[strings.LastIndex(arn, "/")+1:]
	switch {
	case st.pmas[id] != nil:
		return st.pmas[id].arn == arn
	case st.rels[id] != nil:
		return st.rels[id].arn == arn
	case st.handshakes[id] != nil:
		return st.handshakes[id].arn == arn
	case st.contracts[id] != nil:
		return st.contracts[id].arn == arn
	}
	return false
}

func (s *Server) pcchanTagResource(req pcbenRequest) (map[string]any, *pcbenErr) {
	arn := pcbenStr(req.in, "resourceArn")
	tags, err := pcchanTags(req.in)
	if err != nil {
		return nil, err
	}
	st := s.partnerCentralChannel
	st.lock(req.now)
	defer st.mu.Unlock()
	if !st.taggedLocked(arn) {
		return nil, pcchanNotFound("Resource", arn)
	}
	merged := map[string]string{}
	for k, v := range st.tags[arn] {
		merged[k] = v
	}
	for k, v := range tags {
		merged[k] = v
	}
	if len(merged) > pcchanMaxTags {
		return nil, pcbenQuota("a resource can have at most %d tags", pcchanMaxTags)
	}
	st.tags[arn] = merged
	return map[string]any{}, nil
}

func (s *Server) pcchanUntagResource(req pcbenRequest) (map[string]any, *pcbenErr) {
	arn := pcbenStr(req.in, "resourceArn")
	st := s.partnerCentralChannel
	st.lock(req.now)
	defer st.mu.Unlock()
	if !st.taggedLocked(arn) {
		return nil, pcchanNotFound("Resource", arn)
	}
	kept := map[string]string{}
	for k, v := range st.tags[arn] {
		if !pcbenContains(pcbenStrings(req.in, "tagKeys"), k) {
			kept[k] = v
		}
	}
	st.tags[arn] = kept
	return map[string]any{}, nil
}

func (s *Server) pcchanListTags(req pcbenRequest) (map[string]any, *pcbenErr) {
	arn := pcbenStr(req.in, "resourceArn")
	st := s.partnerCentralChannel
	st.lock(req.now)
	defer st.mu.Unlock()
	if !st.taggedLocked(arn) {
		return nil, pcchanNotFound("Resource", arn)
	}
	return map[string]any{"tags": pcbenTagList(st.tags[arn], "key", "value")}, nil
}
