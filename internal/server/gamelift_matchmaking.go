package server

import (
	"encoding/json"
	"math"
	"regexp"
	"slices"
	"sort"
	"time"
)

// GameLift FlexMatch: rule sets, matchmaking configurations and tickets.
//
// Tickets go QUEUED -> SEARCHING, then either into a match or TIMED_OUT
// after the configuration's RequestTimeoutSeconds. Matching is
// deterministic: tickets are taken oldest first, a seed ticket greedily
// gathers later tickets while the match still satisfies the rule set, and a
// match forms as soon as every team has its minPlayers. A match then goes
//
//	REQUIRES_ACCEPTANCE (when required) -> PLACING -> COMPLETED
//
// (STANDALONE configurations complete without a game session; WITH_QUEUE
// ones start a placement on the first queue and fail if it doesn't fulfil).
// Backfill tickets seed matches that add players to their game session.
//
// ponytail: the matcher evaluates a subset of the rule language: teams
// (name, minPlayers, maxPlayers), player attribute defaults, batchDistance
// rules and comparison rules with = or != over attributes[X]. Other rule
// types and operations are accepted by validation and don't constrain
// matches; teams' quantity is ignored.

var (
	glftRuleTypes = map[string]bool{"comparison": true, "distance": true, "collection": true, "latency": true,
		"absoluteSort": true, "distanceSort": true, "compound": true, "batchDistance": true}
	glftAttrTypes = map[string]bool{"string": true, "number": true, "string_list": true, "string_number_map": true}
	glftMeasure   = regexp.MustCompile(`attributes\[([A-Za-z0-9_\-]+)\]`)
	glftTerminal  = map[string]bool{"COMPLETED": true, "FAILED": true, "CANCELLED": true, "TIMED_OUT": true}
)

type glftRules struct {
	PlayerAttributes []struct {
		Name    string `json:"name"`
		Type    string `json:"type"`
		Default any    `json:"default"`
	} `json:"playerAttributes"`
	Teams []struct {
		Name       string `json:"name"`
		MinPlayers int    `json:"minPlayers"`
		MaxPlayers int    `json:"maxPlayers"`
	} `json:"teams"`
	Rules []struct {
		Name           string   `json:"name"`
		Type           string   `json:"type"`
		Measurements   []string `json:"measurements"`
		Operation      string   `json:"operation"`
		BatchAttribute string   `json:"batchAttribute"`
		MaxDistance    *float64 `json:"maxDistance"`
	} `json:"rules"`
}

func glftParseRuleSet(body string) (*glftRules, *cborErr) {
	var r glftRules
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		return nil, glftBad("RuleSetBody is not valid JSON: %v", err)
	}
	if len(r.Teams) == 0 || len(r.Teams) > 10 {
		return nil, glftBad("a rule set needs between 1 and 10 teams")
	}
	if len(r.Rules) > 50 || len(r.PlayerAttributes) > 50 {
		return nil, glftBad("a rule set can have at most 50 rules and 50 player attributes")
	}
	seen, total := map[string]bool{}, 0
	for _, t := range r.Teams {
		if t.Name == "" || seen["team:"+t.Name] {
			return nil, glftBad("team names must be unique and non-empty")
		}
		seen["team:"+t.Name] = true
		if t.MinPlayers < 1 || t.MaxPlayers < t.MinPlayers {
			return nil, glftBad("team %s needs 1 <= minPlayers <= maxPlayers", t.Name)
		}
		total += t.MaxPlayers
	}
	if total > glftMaxPlayers {
		return nil, glftBad("a match can have at most %d players", glftMaxPlayers)
	}
	attrs := map[string]bool{}
	for _, a := range r.PlayerAttributes {
		if a.Name == "" || attrs[a.Name] || !glftAttrTypes[a.Type] {
			return nil, glftBad("player attribute %q needs a unique name and a type of string, number, string_list or string_number_map", a.Name)
		}
		attrs[a.Name] = true
	}
	for _, rule := range r.Rules {
		if rule.Name == "" || seen["rule:"+rule.Name] || !glftRuleTypes[rule.Type] {
			return nil, glftBad("rule %q needs a unique name and a known type", rule.Name)
		}
		seen["rule:"+rule.Name] = true
		switch rule.Type {
		case "batchDistance":
			if !attrs[rule.BatchAttribute] {
				return nil, glftBad("rule %s: batchAttribute %q is not a declared player attribute", rule.Name, rule.BatchAttribute)
			}
		case "comparison":
			if rule.Operation == "" || len(rule.Measurements) == 0 {
				return nil, glftBad("rule %s: a comparison needs an operation and measurements", rule.Name)
			}
		}
	}
	return &r, nil
}

