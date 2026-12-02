package server

import (
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// GameLift game sessions, player sessions, game session queues and
// placements. A game session takes one server process on a compute of an
// ACTIVE fleet location (ACTIVATING -> ACTIVE; TERMINATING -> TERMINATED).
// A placement waits one step, then tries the queue's destinations in order
// until one has a free process (FULFILLED) or the queue timeout passes
// (TIMED_OUT). Player sessions are RESERVED until the player connects
// (one step later, ACTIVE) and COMPLETED when the game session ends.

type glftSession struct {
	arn, fleetID, fleetArn, location, compute, ip, dns string
	port                                               int
	m                                                  glftMachine
	spec                                               map[string]any
	max                                                int
	policy, protection, reason, token, creator         string
	created, terminated                                time.Time
	players                                            []string
}

func (gs *glftSession) live() bool { return gs.m.state == "ACTIVATING" || gs.m.state == "ACTIVE" }

type glftPlayer struct {
	id, playerID, session, data string
	m                           glftMachine
	created, terminated         time.Time
}

func (p *glftPlayer) live() bool { return p.m.state == "RESERVED" || p.m.state == "ACTIVE" }

func (st *glftStore) playerCountLocked(gs *glftSession) int {
	n := 0
	for _, id := range gs.players {
		if p := st.players[id]; p != nil && p.live() {
			n++
		}
	}
	return n
}

func (st *glftStore) sessionPayloadLocked(gs *glftSession) map[string]any {
	out := glftMerge(gs.spec, nil)
	out["GameSessionId"], out["FleetId"], out["FleetArn"] = gs.arn, gs.fleetID, gs.fleetArn
	out["CreationTime"], out["TerminationTime"] = glftEpoch(gs.created), glftEpoch(gs.terminated)
	out["CurrentPlayerSessionCount"], out["MaximumPlayerSessionCount"] = float64(st.playerCountLocked(gs)), float64(gs.max)
	out["Status"], out["IpAddress"], out["DnsName"], out["Port"] = gs.m.state, gs.ip, gs.dns, float64(gs.port)
	out["PlayerSessionCreationPolicy"], out["Location"], out["ComputeName"] = gs.policy, gs.location, gs.compute
	if gs.reason != "" {
		out["StatusReason"] = gs.reason
	}
	if gs.creator != "" {
		out["CreatorId"] = gs.creator
	}
	return out
}

func (st *glftStore) playerPayloadLocked(p *glftPlayer) map[string]any {
	gs := st.sessions[p.session]
	out := map[string]any{
		"PlayerSessionId": p.id, "PlayerId": p.playerID, "GameSessionId": p.session, "Status": p.m.state,
		"CreationTime": glftEpoch(p.created), "TerminationTime": glftEpoch(p.terminated),
	}
	if p.data != "" {
		out["PlayerData"] = p.data
	}
	if gs != nil {
		out["FleetId"], out["FleetArn"], out["IpAddress"], out["DnsName"], out["Port"] = gs.fleetID, gs.fleetArn, gs.ip, gs.dns, float64(gs.port)
	}
	return out
}

func (st *glftStore) settleSessionsLocked(now time.Time) {
	for _, id := range glftSortedKeys(st.sessions) {
		gs := st.sessions[id]
		if slices.Contains(gs.m.advance(now), "TERMINATED") {
			st.finishSessionLocked(gs, now)
		}
		if gs.m.state == "TERMINATED" && now.Sub(gs.terminated) > glftGoneTTL {
			st.dropSessionLocked(id)
		}
	}
	for _, p := range st.players {
		p.m.advance(now)
	}
}

// dropSessionLocked forgets a game session and its player sessions.
func (st *glftStore) dropSessionLocked(arn string) {
	if gs := st.sessions[arn]; gs != nil {
		for _, pid := range gs.players {
			delete(st.players, pid)
		}
	}
	delete(st.sessions, arn)
}

func (st *glftStore) finishSessionLocked(gs *glftSession, now time.Time) {
	gs.terminated = now
	for _, pid := range gs.players {
		if p := st.players[pid]; p != nil && p.live() {
			p.m.set(st, "COMPLETED")
			p.terminated = now
		}
	}
}

func (st *glftStore) terminateSessionLocked(gs *glftSession, mode string) {
	if mode == "FORCE_TERMINATE" {
		gs.m.set(st, "TERMINATED")
		gs.reason = "FORCE_TERMINATED"
		st.finishSessionLocked(gs, st.now())
		return
	}
	gs.m.set(st, "TERMINATING", "TERMINATED")
	gs.reason = "TRIGGERED_ON_PROCESS_TERMINATE"
}

type glftSessionSpec struct {
	id, token, creator string
	max                int
	spec               map[string]any
}

// newSessionLocked starts a game session on a free process of a fleet location.
func (st *glftStore) newSessionLocked(f *glftFleet, loc string, in glftSessionSpec) (*glftSession, *cborErr) {
	l := f.locs[loc]
	if f.m.state != "ACTIVE" || !glftActive(l) {
		return nil, glftErr("InvalidFleetStatusException", "fleet %s is not ACTIVE in %s", f.id, loc)
	}
	if in.max > glftMaxPlayers {
		return nil, glftBad("MaximumPlayerSessionCount can be at most %d", glftMaxPlayers)
	}
	live := 0
	for _, other := range st.sessions {
		if other.m.state != "TERMINATED" {
			live++
		}
	}
	if live >= glftMaxSessions {
		return nil, glftLimit("an account can have at most %d game sessions", glftMaxSessions)
	}
	glftEvict(st.sessions, glftMaxSessionRecords, func(gs *glftSession) (time.Time, bool) { return gs.terminated, gs.m.state == "TERMINATED" },
		st.dropSessionLocked)
	if len(st.sessions) >= glftMaxSessionRecords {
		return nil, glftLimit("at most %d game session records can be kept", glftMaxSessionRecords)
	}
	used := map[string]int{}
	for _, gs := range st.liveSessionsLocked(f, loc) {
		used[gs.compute]++
	}
	for _, h := range f.hostsLocked(loc) {
		n := used[h.name]
		if n >= f.processes() {
			continue
		}
		port := 7777 + n
		if len(f.inbound) > 0 {
			p, _ := f.inbound[0].(map[string]any)
			port = min(cborNum(p, "FromPort", 7777)+n, cborNum(p, "ToPort", 60000))
		}
		id := in.id
		if id == "" {
			id = glftNewID("gsess")
		}
		protection, _ := f.spec["NewGameSessionProtectionPolicy"].(string)
		gs := &glftSession{
			arn: "arn:aws:gamelift:" + glftRegion + "::gamesession/" + f.id + "/" + id, fleetID: f.id, fleetArn: f.arn,
			location: loc, compute: h.name, ip: h.ip, dns: h.dns, port: port, spec: in.spec, max: in.max, policy: "ACCEPT_ALL",
			protection: protection, token: in.token, creator: in.creator, created: st.now(),
		}
		if st.sessions[gs.arn] != nil {
			return nil, glftConflict("game session %s already exists", gs.arn)
		}
		gs.m.set(st, "ACTIVATING", "ACTIVE")
		st.sessions[gs.arn] = gs
		return gs, nil
	}
	return nil, glftErr("FleetCapacityExceededException", "fleet %s has no free server process in %s", f.id, loc)
}

// addPlayersLocked reserves player sessions in gs.
func (st *glftStore) addPlayersLocked(gs *glftSession, ids []string, data map[string]any) ([]*glftPlayer, *cborErr) {
	if gs.policy == "DENY_ALL" {
		return nil, glftErr("InvalidGameSessionStatusException", "game session %s doesn't accept new players", gs.arn)
	}
	if len(st.players)+len(ids) > glftMaxPlayerTotal {
		return nil, glftLimit("at most %d player sessions can be tracked", glftMaxPlayerTotal)
	}
	if st.playerCountLocked(gs)+len(ids) > gs.max {
		return nil, glftErr("GameSessionFullException", "game session %s has room for %d players", gs.arn, gs.max)
	}
	seen := map[string]bool{}
	for _, pid := range gs.players {
		if p := st.players[pid]; p != nil && p.live() {
			seen[p.playerID] = true
		}
	}
	for _, id := range ids {
		if seen[id] {
			return nil, glftBad("player %s already has a session in %s", id, gs.arn)
		}
		seen[id] = true
	}
	var out []*glftPlayer
	for _, id := range ids {
		p := &glftPlayer{id: glftNewID("psess"), playerID: id, session: gs.arn, created: st.now()}
		p.data, _ = data[id].(string)
		p.m.set(st, "RESERVED", "ACTIVE")
		st.players[p.id] = p
		gs.players = append(gs.players, p.id)
		out = append(out, p)
	}
	return out, nil
}

// fleetForLocked resolves FleetId or AliasId (exactly one when required).
func (st *glftStore) fleetForLocked(in map[string]any, required bool) (*glftFleet, *cborErr) {
	fleetID, aliasID := cborStr(in, "FleetId"), cborStr(in, "AliasId")
	switch {
	case fleetID != "" && aliasID != "":
		return nil, glftBad("give either FleetId or AliasId, not both")
	case fleetID != "":
		return st.fleetLocked(fleetID)
	case aliasID != "":
		return st.resolveAliasLocked(aliasID)
	case required:
		return nil, glftBad("FleetId or AliasId is required")
	}
	return nil, nil
}

func glftCreateGameSession(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, err := st.fleetForLocked(in, true)
	if err != nil {
		return nil, err
	}
	token := cborStr(in, "IdempotencyToken")
	if token != "" {
		for _, gs := range st.sessions {
			if gs.token != token {
				continue
			}
			if gs.fleetID != f.id {
				return nil, glftErr("IdempotentParameterMismatchException", "IdempotencyToken %s was used for another fleet", token)
			}
			return map[string]any{"GameSession": st.sessionPayloadLocked(gs)}, nil
		}
	}
	loc, err := f.locLocked(cborStr(in, "Location"))
	if err != nil {
		return nil, err
	}
	creator := cborStr(in, "CreatorId")
	if limit := cborObj(f.spec, "ResourceCreationLimitPolicy"); limit != nil && creator != "" {
		perCreator, period := cborNum(limit, "NewGameSessionsPerCreator", 0), cborNum(limit, "PolicyPeriodInMinutes", 0)
		since := st.now().Add(-time.Duration(period) * time.Minute)
		n := 0
		for _, gs := range st.sessions {
			if gs.fleetID == f.id && gs.creator == creator && gs.created.After(since) {
				n++
			}
		}
		if perCreator > 0 && n >= perCreator {
			return nil, glftLimit("creator %s has started %d game sessions in the last %d minutes", creator, n, period)
		}
	}
	gs, err := st.newSessionLocked(f, loc.name, glftSessionSpec{
		id: cborStr(in, "GameSessionId"), token: token, creator: creator, max: cborNum(in, "MaximumPlayerSessionCount", 0),
		spec: glftPick(in, "Name", "GameProperties", "GameSessionData"),
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"GameSession": st.sessionPayloadLocked(gs)}, nil
}

func (st *glftStore) sessionLocked(arn string) (*glftSession, *cborErr) {
	gs := st.sessions[arn]
	if gs == nil {
		return nil, glftNotFound("game session %s was not found", arn)
	}
	return gs, nil
}

func glftUpdateGameSession(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	gs, err := st.sessionLocked(cborStr(in, "GameSessionId"))
	if err != nil {
		return nil, err
	}
	if gs.m.state != "ACTIVE" {
		return nil, glftErr("InvalidGameSessionStatusException", "game session %s is %s", gs.arn, gs.m.state)
	}
	if n, ok := glftNum(in["MaximumPlayerSessionCount"]); ok {
		if n > glftMaxPlayers {
			return nil, glftBad("MaximumPlayerSessionCount can be at most %d", glftMaxPlayers)
		}
		gs.max = n
	}
	gs.spec = glftMerge(gs.spec, in, "Name", "GameProperties")
	if v := cborStr(in, "PlayerSessionCreationPolicy"); v != "" {
		gs.policy = v
	}
	if v := cborStr(in, "ProtectionPolicy"); v != "" {
		gs.protection = v
	}
	return map[string]any{"GameSession": st.sessionPayloadLocked(gs)}, nil
}

func glftTerminateGameSession(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	gs, err := st.sessionLocked(cborStr(in, "GameSessionId"))
	if err != nil {
		return nil, err
	}
	if !gs.live() {
		return nil, glftErr("InvalidGameSessionStatusException", "game session %s is %s", gs.arn, gs.m.state)
	}
	st.terminateSessionLocked(gs, cborStr(in, "TerminationMode"))
	return map[string]any{"GameSession": st.sessionPayloadLocked(gs)}, nil
}

// matchSessionsLocked filters game sessions by fleet/alias/ID, location and status.
func (st *glftStore) matchSessionsLocked(in map[string]any) ([]*glftSession, *cborErr) {
	f, err := st.fleetForLocked(in, false)
	if err != nil {
		return nil, err
	}
	id, loc, status := cborStr(in, "GameSessionId"), cborStr(in, "Location"), cborStr(in, "StatusFilter")
	if f == nil && id == "" {
		return nil, glftBad("FleetId, AliasId or GameSessionId is required")
	}
	var out []*glftSession
	for _, gs := range st.sessions {
		if (f != nil && gs.fleetID != f.id) || (id != "" && gs.arn != id) || (loc != "" && gs.location != loc) ||
			(status != "" && gs.m.state != status) {
			continue
		}
		out = append(out, gs)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].created.Equal(out[j].created) {
			return out[i].created.Before(out[j].created)
		}
		return out[i].arn < out[j].arn
	})
	return out, nil
}

