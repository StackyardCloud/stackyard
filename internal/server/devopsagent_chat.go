package server

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Chats with the agent. SendMessage answers deterministically from the
// agent space and what Stackyard holds for the account (EKS clusters, Lambda
// functions, CloudWatch alarms, read with the DevOps Agent lock released).
// Both sides of the conversation are kept as the chat's messages, which
// ListPendingMessages returns, and as journal records of the chat's
// execution. A request to change something (restart, scale, roll back...)
// makes the agent ask for approval, which UpdateApprovalAction or a later
// message's approvalAction decides.

const (
	dvoaMaxChats        = 20 // per agent space, oldest dropped
	dvoaMaxMessages     = 100
	dvoaMaxChatBytes    = 128 << 10 // message text kept per chat, oldest dropped
	dvoaMaxApprovals    = 100       // per agent space, oldest dropped
	dvoaQuoteChars      = 200
	dvoaChunkChars      = 120
	dvoaMessageSeconds  = 30 // on-demand agent time billed per message
	dvoaDefaultApproval = 3600
)

type dvoaMsg struct {
	id, role string
	blocks   []any
	size     int
}

type dvoaChat struct {
	exec                             *dvoaExec // the chat's execution and journal
	userID, userType, summary, state string
	created, updated                 time.Time
	msgs                             []dvoaMsg
	bytes                            int
}

type dvoaApproval struct {
	id, chatID, tool, status string
	singleUse                bool
	created, expires         time.Time
}

func (c *dvoaChat) json() map[string]any {
	out := map[string]any{"executionId": c.exec.id, "createdAt": dvoaEpoch(c.created), "updatedAt": dvoaEpoch(c.updated), "archiveStatus": c.state}
	if c.summary != "" {
		out["summary"] = c.summary
	}
	return out
}

// addMsg keeps a message, dropping the oldest beyond the count and byte caps.
func (c *dvoaChat) addMsg(m dvoaMsg) {
	c.msgs = append(c.msgs, m)
	c.bytes += m.size
	drop := 0
	for len(c.msgs)-drop > dvoaMaxMessages || (c.bytes > dvoaMaxChatBytes && len(c.msgs)-drop > 1) {
		c.bytes -= c.msgs[drop].size
		drop++
	}
	if drop > 0 {
		c.msgs = append([]dvoaMsg(nil), c.msgs[drop:]...)
	}
}

func (s *Server) dvoaCreateChat(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, derr := st.spaceLocked(dvoaStr(in, "agentSpaceId"))
	if derr != nil {
		return nil, derr
	}
	now := st.nowLocked()
	c := &dvoaChat{exec: &dvoaExec{id: dvoaNewID(), subTask: "chat", agentType: "devops-agent", status: "WAITING", created: now, updated: now},
		userID: dvoaStr(in, "userId"), userType: dvoaStr(in, "userType"), state: "ACTIVE", created: now, updated: now}
	if c.userType == "" {
		c.userType = "IAM"
	}
	sp.chats[c.exec.id] = c
	for len(sp.chats) > dvoaMaxChats {
		oldest := ""
		for id, other := range sp.chats {
			if oldest == "" || other.created.Before(sp.chats[oldest].created) {
				oldest = id
			}
		}
		delete(sp.chats, oldest)
	}
	return map[string]any{"executionId": c.exec.id, "createdAt": dvoaEpoch(now)}, nil
}

func (st *dvoaStore) chatLocked(in map[string]any) (*dvoaSpace, *dvoaChat, *dvoaErr) {
	sp, derr := st.spaceLocked(dvoaStr(in, "agentSpaceId"))
	if derr != nil {
		return nil, nil, derr
	}
	c := sp.chats[dvoaStr(in, "executionId")]
	if c == nil {
		return nil, nil, dvoaNotFound("Chat %s was not found.", dvoaStr(in, "executionId"))
	}
	return sp, c, nil
}

func (s *Server) dvoaGetChat(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	_, c, derr := st.chatLocked(in)
	if derr != nil {
		return nil, derr
	}
	return c.json(), nil
}