// ---- rule sets ----

type glftRuleSet struct {
	name, arn, body string
	rules           *glftRules
	created         time.Time
}

func (rs *glftRuleSet) payload() map[string]any {
	return map[string]any{"RuleSetName": rs.name, "RuleSetArn": rs.arn, "RuleSetBody": rs.body, "CreationTime": glftEpoch(rs.created)}
}

func glftValidateRuleSet(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	if _, err := glftParseRuleSet(cborStr(in, "RuleSetBody")); err != nil {
		return nil, err
	}
	return map[string]any{"Valid": true}, nil
}

func glftCreateRuleSet(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	name := cborStr(in, "Name")
	rules, err := glftParseRuleSet(cborStr(in, "RuleSetBody"))
	if err != nil {
		return nil, err
	}
	if st.ruleSets[name] != nil {
		return nil, glftBad("rule set %s already exists", name)
	}
	if len(st.ruleSets) >= glftMaxRuleSets {
		return nil, glftLimit("an account can have at most %d rule sets", glftMaxRuleSets)
	}
	tags, err := glftTagsIn(in)
	if err != nil {
		return nil, err
	}
	rs := &glftRuleSet{name: name, arn: glftArn("matchmakingruleset", name), body: cborStr(in, "RuleSetBody"), rules: rules, created: st.now()}
	st.ruleSets[name] = rs
	st.setTagsLocked(rs.arn, tags)
	return map[string]any{"RuleSet": rs.payload()}, nil
}

func glftDeleteRuleSet(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	name := glftTail(cborStr(in, "Name"))
	rs := st.ruleSets[name]
	if rs == nil {
		return nil, glftNotFound("rule set %s was not found", name)
	}
	for _, c := range st.configs {
		if c.spec["RuleSetName"] == name {
			return nil, glftBad("rule set %s is used by matchmaking configuration %s", name, c.name)
		}
	}
	delete(st.ruleSets, name)
	delete(st.tags, rs.arn)
	return map[string]any{}, nil
}

func glftDescribeRuleSets(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	names := cborStrings(in, "Names")
	items := []any{}
	if len(names) == 0 {
		for _, n := range glftSortedKeys(st.ruleSets) {
			items = append(items, st.ruleSets[n].payload())
		}
	}
	for _, n := range names {
		rs := st.ruleSets[glftTail(n)]
		if rs == nil {
			return nil, glftNotFound("rule set %s was not found", n)
		}
		items = append(items, rs.payload())
	}
	page, next, err := glftPage(in, items)
	if err != nil {
		return nil, err
	}
	return map[string]any{"RuleSets": page, "NextToken": next}, nil
}

// ---- configurations ----

type glftConfig struct {
	name, arn string
	spec      map[string]any
	created   time.Time
}

func (c *glftConfig) payload() map[string]any {
	out := glftMerge(c.spec, nil)
	out["Name"], out["ConfigurationArn"], out["CreationTime"] = c.name, c.arn, glftEpoch(c.created)
	return out
}

var glftConfigKeys = []string{"Description", "GameSessionQueueArns", "RequestTimeoutSeconds", "AcceptanceTimeoutSeconds",
	"AcceptanceRequired", "RuleSetName", "NotificationTarget", "AdditionalPlayerCount", "CustomEventData", "GameProperties",
	"GameSessionData", "BackfillMode", "FlexMatchMode"}

