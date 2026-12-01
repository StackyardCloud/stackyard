package server

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Backlog tasks run asynchronously: PENDING_START -> IN_PROGRESS (an
// execution starts and writes journal records) -> COMPLETED, when
// investigations and evaluations leave a recommendation behind. Goals
// schedule evaluation tasks; recommendations keep their recent versions.
// Triggers start agent work on a schedule.

const (
	dvoaMaxTasks       = 200 // per agent space
	dvoaMaxRecs        = 200 // per agent space, oldest dropped
	dvoaMaxRecVersions = 10
	dvoaMaxJournal     = 200       // records per execution, oldest dropped
	dvoaMaxJournalSize = 128 << 10 // bytes of record content per execution
	dvoaMaxTriggers    = 50        // per agent space
)

type dvoaRecord struct {
	id, typ          string
	size             int
	content          map[string]any
	userID, userType string
	created          time.Time
}

type dvoaExec struct {
	id, subTask, agentType, status string
	created, updated               time.Time
	journal                        []dvoaRecord
	seq, bytes                     int
}

// record appends a journal record, dropping the oldest beyond the cap.
func (e *dvoaExec) record(typ string, content map[string]any, now time.Time, userID, userType string) {
	e.seq++
	raw, _ := json.Marshal(content)
	e.journal = append(e.journal, dvoaRecord{id: fmt.Sprintf("%s-%06d", e.id[:8], e.seq), typ: typ, content: content,
		userID: userID, userType: userType, created: now, size: len(raw)})
	e.bytes += len(raw)
	drop := 0
	for len(e.journal)-drop > dvoaMaxJournal || (e.bytes > dvoaMaxJournalSize && len(e.journal)-drop > 1) {
		e.bytes -= e.journal[drop].size
		drop++
	}
	if drop > 0 {
		e.journal = append([]dvoaRecord(nil), e.journal[drop:]...)
	}
	e.updated = now
}

func (e *dvoaExec) json(spaceID string) map[string]any {
	return map[string]any{"agentSpaceId": spaceID, "executionId": e.id, "agentSubTask": e.subTask, "agentType": e.agentType,
		"executionStatus": e.status, "createdAt": dvoaEpoch(e.created), "updatedAt": dvoaEpoch(e.updated), "uid": e.id}
}

type dvoaTask struct {
	id, title, desc, typ, priority, status, reason, token, primary, goalID string
	ref                                                                    map[string]any
	linked                                                                 bool
	version                                                                int
	created, updated, changed                                              time.Time
	exec                                                                   *dvoaExec
}

var dvoaTerminalTask = map[string]bool{"COMPLETED": true, "FAILED": true, "TIMED_OUT": true, "CANCELED": true, "SKIPPED": true}

var dvoaPriorityRank = map[string]int{"CRITICAL": 0, "HIGH": 1, "MEDIUM": 2, "LOW": 3, "MINIMAL": 4}

func dvoaUsageKind(taskType string) string {
	switch taskType {
	case "INVESTIGATION":
		return "investigation"
	case "EVALUATION":
		return "evaluation"
	}
	return "ondemand"
}

func (t *dvoaTask) json(spaceID string) map[string]any {
	out := map[string]any{"agentSpaceId": spaceID, "taskId": t.id, "title": t.title, "taskType": t.typ, "priority": t.priority,
		"status": t.status, "version": t.version, "createdAt": dvoaISO(t.created), "updatedAt": dvoaISO(t.updated),
		"hasLinkedTasks": t.linked}
	if t.desc != "" {
		out["description"] = t.desc
	}
	if t.ref != nil {
		out["reference"] = dvoaClone(t.ref)
	}
	if t.exec != nil {
		out["executionId"] = t.exec.id
	}
	if t.primary != "" {
		out["primaryTaskId"] = t.primary
	}
	if t.reason != "" {
		out["statusReason"] = t.reason
	}
	return out
}

func (t *dvoaTask) setStatus(status, reason string, now time.Time) {
	t.status, t.reason, t.changed, t.updated = status, reason, now, now
	t.version++
}

func (t *dvoaTask) startLocked(at time.Time) {
	t.status, t.changed, t.updated = "IN_PROGRESS", at, at
	if t.exec == nil {
		t.exec = &dvoaExec{id: dvoaNewID(), subTask: strings.ToLower(t.typ), agentType: "devops-agent", created: at}
	}
	t.exec.status = "RUNNING"
	t.exec.record("task_started", map[string]any{"taskId": t.id, "title": t.title, "priority": t.priority}, at, "", "")
}

// tickTaskLocked advances one task to now.
func (st *dvoaStore) tickTaskLocked(sp *dvoaSpace, t *dvoaTask, now time.Time) {
	if t.status == "PENDING_START" && now.Sub(t.changed) >= dvoaStartDelay {
		t.startLocked(t.changed.Add(dvoaStartDelay))
	}
	if t.status == "IN_PROGRESS" && now.Sub(t.changed) >= dvoaRunTime {
		st.finishTaskLocked(sp, t, t.changed.Add(dvoaRunTime))
	}
}

// finishTaskLocked completes a task: its journal gets the agent's findings
// and investigations and evaluations propose a recommendation.
func (st *dvoaStore) finishTaskLocked(sp *dvoaSpace, t *dvoaTask, at time.Time) {
	if t.exec == nil {
		t.startLocked(at)
	}
	ran := at.Sub(t.exec.created)
	t.exec.record("investigation_step", map[string]any{"summary": fmt.Sprintf("Reviewed %d associated integrations and %d assets.", len(sp.assocs), len(sp.assets))}, at, "", "")
	t.exec.status = "STOPPED"
	t.setStatus("COMPLETED", "", at)
	t.exec.record("task_completed", map[string]any{"taskId": t.id, "status": "COMPLETED"}, at, "", "")
	st.addUsageLocked(dvoaUsageKind(t.typ), ran.Seconds(), at)
	if g := sp.goals[t.goalID]; g != nil {
		g.lastEvaluated, g.lastSuccess = at, t.id
	}
	if t.typ != "INVESTIGATION" && t.typ != "EVALUATION" && t.typ != "CODE_CHANGE_RISK_ANALYSIS" {
		return
	}
	prio := map[string]string{"CRITICAL": "HIGH", "HIGH": "HIGH", "MEDIUM": "MEDIUM"}[t.priority]
	if prio == "" {
		prio = "LOW"
	}
	r := &dvoaRec{id: "rec-" + dvoaRandHex(8), taskID: t.id, goalID: t.goalID, title: "Follow up on " + t.title,
		summary: fmt.Sprintf("The %s of %q found work to prevent a recurrence.", strings.ToLower(strings.ReplaceAll(t.typ, "_", " ")), t.title),
		spec:    fmt.Sprintf("1. Add an alarm on the signal that surfaced %q.\n2. Document the mitigation in a runbook asset.\n3. Re-run the evaluation after the change.", t.title),
		status:  "PROPOSED", priority: prio, version: 1, created: at, updated: at}
	if g := sp.goals[t.goalID]; g != nil {
		r.goalVersion = g.version
	}
	r.snapshotLocked()
	sp.recs[r.id] = r
	if len(sp.recs) > dvoaMaxRecs {
		oldest := ""
		for id, rec := range sp.recs {
			if oldest == "" || rec.created.Before(sp.recs[oldest].created) {
				oldest = id
			}
		}
		delete(sp.recs, oldest)
	}
}

func (st *dvoaStore) taskLocked(in map[string]any) (*dvoaSpace, *dvoaTask, *dvoaErr) {
	sp, derr := st.spaceLocked(dvoaStr(in, "agentSpaceId"))
	if derr != nil {
		return nil, nil, derr
	}
	t := sp.tasks[dvoaStr(in, "taskId")]
	if t == nil {
		return nil, nil, dvoaNotFound("Task %s was not found.", dvoaStr(in, "taskId"))
	}
	return sp, t, nil
}

// newTaskLocked queues a task; one that refers to the same external item
// as an open task is linked to it instead of running again.
func (st *dvoaStore) newTaskLocked(sp *dvoaSpace, typ, title, desc, priority string, ref map[string]any, now time.Time) (*dvoaTask, *dvoaErr) {
	if len(sp.tasks) >= dvoaMaxTasks {
		return nil, dvoaQuota("An agent space can hold at most %d backlog tasks.", dvoaMaxTasks)
	}
	if st.usageExceededLocked(dvoaUsageKind(typ), now) {
		return nil, dvoaQuota("This month's %s hours are used up.", dvoaUsageKind(typ))
	}
	t := &dvoaTask{id: "task-" + dvoaRandHex(8), title: title, desc: desc, typ: typ, priority: priority, ref: ref,
		status: "PENDING_START", version: 1, created: now, updated: now, changed: now}
	if ref != nil {
		for _, id := range dvoaSortedKeys(sp.tasks) {
			o := sp.tasks[id]
			if o.ref != nil && o.primary == "" && !dvoaTerminalTask[o.status] &&
				dvoaStr(o.ref, "system") == dvoaStr(ref, "system") && dvoaStr(o.ref, "referenceId") == dvoaStr(ref, "referenceId") {
				t.status, t.primary, o.linked = "LINKED", o.id, true
				break
			}
		}
	}
	sp.tasks[t.id] = t
	return t, nil
}

func (s *Server) dvoaCreateBacklogTask(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, derr := st.spaceLocked(dvoaStr(in, "agentSpaceId"))
	if derr != nil {
		return nil, derr
	}
	token := dvoaStr(in, "clientToken")
	for _, t := range sp.tasks {
		if token != "" && t.token == token {
			return map[string]any{"task": t.json(sp.id)}, nil
		}
	}
	ref := dvoaObj(in, "reference")
	if ref != nil && sp.assocs[dvoaStr(ref, "associationId")] == nil {
		return nil, dvoaNotFound("Association %s was not found.", dvoaStr(ref, "associationId"))
	}
	t, derr := st.newTaskLocked(sp, dvoaStr(in, "taskType"), dvoaStr(in, "title"), dvoaStr(in, "description"), dvoaStr(in, "priority"), ref, st.nowLocked())
	if derr != nil {
		return nil, derr
	}
	t.token = token
	return map[string]any{"task": t.json(sp.id)}, nil
}

func (s *Server) dvoaGetBacklogTask(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, t, derr := st.taskLocked(in)
	if derr != nil {
		return nil, derr
	}
	return map[string]any{"task": t.json(sp.id)}, nil
}

func dvoaOneOf(filter map[string]any, key, v string) bool {
	want := dvoaStrings(filter, key)
	return len(want) == 0 || want[0] == v
}

func (s *Server) dvoaListBacklogTasks(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, derr := st.spaceLocked(dvoaStr(in, "agentSpaceId"))
	if derr != nil {
		return nil, derr
	}
	f := dvoaObj(in, "filter")
	after, hasAfter := dvoaTimeIn(f, "createdAfter")
	before, hasBefore := dvoaTimeIn(f, "createdBefore")
	var list []*dvoaTask
	for _, t := range sp.tasks {
		if !dvoaOneOf(f, "priority", t.priority) || !dvoaOneOf(f, "status", t.status) || !dvoaOneOf(f, "taskType", t.typ) ||
			(dvoaStr(f, "primaryTaskId") != "" && t.primary != dvoaStr(f, "primaryTaskId")) ||
			(hasAfter && t.created.Before(after)) || (hasBefore && t.created.After(before)) {
			continue
		}
		list = append(list, t)
	}
	desc := dvoaStr(in, "order") != "ASC"
	byPriority := dvoaStr(in, "sortField") == "PRIORITY"
	sort.Slice(list, func(i, j int) bool {
		a, b := list[i], list[j]
		if desc {
			a, b = b, a
		}
		if byPriority && a.priority != b.priority {
			return dvoaPriorityRank[a.priority] > dvoaPriorityRank[b.priority] // DESC puts CRITICAL first
		}
		if !a.created.Equal(b.created) {
			return a.created.Before(b.created)
		}
		return a.id < b.id
	})
	start, end, next, derr := dvoaPage(len(list), dvoaStr(in, "nextToken"), dvoaInt(in, "limit", dvoaPageDefault))
	if derr != nil {
		return nil, derr
	}
	items := []any{}
	for _, t := range list[start:end] {
		items = append(items, t.json(sp.id))
	}
	return dvoaWithNext(map[string]any{"tasks": items}, next), nil
}

var dvoaExecEnd = map[string]string{"FAILED": "FAILED", "TIMED_OUT": "TIMED_OUT", "CANCELED": "CANCELED", "SKIPPED": "CANCELED"}

func (s *Server) dvoaUpdateBacklogTask(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, t, derr := st.taskLocked(in)
	if derr != nil {
		return nil, derr
	}
	to := dvoaStr(in, "taskStatus")
	if to == "" {
		return map[string]any{"task": t.json(sp.id)}, nil
	}
	if dvoaTerminalTask[t.status] {
		return nil, dvoaConflict("Task %s is %s and can't change status.", t.id, t.status)
	}
	now := st.nowLocked()
	switch {
	case to == "COMPLETED":
		st.finishTaskLocked(sp, t, now)
	case to == "IN_PROGRESS":
		t.startLocked(now)
		t.version++
	case dvoaExecEnd[to] != "":
		if t.exec != nil {
			t.exec.status = dvoaExecEnd[to]
			t.exec.record("task_stopped", map[string]any{"taskId": t.id, "status": to}, now, "", "")
		}
		t.setStatus(to, "Set by the operator.", now)
	default:
		if t.exec != nil && t.exec.status == "RUNNING" {
			t.exec.status = "WAITING"
			t.exec.updated = now
		}
		t.setStatus(to, "", now)
	}
	return map[string]any{"task": t.json(sp.id)}, nil
}

// Executions and journals.

// execLocked finds a task execution or a chat by execution ID.
func (sp *dvoaSpace) execLocked(id string) *dvoaExec {
	for _, t := range sp.tasks {
		if t.exec != nil && t.exec.id == id {
			return t.exec
		}
	}
	if c := sp.chats[id]; c != nil {
		return c.exec
	}
	return nil
}

func (s *Server) dvoaListExecutions(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, t, derr := st.taskLocked(in)
	if derr != nil {
		return nil, derr
	}
	n := 0
	if t.exec != nil {
		n = 1
	}
	start, end, next, derr := dvoaPage(n, dvoaStr(in, "nextToken"), dvoaInt(in, "limit", dvoaPageDefault))
	if derr != nil {
		return nil, derr
	}
	items := []any{}
	if start < end {
		items = append(items, t.exec.json(sp.id))
	}
	return dvoaWithNext(map[string]any{"executions": items}, next), nil
}

func (s *Server) dvoaListJournalRecords(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, derr := st.spaceLocked(dvoaStr(in, "agentSpaceId"))
	if derr != nil {
		return nil, derr
	}
	e := sp.execLocked(dvoaStr(in, "executionId"))
	if e == nil {
		return nil, dvoaNotFound("Execution %s was not found.", dvoaStr(in, "executionId"))
	}
	var recs []dvoaRecord
	for _, r := range e.journal {
		if t := dvoaStr(in, "recordType"); t == "" || r.typ == t {
			recs = append(recs, r)
		}
	}
	if dvoaStr(in, "order") == "DESC" {
		for i, j := 0, len(recs)-1; i < j; i, j = i+1, j-1 {
			recs[i], recs[j] = recs[j], recs[i]
		}
	}
	start, end, next, derr := dvoaPage(len(recs), dvoaStr(in, "nextToken"), dvoaInt(in, "limit", dvoaPageDefault))
	if derr != nil {
		return nil, derr
	}
	items := []any{}
	for _, r := range recs[start:end] {
		item := map[string]any{"agentSpaceId": sp.id, "executionId": e.id, "recordId": r.id, "recordType": r.typ,
			"content": dvoaClone(r.content), "createdAt": dvoaEpoch(r.created)}
		if r.userID != "" {
			item["userReference"] = map[string]any{"userId": r.userID, "userType": r.userType}
		}
		items = append(items, item)
	}
	return dvoaWithNext(map[string]any{"records": items}, next), nil
}

// Goals.

type dvoaGoal struct {
	id, title, goalType, status, desc, objectives, schedule, lastTask, lastSuccess string
	version                                                                        int
	created, updated, lastEvaluated                                                time.Time
}

func (g *dvoaGoal) json(spaceID string) map[string]any {
	sched := map[string]any{"state": g.schedule}
	if g.schedule == "ENABLED" {
		sched["expression"] = "rate(1 day)"
	}
	out := map[string]any{"agentSpaceArn": dvoaSpaceArn(spaceID), "goalId": g.id, "title": g.title, "goalType": g.goalType,
		"status": g.status, "content": map[string]any{"description": g.desc, "objectives": g.objectives},
		"version": g.version, "createdAt": dvoaISO(g.created), "updatedAt": dvoaISO(g.updated), "evaluationSchedule": sched}
	if !g.lastEvaluated.IsZero() {
		out["lastEvaluatedAt"] = dvoaISO(g.lastEvaluated)
	}
	if g.lastTask != "" {
		out["lastTaskId"] = g.lastTask
	}
	if g.lastSuccess != "" {
		out["lastSuccessfulTaskId"] = g.lastSuccess
	}
	return out
}

func (s *Server) dvoaListGoals(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, derr := st.spaceLocked(dvoaStr(in, "agentSpaceId"))
	if derr != nil {
		return nil, derr
	}
	var list []*dvoaGoal
	for _, id := range dvoaSortedKeys(sp.goals) {
		g := sp.goals[id]
		if (dvoaStr(in, "status") == "" || g.status == dvoaStr(in, "status")) && (dvoaStr(in, "goalType") == "" || g.goalType == dvoaStr(in, "goalType")) {
			list = append(list, g)
		}
	}
	start, end, next, derr := dvoaPage(len(list), dvoaStr(in, "nextToken"), dvoaInt(in, "limit", dvoaPageDefault))
	if derr != nil {
		return nil, derr
	}
	items := []any{}
	for _, g := range list[start:end] {
		items = append(items, g.json(sp.id))
	}
	return dvoaWithNext(map[string]any{"goals": items}, next), nil
}

// UpdateGoal turns the goal's evaluation schedule on or off; turning it on
// queues an evaluation right away.
func (s *Server) dvoaUpdateGoal(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, derr := st.spaceLocked(dvoaStr(in, "agentSpaceId"))
	if derr != nil {
		return nil, derr
	}
	g := sp.goals[dvoaStr(in, "goalId")]
	if g == nil {
		return nil, dvoaNotFound("Goal %s was not found.", dvoaStr(in, "goalId"))
	}
	state := dvoaStr(dvoaObj(in, "evaluationSchedule"), "state")
	if state == "" {
		return map[string]any{"goal": g.json(sp.id)}, nil
	}
	now := st.nowLocked()
	if state == "ENABLED" && g.schedule != "ENABLED" {
		if last := sp.tasks[g.lastTask]; last == nil || dvoaTerminalTask[last.status] {
			t, derr := st.newTaskLocked(sp, "EVALUATION", "Evaluate goal: "+g.title, g.desc, "MEDIUM", nil, now)
			if derr != nil {
				return nil, derr
			}
			t.goalID, g.lastTask = g.id, t.id
		}
	}
	g.schedule, g.updated = state, now
	g.version++
	return map[string]any{"goal": g.json(sp.id)}, nil
}

// Recommendations.

type dvoaRec struct {
	id, taskID, goalID, title, summary, spec, status, priority, context string
	goalVersion, version                                                int
	created, updated                                                    time.Time
	history                                                             []dvoaRec
}

func (r *dvoaRec) snapshotLocked() {
	snap := *r
	snap.history = nil
	r.history = append(r.history, snap)
	if over := len(r.history) - dvoaMaxRecVersions; over > 0 {
		r.history = append([]dvoaRec(nil), r.history[over:]...)
	}
}

func (r *dvoaRec) json(spaceID string) map[string]any {
	out := map[string]any{"agentSpaceArn": dvoaSpaceArn(spaceID), "recommendationId": r.id, "taskId": r.taskID, "title": r.title,
		"content": map[string]any{"summary": r.summary, "spec": r.spec}, "status": r.status, "priority": r.priority,
		"createdAt": dvoaISO(r.created), "updatedAt": dvoaISO(r.updated), "version": r.version}
	if r.goalID != "" {
		out["goalId"], out["goalVersion"] = r.goalID, r.goalVersion
	}
	if r.context != "" {
		out["additionalContext"] = r.context
	}
	return out
}

func (st *dvoaStore) recLocked(in map[string]any) (*dvoaSpace, *dvoaRec, *dvoaErr) {
	sp, derr := st.spaceLocked(dvoaStr(in, "agentSpaceId"))
	if derr != nil {
		return nil, nil, derr
	}
	r := sp.recs[dvoaStr(in, "recommendationId")]
	if r == nil {
		return nil, nil, dvoaNotFound("Recommendation %s was not found.", dvoaStr(in, "recommendationId"))
	}
	return sp, r, nil
}

func (s *Server) dvoaGetRecommendation(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, r, derr := st.recLocked(in)
	if derr != nil {
		return nil, derr
	}
	if want := dvoaInt(in, "recommendationVersion", 0); want != 0 && want != r.version {
		for i := range r.history {
			if r.history[i].version == want {
				return map[string]any{"recommendation": r.history[i].json(sp.id)}, nil
			}
		}
		return nil, dvoaNotFound("Version %d of recommendation %s was not found.", want, r.id)
	}
	return map[string]any{"recommendation": r.json(sp.id)}, nil
}

func (s *Server) dvoaListRecommendations(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, derr := st.spaceLocked(dvoaStr(in, "agentSpaceId"))
	if derr != nil {
		return nil, derr
	}
	var list []*dvoaRec
	for _, r := range sp.recs {
		if (dvoaStr(in, "taskId") == "" || r.taskID == dvoaStr(in, "taskId")) && (dvoaStr(in, "goalId") == "" || r.goalID == dvoaStr(in, "goalId")) &&
			(dvoaStr(in, "status") == "" || r.status == dvoaStr(in, "status")) && (dvoaStr(in, "priority") == "" || r.priority == dvoaStr(in, "priority")) {
			list = append(list, r)
		}
	}
	sort.Slice(list, func(i, j int) bool {
		if !list[i].created.Equal(list[j].created) {
			return list[i].created.Before(list[j].created)
		}
		return list[i].id < list[j].id
	})
	start, end, next, derr := dvoaPage(len(list), dvoaStr(in, "nextToken"), dvoaInt(in, "limit", dvoaPageDefault))
	if derr != nil {
		return nil, derr
	}
	items := []any{}
	for _, r := range list[start:end] {
		items = append(items, r.json(sp.id))
	}
	return dvoaWithNext(map[string]any{"recommendations": items}, next), nil
}

var dvoaRecMoves = map[string]map[string]bool{
	"PROPOSED": {"ACCEPTED": true, "REJECTED": true, "CLOSED": true},
	"ACCEPTED": {"COMPLETED": true, "CLOSED": true},
}

// UpdateRecommendation moves a proposal through review, or sends it back to
// the agent with additional context (UPDATE_IN_PROGRESS -> PROPOSED).
func (s *Server) dvoaUpdateRecommendation(in map[string]any) (map[string]any, *dvoaErr) {
	to, ctx := dvoaStr(in, "status"), dvoaStr(in, "additionalContext")
	if (to == "") == (ctx == "") {
		return nil, dvoaValidation("set exactly one of status or additionalContext")
	}
	if len(ctx) > 10000 {
		return nil, dvoaValidation("additionalContext must be at most 10000 characters")
	}
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, r, derr := st.recLocked(in)
	if derr != nil {
		return nil, derr
	}
	if r.status == "UPDATE_IN_PROGRESS" {
		return nil, dvoaConflict("Recommendation %s is being updated.", r.id)
	}
	if to != "" && !dvoaRecMoves[r.status][to] {
		return nil, dvoaConflict("Recommendation %s can't move from %s to %s.", r.id, r.status, to)
	}
	if ctx != "" {
		if r.status != "PROPOSED" && r.status != "ACCEPTED" {
			return nil, dvoaConflict("Recommendation %s is %s.", r.id, r.status)
		}
		to, r.context = "UPDATE_IN_PROGRESS", ctx
	}
	r.status, r.updated = to, st.nowLocked()
	r.version++
	r.snapshotLocked()
	return map[string]any{"recommendation": r.json(sp.id)}, nil
}

// Triggers.

type dvoaTrigger struct {
	id, typ, status, token string
	cond                   map[string]any
	action                 any
	created, updated       time.Time
}

var dvoaRateExpr = regexp.MustCompile(`^rate\(\d{1,4} (minute|minutes|hour|hours|day|days)\)$`)

func dvoaCheckCron(expr string) *dvoaErr {
	body := strings.TrimSuffix(strings.TrimPrefix(expr, "cron("), ")")
	if n := len(strings.Fields(body)); n < 5 || n > 6 {
		return dvoaValidation("cron expression %q must have 5 or 6 fields", expr)
	}
	return nil
}

// dvoaCheckCondition checks a trigger's schedule.
func dvoaCheckCondition(cond map[string]any) *dvoaErr {
	sched := dvoaObj(cond, "schedule")
	if len(cond) != 1 || sched == nil {
		return dvoaValidation("condition must set schedule")
	}
	expr, spec := dvoaStr(sched, "expression"), dvoaObj(sched, "spec")
	if (expr == "") == (spec == nil) {
		return dvoaValidation("schedule must set exactly one of expression or spec")
	}
	if expr != "" {
		if strings.HasPrefix(expr, "cron(") {
			return dvoaCheckCron(expr)
		}
		if !dvoaRateExpr.MatchString(expr) {
			return dvoaValidation("expression must be rate(N unit) or cron(...)")
		}
		return nil
	}
	kind, body, derr := dvoaUnion(sched, "spec")
	if derr != nil {
		return derr
	}
	if kind == "cron" {
		return dvoaCheckCron(dvoaStr(body, "expression"))
	}
	if dvoaStr(body, "startAfter") >= dvoaStr(body, "startBefore") {
		return dvoaValidation("timeRange startAfter must be before startBefore")
	}
	if _, _, derr := dvoaUnion(body, "recurrence"); derr != nil {
		return derr
	}
	return nil
}

func dvoaCheckTriggerStatus(status string) *dvoaErr {
	if status != "ENABLED" && status != "DISABLED" {
		return dvoaValidation("status must be ENABLED or DISABLED")
	}
	return nil
}

func (t *dvoaTrigger) json(spaceID string) map[string]any {
	action := dvoaClone(t.action)
	if action == nil {
		action = map[string]any{}
	}
	return map[string]any{"triggerId": t.id, "agentSpaceId": spaceID, "type": t.typ, "condition": dvoaClone(t.cond),
		"action": action, "status": t.status, "createdAt": dvoaEpoch(t.created), "updatedAt": dvoaEpoch(t.updated)}
}

func (s *Server) dvoaCreateTrigger(in map[string]any) (map[string]any, *dvoaErr) {
	cond := dvoaObj(in, "condition")
	if derr := dvoaCheckCondition(cond); derr != nil {
		return nil, derr
	}
	if derr := dvoaDocSize(in["action"], "action", dvoaMaxDocBytes); derr != nil {
		return nil, derr
	}
	status := dvoaStr(in, "status")
	if status == "" {
		status = "ENABLED"
	}
	if derr := dvoaCheckTriggerStatus(status); derr != nil {
		return nil, derr
	}
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, derr := st.spaceLocked(dvoaStr(in, "agentSpaceId"))
	if derr != nil {
		return nil, derr
	}
	token := dvoaStr(in, "clientToken")
	for _, t := range sp.triggers {
		if token != "" && t.token == token {
			return map[string]any{"trigger": t.json(sp.id)}, nil
		}
	}
	if len(sp.triggers) >= dvoaMaxTriggers {
		return nil, dvoaQuota("An agent space can have at most %d triggers.", dvoaMaxTriggers)
	}
	now := st.nowLocked()
	t := &dvoaTrigger{id: "trigger-" + dvoaRandHex(8), typ: dvoaStr(in, "type"), status: status, token: token, cond: cond,
		action: in["action"], created: now, updated: now}
	sp.triggers[t.id] = t
	return map[string]any{"trigger": t.json(sp.id)}, nil
}

func (st *dvoaStore) triggerLocked(in map[string]any) (*dvoaSpace, *dvoaTrigger, *dvoaErr) {
	sp, derr := st.spaceLocked(dvoaStr(in, "agentSpaceId"))
	if derr != nil {
		return nil, nil, derr
	}
	t := sp.triggers[dvoaStr(in, "triggerId")]
	if t == nil {
		return nil, nil, dvoaNotFound("Trigger %s was not found.", dvoaStr(in, "triggerId"))
	}
	return sp, t, nil
}

func (s *Server) dvoaGetTrigger(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, t, derr := st.triggerLocked(in)
	if derr != nil {
		return nil, derr
	}
	return map[string]any{"trigger": t.json(sp.id)}, nil
}

func (s *Server) dvoaListTriggers(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, derr := st.spaceLocked(dvoaStr(in, "agentSpaceId"))
	if derr != nil {
		return nil, derr
	}
	var list []*dvoaTrigger
	for _, id := range dvoaSortedKeys(sp.triggers) {
		if t := sp.triggers[id]; dvoaStr(in, "status") == "" || t.status == dvoaStr(in, "status") {
			list = append(list, t)
		}
	}
	start, end, next, derr := dvoaPage(len(list), dvoaStr(in, "nextToken"), dvoaInt(in, "maxResults", dvoaPageDefault))
	if derr != nil {
		return nil, derr
	}
	items := []any{}
	for _, t := range list[start:end] {
		items = append(items, t.json(sp.id))
	}
	return dvoaWithNext(map[string]any{"items": items}, next), nil
}

func (s *Server) dvoaUpdateTrigger(in map[string]any) (map[string]any, *dvoaErr) {
	status := dvoaStr(in, "status")
	if status != "" {
		if derr := dvoaCheckTriggerStatus(status); derr != nil {
			return nil, derr
		}
	}
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, t, derr := st.triggerLocked(in)
	if derr != nil {
		return nil, derr
	}
	if status != "" && status != t.status {
		t.status, t.updated = status, st.nowLocked()
	}
	return map[string]any{"trigger": t.json(sp.id)}, nil
}

func (s *Server) dvoaDeleteTrigger(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, t, derr := st.triggerLocked(in)
	if derr != nil {
		return nil, derr
	}
	delete(sp.triggers, t.id)
	return map[string]any{}, nil
}
