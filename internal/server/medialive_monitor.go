package server

import (
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Workflow monitor: CloudWatch alarm and EventBridge rule templates in
// groups, and signal maps that discover a media workflow from an entry point
// and deploy its monitors. A deployment puts one alarm per matching template
// and resource into the Stackyard CloudWatch store (a dry run puts none);
// deleting the deployment or the signal map removes them.

var mlvMonitorHandlers = map[string]mlvHandler{
	"CreateCloudWatchAlarmTemplateGroup": (*Server).mlvCreateGroup, "GetCloudWatchAlarmTemplateGroup": (*Server).mlvGetGroup,
	"UpdateCloudWatchAlarmTemplateGroup": (*Server).mlvUpdateGroup, "DeleteCloudWatchAlarmTemplateGroup": (*Server).mlvDeleteGroup,
	"ListCloudWatchAlarmTemplateGroups":  (*Server).mlvListGroups,
	"CreateEventBridgeRuleTemplateGroup": (*Server).mlvCreateGroup, "GetEventBridgeRuleTemplateGroup": (*Server).mlvGetGroup,
	"UpdateEventBridgeRuleTemplateGroup": (*Server).mlvUpdateGroup, "DeleteEventBridgeRuleTemplateGroup": (*Server).mlvDeleteGroup,
	"ListEventBridgeRuleTemplateGroups": (*Server).mlvListGroups,
	"CreateCloudWatchAlarmTemplate":     (*Server).mlvCreateTemplate, "GetCloudWatchAlarmTemplate": (*Server).mlvGetTemplate,
	"UpdateCloudWatchAlarmTemplate": (*Server).mlvUpdateTemplate, "DeleteCloudWatchAlarmTemplate": (*Server).mlvDeleteTemplate,
	"ListCloudWatchAlarmTemplates":  (*Server).mlvListTemplates,
	"CreateEventBridgeRuleTemplate": (*Server).mlvCreateTemplate, "GetEventBridgeRuleTemplate": (*Server).mlvGetTemplate,
	"UpdateEventBridgeRuleTemplate": (*Server).mlvUpdateTemplate, "DeleteEventBridgeRuleTemplate": (*Server).mlvDeleteTemplate,
	"ListEventBridgeRuleTemplates": (*Server).mlvListTemplates,
	"CreateSignalMap":              (*Server).mlvCreateSignalMap, "GetSignalMap": (*Server).mlvGetSignalMap,
	"ListSignalMaps": (*Server).mlvListSignalMaps, "StartUpdateSignalMap": (*Server).mlvUpdateSignalMap,
	"DeleteSignalMap": (*Server).mlvDeleteSignalMap, "StartMonitorDeployment": (*Server).mlvStartDeployment,
	"StartDeleteMonitorDeployment": (*Server).mlvDeleteDeployment,
}

const mlvMaxAlarms = 200

// mlvMonitorKind maps an operation to its group and template kinds, ARN
// resource names and the signal map member listing its groups.
func mlvMonitorKind(op string) (group, template, groupRes, templateRes, mapMember string) {
	if strings.Contains(op, "CloudWatch") {
		return "cwgroup", "cwtemplate", "cloudwatch-alarm-template-group", "cloudwatch-alarm-template", "cloudWatchAlarmTemplateGroupIds"
	}
	return "ebgroup", "ebtemplate", "eventbridge-rule-template-group", "eventbridge-rule-template", "eventBridgeRuleTemplateGroupIds"
}

func mlvName(name string) *mlvErr {
	if name == "" || len(name) > 255 || strings.ContainsAny(name, " \t\r\n") {
		return mlvBad("names are 1 to 255 characters without whitespace")
	}
	return nil
}

// find resolves an identifier (ID, name or ARN) of kind.
func (st *mlvStore) find(kind, ident string) (*mlvRes, *mlvErr) {
	if r := st.items[mlvKey(kind, "", ident)]; r != nil {
		return r, nil
	}
	if r := st.byArn[ident]; r != nil && r.kind == kind {
		return r, nil
	}
	for _, r := range st.list(kind, "") {
		if rjdStr(r.doc, "name") == ident {
			return r, nil
		}
	}
	return nil, mlvNotFound("%s %s does not exist", mlvKindNames[kind], ident)
}

func (r *mlvRes) shapeMonitor() map[string]any {
	out := r.shape()
	out["createdAt"], out["modifiedAt"] = mlvTime(r.created), mlvTime(r.modified)
	return out
}

func (st *mlvStore) nameTaken(kind, name, self string) bool {
	for _, r := range st.list(kind, "") {
		if rjdStr(r.doc, "name") == name && r.id != self {
			return true
		}
	}
	return false
}

// Groups.

func (st *mlvStore) templateCount(group *mlvRes) int {
	n := 0
	tkind := map[string]string{"cwgroup": "cwtemplate", "ebgroup": "ebtemplate"}[group.kind]
	for _, t := range st.list(tkind, "") {
		if t.doc["groupId"] == group.id {
			n++
		}
	}
	return n
}

func (st *mlvStore) shapeGroup(r *mlvRes) map[string]any {
	out := r.shapeMonitor()
	out["templateCount"] = st.templateCount(r)
	return out
}

func (s *Server) mlvCreateGroup(req mlvRequest) (map[string]any, *mlvErr) {
	kind, _, res, _, _ := mlvMonitorKind(req.op)
	name := rjdStr(req.in, "name")
	if err := mlvName(name); err != nil {
		return nil, err
	}
	tags, err := mlvTagsIn(rjdMap(req.in, "tags"))
	if err != nil {
		return nil, err
	}
	st := s.mediaLive
	defer st.lock()()
	if r := st.token(req.op, rjdStr(req.in, "requestId")); r != nil {
		return st.shapeGroup(r), nil
	}
	if st.nameTaken(kind, name, "") {
		return nil, mlvConflict("a group named %s already exists", name)
	}
	id := st.newID(kind, "")
	r, err := st.add(kind, "", id, mlvArn(res+":"+id), mlvPick(req.in, "name", "description"), tags)
	if err != nil {
		return nil, err
	}
	st.remember(req.op, rjdStr(req.in, "requestId"), r)
	return st.shapeGroup(r), nil
}

func (s *Server) mlvGetGroup(req mlvRequest) (map[string]any, *mlvErr) {
	kind, _, _, _, _ := mlvMonitorKind(req.op)
	st := s.mediaLive
	defer st.lock()()
	r, err := st.find(kind, rjdStr(req.in, "Identifier"))
	if err != nil {
		return nil, err
	}
	return st.shapeGroup(r), nil
}

func (s *Server) mlvUpdateGroup(req mlvRequest) (map[string]any, *mlvErr) {
	kind, _, _, _, _ := mlvMonitorKind(req.op)
	st := s.mediaLive
	defer st.lock()()
	r, err := st.find(kind, rjdStr(req.in, "Identifier"))
	if err != nil {
		return nil, err
	}
	if err := st.replace(r, mlvMerge(r.doc, req.in, "description")); err != nil {
		return nil, err
	}
	return st.shapeGroup(r), nil
}

func (s *Server) mlvDeleteGroup(req mlvRequest) (map[string]any, *mlvErr) {
	kind, _, _, _, member := mlvMonitorKind(req.op)
	st := s.mediaLive
	defer st.lock()()
	r, err := st.find(kind, rjdStr(req.in, "Identifier"))
	if err != nil {
		return nil, err
	}
	if n := st.templateCount(r); n > 0 {
		return nil, mlvConflict("group %s still has %d templates", r.id, n)
	}
	for _, sm := range st.list("signalmap", "") {
		for _, g := range mlvStrs(sm.doc, member) {
			if g == r.id {
				return nil, mlvConflict("signal map %s uses group %s", sm.id, r.id)
			}
		}
	}
	st.drop(mlvKey(kind, "", r.id), r)
	return map[string]any{}, nil
}

// signalMapGroups returns the group IDs a signalMapIdentifier filter allows
// (nil when there is no filter).
func (st *mlvStore) signalMapGroups(in map[string]any, member string) (map[string]bool, *mlvErr) {
	ident := rjdStr(in, "SignalMapIdentifier")
	if ident == "" {
		return nil, nil
	}
	sm, err := st.find("signalmap", ident)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, g := range mlvStrs(sm.doc, member) {
		out[g] = true
	}
	return out, nil
}

func (s *Server) mlvListGroups(req mlvRequest) (map[string]any, *mlvErr) {
	kind, _, _, _, member := mlvMonitorKind(req.op)
	key := map[string]string{"cwgroup": "cloudWatchAlarmTemplateGroups", "ebgroup": "eventBridgeRuleTemplateGroups"}[kind]
	st := s.mediaLive
	defer st.lock()()
	allowed, err := st.signalMapGroups(req.in, member)
	if err != nil {
		return nil, err
	}
	var items []any
	if rjdStr(req.in, "Scope") != "aws-managed" {
		for _, r := range st.list(kind, "") {
			if allowed == nil || allowed[r.id] {
				items = append(items, st.shapeGroup(r))
			}
		}
	}
	return mlvPage(req.in, items, key)
}

// Templates.

var mlvTemplateMembers = map[string][]string{
	"cwtemplate": {"name", "description", "comparisonOperator", "datapointsToAlarm", "evaluationPeriods", "metricName",
		"period", "statistic", "targetResourceType", "threshold", "treatMissingData"},
	"ebtemplate": {"name", "description", "eventType", "eventTargets"},
}

func mlvCheckTemplate(kind string, doc map[string]any) *mlvErr {
	if err := mlvName(rjdStr(doc, "name")); err != nil {
		return err
	}
	if kind == "ebtemplate" {
		targets := rjdList(doc, "eventTargets")
		if len(targets) > 5 {
			return mlvBad("a rule template has at most five event targets")
		}
		for _, t := range targets {
			if tm, _ := t.(map[string]any); !strings.HasPrefix(rjdStr(tm, "arn"), "arn:") {
				return mlvBad("event targets are ARNs")
			}
		}
		return nil
	}
	period := rjdInt(doc, "period")
	if period != 10 && period != 30 && period%60 != 0 {
		return mlvBad("period must be 10, 30 or a multiple of 60 seconds")
	}
	if dp, ok := doc["datapointsToAlarm"]; ok && rjdInt(doc, "datapointsToAlarm") > rjdInt(doc, "evaluationPeriods") {
		return mlvBad("datapointsToAlarm (%v) can't exceed evaluationPeriods", dp)
	}
	if rjdStr(doc, "metricName") == "" {
		return mlvBad("metricName is required")
	}
	return nil
}

// markChanged flags signal maps using group whose monitors are deployed.
func (st *mlvStore) markChanged(member, group string) {
	for _, sm := range st.list("signalmap", "") {
		for _, g := range mlvStrs(sm.doc, member) {
			if g == group && sm.deployed != "" {
				sm.changed = true
			}
		}
	}
}

func (st *mlvStore) shapeTemplate(r *mlvRes) map[string]any {
	out := r.shapeMonitor()
	if r.kind == "ebtemplate" {
		out["eventTargetCount"] = len(rjdList(r.doc, "eventTargets"))
	}
	return out
}

func (s *Server) mlvCreateTemplate(req mlvRequest) (map[string]any, *mlvErr) {
	gkind, kind, _, res, member := mlvMonitorKind(req.op)
	doc := mlvPick(req.in, mlvTemplateMembers[kind]...)
	if err := mlvCheckTemplate(kind, doc); err != nil {
		return nil, err
	}
	tags, err := mlvTagsIn(rjdMap(req.in, "tags"))
	if err != nil {
		return nil, err
	}
	st := s.mediaLive
	defer st.lock()()
	if r := st.token(req.op, rjdStr(req.in, "requestId")); r != nil {
		return st.shapeTemplate(r), nil
	}
	group, err := st.find(gkind, rjdStr(req.in, "groupIdentifier"))
	if err != nil {
		return nil, err
	}
	if st.nameTaken(kind, rjdStr(doc, "name"), "") {
		return nil, mlvConflict("a template named %s already exists", rjdStr(doc, "name"))
	}
	doc["groupId"] = group.id
	id := st.newID(kind, "")
	r, err := st.add(kind, "", id, mlvArn(res+":"+id), doc, tags)
	if err != nil {
		return nil, err
	}
	st.markChanged(member, group.id)
	st.remember(req.op, rjdStr(req.in, "requestId"), r)
	return st.shapeTemplate(r), nil
}

func (s *Server) mlvGetTemplate(req mlvRequest) (map[string]any, *mlvErr) {
	_, kind, _, _, _ := mlvMonitorKind(req.op)
	st := s.mediaLive
	defer st.lock()()
	r, err := st.find(kind, rjdStr(req.in, "Identifier"))
	if err != nil {
		return nil, err
	}
	return st.shapeTemplate(r), nil
}

func (s *Server) mlvUpdateTemplate(req mlvRequest) (map[string]any, *mlvErr) {
	gkind, kind, _, _, member := mlvMonitorKind(req.op)
	st := s.mediaLive
	defer st.lock()()
	r, err := st.find(kind, rjdStr(req.in, "Identifier"))
	if err != nil {
		return nil, err
	}
	doc := mlvMerge(r.doc, req.in, mlvTemplateMembers[kind]...)
	if err := mlvCheckTemplate(kind, doc); err != nil {
		return nil, err
	}
	if st.nameTaken(kind, rjdStr(doc, "name"), r.id) {
		return nil, mlvConflict("a template named %s already exists", rjdStr(doc, "name"))
	}
	if ident := rjdStr(req.in, "groupIdentifier"); ident != "" {
		group, err := st.find(gkind, ident)
		if err != nil {
			return nil, err
		}
		doc["groupId"] = group.id
	}
	st.markChanged(member, rjdStr(r.doc, "groupId"))
	st.markChanged(member, rjdStr(doc, "groupId"))
	if err := st.replace(r, doc); err != nil {
		return nil, err
	}
	return st.shapeTemplate(r), nil
}

func (s *Server) mlvDeleteTemplate(req mlvRequest) (map[string]any, *mlvErr) {
	_, kind, _, _, member := mlvMonitorKind(req.op)
	st := s.mediaLive
	defer st.lock()()
	r, err := st.find(kind, rjdStr(req.in, "Identifier"))
	if err != nil {
		return nil, err
	}
	st.markChanged(member, rjdStr(r.doc, "groupId"))
	st.drop(mlvKey(kind, "", r.id), r)
	return map[string]any{}, nil
}

func (s *Server) mlvListTemplates(req mlvRequest) (map[string]any, *mlvErr) {
	gkind, kind, _, _, member := mlvMonitorKind(req.op)
	key := map[string]string{"cwtemplate": "cloudWatchAlarmTemplates", "ebtemplate": "eventBridgeRuleTemplates"}[kind]
	st := s.mediaLive
	defer st.lock()()
	allowed, err := st.signalMapGroups(req.in, member)
	if err != nil {
		return nil, err
	}
	group := ""
	if ident := rjdStr(req.in, "GroupIdentifier"); ident != "" {
		g, err := st.find(gkind, ident)
		if err != nil {
			return nil, err
		}
		group = g.id
	}
	var items []any
	if rjdStr(req.in, "Scope") != "aws-managed" {
		for _, r := range st.list(kind, "") {
			gid := rjdStr(r.doc, "groupId")
			if (group == "" || gid == group) && (allowed == nil || allowed[gid]) {
				items = append(items, st.shapeTemplate(r))
			}
		}
	}
	return mlvPage(req.in, items, key)
}

// Signal maps.

// mlvResourceType names the CloudWatch alarm target type of an ARN.
func mlvResourceType(arn string) string {
	switch {
	case strings.Contains(arn, ":medialive:") && strings.Contains(arn, ":channel:"):
		return "MEDIALIVE_CHANNEL"
	case strings.Contains(arn, ":medialive:") && strings.Contains(arn, ":multiplex:"):
		return "MEDIALIVE_MULTIPLEX"
	case strings.Contains(arn, ":medialive:") && strings.Contains(arn, ":inputDevice:"):
		return "MEDIALIVE_INPUT_DEVICE"
	case strings.Contains(arn, ":mediaconnect:") && (strings.Contains(arn, ":flow:") || strings.Contains(arn, ":flow/")):
		return "MEDIACONNECT_FLOW"
	case strings.Contains(arn, ":mediapackagev2:"):
		return "MEDIAPACKAGE_CHANNEL"
	}
	return ""
}

func mlvNeighbor(arn, name string) map[string]any { return map[string]any{"arn": arn, "name": name} }

// discover builds the media resource map reachable from entry. flowOK says
// whether entry is a MediaConnect flow the MediaConnect store holds.
func (st *mlvStore) discover(entry string, flowOK bool) (map[string]any, string) {
	out := map[string]any{}
	addChannel := func(ch *mlvRes, extra []any) {
		sources, dests := append([]any{}, extra...), []any{}
		for _, a := range rjdList(ch.doc, "inputAttachments") {
			am, _ := a.(map[string]any)
			if in, _ := st.get("input", "", rjdStr(am, "inputId")); in != nil {
				sources = append(sources, mlvNeighbor(in.arn, rjdStr(in.doc, "name")))
				out[in.arn] = map[string]any{"name": rjdStr(in.doc, "name"), "sources": []any{}, "destinations": []any{mlvNeighbor(ch.arn, rjdStr(ch.doc, "name"))}}
			}
		}
		for _, d := range rjdList(ch.doc, "destinations") {
			dm, _ := d.(map[string]any)
			for _, raw := range rjdList(dm, "mediaPackageSettings") {
				mp, _ := raw.(map[string]any)
				if g, n := rjdStr(mp, "channelGroup"), rjdStr(mp, "channelName"); g != "" && n != "" {
					dests = append(dests, mlvNeighbor(mpkgChannelARN(g, n), n))
				}
			}
		}
		out[ch.arn] = map[string]any{"name": rjdStr(ch.doc, "name"), "sources": sources, "destinations": dests}
	}
	r := st.byArn[entry]
	switch {
	case r != nil && r.kind == "channel" && !r.deleted():
		addChannel(r, nil)
	case r != nil && r.kind == "multiplex" && !r.deleted():
		sources := []any{}
		for _, p := range st.list("program", r.id) {
			if ch, _ := st.get("channel", "", st.programChannel(r.id, p.id)); ch != nil {
				sources = append(sources, mlvNeighbor(ch.arn, rjdStr(ch.doc, "name")))
				addChannel(ch, nil)
			}
		}
		out[r.arn] = map[string]any{"name": rjdStr(r.doc, "name"), "sources": sources, "destinations": []any{}}
	case r != nil && r.kind == "device" && !r.deleted():
		out[r.arn] = map[string]any{"name": rjdStr(r.doc, "name"), "sources": []any{}, "destinations": []any{}}
	case flowOK:
		dests := []any{}
		for _, in := range st.list("input", "") {
			for _, f := range rjdList(in.doc, "mediaConnectFlows") {
				if fm, _ := f.(map[string]any); rjdStr(fm, "flowArn") == entry {
					dests = append(dests, mlvNeighbor(in.arn, rjdStr(in.doc, "name")))
				}
			}
		}
		out[entry] = map[string]any{"name": entry[strings.LastIndex(entry, ":")+1:], "sources": []any{}, "destinations": dests}
	default:
		return nil, fmt.Sprintf("discovery found no resource %s", entry)
	}
	return out, ""
}

// resolveGroups turns group identifiers into IDs.
func (st *mlvStore) resolveGroups(kind string, idents []string) ([]any, *mlvErr) {
	if len(idents) > 10 {
		return nil, mlvBad("a signal map takes at most 10 groups of each kind")
	}
	out := []any{}
	for _, ident := range idents {
		g, err := st.find(kind, ident)
		if err != nil {
			return nil, err
		}
		out = append(out, g.id)
	}
	return out, nil
}

func (r *mlvRes) shapeSignalMap(summary bool) map[string]any {
	out := r.shapeMonitor()
	mon := r.states["monitorDeployment.status"]
	if summary {
		out["monitorDeploymentStatus"] = mon.status
		return out
	}
	out["monitorDeployment"] = map[string]any{"status": mon.status}
	if mon.status != "NOT_DEPLOYED" && !r.dryRun {
		out["monitorDeployment"] = map[string]any{"status": mon.status, "detailsUri": "https://console.aws.amazon.com/medialive/home#/workflow-monitor/" + r.id}
	}
	if r.deployed != "" {
		out["lastSuccessfulMonitorDeployment"] = map[string]any{"status": r.deployed, "detailsUri": "https://console.aws.amazon.com/medialive/home#/workflow-monitor/" + r.id}
	}
	out["monitorChangesPendingDeployment"] = r.changed
	return out
}

// mlvEntryFlow reports whether entry is a MediaConnect flow; called without
// the MediaLive lock.
func (s *Server) mlvEntryFlow(entry string) bool {
	return strings.Contains(entry, ":mediaconnect:") && s.mediaconnect.mlvHasFlow(entry)
}

func (st *mlvStore) signalMapDoc(in, cur map[string]any, flowOK, rediscover bool) (map[string]any, string, *mlvErr) {
	doc := mlvMerge(cur, in, "name", "description", "discoveryEntryPointArn")
	if err := mlvName(rjdStr(doc, "name")); err != nil {
		return nil, "", err
	}
	for kind, pair := range map[string][2]string{"cwgroup": {"cloudWatchAlarmTemplateGroupIdentifiers", "cloudWatchAlarmTemplateGroupIds"},
		"ebgroup": {"eventBridgeRuleTemplateGroupIdentifiers", "eventBridgeRuleTemplateGroupIds"}} {
		if _, ok := in[pair[0]]; !ok && cur != nil {
			continue
		}
		ids, err := st.resolveGroups(kind, rjdStrings(in, pair[0]))
		if err != nil {
			return nil, "", err
		}
		doc[pair[1]] = ids
	}
	failure := ""
	if rediscover {
		m, msg := st.discover(rjdStr(doc, "discoveryEntryPointArn"), flowOK)
		failure = msg
		doc["mediaResourceMap"], doc["lastDiscoveredAt"] = m, mlvTime(time.Now())
		delete(doc, "errorMessage")
		if failure != "" {
			doc["mediaResourceMap"], doc["errorMessage"] = map[string]any{}, failure
		}
	}
	return doc, failure, nil
}

func (s *Server) mlvCreateSignalMap(req mlvRequest) (map[string]any, *mlvErr) {
	flowOK := s.mlvEntryFlow(rjdStr(req.in, "discoveryEntryPointArn"))
	tags, err := mlvTagsIn(rjdMap(req.in, "tags"))
	if err != nil {
		return nil, err
	}
	st := s.mediaLive
	defer st.lock()()
	if r := st.token(req.op, rjdStr(req.in, "requestId")); r != nil {
		return r.shapeSignalMap(false), nil
	}
	if st.nameTaken("signalmap", rjdStr(req.in, "name"), "") {
		return nil, mlvConflict("a signal map named %s already exists", rjdStr(req.in, "name"))
	}
	doc, failure, err := st.signalMapDoc(req.in, nil, flowOK, true)
	if err != nil {
		return nil, err
	}
	id := st.newID("signalmap", "")
	r, err := st.add("signalmap", "", id, mlvArn("signal-map:"+id), doc, tags)
	if err != nil {
		return nil, err
	}
	final := "CREATE_COMPLETE"
	if failure != "" {
		final = "CREATE_FAILED"
	}
	r.begin("status", "CREATE_IN_PROGRESS", final, time.Now().Add(st.settle))
	r.set("monitorDeployment.status", "NOT_DEPLOYED")
	st.remember(req.op, rjdStr(req.in, "requestId"), r)
	return r.shapeSignalMap(false), nil
}

func (s *Server) mlvGetSignalMap(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.find("signalmap", rjdStr(req.in, "Identifier"))
	if err != nil {
		return nil, err
	}
	return r.shapeSignalMap(false), nil
}

func (s *Server) mlvListSignalMaps(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	filters := map[string]string{}
	for q, kind := range map[string]string{"CloudWatchAlarmTemplateGroupIdentifier": "cwgroup", "EventBridgeRuleTemplateGroupIdentifier": "ebgroup"} {
		if ident := rjdStr(req.in, q); ident != "" {
			g, err := st.find(kind, ident)
			if err != nil {
				return nil, err
			}
			filters[map[string]string{"cwgroup": "cloudWatchAlarmTemplateGroupIds", "ebgroup": "eventBridgeRuleTemplateGroupIds"}[kind]] = g.id
		}
	}
	var items []any
	for _, r := range st.list("signalmap", "") {
		keep := true
		for member, id := range filters {
			found := false
			for _, g := range mlvStrs(r.doc, member) {
				found = found || g == id
			}
			keep = keep && found
		}
		if keep {
			items = append(items, r.shapeSignalMap(true))
		}
	}
	return mlvPage(req.in, items, "signalMaps")
}

// busy reports a signal map with a discovery or deployment in progress.
func (r *mlvRes) busy() bool {
	return strings.HasSuffix(r.states["status"].status, "_IN_PROGRESS") || strings.HasSuffix(r.states["monitorDeployment.status"].status, "_IN_PROGRESS")
}

func (s *Server) mlvUpdateSignalMap(req mlvRequest) (map[string]any, *mlvErr) {
	in := req.in
	st := s.mediaLive
	unlock := st.lock()
	r, err := st.find("signalmap", rjdStr(in, "Identifier"))
	entry := ""
	if err == nil {
		entry = rjdStr(mlvMerge(r.doc, in, "discoveryEntryPointArn"), "discoveryEntryPointArn")
	}
	unlock()
	if err != nil {
		return nil, err
	}
	flowOK := s.mlvEntryFlow(entry)
	defer st.lock()()
	if r, err = st.find("signalmap", rjdStr(in, "Identifier")); err != nil {
		return nil, err
	}
	if r.busy() {
		return nil, mlvConflict("signal map %s has an operation in progress", r.id)
	}
	if name := rjdStr(in, "name"); name != "" && st.nameTaken("signalmap", name, r.id) {
		return nil, mlvConflict("a signal map named %s already exists", name)
	}
	force, _ := in["forceRediscovery"].(bool)
	rediscover := force || entry != rjdStr(r.doc, "discoveryEntryPointArn")
	doc, failure, err := st.signalMapDoc(in, r.doc, flowOK, rediscover)
	if err != nil {
		return nil, err
	}
	if err := st.replace(r, doc); err != nil {
		return nil, err
	}
	if r.deployed != "" {
		r.changed = true
	}
	final := "UPDATE_COMPLETE"
	if failure != "" {
		final = "UPDATE_FAILED"
	}
	r.begin("status", "UPDATE_IN_PROGRESS", final, time.Now().Add(st.settle))
	return r.shapeSignalMap(false), nil
}

// alarmNames lists one alarm per CloudWatch template and matching resource.
func (st *mlvStore) alarmNames(r *mlvRes) []string {
	var names []string
	groups := map[string]bool{}
	for _, g := range mlvStrs(r.doc, "cloudWatchAlarmTemplateGroupIds") {
		groups[g] = true
	}
	var arns []string
	for arn := range rjdMap(r.doc, "mediaResourceMap") {
		arns = append(arns, arn)
	}
	sort.Strings(arns)
	for _, t := range st.list("cwtemplate", "") {
		if !groups[rjdStr(t.doc, "groupId")] {
			continue
		}
		for _, arn := range arns {
			if mlvResourceType(arn) == rjdStr(t.doc, "targetResourceType") && len(names) < mlvMaxAlarms {
				names = append(names, fmt.Sprintf("MediaLive-%s-%s-%s", r.id, rjdStr(t.doc, "name"), arn[strings.LastIndexAny(arn, ":/")+1:]))
			}
		}
	}
	return names
}

func (s *Server) mlvSyncAlarms(remove, put []string) {
	keep := map[string]bool{}
	for _, n := range put {
		keep[n] = true
		s.cloudwatch.Handle("PutMetricAlarm", url.Values{"AlarmName": {n}})
	}
	for _, n := range remove {
		if !keep[n] {
			s.cloudwatch.Handle("DeleteAlarms", url.Values{"AlarmNames.member": {n}})
		}
	}
}

func (s *Server) mlvStartDeployment(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	unlock := st.lock()
	r, err := st.find("signalmap", rjdStr(req.in, "Identifier"))
	if err != nil {
		unlock()
		return nil, err
	}
	if s := r.states["status"].status; r.busy() || (s != "CREATE_COMPLETE" && s != "UPDATE_COMPLETE" && s != "READY") {
		unlock()
		return nil, mlvConflict("signal map %s is %s; deploy it once discovery has completed", r.id, s)
	}
	dry, _ := req.in["dryRun"].(bool)
	old, put := r.alarms, []string(nil)
	if dry {
		r.begin("monitorDeployment.status", "DRY_RUN_DEPLOYMENT_IN_PROGRESS", "DRY_RUN_DEPLOYMENT_COMPLETE", time.Now().Add(st.settle))
		old = nil
	} else {
		put = st.alarmNames(r)
		r.alarms = put
		r.begin("monitorDeployment.status", "DEPLOYMENT_IN_PROGRESS", "DEPLOYMENT_COMPLETE", time.Now().Add(st.settle))
		r.deployed, r.changed = "DEPLOYMENT_COMPLETE", false
	}
	r.dryRun = dry
	out := r.shapeSignalMap(false)
	unlock()
	s.mlvSyncAlarms(old, put)
	return out, nil
}

func (s *Server) mlvDeleteDeployment(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	unlock := st.lock()
	r, err := st.find("signalmap", rjdStr(req.in, "Identifier"))
	if err != nil {
		unlock()
		return nil, err
	}
	mon := r.states["monitorDeployment.status"].status
	if r.busy() || mon == "NOT_DEPLOYED" || mon == "DELETE_COMPLETE" {
		unlock()
		return nil, mlvConflict("signal map %s has no monitor deployment to delete (%s)", r.id, mon)
	}
	old := r.alarms
	r.alarms, r.deployed, r.changed, r.dryRun = nil, "", false, false
	r.begin("monitorDeployment.status", "DELETE_IN_PROGRESS", "DELETE_COMPLETE", time.Now().Add(st.settle))
	out := r.shapeSignalMap(false)
	unlock()
	s.mlvSyncAlarms(old, nil)
	return out, nil
}

func (s *Server) mlvDeleteSignalMap(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	unlock := st.lock()
	r, err := st.find("signalmap", rjdStr(req.in, "Identifier"))
	if err != nil {
		unlock()
		return nil, err
	}
	if r.busy() {
		unlock()
		return nil, mlvConflict("signal map %s has an operation in progress", r.id)
	}
	old := r.alarms
	st.drop(mlvKey("signalmap", "", r.id), r)
	unlock()
	s.mlvSyncAlarms(old, nil)
	return map[string]any{}, nil
}