func (st *glftStore) configSpecLocked(base, in map[string]any) (map[string]any, *cborErr) {
	spec := glftMerge(base, in, glftConfigKeys...)
	rs := st.ruleSets[glftTail(cborStr(spec, "RuleSetName"))]
	if rs == nil {
		return nil, glftNotFound("rule set %s was not found", cborStr(spec, "RuleSetName"))
	}
	spec["RuleSetName"], spec["RuleSetArn"] = rs.name, rs.arn
	if spec["FlexMatchMode"] == nil {
		spec["FlexMatchMode"] = "WITH_QUEUE"
	}
	queues := cborStrings(spec, "GameSessionQueueArns")
	if len(queues) > 10 {
		return nil, glftLimit("a configuration can use at most 10 queues")
	}
	if spec["FlexMatchMode"] == "WITH_QUEUE" && len(queues) == 0 {
		return nil, glftBad("a WITH_QUEUE configuration needs GameSessionQueueArns")
	}
	for _, q := range queues {
		if _, err := st.queueLocked(q); err != nil {
			return nil, err
		}
	}
	if accept, _ := spec["AcceptanceRequired"].(bool); accept && spec["AcceptanceTimeoutSeconds"] == nil {
		return nil, glftBad("AcceptanceRequired needs AcceptanceTimeoutSeconds")
	}
	if spec["BackfillMode"] == nil {
		spec["BackfillMode"] = "MANUAL"
	}
	return spec, nil
}

func glftCreateConfig(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	name := cborStr(in, "Name")
	if st.configs[name] != nil {
		return nil, glftBad("matchmaking configuration %s already exists", name)
	}
	if len(st.configs) >= glftMaxConfigs {
		return nil, glftLimit("an account can have at most %d matchmaking configurations", glftMaxConfigs)
	}
	spec, err := st.configSpecLocked(nil, in)
	if err != nil {
		return nil, err
	}
	tags, err := glftTagsIn(in)
	if err != nil {
		return nil, err
	}
	c := &glftConfig{name: name, arn: glftArn("matchmakingconfiguration", name), spec: spec, created: st.now()}
	st.configs[name] = c
	st.setTagsLocked(c.arn, tags)
	return map[string]any{"Configuration": c.payload()}, nil
}

func (st *glftStore) configLocked(nameOrArn string) (*glftConfig, *cborErr) {
	c := st.configs[glftTail(nameOrArn)]
	if c == nil {
		return nil, glftNotFound("matchmaking configuration %s was not found", nameOrArn)
	}
	return c, nil
}

func glftUpdateConfig(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	c, err := st.configLocked(cborStr(in, "Name"))
	if err != nil {
		return nil, err
	}
	spec, err := st.configSpecLocked(c.spec, in)
	if err != nil {
		return nil, err
	}
	c.spec = spec
	return map[string]any{"Configuration": c.payload()}, nil
}

func glftDeleteConfig(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	c, err := st.configLocked(cborStr(in, "Name"))
	if err != nil {
		return nil, err
	}
	for _, t := range st.tickets {
		if t.config == c.name && !glftTerminal[t.status] {
			return nil, glftBad("configuration %s has active ticket %s", c.name, t.id)
		}
	}
	delete(st.configs, c.name)
	delete(st.tags, c.arn)
	return map[string]any{}, nil
}

func glftDescribeConfigs(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	names, ruleSet := cborStrings(in, "Names"), glftTail(cborStr(in, "RuleSetName"))
	if len(names) == 0 {
		names = glftSortedKeys(st.configs)
	}
	items := []any{}
	for _, n := range names {
		if c := st.configs[glftTail(n)]; c != nil && (ruleSet == "" || c.spec["RuleSetName"] == ruleSet) {
			items = append(items, c.payload())
		}
	}
	page, next, err := glftPage(in, items)
	if err != nil {
		return nil, err
	}
	return map[string]any{"Configurations": page, "NextToken": next}, nil
}

// ---- tickets ----

type glftTicket struct {
	id, config, status, reason, message string
	backfill                            string // game session ARN of a backfill ticket
	match                               string
	start, end                          time.Time
	players                             []map[string]any
	accepted                            map[string]string
	conn                                map[string]any
}

type glftMatch struct {
	id, config, backfill string
	tickets              []string
	deadline             time.Time
	placing              bool
}