func glftDescribeGameSessions(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	matched, err := st.matchSessionsLocked(in)
	if err != nil {
		return nil, err
	}
	items := []any{}
	for _, gs := range matched {
		items = append(items, st.sessionPayloadLocked(gs))
	}
	page, next, err := glftPage(in, items)
	if err != nil {
		return nil, err
	}
	return map[string]any{"GameSessions": page, "NextToken": next}, nil
}

func glftDescribeGameSessionDetails(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	matched, err := st.matchSessionsLocked(in)
	if err != nil {
		return nil, err
	}
	items := []any{}
	for _, gs := range matched {
		items = append(items, map[string]any{"GameSession": st.sessionPayloadLocked(gs), "ProtectionPolicy": gs.protection})
	}
	page, next, err := glftPage(in, items)
	if err != nil {
		return nil, err
	}
	return map[string]any{"GameSessionDetails": page, "NextToken": next}, nil
}

// ---- search: a subset of the filter and sort expression language ----

var (
	glftSplitOr  = regexp.MustCompile(`(?i)\s+OR\s+`)
	glftSplitAnd = regexp.MustCompile(`(?i)\s+AND\s+`)
	glftTerm     = regexp.MustCompile(`^\s*([A-Za-z][A-Za-z0-9_.\-]*)\s*(<=|>=|<>|!=|=|<|>)\s*(?:'([^']*)'|"([^"]*)"|(\S+))\s*$`)
	glftSortExpr = regexp.MustCompile(`(?i)^\s*([A-Za-z][A-Za-z0-9_.\-]*)\s+(ASC|DESC)\s*$`)
)

