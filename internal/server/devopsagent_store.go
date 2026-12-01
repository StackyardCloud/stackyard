package server

import (
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Bounds on everything a caller can grow.
const (
	dvoaMaxSpaces       = 20
	dvoaMaxServices     = 50
	dvoaMaxAssociations = 50 // per agent space
	dvoaMaxConnections  = 20
	dvoaMaxTags         = 50
	dvoaMaxDocBytes     = 16 << 10 // metadata documents, trigger actions
	dvoaPageDefault     = 50
)

// Async transitions, evaluated lazily against the store clock.
const (
	dvoaConnDelay  = time.Second            // CREATE/DELETE_IN_PROGRESS -> ACTIVE/gone
	dvoaStartDelay = 500 * time.Millisecond // task PENDING_START -> IN_PROGRESS
	dvoaRunTime    = 2 * time.Second        // task IN_PROGRESS -> COMPLETED
	dvoaRecDelay   = time.Second            // recommendation UPDATE_IN_PROGRESS -> PROPOSED
)

type dvoaStore struct {
	mu       sync.Mutex
	skew     time.Duration // tests move the clock forward
	spaces   map[string]*dvoaSpace
	services map[string]*dvoaService
	conns    map[string]*dvoaConn
	usage    dvoaUsage
}

type dvoaSpace struct {
	id, name, desc, locale, kms, sourceMode, token string
	prefs                                          map[string]any
	tags                                           map[string]string
	created, updated                               time.Time
	assocs                                         map[string]*dvoaAssoc
	operator                                       map[string]*dvoaAuth // by auth flow
	assets                                         map[string]*dvoaAsset
	tasks                                          map[string]*dvoaTask
	recs                                           map[string]*dvoaRec
	goals                                          map[string]*dvoaGoal
	chats                                          map[string]*dvoaChat
	triggers                                       map[string]*dvoaTrigger
	approvals                                      map[string]*dvoaApproval
}

func newDevOpsAgentStore() *dvoaStore {
	return &dvoaStore{spaces: map[string]*dvoaSpace{}, services: map[string]*dvoaService{}, conns: map[string]*dvoaConn{}}
}

func (st *dvoaStore) nowLocked() time.Time { return time.Now().UTC().Add(st.skew) }

func dvoaNewID() string { return uuid.NewString() }

// dvoaNewV7 makes the version 7 UUIDs the model asks for (approval IDs).
func dvoaNewV7() string { return uuid.Must(uuid.NewV7()).String() }

func dvoaSpaceArn(id string) string {
	return "arn:aws:aidevops:" + dvoaRegion + ":" + dvoaAccount + ":agentspace/" + id
}

func dvoaServiceArn(id string) string {
	return "arn:aws:aidevops:" + dvoaRegion + ":" + dvoaAccount + ":service/" + id
}

func dvoaConnArn(name string) string {
	return "arn:aws:aidevops:" + dvoaRegion + ":" + dvoaAccount + ":privateconnection/" + name
}

// spaceLocked returns the agent space with its async work brought up to now.
func (st *dvoaStore) spaceLocked(id string) (*dvoaSpace, *dvoaErr) {
	sp := st.spaces[id]
	if sp == nil {
		return nil, dvoaNotFound("Agent space %s was not found.", id)
	}
	st.tickLocked(sp, st.nowLocked())
	return sp, nil
}

func dvoaStringMap(in map[string]any, key string) map[string]string {
	out := map[string]string{}
	for k, v := range dvoaObj(in, key) {
		if s, ok := v.(string); ok {
			out[k] = s
		}
	}
	return out
}

func dvoaCopyTags(tags map[string]string) map[string]any {
	out := make(map[string]any, len(tags))
	for k, v := range tags {
		out[k] = v
	}
	return out
}

func dvoaSortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Agent spaces.

func (sp *dvoaSpace) json(full bool) map[string]any {
	out := map[string]any{
		"agentSpaceId": sp.id, "name": sp.name, "createdAt": dvoaISO(sp.created), "updatedAt": dvoaISO(sp.updated),
	}
	if sp.locale != "" {
		out["locale"] = sp.locale
	}
	if sp.kms != "" {
		out["kmsKeyArn"] = sp.kms
	}
	if sp.sourceMode != "" {
		out["awsSourceMode"] = sp.sourceMode
	}
	if full {
		if sp.desc != "" {
			out["description"] = sp.desc
		}
		prefs := make(map[string]any, len(sp.prefs))
		for k, v := range sp.prefs {
			prefs[k] = v
		}
		out["preferences"] = prefs
	}
	return out
}

func dvoaPrefs(in map[string]any) (map[string]any, *dvoaErr) {
	prefs := dvoaObj(in, "preferences")
	if len(prefs) > 25 {
		return nil, dvoaValidation("preferences takes at most 25 entries")
	}
	out := make(map[string]any, len(prefs))
	for k, v := range prefs {
		if len(k) > 128 {
			return nil, dvoaValidation("preference names must be at most 128 characters")
		}
		out[k] = v
	}
	return out, nil
}

func dvoaCheckTags(tags map[string]string) *dvoaErr {
	if len(tags) > dvoaMaxTags {
		return dvoaValidation("a resource can have at most %d tags", dvoaMaxTags)
	}
	for k := range tags {
		if k == "" || len(k) > 128 || strings.HasPrefix(strings.ToLower(k), "aws:") {
			return dvoaValidation("invalid tag key %q", k)
		}
	}
	return nil
}

func (s *Server) dvoaCreateAgentSpace(in map[string]any) (map[string]any, *dvoaErr) {
	prefs, derr := dvoaPrefs(in)
	if derr != nil {
		return nil, derr
	}
	tags := dvoaStringMap(in, "tags")
	if derr := dvoaCheckTags(tags); derr != nil {
		return nil, derr
	}
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	token := dvoaStr(in, "clientToken")
	for _, sp := range st.spaces {
		if token != "" && sp.token == token {
			if sp.name != dvoaStr(in, "name") {
				return nil, dvoaConflict("clientToken %s was used with a different request", token)
			}
			return map[string]any{"agentSpace": sp.json(true), "tags": dvoaCopyTags(sp.tags)}, nil
		}
	}
	if len(st.spaces) >= dvoaMaxSpaces {
		return nil, dvoaQuota("An account can have at most %d agent spaces.", dvoaMaxSpaces)
	}
	now := st.nowLocked()
	sp := &dvoaSpace{
		id: dvoaNewID(), name: dvoaStr(in, "name"), desc: dvoaStr(in, "description"), locale: dvoaStr(in, "locale"),
		kms: dvoaStr(in, "kmsKeyArn"), sourceMode: dvoaStr(in, "awsSourceMode"), token: token, prefs: prefs, tags: tags,
		created: now, updated: now, assocs: map[string]*dvoaAssoc{}, operator: map[string]*dvoaAuth{},
		assets: map[string]*dvoaAsset{}, tasks: map[string]*dvoaTask{}, recs: map[string]*dvoaRec{},
		goals: map[string]*dvoaGoal{}, chats: map[string]*dvoaChat{}, triggers: map[string]*dvoaTrigger{},
		approvals: map[string]*dvoaApproval{},
	}
	if sp.sourceMode == "" {
		sp.sourceMode = "standalone"
	}
	// Every agent space comes with its daily on-call report goal.
	g := &dvoaGoal{id: dvoaNewID(), title: "Daily on-call report", goalType: "ONCALL_REPORT", status: "ACTIVE",
		desc:       "Summarize the last day's incidents, alarms and open work for the on-call engineer.",
		objectives: "Surface unresolved incidents; list risky changes; recommend follow-ups.",
		schedule:   "DISABLED", version: 1, created: now, updated: now}
	sp.goals[g.id] = g
	st.spaces[sp.id] = sp
	return map[string]any{"agentSpace": sp.json(true), "tags": dvoaCopyTags(tags)}, nil
}

func (s *Server) dvoaGetAgentSpace(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, derr := st.spaceLocked(dvoaStr(in, "agentSpaceId"))
	if derr != nil {
		return nil, derr
	}
	return map[string]any{"agentSpace": sp.json(dvoaStr(in, "includedData") != "METADATA_ONLY"), "tags": dvoaCopyTags(sp.tags)}, nil
}

func (s *Server) dvoaListAgentSpaces(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	spaces := make([]*dvoaSpace, 0, len(st.spaces))
	for _, sp := range st.spaces {
		spaces = append(spaces, sp)
	}
	sort.Slice(spaces, func(i, j int) bool {
		if !spaces[i].created.Equal(spaces[j].created) {
			return spaces[i].created.Before(spaces[j].created)
		}
		return spaces[i].id < spaces[j].id
	})
	start, end, next, derr := dvoaPage(len(spaces), dvoaStr(in, "nextToken"), dvoaInt(in, "maxResults", dvoaPageDefault))
	if derr != nil {
		return nil, derr
	}
	full := dvoaStr(in, "includedData") == "ALL_DATA"
	items := []any{}
	for _, sp := range spaces[start:end] {
		items = append(items, sp.json(full))
	}
	return dvoaWithNext(map[string]any{"agentSpaces": items}, next), nil
}

func (s *Server) dvoaUpdateAgentSpace(in map[string]any) (map[string]any, *dvoaErr) {
	prefs, derr := dvoaPrefs(in)
	if derr != nil {
		return nil, derr
	}
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, derr := st.spaceLocked(dvoaStr(in, "agentSpaceId"))
	if derr != nil {
		return nil, derr
	}
	if v := dvoaStr(in, "name"); v != "" {
		sp.name = v
	}
	if v := dvoaStr(in, "description"); v != "" {
		sp.desc = v
	}
	if v := dvoaStr(in, "locale"); v != "" {
		sp.locale = v
	}
	if v := dvoaStr(in, "awsSourceMode"); v != "" {
		sp.sourceMode = v
	}
	if in["preferences"] != nil {
		sp.prefs = prefs
	}
	sp.updated = st.nowLocked()
	return map[string]any{"agentSpace": sp.json(true)}, nil
}

func (s *Server) dvoaDeleteAgentSpace(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	id := dvoaStr(in, "agentSpaceId")
	if st.spaces[id] == nil {
		return nil, dvoaNotFound("Agent space %s was not found.", id)
	}
	delete(st.spaces, id)
	return map[string]any{}, nil
}

// Tags: agent spaces, registered services and private connections.

func (st *dvoaStore) tagsLocked(arn string) (map[string]string, func(map[string]string), *dvoaErr) {
	prefix := "arn:aws:aidevops:" + dvoaRegion + ":" + dvoaAccount + ":"
	rest, ok := strings.CutPrefix(arn, prefix)
	kind, id, ok2 := strings.Cut(rest, "/")
	if ok && ok2 {
		switch kind {
		case "agentspace":
			if sp := st.spaces[id]; sp != nil {
				return sp.tags, func(t map[string]string) { sp.tags = t }, nil
			}
		case "service":
			if svc := st.services[id]; svc != nil {
				return svc.tags, func(t map[string]string) { svc.tags = t }, nil
			}
		case "privateconnection":
			if c := st.conns[id]; c != nil {
				return c.tags, func(t map[string]string) { c.tags = t }, nil
			}
		}
	}
	return nil, nil, dvoaNotFound("Resource %s was not found.", arn)
}

func (s *Server) dvoaListTags(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	tags, _, derr := st.tagsLocked(dvoaStr(in, "resourceArn"))
	if derr != nil {
		return nil, derr
	}
	return map[string]any{"tags": dvoaCopyTags(tags)}, nil
}

func (s *Server) dvoaTagResource(in map[string]any) (map[string]any, *dvoaErr) {
	add := dvoaStringMap(in, "tags")
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	tags, set, derr := st.tagsLocked(dvoaStr(in, "resourceArn"))
	if derr != nil {
		return nil, derr
	}
	merged := make(map[string]string, len(tags)+len(add))
	for k, v := range tags {
		merged[k] = v
	}
	for k, v := range add {
		merged[k] = v
	}
	if derr := dvoaCheckTags(merged); derr != nil {
		return nil, derr
	}
	set(merged)
	return map[string]any{}, nil
}

func (s *Server) dvoaUntagResource(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	tags, set, derr := st.tagsLocked(dvoaStr(in, "resourceArn"))
	if derr != nil {
		return nil, derr
	}
	kept := make(map[string]string, len(tags))
	for k, v := range tags {
		kept[k] = v
	}
	for _, k := range dvoaStrings(in, "tagKeys") {
		delete(kept, k)
	}
	set(kept)
	return map[string]any{}, nil
}

// Account usage: agent hours spent this calendar month, by kind.

type dvoaUsage struct {
	month   string
	seconds map[string]float64
}

var dvoaUsageLimits = []struct {
	member, kind string
	hours        int
}{
	{"monthlyAccountInvestigationHours", "investigation", 80},
	{"monthlyAccountEvaluationHours", "evaluation", 15},
	{"monthlyAccountSystemLearningHours", "learning", 30},
	{"monthlyAccountOnDemandHours", "ondemand", 50},
	{"monthlyAccountGraderHours", "grader", 10},
}

func (st *dvoaStore) addUsageLocked(kind string, seconds float64, now time.Time) {
	month := now.Format("2006-01")
	if st.usage.month != month {
		st.usage = dvoaUsage{month: month, seconds: map[string]float64{}}
	}
	st.usage.seconds[kind] += seconds
}

// usageExceededLocked reports whether this month's hours of kind are used up.
func (st *dvoaStore) usageExceededLocked(kind string, now time.Time) bool {
	if st.usage.month != now.Format("2006-01") {
		return false
	}
	for _, l := range dvoaUsageLimits {
		if l.kind == kind {
			return st.usage.seconds[kind] >= float64(l.hours)*3600
		}
	}
	return false
}

func (s *Server) dvoaGetAccountUsage(map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	now := st.nowLocked()
	for _, sp := range st.spaces {
		st.tickLocked(sp, now)
	}
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	out := map[string]any{"usagePeriodStartTime": dvoaISO(start), "usagePeriodEndTime": dvoaISO(start.AddDate(0, 1, 0))}
	current := st.usage.month == now.Format("2006-01")
	for _, l := range dvoaUsageLimits {
		used := 0.0
		if current {
			used = float64(int(st.usage.seconds[l.kind]/0.36)) / 10000 // hours, four decimals
		}
		out[l.member] = map[string]any{"limit": l.hours, "usage": used}
	}
	return out, nil
}

// tickLocked moves the space's asynchronous work up to now: backlog tasks
// start and finish (recording executions, journals and recommendations), and
// recommendations being reworked come back as proposals.
func (st *dvoaStore) tickLocked(sp *dvoaSpace, now time.Time) {
	for _, id := range dvoaSortedKeys(sp.tasks) {
		st.tickTaskLocked(sp, sp.tasks[id], now)
	}
	for _, r := range sp.recs {
		if r.status == "UPDATE_IN_PROGRESS" && now.Sub(r.updated) >= dvoaRecDelay {
			r.status = "PROPOSED"
			r.spec = r.spec + "\n\nRevised with the additional context: " + r.context
			r.updated = r.updated.Add(dvoaRecDelay)
			r.version++
			r.snapshotLocked()
		}
	}
	for _, a := range sp.approvals {
		if a.status == "APPROVED" && !a.expires.IsZero() && now.After(a.expires) {
			a.status = "REVOKED"
		}
	}
}