func (st *glftStore) ticketPayloadLocked(t *glftTicket) map[string]any {
	players := make([]any, 0, glftMaxTicketPlayers)
	for _, p := range t.players {
		players = append(players, p)
	}
	out := map[string]any{
		"TicketId": t.id, "ConfigurationName": t.config, "ConfigurationArn": glftArn("matchmakingconfiguration", t.config),
		"Status": t.status, "StartTime": glftEpoch(t.start), "EndTime": glftEpoch(t.end), "Players": players,
	}
	if t.reason != "" {
		out["StatusReason"] = t.reason
	}
	if t.message != "" {
		out["StatusMessage"] = t.message
	}
	if t.conn != nil {
		out["GameSessionConnectionInfo"] = t.conn
	}
	return out
}

func (st *glftStore) endTicketLocked(t *glftTicket, status, reason string) {
	t.status, t.reason, t.end = status, reason, st.now()
}

// newTicketLocked validates players and stores a QUEUED ticket.
func (st *glftStore) newTicketLocked(id string, c *glftConfig, players []any, backfill string) (*glftTicket, *cborErr) {
	if id == "" {
		id = glftNewID("ticket")
	}
	if st.tickets[id] != nil {
		return nil, glftBad("ticket %s already exists", id)
	}
	if len(players) == 0 || len(players) > glftMaxTicketPlayers {
		return nil, glftBad("a ticket needs between 1 and %d players", glftMaxTicketPlayers)
	}
	glftEvict(st.tickets, glftMaxTickets, func(t *glftTicket) (time.Time, bool) { return t.end, glftTerminal[t.status] },
		func(id string) { delete(st.tickets, id) })
	if len(st.tickets) >= glftMaxTickets {
		return nil, glftLimit("at most %d matchmaking tickets can be tracked", glftMaxTickets)
	}
	rules := st.ruleSets[cborStr(c.spec, "RuleSetName")].rules
	busy := map[string]bool{}
	for _, other := range st.tickets {
		if !glftTerminal[other.status] && other.backfill == "" {
			for _, p := range other.players {
				busy[cborStr(p, "PlayerId")] = true
			}
		}
	}
	seen := map[string]bool{}
	var stored []map[string]any
	for _, item := range players {
		p, _ := item.(map[string]any)
		pid := cborStr(p, "PlayerId")
		if pid == "" || seen[pid] {
			return nil, glftBad("players need unique PlayerIds")
		}
		if busy[pid] && backfill == "" {
			return nil, glftBad("player %s is already in an active matchmaking ticket", pid)
		}
		seen[pid] = true
		if team := cborStr(p, "Team"); team != "" && glftTeamIndex(rules, team) < 0 {
			return nil, glftBad("team %s is not in rule set %s", team, cborStr(c.spec, "RuleSetName"))
		}
		stored = append(stored, glftPick(p, "PlayerId", "PlayerAttributes", "Team", "LatencyInMs"))
	}
	t := &glftTicket{id: id, config: c.name, status: "QUEUED", backfill: backfill, start: st.now(), players: stored}
	st.tickets[id] = t
	return t, nil
}

func glftStartMatchmaking(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	c, err := st.configLocked(cborStr(in, "ConfigurationName"))
	if err != nil {
		return nil, err
	}
	t, err := st.newTicketLocked(cborStr(in, "TicketId"), c, cborList(in, "Players"), "")
	if err != nil {
		return nil, err
	}
	return map[string]any{"MatchmakingTicket": st.ticketPayloadLocked(t)}, nil
}

func glftStartMatchBackfill(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	c, err := st.configLocked(cborStr(in, "ConfigurationName"))
	if err != nil {
		return nil, err
	}
	arn := cborStr(in, "GameSessionArn")
	if arn == "" {
		return nil, glftBad("GameSessionArn is required for backfill")
	}
	gs, err := st.sessionLocked(arn)
	if err != nil {
		return nil, err
	}
	if !gs.live() {
		return nil, glftErr("InvalidRequestException", "game session %s is %s", gs.arn, gs.m.state)
	}
	t, err := st.newTicketLocked(cborStr(in, "TicketId"), c, cborList(in, "Players"), gs.arn)
	if err != nil {
		return nil, err
	}
	return map[string]any{"MatchmakingTicket": st.ticketPayloadLocked(t)}, nil
}