// sessionValue returns a searchable attribute as a string and, when numeric, a number.
func (st *glftStore) sessionValueLocked(gs *glftSession, operand string) (string, float64, bool, bool) {
	switch {
	case operand == "gameSessionId":
		return gs.arn, 0, false, true
	case operand == "gameSessionName":
		name, _ := gs.spec["Name"].(string)
		return name, 0, false, true
	case operand == "maximumSessions":
		return "", float64(gs.max), true, true
	case operand == "playerSessionCount":
		return "", float64(st.playerCountLocked(gs)), true, true
	case operand == "creationTimeMillis":
		return "", float64(gs.created.UnixMilli()), true, true
	case operand == "hasAvailablePlayerSessions":
		return strconv.FormatBool(gs.policy == "ACCEPT_ALL" && st.playerCountLocked(gs) < gs.max), 0, false, true
	case strings.HasPrefix(operand, "gameSessionProperties."):
		key := strings.TrimPrefix(operand, "gameSessionProperties.")
		for _, item := range cborList(gs.spec, "GameProperties") {
			p, _ := item.(map[string]any)
			if cborStr(p, "Key") == key {
				v := cborStr(p, "Value")
				n, err := strconv.ParseFloat(v, 64)
				return v, n, err == nil, true
			}
		}
		return "", 0, false, true
	}
	return "", 0, false, false
}

