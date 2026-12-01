package server

import (
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Wisdom state: assistants (with their knowledge-base associations and
// sessions) and knowledge bases (with contents, quick responses and import
// jobs), plus pending uploads. One mutex guards it all; responses are built
// under it from fresh maps.

const (
	wsdmMaxAssistants   = 100
	wsdmMaxKBs          = 100
	wsdmMaxAssociations = 25
	wsdmMaxSessions     = 500
	wsdmMaxContents     = 500
	wsdmMaxQuick        = 1000
	wsdmMaxJobs         = 100
	wsdmMaxUploads      = 200
	wsdmMaxTokens       = 2000
	wsdmMaxNotified     = 1000
	wsdmMaxBytes        = 64 << 20 // uploaded bytes held across all uploads and contents
	wsdmDefaultDelay    = 300 * time.Millisecond
)

type wsdmStore struct {
	mu         sync.Mutex
	delay      time.Duration
	assistants map[string]*wsdmAssistant
	kbs        map[string]*wsdmKB
	uploads    map[string]*wsdmUpload
	tokens     map[string]string // operation|parent|clientToken -> resource ID
	bytes      int
}

type wsdmAssistant struct {
	id, name, description, kmsKeyID string
	tags                            map[string]string
	created                         time.Time
	associations                    map[string]*wsdmAssociation
	sessions                        map[string]*wsdmSession
}

type wsdmAssociation struct {
	id, kbID string
	tags     map[string]string
}

type wsdmSession struct {
	id, name, description string
	tags                  map[string]string
	created               time.Time
	notified              map[string]bool // recommendation IDs the agent has seen
}

type wsdmKB struct {
	id, name, typ, description, kmsKeyID, templateURI string
	appIntegrationArn                                 string
	objectFields                                      []string
	tags                                              map[string]string
	created, modified                                 time.Time
	contents                                          map[string]*wsdmContent
	quick                                             map[string]*wsdmQuick
	jobs                                              map[string]*wsdmJob
}

func newWisdomStore() *wsdmStore {
	return &wsdmStore{
		delay:      wsdmDefaultDelay,
		assistants: map[string]*wsdmAssistant{},
		kbs:        map[string]*wsdmKB{},
		uploads:    map[string]*wsdmUpload{},
		tokens:     map[string]string{},
	}
}

// idem returns the resource ID an earlier call with the same client token
// created, if any.
func (st *wsdmStore) idem(op, parent, token string) string {
	if token == "" {
		return ""
	}
	return st.tokens[op+"|"+parent+"|"+token]
}

func (st *wsdmStore) remember(op, parent, token, id string) {
	if token == "" {
		return
	}
	if len(st.tokens) >= wsdmMaxTokens {
		st.tokens = map[string]string{}
	}
	st.tokens[op+"|"+parent+"|"+token] = id
}

func wsdmPageOf(in map[string]any, n int) (int, int, string, *wsdmErr) {
	limit, _ := lcoreInt(in, "maxResults")
	start, end, next, ok := lcorePage(lcoreStr(in, "nextToken"), n, limit, 100)
	if !ok {
		return 0, 0, "", wsdmInvalid("invalid nextToken")
	}
	return start, end, next, nil
}

func (st *wsdmStore) kmsValid(s *Server, key string) *wsdmErr {
	if key == "" {
		return nil
	}
	k, err := s.kms.DescribeKey(key)
	if err != nil {
		return wsdmInvalid("KMS key %s does not exist", key)
	}
	if !k.Enabled {
		return wsdmInvalid("KMS key %s is not enabled", key)
	}
	return nil
}

// ---- assistants ----

func (a *wsdmAssistant) data() map[string]any {
	out := map[string]any{
		"assistantArn": wsdmArn("assistant", a.id), "assistantId": a.id, "name": a.name,
		"status": "ACTIVE", "type": "AGENT", "tags": wsdmAnyMap(a.tags),
	}
	if a.description != "" {
		out["description"] = a.description
	}
	if a.kmsKeyID != "" {
		out["serverSideEncryptionConfiguration"] = map[string]any{"kmsKeyId": a.kmsKeyID}
	}
	return out
}

func (st *wsdmStore) assistant(ref string) (*wsdmAssistant, *wsdmErr) {
	id := wsdmRef(ref)
	if a := st.assistants[id]; a != nil {
		return a, nil
	}
	return nil, wsdmNotFound("Assistant", ref)
}

func (s *Server) wsdmCreateAssistant(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	key := lcoreStr(lcoreObj(req.in, "serverSideEncryptionConfiguration"), "kmsKeyId")
	// The KMS store is consulted before this store's lock is taken.
	if e := st.kmsValid(s, key); e != nil {
		return nil, e
	}
	tags, ok := lcoreMergeTags(nil, lcoreObj(req.in, "tags"))
	if !ok {
		return nil, wsdmInvalid("at most %d tags, none starting with aws:", lcoreMaxTags)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	token := lcoreStr(req.in, "clientToken")
	if a := st.assistants[st.idem("assistant", "", token)]; a != nil {
		return map[string]any{"assistant": a.data()}, nil
	}
	name := lcoreStr(req.in, "name")
	for _, a := range st.assistants {
		if a.name == name {
			return nil, wsdmConflict("an assistant named %s already exists", name)
		}
	}
	if len(st.assistants) >= wsdmMaxAssistants {
		return nil, wsdmQuota("at most %d assistants", wsdmMaxAssistants)
	}
	a := &wsdmAssistant{
		id: uuid.NewString(), name: name, description: lcoreStr(req.in, "description"), kmsKeyID: key,
		tags: tags, created: time.Now().UTC(),
		associations: map[string]*wsdmAssociation{}, sessions: map[string]*wsdmSession{},
	}
	st.assistants[a.id] = a
	st.remember("assistant", "", token, a.id)
	return map[string]any{"assistant": a.data()}, nil
}

func (s *Server) wsdmGetAssistant(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	a, e := st.assistant(lcoreStr(req.in, "assistantId"))
	if e != nil {
		return nil, e
	}
	return map[string]any{"assistant": a.data()}, nil
}

func (s *Server) wsdmListAssistants(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	ids := wsdmSortedIDs(st.assistants, func(a *wsdmAssistant) string { return a.name })
	start, end, next, e := wsdmPageOf(req.in, len(ids))
	if e != nil {
		return nil, e
	}
	items := []any{}
	for _, id := range ids[start:end] {
		items = append(items, st.assistants[id].data())
	}
	return map[string]any{"assistantSummaries": items, "nextToken": next}, nil
}

func (s *Server) wsdmDeleteAssistant(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	a, e := st.assistant(lcoreStr(req.in, "assistantId"))
	if e != nil {
		return nil, e
	}
	delete(st.assistants, a.id)
	return map[string]any{}, nil
}

// wsdmSortedIDs orders a map's keys by a sort key, then ID.
func wsdmSortedIDs[T any](m map[string]T, key func(T) string) []string {
	ids := make([]string, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		ki, kj := key(m[ids[i]]), key(m[ids[j]])
		if ki != kj {
			return ki < kj
		}
		return ids[i] < ids[j]
	})
	return ids
}

// ---- assistant associations ----

func (as *wsdmAssociation) data(a *wsdmAssistant) map[string]any {
	return map[string]any{
		"assistantArn": wsdmArn("assistant", a.id), "assistantId": a.id,
		"assistantAssociationArn": wsdmArn("association", a.id, as.id), "assistantAssociationId": as.id,
		"associationType": "KNOWLEDGE_BASE", "tags": wsdmAnyMap(as.tags),
		"associationData": map[string]any{"knowledgeBaseAssociation": map[string]any{
			"knowledgeBaseId": as.kbID, "knowledgeBaseArn": wsdmArn("knowledge-base", as.kbID),
		}},
	}
}

func (s *Server) wsdmCreateAssociation(req wsdmReq) (map[string]any, *wsdmErr) {
	tags, ok := lcoreMergeTags(nil, lcoreObj(req.in, "tags"))
	if !ok {
		return nil, wsdmInvalid("at most %d tags, none starting with aws:", lcoreMaxTags)
	}
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	a, e := st.assistant(lcoreStr(req.in, "assistantId"))
	if e != nil {
		return nil, e
	}
	token := lcoreStr(req.in, "clientToken")
	if as := a.associations[st.idem("association", a.id, token)]; as != nil {
		return map[string]any{"assistantAssociation": as.data(a)}, nil
	}
	kbRef := lcoreStr(lcoreObj(req.in, "association"), "knowledgeBaseId")
	if kbRef == "" {
		return nil, wsdmInvalid("association.knowledgeBaseId is required")
	}
	kb, e := st.kb(kbRef)
	if e != nil {
		return nil, e
	}
	for _, as := range a.associations {
		if as.kbID == kb.id {
			return nil, wsdmConflict("knowledge base %s is already associated with assistant %s", kb.id, a.id)
		}
	}
	if len(a.associations) >= wsdmMaxAssociations {
		return nil, wsdmQuota("at most %d associations per assistant", wsdmMaxAssociations)
	}
	as := &wsdmAssociation{id: uuid.NewString(), kbID: kb.id, tags: tags}
	a.associations[as.id] = as
	st.remember("association", a.id, token, as.id)
	return map[string]any{"assistantAssociation": as.data(a)}, nil
}

func (st *wsdmStore) association(in map[string]any) (*wsdmAssistant, *wsdmAssociation, *wsdmErr) {
	a, e := st.assistant(lcoreStr(in, "assistantId"))
	if e != nil {
		return nil, nil, e
	}
	ref := lcoreStr(in, "assistantAssociationId")
	if as := a.associations[wsdmRef(ref)]; as != nil {
		return a, as, nil
	}
	return nil, nil, wsdmNotFound("AssistantAssociation", ref)
}

func (s *Server) wsdmGetAssociation(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	a, as, e := st.association(req.in)
	if e != nil {
		return nil, e
	}
	return map[string]any{"assistantAssociation": as.data(a)}, nil
}

func (s *Server) wsdmDeleteAssociation(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	a, as, e := st.association(req.in)
	if e != nil {
		return nil, e
	}
	delete(a.associations, as.id)
	return map[string]any{}, nil
}

func (s *Server) wsdmListAssociations(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	a, e := st.assistant(lcoreStr(req.in, "assistantId"))
	if e != nil {
		return nil, e
	}
	ids := wsdmSortedIDs(a.associations, func(as *wsdmAssociation) string { return as.kbID })
	start, end, next, e := wsdmPageOf(req.in, len(ids))
	if e != nil {
		return nil, e
	}
	items := []any{}
	for _, id := range ids[start:end] {
		items = append(items, a.associations[id].data(a))
	}
	return map[string]any{"assistantAssociationSummaries": items, "nextToken": next}, nil
}

// ---- sessions ----

func (se *wsdmSession) data(a *wsdmAssistant) map[string]any {
	out := map[string]any{
		"sessionArn": wsdmArn("session", a.id, se.id), "sessionId": se.id, "name": se.name, "tags": wsdmAnyMap(se.tags),
	}
	if se.description != "" {
		out["description"] = se.description
	}
	return out
}

func (s *Server) wsdmCreateSession(req wsdmReq) (map[string]any, *wsdmErr) {
	tags, ok := lcoreMergeTags(nil, lcoreObj(req.in, "tags"))
	if !ok {
		return nil, wsdmInvalid("at most %d tags, none starting with aws:", lcoreMaxTags)
	}
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	a, e := st.assistant(lcoreStr(req.in, "assistantId"))
	if e != nil {
		return nil, e
	}
	token := lcoreStr(req.in, "clientToken")
	if se := a.sessions[st.idem("session", a.id, token)]; se != nil {
		return map[string]any{"session": se.data(a)}, nil
	}
	name := lcoreStr(req.in, "name")
	for _, se := range a.sessions {
		if se.name == name {
			return nil, wsdmConflict("a session named %s already exists", name)
		}
	}
	if len(a.sessions) >= wsdmMaxSessions {
		// The oldest session ends to make room, as sessions expire in Wisdom.
		oldest := ""
		for id, se := range a.sessions {
			if oldest == "" || se.created.Before(a.sessions[oldest].created) {
				oldest = id
			}
		}
		delete(a.sessions, oldest)
	}
	se := &wsdmSession{
		id: uuid.NewString(), name: name, description: lcoreStr(req.in, "description"),
		tags: tags, created: time.Now().UTC(), notified: map[string]bool{},
	}
	a.sessions[se.id] = se
	st.remember("session", a.id, token, se.id)
	return map[string]any{"session": se.data(a)}, nil
}

func (st *wsdmStore) session(in map[string]any) (*wsdmAssistant, *wsdmSession, *wsdmErr) {
	a, e := st.assistant(lcoreStr(in, "assistantId"))
	if e != nil {
		return nil, nil, e
	}
	ref := lcoreStr(in, "sessionId")
	if se := a.sessions[wsdmRef(ref)]; se != nil {
		return a, se, nil
	}
	return nil, nil, wsdmNotFound("Session", ref)
}

func (s *Server) wsdmGetSession(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	a, se, e := st.session(req.in)
	if e != nil {
		return nil, e
	}
	return map[string]any{"session": se.data(a)}, nil
}

// wsdmNameFilter checks the NAME EQUALS filters of a search expression.
func wsdmNameFilter(in map[string]any) func(name string) bool {
	var want []string
	for _, f := range lcoreList(lcoreObj(in, "searchExpression"), "filters") {
		fm, _ := f.(map[string]any)
		want = append(want, lcoreStr(fm, "value"))
	}
	return func(name string) bool {
		for _, w := range want {
			if name != w {
				return false
			}
		}
		return true
	}
}

func (s *Server) wsdmSearchSessions(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	a, e := st.assistant(lcoreStr(req.in, "assistantId"))
	if e != nil {
		return nil, e
	}
	match := wsdmNameFilter(req.in)
	var ids []string
	for _, id := range wsdmSortedIDs(a.sessions, func(se *wsdmSession) string { return se.name }) {
		if match(a.sessions[id].name) {
			ids = append(ids, id)
		}
	}
	start, end, next, e := wsdmPageOf(req.in, len(ids))
	if e != nil {
		return nil, e
	}
	items := []any{}
	for _, id := range ids[start:end] {
		items = append(items, map[string]any{
			"assistantArn": wsdmArn("assistant", a.id), "assistantId": a.id,
			"sessionArn": wsdmArn("session", a.id, id), "sessionId": id,
		})
	}
	return map[string]any{"sessionSummaries": items, "nextToken": next}, nil
}

// ---- knowledge bases ----

func (kb *wsdmKB) data() map[string]any {
	out := map[string]any{
		"knowledgeBaseArn": wsdmArn("knowledge-base", kb.id), "knowledgeBaseId": kb.id, "name": kb.name,
		"knowledgeBaseType": kb.typ, "status": "ACTIVE", "tags": wsdmAnyMap(kb.tags),
		"lastContentModificationTime": wsdmEpoch(kb.modified),
	}
	if kb.description != "" {
		out["description"] = kb.description
	}
	if kb.kmsKeyID != "" {
		out["serverSideEncryptionConfiguration"] = map[string]any{"kmsKeyId": kb.kmsKeyID}
	}
	if kb.templateURI != "" {
		out["renderingConfiguration"] = map[string]any{"templateUri": kb.templateURI}
	}
	if kb.appIntegrationArn != "" {
		ai := map[string]any{"appIntegrationArn": kb.appIntegrationArn}
		if len(kb.objectFields) > 0 {
			ai["objectFields"] = c9AnyStrings(kb.objectFields)
		}
		out["sourceConfiguration"] = map[string]any{"appIntegrations": ai}
	}
	return out
}

func wsdmEpoch(t time.Time) float64 { return float64(t.UnixMilli()) / 1000 }

func (st *wsdmStore) kb(ref string) (*wsdmKB, *wsdmErr) {
	if kb := st.kbs[wsdmRef(ref)]; kb != nil {
		return kb, nil
	}
	return nil, wsdmNotFound("KnowledgeBase", ref)
}

// wsdmHTTPURL reports whether v is an absolute http or https URL with a host.
func wsdmHTTPURL(v string) bool {
	u, err := url.Parse(v)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// wsdmTemplateURI checks a rendering template: an http(s) URL whose scheme,
// host and the start of its path are literal text, so placeholders can only
// fill in the path, query or fragment.
func wsdmTemplateURI(v string) *wsdmErr {
	if v == "" {
		return nil
	}
	bad := wsdmInvalid("templateUri must be an http or https URL with a literal host; placeholders may only appear after it")
	if i := strings.Index(v, "{{"); i >= 0 {
		literal := v[:i]
		_, rest, ok := strings.Cut(literal, "://")
		if !ok || !strings.ContainsAny(rest, "/?#") || !wsdmHTTPURL(literal) {
			return bad
		}
	}
	if !wsdmHTTPURL(strings.NewReplacer("{{", "", "}}", "").Replace(v)) {
		return bad
	}
	return nil
}

// wsdmLinkOut checks an overrideLinkOutUri: an http or https URL.
func wsdmLinkOut(v string) *wsdmErr {
	if v != "" && !wsdmHTTPURL(v) {
		return wsdmInvalid("overrideLinkOutUri must be an http or https URL")
	}
	return nil
}

func (s *Server) wsdmCreateKnowledgeBase(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	key := lcoreStr(lcoreObj(req.in, "serverSideEncryptionConfiguration"), "kmsKeyId")
	if e := st.kmsValid(s, key); e != nil {
		return nil, e
	}
	tags, ok := lcoreMergeTags(nil, lcoreObj(req.in, "tags"))
	if !ok {
		return nil, wsdmInvalid("at most %d tags, none starting with aws:", lcoreMaxTags)
	}
	typ := lcoreStr(req.in, "knowledgeBaseType")
	ai := lcoreObj(lcoreObj(req.in, "sourceConfiguration"), "appIntegrations")
	arn := lcoreStr(ai, "appIntegrationArn")
	switch {
	case typ == "EXTERNAL" && arn == "":
		return nil, wsdmInvalid("an EXTERNAL knowledge base needs sourceConfiguration.appIntegrations")
	case typ != "EXTERNAL" && arn != "":
		return nil, wsdmInvalid("sourceConfiguration is only valid for EXTERNAL knowledge bases")
	case arn != "" && !strings.Contains(arn, ":app-integrations:"):
		return nil, wsdmInvalid("appIntegrationArn must be an Amazon AppIntegrations data integration ARN")
	}
	template := lcoreStr(lcoreObj(req.in, "renderingConfiguration"), "templateUri")
	if e := wsdmTemplateURI(template); e != nil {
		return nil, e
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	token := lcoreStr(req.in, "clientToken")
	if kb := st.kbs[st.idem("kb", "", token)]; kb != nil {
		return map[string]any{"knowledgeBase": kb.data()}, nil
	}
	name := lcoreStr(req.in, "name")
	for _, kb := range st.kbs {
		if kb.name == name {
			return nil, wsdmConflict("a knowledge base named %s already exists", name)
		}
	}
	if len(st.kbs) >= wsdmMaxKBs {
		return nil, wsdmQuota("at most %d knowledge bases", wsdmMaxKBs)
	}
	now := time.Now().UTC()
	kb := &wsdmKB{
		id: uuid.NewString(), name: name, typ: typ, description: lcoreStr(req.in, "description"),
		kmsKeyID: key, templateURI: template, appIntegrationArn: arn,
		objectFields: lcoreStrings(lcoreList(ai, "objectFields")), tags: tags, created: now, modified: now,
		contents: map[string]*wsdmContent{}, quick: map[string]*wsdmQuick{}, jobs: map[string]*wsdmJob{},
	}
	st.kbs[kb.id] = kb
	st.remember("kb", "", token, kb.id)
	return map[string]any{"knowledgeBase": kb.data()}, nil
}

func (s *Server) wsdmGetKnowledgeBase(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	kb, e := st.kb(lcoreStr(req.in, "knowledgeBaseId"))
	if e != nil {
		return nil, e
	}
	return map[string]any{"knowledgeBase": kb.data()}, nil
}

func (s *Server) wsdmListKnowledgeBases(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	ids := wsdmSortedIDs(st.kbs, func(kb *wsdmKB) string { return kb.name })
	start, end, next, e := wsdmPageOf(req.in, len(ids))
	if e != nil {
		return nil, e
	}
	items := []any{}
	for _, id := range ids[start:end] {
		items = append(items, st.kbs[id].data())
	}
	return map[string]any{"knowledgeBaseSummaries": items, "nextToken": next}, nil
}

func (s *Server) wsdmDeleteKnowledgeBase(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	kb, e := st.kb(lcoreStr(req.in, "knowledgeBaseId"))
	if e != nil {
		return nil, e
	}
	for _, a := range st.assistants {
		for _, as := range a.associations {
			if as.kbID == kb.id {
				return nil, wsdmConflict("knowledge base %s is associated with assistant %s", kb.id, a.id)
			}
		}
	}
	for _, c := range kb.contents {
		st.bytes -= len(c.body)
	}
	for id, u := range st.uploads {
		if u.kbID == kb.id {
			st.dropUpload(id)
		}
	}
	delete(st.kbs, kb.id)
	return map[string]any{}, nil
}

func (s *Server) wsdmUpdateTemplateURI(req wsdmReq) (map[string]any, *wsdmErr) {
	template := lcoreStr(req.in, "templateUri")
	if e := wsdmTemplateURI(template); e != nil {
		return nil, e
	}
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	kb, e := st.kb(lcoreStr(req.in, "knowledgeBaseId"))
	if e != nil {
		return nil, e
	}
	kb.templateURI = template
	return map[string]any{"knowledgeBase": kb.data()}, nil
}

func (s *Server) wsdmRemoveTemplateURI(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	kb, e := st.kb(lcoreStr(req.in, "knowledgeBaseId"))
	if e != nil {
		return nil, e
	}
	kb.templateURI = ""
	return map[string]any{}, nil
}

// ---- tags ----

// wsdmTagged finds the tag map of the resource an ARN names and a setter.
func (st *wsdmStore) wsdmTagged(arn string) (map[string]string, func(map[string]string), *wsdmErr) {
	notFound := wsdmNotFound("Resource", arn)
	prefix := "arn:aws:wisdom:" + wsdmRegion + ":" + wsdmAccount + ":"
	rest, ok := strings.CutPrefix(arn, prefix)
	if !ok {
		return nil, nil, notFound
	}
	kind, path, _ := strings.Cut(rest, "/")
	ids := strings.Split(path, "/")
	switch {
	case kind == "assistant" && len(ids) == 1:
		if a := st.assistants[ids[0]]; a != nil {
			return a.tags, func(t map[string]string) { a.tags = t }, nil
		}
	case kind == "knowledge-base" && len(ids) == 1:
		if kb := st.kbs[ids[0]]; kb != nil {
			return kb.tags, func(t map[string]string) { kb.tags = t }, nil
		}
	case kind == "session" && len(ids) == 2:
		if a := st.assistants[ids[0]]; a != nil && a.sessions[ids[1]] != nil {
			se := a.sessions[ids[1]]
			return se.tags, func(t map[string]string) { se.tags = t }, nil
		}
	case kind == "association" && len(ids) == 2:
		if a := st.assistants[ids[0]]; a != nil && a.associations[ids[1]] != nil {
			as := a.associations[ids[1]]
			return as.tags, func(t map[string]string) { as.tags = t }, nil
		}
	case kind == "content" && len(ids) == 2:
		if kb := st.kbs[ids[0]]; kb != nil && kb.contents[ids[1]] != nil {
			c := kb.contents[ids[1]]
			return c.tags, func(t map[string]string) { c.tags = t }, nil
		}
	case kind == "quick-response" && len(ids) == 2:
		if kb := st.kbs[ids[0]]; kb != nil && kb.quick[ids[1]] != nil {
			q := kb.quick[ids[1]]
			return q.tags, func(t map[string]string) { q.tags = t }, nil
		}
	}
	return nil, nil, notFound
}

func (s *Server) wsdmTagResource(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	arn := lcoreStr(req.in, "resourceArn")
	tags, set, e := st.wsdmTagged(arn)
	if e != nil {
		return nil, e
	}
	merged, ok := lcoreMergeTags(tags, lcoreObj(req.in, "tags"))
	if !ok {
		return nil, &wsdmErr{status: 400, code: "TooManyTagsException", msg: "a resource takes at most 50 tags, none starting with aws:", resID: arn}
	}
	set(merged)
	return map[string]any{}, nil
}

func (s *Server) wsdmUntagResource(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	tags, set, e := st.wsdmTagged(lcoreStr(req.in, "resourceArn"))
	if e != nil {
		return nil, e
	}
	set(lcoreDropTags(tags, lcoreStrings(lcoreList(req.in, "tagKeys"))))
	return map[string]any{}, nil
}

func (s *Server) wsdmListTags(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	tags, _, e := st.wsdmTagged(lcoreStr(req.in, "resourceArn"))
	if e != nil {
		return nil, e
	}
	return map[string]any{"tags": wsdmAnyMap(tags)}, nil
}