func (s *Server) dvoaListChats(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, derr := st.spaceLocked(dvoaStr(in, "agentSpaceId"))
	if derr != nil {
		return nil, derr
	}
	var list []*dvoaChat
	for _, c := range sp.chats {
		if (dvoaStr(in, "userId") == "" || c.userID == dvoaStr(in, "userId")) && (dvoaStr(in, "archiveStatus") == "" || c.state == dvoaStr(in, "archiveStatus")) {
			list = append(list, c)
		}
	}
	sort.Slice(list, func(i, j int) bool { // newest first
		if !list[i].created.Equal(list[j].created) {
			return list[i].created.After(list[j].created)
		}
		return list[i].exec.id < list[j].exec.id
	})
	start, end, next, derr := dvoaPage(len(list), dvoaStr(in, "nextToken"), dvoaInt(in, "maxResults", 20))
	if derr != nil {
		return nil, derr
	}
	items := []any{}
	for _, c := range list[start:end] {
		items = append(items, c.json())
	}
	return dvoaWithNext(map[string]any{"executions": items}, next), nil
}

func (s *Server) dvoaUpdateChat(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	_, c, derr := st.chatLocked(in)
	if derr != nil {
		return nil, derr
	}
	if v := dvoaStr(in, "summary"); v != "" {
		c.summary = v
	}
	if v := dvoaStr(in, "archiveStatus"); v != "" {
		c.state = v
	}
	c.updated = st.nowLocked()
	out := c.json()
	delete(out, "createdAt")
	return out, nil
}

func (s *Server) dvoaListPendingMessages(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, c, derr := st.chatLocked(in)
	if derr != nil {
		return nil, derr
	}
	msgs := []any{}
	for _, m := range c.msgs {
		msgs = append(msgs, map[string]any{"messageId": m.id, "message": map[string]any{m.role + "Message": dvoaClone(m.blocks)}})
	}
	return map[string]any{"agentSpaceId": sp.id, "executionId": c.exec.id, "messages": msgs, "createdAt": dvoaEpoch(c.created)}, nil
}

// Approvals.

var dvoaMutatingWords = []struct{ word, tool string }{
	{"rollback", "deployment_rollback"}, {"roll back", "deployment_rollback"}, {"restart", "service_restart"},
	{"reboot", "instance_reboot"}, {"scale", "capacity_scale"}, {"terminate", "instance_terminate"}, {"delete", "resource_delete"},
}

func dvoaMutatingTool(content string) string {
	lower := strings.ToLower(content)
	for _, m := range dvoaMutatingWords {
		if strings.Contains(lower, m.word) {
			return m.tool
		}
	}
	return ""
}

// decideApprovalLocked applies an operator's decision to a pending approval.
func (st *dvoaStore) decideApprovalLocked(sp *dvoaSpace, id, action string, ttl int, singleUse bool, reason string, now time.Time) (*dvoaApproval, *dvoaErr) {
	a := sp.approvals[id]
	if a == nil {
		return nil, dvoaNotFound("Approval %s was not found.", id)
	}
	if a.status != "PENDING" {
		return nil, dvoaConflict("Approval %s is %s.", id, a.status)
	}
	a.status = action
	if action == "APPROVED" {
		if ttl == 0 {
			ttl = dvoaDefaultApproval
		}
		a.expires, a.singleUse = now.Add(time.Duration(ttl)*time.Second), singleUse
	}
	if c := sp.chats[a.chatID]; c != nil {
		c.exec.record("approval_decision", map[string]any{"approvalId": id, "tool": a.tool, "action": action, "reason": reason}, now, c.userID, c.userType)
		if action == "APPROVED" {
			c.exec.record("tool_result", map[string]any{"approvalId": id, "tool": a.tool, "result": "completed"}, now, "", "")
			if singleUse {
				a.status = "REDEEMED"
			}
		}
	}
	return a, nil
}