func glftDescribeMatchmaking(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	ids := cborStrings(in, "TicketIds")
	if len(ids) > 10 {
		return nil, glftBad("at most 10 tickets can be described at once")
	}
	items := []any{}
	for _, id := range ids {
		if t := st.tickets[id]; t != nil {
			items = append(items, st.ticketPayloadLocked(t))
		}
	}
	return map[string]any{"TicketList": items}, nil
}

func (st *glftStore) ticketLocked(id string) (*glftTicket, *cborErr) {
	t := st.tickets[id]
	if t == nil {
		return nil, glftNotFound("ticket %s was not found", id)
	}
	return t, nil
}

func glftStopMatchmaking(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	t, err := st.ticketLocked(cborStr(in, "TicketId"))
	if err != nil {
		return nil, err
	}
	if glftTerminal[t.status] || t.status == "PLACING" {
		return nil, glftBad("ticket %s is %s and can't be stopped", t.id, t.status)
	}
	if m := st.matches[t.match]; m != nil {
		st.releaseMatchLocked(m, map[string]string{t.id: "CANCELLED"})
	}
	st.endTicketLocked(t, "CANCELLED", "stopped by StopMatchmaking")
	return map[string]any{}, nil
}

func glftAcceptMatch(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	t, err := st.ticketLocked(cborStr(in, "TicketId"))
	if err != nil {
		return nil, err
	}
	if t.status != "REQUIRES_ACCEPTANCE" {
		return nil, glftBad("ticket %s is %s, not REQUIRES_ACCEPTANCE", t.id, t.status)
	}
	ids := cborStrings(in, "PlayerIds")
	for _, pid := range ids {
		if !slices.ContainsFunc(t.players, func(p map[string]any) bool { return cborStr(p, "PlayerId") == pid }) {
			return nil, glftBad("player %s is not in ticket %s", pid, t.id)
		}
	}
	for _, pid := range ids {
		t.accepted[pid] = cborStr(in, "AcceptanceType")
	}
	return map[string]any{}, nil
}

// ---- matching ----

type glftCandidate struct {
	pid, team string
	attrs     map[string]any
}

func glftTeamIndex(r *glftRules, name string) int {
	for i, t := range r.Teams {
		if t.Name == name {
			return i
		}
	}
	return -1
}

// glftAttr reads a player attribute (or its declared default) as a string and number.
func glftAttr(r *glftRules, attrs map[string]any, name string) (string, float64, bool) {
	if v := cborObj(attrs, name); v != nil {
		if n, ok := v["N"].(float64); ok {
			return "", n, true
		}
		if s, ok := v["S"].(string); ok {
			return s, math.NaN(), true
		}
	}
	for _, a := range r.PlayerAttributes {
		if a.Name == name && a.Default != nil {
			switch d := a.Default.(type) {
			case float64:
				return "", d, true
			case string:
				return d, math.NaN(), true
			}
		}
	}
	return "", 0, false
}

// glftAssign places candidates on teams; it fails if a team overflows.
func glftAssign(r *glftRules, cands []glftCandidate) ([]int, bool) {
	if len(r.Teams) > 10 || len(cands) > glftMaxPlayers {
		return nil, false
	}
	nTeams, nCands := len(r.Teams), len(cands)
	if nTeams > 10 {
		nTeams = 10
	}
	if nCands > glftMaxPlayers {
		nCands = glftMaxPlayers
	}
	counts := make([]int, nTeams)
	teams := make([]int, nCands)
	for i, c := range cands {
		teams[i] = -1
		if c.team != "" {
			teams[i] = glftTeamIndex(r, c.team)
			if teams[i] < 0 {
				return nil, false
			}
			counts[teams[i]]++
		}
	}
	for i := range cands {
		if teams[i] >= 0 {
			continue
		}
		best := -1
		for ti, t := range r.Teams {
			if counts[ti] < t.MaxPlayers && (best < 0 || counts[ti] < counts[best]) {
				best = ti
			}
		}
		if best < 0 {
			return nil, false
		}
		teams[i] = best
		counts[best]++
	}
	for ti, t := range r.Teams {
		if counts[ti] > t.MaxPlayers {
			return nil, false
		}
	}
	return teams, true
}