type glftClause struct{ operand, op, value string }

func glftParseFilter(expr string) ([][]glftClause, *cborErr) {
	var out [][]glftClause
	terms := 0
	for _, disj := range glftSplitOr.Split(expr, -1) {
		var conj []glftClause
		for _, raw := range glftSplitAnd.Split(disj, -1) {
			m := glftTerm.FindStringSubmatch(raw)
			if m == nil {
				return nil, glftBad("FilterExpression term %q isn't supported (operand operator value, joined by AND/OR)", raw)
			}
			if terms++; terms > 20 {
				return nil, glftBad("FilterExpression can have at most 20 terms")
			}
			conj = append(conj, glftClause{operand: m[1], op: m[2], value: m[3] + m[4] + m[5]})
		}
		out = append(out, conj)
	}
	return out, nil
}

func (st *glftStore) clauseMatchesLocked(gs *glftSession, c glftClause) (bool, *cborErr) {
	s, n, numeric, ok := st.sessionValueLocked(gs, c.operand)
	if !ok {
		return false, glftBad("FilterExpression operand %s isn't supported", c.operand)
	}
	cmp := strings.Compare(s, c.value)
	if want, err := strconv.ParseFloat(c.value, 64); err == nil && numeric {
		switch {
		case n < want:
			cmp = -1
		case n > want:
			cmp = 1
		default:
			cmp = 0
		}
	}
	switch c.op {
	case "=":
		return cmp == 0, nil
	case "<>", "!=":
		return cmp != 0, nil
	case "<":
		return cmp < 0, nil
	case "<=":
		return cmp <= 0, nil
	case ">":
		return cmp > 0, nil
	}
	return cmp >= 0, nil
}