func (s *Server) dvoaUpdateApprovalAction(in map[string]any) (map[string]any, *dvoaErr) {
	if p := dvoaObj(in, "finalPattern"); p != nil {
		if derr := dvoaDocSize(p, "finalPattern", 64<<10); derr != nil {
			return nil, derr
		}
	}
	single, _ := dvoaBool(in, "singleUse")
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, derr := st.spaceLocked(dvoaStr(in, "agentSpaceId"))
	if derr != nil {
		return nil, derr
	}
	action := dvoaStr(in, "action")
	a, derr := st.decideApprovalLocked(sp, dvoaStr(in, "approvalId"), action, dvoaInt(in, "ttlSeconds", 0), single, dvoaStr(in, "reason"), st.nowLocked())
	if derr != nil {
		return nil, derr
	}
	out := map[string]any{"approvalId": a.id, "status": action}
	if !a.expires.IsZero() {
		out["expiresAt"] = dvoaEpoch(a.expires)
	}
	return out, nil
}

// SendMessage.

type dvoaInventory struct{ clusters, functions, alarms int }

// dvoaReadInventory counts what Stackyard holds for the account. Callers
// must not hold the DevOps Agent lock.
func (s *Server) dvoaReadInventory() dvoaInventory {
	var inv dvoaInventory
	if s.eks != nil {
		inv.clusters = len(s.eks.ListClusters())
	}
	if s.lambda != nil {
		fns, _ := s.lambda.ListFunctions(0, 0)
		inv.functions = len(fns)
	}
	if s.cloudwatch != nil {
		s.cloudwatch.mu.Lock()
		inv.alarms = len(s.cloudwatch.alarms)
		s.cloudwatch.mu.Unlock()
	}
	return inv
}

func dvoaQuote(s string) string {
	r := []rune(strings.Join(strings.Fields(s), " "))
	if len(r) > dvoaQuoteChars {
		return string(r[:dvoaQuoteChars]) + "..."
	}
	return string(r)
}

func dvoaChunks(text string) []string {
	r := []rune(text)
	var out []string
	for len(r) > dvoaChunkChars {
		out = append(out, string(r[:dvoaChunkChars]))
		r = r[dvoaChunkChars:]
	}
	return append(out, string(r))
}

func (s *Server) dvoaSendMessageEvents(in map[string]any) ([]dvoaEvent, *dvoaErr) {
	content := dvoaStr(in, "content")
	if strings.TrimSpace(content) == "" {
		return nil, dvoaValidation("content must not be empty")
	}
	assetIDs := dvoaStrings(in, "assetIds")
	approval := dvoaObj(dvoaObj(in, "context"), "approvalAction")
	st := s.devOpsAgent
	check := func() (*dvoaSpace, *dvoaChat, *dvoaErr) {
		sp, c, derr := st.chatLocked(in)
		if derr != nil {
			return nil, nil, derr
		}
		if c.state == "ARCHIVED" {
			e := dvoaConflict("Chat %s is archived.", c.exec.id)
			e.reason = "CHAT_ARCHIVED"
			return nil, nil, e
		}
		for _, id := range assetIDs {
			if sp.assets[id] == nil {
				return nil, nil, dvoaNotFound("Asset %s was not found.", id)
			}
		}
		return sp, c, nil
	}
	st.mu.Lock()
	_, _, derr := check()
	st.mu.Unlock()
	if derr != nil {
		return nil, derr
	}
	inv := s.dvoaReadInventory()

	st.mu.Lock()
	defer st.mu.Unlock()
	sp, c, derr := check() // the chat may have changed while the inventory was read
	if derr != nil {
		return nil, derr
	}
	now := st.nowLocked()
	var notes []string
	if approval != nil {
		action := dvoaStr(approval, "action")
		if action == "" {
			action = "APPROVED"
		}
		a, derr := st.decideApprovalLocked(sp, dvoaStr(approval, "approvalId"), action, 0, false, "", now)
		if derr != nil {
			return nil, derr
		}
		notes = append(notes, fmt.Sprintf("Approval %s is %s.", a.id, strings.ToLower(action)))
	}
	userMsgID := dvoaNewID()
	c.addMsg(dvoaMsg{id: userMsgID, role: "user", blocks: []any{map[string]any{"text": content}}, size: len(content)})
	c.exec.record("user_message", map[string]any{"messageId": userMsgID, "text": content}, now, c.userID, c.userType)

	open := 0
	for _, t := range sp.tasks {
		if !dvoaTerminalTask[t.status] {
			open++
		}
	}
	reply := fmt.Sprintf("You asked: %q. Agent space %s has %d associated integration(s) and %d open backlog task(s). "+
		"In account %s I can see %d EKS cluster(s), %d Lambda function(s) and %d CloudWatch alarm(s).",
		dvoaQuote(content), sp.name, len(sp.assocs), open, dvoaAccount, inv.clusters, inv.functions, inv.alarms)
	if len(assetIDs) > 0 {
		reply += " I consulted asset(s) " + strings.Join(assetIDs, ", ") + "."
	}
	for _, n := range notes {
		reply += " " + n
	}
	blocks := []any{}
	var toolUse map[string]any
	if tool := dvoaMutatingTool(content); tool != "" {
		a := &dvoaApproval{id: dvoaNewV7(), chatID: c.exec.id, tool: tool, status: "PENDING", created: now}
		sp.approvals[a.id] = a
		st.trimApprovalsLocked(sp)
		reply += fmt.Sprintf(" Running %s changes your resources, so it needs your approval: %s.", tool, a.id)
		toolUse = map[string]any{"toolUseId": a.id, "name": tool, "approvalId": a.id, "input": map[string]any{"request": dvoaQuote(content)}}
		c.exec.record("approval_request", map[string]any{"approvalId": a.id, "tool": tool}, now, "", "")
	}
	blocks = append(blocks, map[string]any{"text": reply})
	if toolUse != nil {
		blocks = append(blocks, map[string]any{"toolUse": toolUse})
	}
	replyID := dvoaNewID()
	c.addMsg(dvoaMsg{id: replyID, role: "assistant", blocks: blocks, size: len(reply)})
	c.exec.record("assistant_message", map[string]any{"messageId": replyID, "text": reply}, now, "", "")
	c.updated = now
	st.addUsageLocked("ondemand", dvoaMessageSeconds, now)
	if c.summary == "" {
		c.summary = dvoaQuote(content)
	}
	return dvoaReplyEvents(replyID, reply, toolUse, len(strings.Fields(content)), len(strings.Fields(reply))), nil
}