func glftComplete(r *glftRules, teams []int) bool {
	n := len(r.Teams)
	if n > 10 {
		return false
	}
	counts := make([]int, n)
	for _, t := range teams {
		counts[t]++
	}
	for ti, t := range r.Teams {
		if counts[ti] < t.MinPlayers {
			return false
		}
	}
	return true
}

// glftRulesHold evaluates the supported rules over every candidate.
func glftRulesHold(r *glftRules, cands []glftCandidate) bool {
	for _, rule := range r.Rules {
		var attr string
		switch rule.Type {
		case "batchDistance":
			attr = rule.BatchAttribute
		case "comparison":
			if rule.Operation != "=" && rule.Operation != "!=" {
				continue
			}
			for _, m := range rule.Measurements {
				if sm := glftMeasure.FindStringSubmatch(m); sm != nil {
					attr = sm[1]
				}
			}
		}
		if attr == "" {
			continue
		}
		seen := map[string]bool{}
		lo, hi := math.Inf(1), math.Inf(-1)
		for _, c := range cands {
			s, n, ok := glftAttr(r, c.attrs, attr)
			if !ok {
				return false
			}
			key := s
			if !math.IsNaN(n) {
				lo, hi, key = math.Min(lo, n), math.Max(hi, n), glftJSON(n)
			}
			if rule.Operation == "!=" && seen[key] {
				return false
			}
			seen[key] = true
		}
		switch {
		case rule.Operation == "!=":
		case rule.Type == "batchDistance" && rule.MaxDistance != nil && len(seen) > 0 && !math.IsInf(lo, 1):
			if hi-lo > *rule.MaxDistance {
				return false
			}
		case len(seen) > 1:
			return false
		}
	}
	return true
}

func glftCandidates(group []*glftTicket) []glftCandidate {
	var out []glftCandidate
	for _, t := range group {
		for _, p := range t.players {
			out = append(out, glftCandidate{pid: cborStr(p, "PlayerId"), team: cborStr(p, "Team"), attrs: cborObj(p, "PlayerAttributes")})
		}
	}
	return out
}

// matchConfigLocked forms every match it can among a configuration's
// SEARCHING tickets, deterministically.
func (st *glftStore) matchConfigLocked(c *glftConfig, now time.Time) {
	rs := st.ruleSets[cborStr(c.spec, "RuleSetName")]
	if rs == nil {
		return
	}
	var pool []*glftTicket
	for _, t := range st.tickets {
		if t.config == c.name && t.status == "SEARCHING" {
			pool = append(pool, t)
		}
	}
	sort.Slice(pool, func(i, j int) bool {
		if (pool[i].backfill != "") != (pool[j].backfill != "") {
			return pool[i].backfill != ""
		}
		if !pool[i].start.Equal(pool[j].start) {
			return pool[i].start.Before(pool[j].start)
		}
		return pool[i].id < pool[j].id
	})
	used := map[string]bool{}
	for i, seed := range pool {
		if used[seed.id] {
			continue
		}
		group := []*glftTicket{seed}
		teams, ok := glftAssign(rs.rules, glftCandidates(group))
		if !ok || !glftRulesHold(rs.rules, glftCandidates(group)) {
			continue
		}
		for _, t := range pool[i+1 : min(len(pool), i+1+glftMatchScan)] {
			if glftComplete(rs.rules, teams) && (seed.backfill == "" || len(group) > 1) {
				break
			}
			if used[t.id] || t.backfill != "" {
				continue
			}
			cand := append(slices.Clone(group), t)
			cands := glftCandidates(cand)
			if tm, ok := glftAssign(rs.rules, cands); ok && glftRulesHold(rs.rules, cands) {
				group, teams = cand, tm
			}
		}
		if !glftComplete(rs.rules, teams) || (seed.backfill != "" && len(group) < 2) {
			continue
		}
		for _, t := range group {
			used[t.id] = true
		}
		st.formMatchLocked(c, rs.rules, group, teams, now)
	}
}