func glftSearchGameSessions(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, err := st.fleetForLocked(in, true)
	if err != nil {
		return nil, err
	}
	var filter [][]glftClause
	if expr := cborStr(in, "FilterExpression"); expr != "" {
		if filter, err = glftParseFilter(expr); err != nil {
			return nil, err
		}
	}
	loc := cborStr(in, "Location")
	var matched []*glftSession
	for _, gs := range st.sessions {
		if gs.fleetID != f.id || gs.m.state != "ACTIVE" || (loc != "" && gs.location != loc) {
			continue
		}
		ok := len(filter) == 0
		for _, conj := range filter {
			all := true
			for _, c := range conj {
				hit, err := st.clauseMatchesLocked(gs, c)
				if err != nil {
					return nil, err
				}
				all = all && hit
			}
			ok = ok || all
		}
		if ok {
			matched = append(matched, gs)
		}
	}
	sortBy, desc := "creationTimeMillis", false
	if expr := cborStr(in, "SortExpression"); expr != "" {
		m := glftSortExpr.FindStringSubmatch(expr)
		if m == nil {
			return nil, glftBad("SortExpression must be <operand> ASC|DESC")
		}
		sortBy, desc = m[1], strings.EqualFold(m[2], "DESC")
		if _, _, _, ok := st.sessionValueLocked(&glftSession{}, sortBy); !ok {
			return nil, glftBad("SortExpression operand %s isn't supported", sortBy)
		}
	}
	less := func(x, y *glftSession) bool {
		a, an, _, _ := st.sessionValueLocked(x, sortBy)
		b, bn, _, _ := st.sessionValueLocked(y, sortBy)
		if an != bn {
			return an < bn
		}
		if a != b {
			return a < b
		}
		return x.arn < y.arn
	}
	sort.Slice(matched, func(i, j int) bool {
		if desc {
			return less(matched[j], matched[i])
		}
		return less(matched[i], matched[j])
	})
	items := []any{}
	for _, gs := range matched {
		items = append(items, st.sessionPayloadLocked(gs))
	}
	page, next, err := glftPage(in, items)
	if err != nil {
		return nil, err
	}
	return map[string]any{"GameSessions": page, "NextToken": next}, nil
}

func glftGetGameSessionLogUrl(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	gs, err := st.sessionLocked(cborStr(in, "GameSessionId"))
	if err != nil {
		return nil, err
	}
	if gs.m.state != "TERMINATED" {
		return nil, glftNotFound("game session %s has no log until it ends", gs.arn)
	}
	key := strings.ReplaceAll(strings.TrimPrefix(gs.arn, "arn:aws:gamelift:"+glftRegion+"::gamesession/"), "/", "-")
	return map[string]any{"PreSignedUrl": "https://gamelift-logs.stackyard.local/" + key + ".zip?X-Amz-Expires=900&X-Amz-Signature=" + cborRandomID(32)}, nil
}

// ---- player sessions ----

func glftCreatePlayerSession(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	gs, err := st.livePlayerTargetLocked(cborStr(in, "GameSessionId"))
	if err != nil {
		return nil, err
	}
	id := cborStr(in, "PlayerId")
	added, err := st.addPlayersLocked(gs, []string{id}, map[string]any{id: in["PlayerData"]})
	if err != nil {
		return nil, err
	}
	return map[string]any{"PlayerSession": st.playerPayloadLocked(added[0])}, nil
}

func glftCreatePlayerSessions(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	gs, err := st.livePlayerTargetLocked(cborStr(in, "GameSessionId"))
	if err != nil {
		return nil, err
	}
	added, err := st.addPlayersLocked(gs, cborStrings(in, "PlayerIds"), cborObj(in, "PlayerDataMap"))
	if err != nil {
		return nil, err
	}
	items := []any{}
	for _, p := range added {
		items = append(items, st.playerPayloadLocked(p))
	}
	return map[string]any{"PlayerSessions": items}, nil
}

func (st *glftStore) livePlayerTargetLocked(arn string) (*glftSession, *cborErr) {
	gs, err := st.sessionLocked(arn)
	if err != nil {
		return nil, err
	}
	if gs.m.state != "ACTIVE" {
		return nil, glftErr("InvalidGameSessionStatusException", "game session %s is %s", gs.arn, gs.m.state)
	}
	return gs, nil
}