func (st *dvoaStore) trimApprovalsLocked(sp *dvoaSpace) {
	for len(sp.approvals) > dvoaMaxApprovals {
		oldest := ""
		for id, a := range sp.approvals {
			if oldest == "" || a.created.Before(sp.approvals[oldest].created) {
				oldest = id
			}
		}
		delete(sp.approvals, oldest)
	}
}

// dvoaReplyEvents renders a reply as the SendMessage event sequence.
func dvoaReplyEvents(responseID, reply string, toolUse map[string]any, inTokens, outTokens int) []dvoaEvent {
	seq := 0
	ev := func(kind string, payload map[string]any) dvoaEvent {
		payload["sequenceNumber"] = seq
		seq++
		return dvoaEvent{kind: kind, payload: payload}
	}
	events := []dvoaEvent{
		ev("responseCreated", map[string]any{"responseId": responseID}),
		ev("responseInProgress", map[string]any{"responseId": responseID}),
		ev("contentBlockStart", map[string]any{"index": 0, "type": "text", "id": responseID + "-0"}),
	}
	for _, chunk := range dvoaChunks(reply) {
		events = append(events, ev("contentBlockDelta", map[string]any{"index": 0, "delta": map[string]any{"textDelta": map[string]any{"text": chunk}}}))
	}
	events = append(events, ev("contentBlockStop", map[string]any{"index": 0, "type": "text", "text": reply, "last": toolUse == nil}))
	if toolUse != nil {
		raw, _ := json.Marshal(toolUse)
		events = append(events,
			ev("contentBlockStart", map[string]any{"index": 1, "type": "tool_use", "id": responseID + "-1", "parentId": responseID + "-0"}),
			ev("contentBlockDelta", map[string]any{"index": 1, "delta": map[string]any{"jsonDelta": map[string]any{"partialJson": string(raw)}}}),
			ev("contentBlockStop", map[string]any{"index": 1, "type": "tool_use", "last": true}))
	}
	events = append(events,
		ev("summary", map[string]any{"content": dvoaQuote(reply)}),
		ev("responseCompleted", map[string]any{"responseId": responseID, "usage": map[string]any{
			"inputTokens": inTokens, "outputTokens": outTokens, "totalTokens": inTokens + outTokens}}))
	return events
}