func (st *glftStore) formMatchLocked(c *glftConfig, r *glftRules, group []*glftTicket, teams []int, now time.Time) {
	m := &glftMatch{id: glftNewID("match"), config: c.name}
	k := 0
	for _, t := range group {
		m.tickets = append(m.tickets, t.id)
		if t.backfill != "" {
			m.backfill = t.backfill
		}
		var players []map[string]any
		for _, p := range t.players {
			np := glftMerge(p, nil)
			np["Team"] = r.Teams[teams[k]].Name
			k++
			players = append(players, np)
		}
		t.players, t.match = players, m.id
	}
	st.matches[m.id] = m
	if accept, _ := c.spec["AcceptanceRequired"].(bool); accept && m.backfill == "" {
		m.deadline = now.Add(time.Duration(cborNum(c.spec, "AcceptanceTimeoutSeconds", 60)) * time.Second)
		for _, t := range group {
			t.status, t.accepted = "REQUIRES_ACCEPTANCE", map[string]string{}
		}
		return
	}
	st.placeMatchLocked(m)
}

// releaseMatchLocked ends a match that didn't go ahead: tickets named in
// ends get that status, the rest search again.
func (st *glftStore) releaseMatchLocked(m *glftMatch, ends map[string]string) {
	for _, id := range m.tickets {
		t := st.tickets[id]
		if t == nil {
			continue
		}
		t.match, t.accepted = "", nil
		if status, ok := ends[id]; ok {
			st.endTicketLocked(t, status, "match was not accepted")
		} else if !glftTerminal[t.status] {
			t.status = "SEARCHING"
		}
	}
	delete(st.matches, m.id)
}

// placeMatchLocked starts game session placement for a match (or completes it).
func (st *glftStore) placeMatchLocked(m *glftMatch) {
	c := st.configs[m.config]
	tickets := st.matchTicketsLocked(m)
	if c == nil {
		st.finishMatchLocked(m, "FAILED", "matchmaking configuration was deleted", nil)
		return
	}
	if c.spec["FlexMatchMode"] == "STANDALONE" {
		st.finishMatchLocked(m, "COMPLETED", "", nil)
		return
	}
	if m.backfill != "" {
		gs := st.sessions[m.backfill]
		var ids []string
		for _, t := range tickets {
			if t.backfill == "" {
				for _, p := range t.players {
					ids = append(ids, cborStr(p, "PlayerId"))
				}
			}
		}
		if gs == nil || !gs.live() {
			st.finishMatchLocked(m, "FAILED", "the game session to backfill has ended", nil)
			return
		}
		added, err := st.addPlayersLocked(gs, ids, nil)
		if err != nil {
			st.finishMatchLocked(m, "FAILED", err.msg, nil)
			return
		}
		var placed []any
		for _, p := range added {
			placed = append(placed, map[string]any{"PlayerId": p.playerID, "PlayerSessionId": p.id})
		}
		st.finishMatchLocked(m, "COMPLETED", "", glftConn(gs, placed))
		return
	}
	var desired []any
	var teams []any
	byTeam := map[string][]any{}
	for _, t := range tickets {
		for _, p := range t.players {
			desired = append(desired, map[string]any{"PlayerId": p["PlayerId"]})
			team := cborStr(p, "Team")
			byTeam[team] = append(byTeam[team], map[string]any{"playerId": p["PlayerId"]})
		}
	}
	for _, name := range glftSortedKeys(byTeam) {
		teams = append(teams, map[string]any{"name": name, "players": byTeam[name]})
	}
	spec := glftPick(c.spec, "GameProperties", "GameSessionData")
	spec["MaximumPlayerSessionCount"] = float64(len(desired) + cborNum(c.spec, "AdditionalPlayerCount", 0))
	spec["MatchmakerData"] = glftJSON(map[string]any{"matchId": m.id, "matchmakingConfigurationArn": c.arn, "teams": teams})
	queues := cborStrings(c.spec, "GameSessionQueueArns")
	if len(queues) == 0 {
		st.finishMatchLocked(m, "FAILED", "the configuration has no game session queue", nil)
		return
	}
	if _, err := st.startPlacementLocked(m.id, glftTail(queues[0]), spec, desired); err != nil {
		st.finishMatchLocked(m, "FAILED", err.msg, nil)
		return
	}
	m.placing = true
	for _, t := range tickets {
		t.status = "PLACING"
	}
}