func glftDescribePlayerSessions(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	sessionID, playerID, psID, status := cborStr(in, "GameSessionId"), cborStr(in, "PlayerId"), cborStr(in, "PlayerSessionId"), cborStr(in, "PlayerSessionStatusFilter")
	if sessionID == "" && playerID == "" && psID == "" {
		return nil, glftBad("GameSessionId, PlayerId or PlayerSessionId is required")
	}
	var matched []*glftPlayer
	for _, p := range st.players {
		if (sessionID != "" && p.session != sessionID) || (playerID != "" && p.playerID != playerID) ||
			(psID != "" && p.id != psID) || (status != "" && p.m.state != status) {
			continue
		}
		matched = append(matched, p)
	}
	sort.Slice(matched, func(i, j int) bool {
		if !matched[i].created.Equal(matched[j].created) {
			return matched[i].created.Before(matched[j].created)
		}
		return matched[i].id < matched[j].id
	})
	items := []any{}
	for _, p := range matched {
		items = append(items, st.playerPayloadLocked(p))
	}
	page, next, err := glftPage(in, items)
	if err != nil {
		return nil, err
	}
	return map[string]any{"PlayerSessions": page, "NextToken": next}, nil
}

func glftGetPlayerConnectionDetails(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	gs, err := st.livePlayerTargetLocked(cborStr(in, "GameSessionId"))
	if err != nil {
		return nil, err
	}
	want := cborStrings(in, "PlayerIds")
	items := []any{}
	for _, pid := range gs.players {
		p := st.players[pid]
		if p == nil || !p.live() || !slices.Contains(want, p.playerID) {
			continue
		}
		items = append(items, map[string]any{"PlayerId": p.playerID,
			"Endpoints": []any{map[string]any{"IpAddress": gs.ip, "Port": float64(gs.port)}}})
	}
	return map[string]any{"GameSessionId": gs.arn, "PlayerConnectionDetails": items}, nil
}

// ---- queues ----

type glftQueue struct {
	name, arn string
	spec      map[string]any
}

func (q *glftQueue) payload() map[string]any {
	out := glftMerge(q.spec, nil)
	out["Name"], out["GameSessionQueueArn"] = q.name, q.arn
	return out
}

func (st *glftStore) queueLocked(nameOrArn string) (*glftQueue, *cborErr) {
	q := st.queues[glftTail(nameOrArn)]
	if q == nil {
		return nil, glftNotFound("game session queue %s was not found", nameOrArn)
	}
	return q, nil
}

// destinationFleetLocked resolves a queue destination (fleet or alias ARN).
func (st *glftStore) destinationFleetLocked(arn string) (*glftFleet, *cborErr) {
	if strings.Contains(arn, ":alias/") {
		return st.resolveAliasLocked(arn)
	}
	return st.fleetLocked(arn)
}

func (st *glftStore) queueSpecLocked(base, in map[string]any) (map[string]any, *cborErr) {
	spec := glftMerge(base, in, "TimeoutInSeconds", "PlayerLatencyPolicies", "Destinations", "FilterConfiguration",
		"PriorityConfiguration", "CustomEventData", "NotificationTarget", "LogConfiguration")
	dests := cborList(spec, "Destinations")
	if len(dests) > glftMaxDestinations || len(cborList(spec, "PlayerLatencyPolicies")) > 10 {
		return nil, glftLimit("a queue can have at most %d destinations and 10 latency policies", glftMaxDestinations)
	}
	for _, item := range dests {
		d, _ := item.(map[string]any)
		arn := cborStr(d, "DestinationArn")
		if strings.Contains(arn, ":alias/") {
			if _, err := st.aliasLocked(arn); err != nil {
				return nil, err
			}
		} else if _, err := st.fleetLocked(arn); err != nil {
			return nil, err
		}
	}
	if spec["TimeoutInSeconds"] == nil {
		spec["TimeoutInSeconds"] = float64(600)
	}
	return spec, nil
}

func glftCreateGameSessionQueue(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	name := cborStr(in, "Name")
	if st.queues[name] != nil {
		return nil, glftBad("game session queue %s already exists", name)
	}
	if len(st.queues) >= glftMaxQueues {
		return nil, glftLimit("an account can have at most %d queues", glftMaxQueues)
	}
	spec, err := st.queueSpecLocked(nil, in)
	if err != nil {
		return nil, err
	}
	tags, err := glftTagsIn(in)
	if err != nil {
		return nil, err
	}
	q := &glftQueue{name: name, arn: glftArn("gamesessionqueue", name), spec: spec}
	st.queues[name] = q
	st.setTagsLocked(q.arn, tags)
	return map[string]any{"GameSessionQueue": q.payload()}, nil
}

func glftUpdateGameSessionQueue(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	q, err := st.queueLocked(cborStr(in, "Name"))
	if err != nil {
		return nil, err
	}
	spec, err := st.queueSpecLocked(q.spec, in)
	if err != nil {
		return nil, err
	}
	add, remove := cborList(in, "AddLogDeliveryDestinations"), cborList(in, "RemoveLogDeliveryDestinations")
	if len(add) > 0 || len(remove) > 0 {
		gone := map[string]bool{}
		for _, d := range remove {
			gone[glftJSON(d)] = true
		}
		var dests []any
		for _, d := range append(slices.Clone(cborList(cborObj(spec, "LogConfiguration"), "DeliveryDestinations")), add...) {
			if !gone[glftJSON(d)] {
				dests = append(dests, d)
			}
		}
		if len(dests) > 3 {
			return nil, glftLimit("a queue can deliver logs to at most 3 destinations")
		}
		spec["LogConfiguration"] = map[string]any{"DeliveryDestinations": dests}
	}
	q.spec = spec
	return map[string]any{"GameSessionQueue": q.payload()}, nil
}

func glftDeleteGameSessionQueue(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	q, err := st.queueLocked(cborStr(in, "Name"))
	if err != nil {
		return nil, err
	}
	for _, c := range st.configs {
		if slices.Contains(cborStrings(c.spec, "GameSessionQueueArns"), q.arn) {
			return nil, glftBad("queue %s is used by matchmaking configuration %s", q.name, c.name)
		}
	}
	delete(st.queues, q.name)
	delete(st.tags, q.arn)
	return map[string]any{}, nil
}

func glftDescribeGameSessionQueues(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	names := cborStrings(in, "Names")
	if len(names) == 0 {
		names = glftSortedKeys(st.queues)
	}
	items := []any{}
	for _, n := range names {
		if q := st.queues[glftTail(n)]; q != nil {
			items = append(items, q.payload())
		}
	}
	page, next, err := glftPage(in, items)
	if err != nil {
		return nil, err
	}
	return map[string]any{"GameSessionQueues": page, "NextToken": next}, nil
}

// ---- placements ----

type glftPlacement struct {
	id, queue, status, session string
	spec                       map[string]any
	desired                    []any
	placed                     []any
	start, end                 time.Time
}

func (st *glftStore) placementPayloadLocked(p *glftPlacement) map[string]any {
	out := glftMerge(p.spec, nil)
	out["PlacementId"], out["GameSessionQueueName"], out["Status"] = p.id, p.queue, p.status
	out["StartTime"], out["EndTime"] = glftEpoch(p.start), glftEpoch(p.end)
	if gs := st.sessions[p.session]; gs != nil && p.status == "FULFILLED" {
		out["GameSessionId"], out["GameSessionArn"], out["GameSessionRegion"] = gs.arn, gs.arn, gs.location
		out["IpAddress"], out["DnsName"], out["Port"], out["PlacedPlayerSessions"] = gs.ip, gs.dns, float64(gs.port), p.placed
	}
	return out
}

func (st *glftStore) settlePlacementsLocked(now time.Time) {
	ids := glftSortedKeys(st.placements)
	sort.SliceStable(ids, func(i, j int) bool { return st.placements[ids[i]].start.Before(st.placements[ids[j]].start) })
	for _, id := range ids {
		p := st.placements[id]
		switch {
		case p.status != "PENDING":
			if now.Sub(p.end) > glftGoneTTL {
				delete(st.placements, id)
			}
		case now.Before(p.start.Add(st.step)):
		case st.placeLocked(p):
			p.status, p.end = "FULFILLED", now
		default:
			q := st.queues[p.queue]
			timeout := 0
			if q != nil {
				timeout = cborNum(q.spec, "TimeoutInSeconds", 600)
			}
			if q == nil || !now.Before(p.start.Add(time.Duration(timeout)*time.Second)) {
				p.status, p.end = "TIMED_OUT", now
			}
		}
	}
}