func glftConn(gs *glftSession, placed []any) map[string]any {
	return map[string]any{"GameSessionArn": gs.arn, "IpAddress": gs.ip, "DnsName": gs.dns, "Port": float64(gs.port),
		"MatchedPlayerSessions": placed}
}

func (st *glftStore) matchTicketsLocked(m *glftMatch) []*glftTicket {
	var out []*glftTicket
	for _, id := range m.tickets {
		if t := st.tickets[id]; t != nil {
			out = append(out, t)
		}
	}
	return out
}

// finishMatchLocked ends every ticket of a match; conn (when set) is the
// game session, and each ticket keeps only its own players' sessions.
func (st *glftStore) finishMatchLocked(m *glftMatch, status, reason string, conn map[string]any) {
	for _, t := range st.matchTicketsLocked(m) {
		if glftTerminal[t.status] {
			continue
		}
		st.endTicketLocked(t, status, reason)
		if conn != nil {
			mine := []any{}
			for _, item := range cborList(conn, "MatchedPlayerSessions") {
				ps, _ := item.(map[string]any)
				if slices.ContainsFunc(t.players, func(p map[string]any) bool { return p["PlayerId"] == ps["PlayerId"] }) {
					mine = append(mine, ps)
				}
			}
			own := glftMerge(conn, nil)
			own["MatchedPlayerSessions"] = mine
			t.conn = own
		}
	}
	delete(st.matches, m.id)
}

func (st *glftStore) settleMatchmakingLocked(now time.Time) {
	for _, id := range glftSortedKeys(st.tickets) {
		t := st.tickets[id]
		c := st.configs[t.config]
		switch {
		case glftTerminal[t.status]:
			if now.Sub(t.end) > glftGoneTTL {
				delete(st.tickets, id)
			}
		case c == nil && t.match == "":
			st.endTicketLocked(t, "FAILED", "matchmaking configuration was deleted")
		case t.status == "QUEUED" && !now.Before(t.start.Add(st.step)):
			t.status = "SEARCHING"
		}
		if t.status == "SEARCHING" && c != nil &&
			!now.Before(t.start.Add(time.Duration(cborNum(c.spec, "RequestTimeoutSeconds", 60))*time.Second)) {
			st.endTicketLocked(t, "TIMED_OUT", "no match was found before the request timeout")
		}
	}
	for _, name := range glftSortedKeys(st.configs) {
		st.matchConfigLocked(st.configs[name], now)
	}
	for _, id := range glftSortedKeys(st.matches) {
		st.progressMatchLocked(st.matches[id], now)
	}
}

func (st *glftStore) progressMatchLocked(m *glftMatch, now time.Time) {
	tickets := st.matchTicketsLocked(m)
	if m.placing {
		p := st.placements[m.id]
		switch {
		case p == nil:
			st.finishMatchLocked(m, "FAILED", "game session placement was lost", nil)
		case p.status == "FULFILLED":
			if gs := st.sessions[p.session]; gs != nil {
				st.finishMatchLocked(m, "COMPLETED", "", glftConn(gs, p.placed))
			} else {
				st.finishMatchLocked(m, "FAILED", "the placed game session has ended", nil)
			}
		case p.status != "PENDING":
			st.finishMatchLocked(m, "FAILED", "game session placement "+p.status, nil)
		}
		return
	}
	rejected, all := map[string]string{}, true
	for _, t := range tickets {
		for _, p := range t.players {
			switch t.accepted[cborStr(p, "PlayerId")] {
			case "REJECT":
				rejected[t.id] = "CANCELLED"
			case "ACCEPT":
			default:
				all = false
			}
		}
	}
	switch {
	case len(rejected) > 0:
		st.releaseMatchLocked(m, rejected)
	case all:
		st.placeMatchLocked(m)
	case !now.Before(m.deadline):
		late := map[string]string{}
		for _, t := range tickets {
			for _, p := range t.players {
				if t.accepted[cborStr(p, "PlayerId")] != "ACCEPT" {
					late[t.id] = "TIMED_OUT"
				}
			}
		}
		st.releaseMatchLocked(m, late)
	}
}