// placeLocked tries the queue's destinations in order for a free process.
func (st *glftStore) placeLocked(p *glftPlacement) bool {
	q := st.queues[p.queue]
	if q == nil {
		return false
	}
	allowed := cborStrings(cborObj(q.spec, "FilterConfiguration"), "AllowedLocations")
	order := cborStrings(cborObj(p.spec, "PriorityConfigurationOverride"), "LocationOrder")
	order = append(order, cborStrings(cborObj(q.spec, "PriorityConfiguration"), "LocationOrder")...)
	for _, item := range cborList(q.spec, "Destinations") {
		d, _ := item.(map[string]any)
		f, err := st.destinationFleetLocked(cborStr(d, "DestinationArn"))
		if err != nil {
			continue
		}
		locs := slices.Clone(f.locOrder)
		sort.SliceStable(locs, func(i, j int) bool { return glftRank(order, locs[i]) < glftRank(order, locs[j]) })
		for _, loc := range locs {
			if len(allowed) > 0 && !slices.Contains(allowed, loc) {
				continue
			}
			if len(st.players)+len(p.desired) > glftMaxPlayerTotal {
				return false
			}
			gs, err := st.newSessionLocked(f, loc, glftSessionSpec{
				max:  cborNum(p.spec, "MaximumPlayerSessionCount", 0),
				spec: glftMerge(glftPick(p.spec, "GameProperties", "GameSessionData", "MatchmakerData"), map[string]any{"Name": p.spec["GameSessionName"]}, "Name"),
			})
			if err != nil {
				continue
			}
			ids, data := []string{}, map[string]any{}
			for _, item := range p.desired {
				dp, _ := item.(map[string]any)
				ids = append(ids, cborStr(dp, "PlayerId"))
				data[cborStr(dp, "PlayerId")] = dp["PlayerData"]
			}
			added, err := st.addPlayersLocked(gs, ids, data)
			if err != nil {
				// Validated at start; never leave a half-made session behind.
				st.dropSessionLocked(gs.arn)
				continue
			}
			p.session, p.placed = gs.arn, []any{}
			for _, pl := range added {
				p.placed = append(p.placed, map[string]any{"PlayerId": pl.playerID, "PlayerSessionId": pl.id})
			}
			return true
		}
	}
	return false
}

func glftRank(order []string, loc string) int {
	if i := slices.Index(order, loc); i >= 0 {
		return i
	}
	return len(order)
}

// startPlacementLocked validates and queues a placement.
func (st *glftStore) startPlacementLocked(id, queueName string, spec map[string]any, desired []any) (*glftPlacement, *cborErr) {
	q, err := st.queueLocked(queueName)
	if err != nil {
		return nil, err
	}
	if st.placements[id] != nil {
		return nil, glftBad("placement %s already exists", id)
	}
	if len(desired) > cborNum(spec, "MaximumPlayerSessionCount", 0) {
		return nil, glftBad("more desired player sessions than MaximumPlayerSessionCount")
	}
	seen := map[string]bool{}
	for _, item := range desired {
		dp, _ := item.(map[string]any)
		pid := cborStr(dp, "PlayerId")
		if strings.TrimSpace(pid) == "" || seen[pid] {
			return nil, glftBad("desired player sessions need unique, non-empty PlayerIds")
		}
		seen[pid] = true
	}
	glftEvict(st.placements, glftMaxPlacements, func(p *glftPlacement) (time.Time, bool) { return p.end, p.status != "PENDING" },
		func(id string) { delete(st.placements, id) })
	if len(st.placements) >= glftMaxPlacements {
		return nil, glftLimit("at most %d pending placements can be tracked", glftMaxPlacements)
	}
	p := &glftPlacement{id: id, queue: q.name, status: "PENDING", spec: spec, desired: desired, start: st.now()}
	st.placements[id] = p
	return p, nil
}

func glftStartGameSessionPlacement(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	if n := cborNum(in, "MaximumPlayerSessionCount", 0); n > glftMaxPlayers {
		return nil, glftBad("MaximumPlayerSessionCount can be at most %d", glftMaxPlayers)
	}
	spec := glftPick(in, "GameProperties", "MaximumPlayerSessionCount", "GameSessionName", "PlayerLatencies",
		"GameSessionData", "PriorityConfigurationOverride")
	p, err := st.startPlacementLocked(cborStr(in, "PlacementId"), cborStr(in, "GameSessionQueueName"), spec, cborList(in, "DesiredPlayerSessions"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"GameSessionPlacement": st.placementPayloadLocked(p)}, nil
}

func (st *glftStore) placementLocked(id string) (*glftPlacement, *cborErr) {
	p := st.placements[id]
	if p == nil {
		return nil, glftNotFound("placement %s was not found", id)
	}
	return p, nil
}

func glftDescribeGameSessionPlacement(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	p, err := st.placementLocked(cborStr(in, "PlacementId"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"GameSessionPlacement": st.placementPayloadLocked(p)}, nil
}

func glftStopGameSessionPlacement(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	p, err := st.placementLocked(cborStr(in, "PlacementId"))
	if err != nil {
		return nil, err
	}
	if p.status != "PENDING" {
		return nil, glftBad("placement %s is %s", p.id, p.status)
	}
	p.status, p.end = "CANCELLED", st.now()
	return map[string]any{"GameSessionPlacement": st.placementPayloadLocked(p)}, nil
}
