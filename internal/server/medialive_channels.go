package server

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Channels: CREATING -> IDLE, STARTING -> RUNNING, STOPPING -> IDLE,
// UPDATING -> IDLE and DELETING -> DELETED, each after st.settle. STANDARD
// channels run two pipelines, SINGLE_PIPELINE channels one.

var mlvChannelHandlers = map[string]mlvHandler{
	"CreateChannel": (*Server).mlvCreateChannel, "DescribeChannel": (*Server).mlvDescribeChannel,
	"ListChannels": (*Server).mlvListChannels, "UpdateChannel": (*Server).mlvUpdateChannel,
	"UpdateChannelClass": (*Server).mlvUpdateChannelClass, "DeleteChannel": (*Server).mlvDeleteChannel,
	"StartChannel": (*Server).mlvStartChannel, "StopChannel": (*Server).mlvStopChannel,
	"RestartChannelPipelines": (*Server).mlvRestartPipelines, "ListAlerts": (*Server).mlvListChannelAlerts,
	"DescribeThumbnails": (*Server).mlvDescribeThumbnails, "BatchUpdateSchedule": (*Server).mlvBatchUpdateSchedule,
	"DescribeSchedule": (*Server).mlvDescribeSchedule, "DeleteSchedule": (*Server).mlvDeleteSchedule,
	"BatchDelete": (*Server).mlvBatchDelete, "BatchStart": (*Server).mlvBatchStart, "BatchStop": (*Server).mlvBatchStop,
}

var mlvChannelMembers = []string{"cdiInputSpecification", "channelClass", "destinations", "encoderSettings",
	"inputAttachments", "inputSpecification", "logLevel", "name", "roleArn", "anywhereSettings",
	"linkedChannelSettings", "channelSecurityGroups", "inferenceSettings", "jpegXsInputSpecification"}

// mlvVersions are the channel engine versions ListVersions reports.
var mlvVersions = []any{
	map[string]any{"version": "2.0"},
	map[string]any{"version": "1.0", "expirationDate": "2027-06-30T00:00:00Z"},
}

// Schedule action caps: name length and encoded size of one action.
const (
	mlvMaxActionName  = 256
	mlvMaxActionBytes = 16 << 10
)

var mlvHHMM = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)

// mlvKeyMask replaces HLS static encryption keys on read.
var mlvKeyMask = strings.Repeat("*", 32)

func mlvPipelines(class string) []string {
	if class == "SINGLE_PIPELINE" {
		return []string{"PIPELINE_0"}
	}
	return []string{"PIPELINE_0", "PIPELINE_1"}
}

// mlvMediaStoreEndpoint returns the MediaStore container endpoint id a
// destination URL names ("" when it isn't a MediaStore URL).
func mlvMediaStoreEndpoint(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if i := strings.Index(u.Path, mstdPathPrefix); i >= 0 {
		id, _, _ := strings.Cut(u.Path[i+len(mstdPathPrefix):], "/")
		return id
	}
	if strings.HasPrefix(u.Scheme, "mediastore") || strings.Contains(u.Host, ".data.mediastore.") {
		id, _, _ := strings.Cut(u.Hostname(), ".")
		return id
	}
	return ""
}

// mlvCheckDestinations checks MediaPackage v2 channels and MediaStore
// containers that output destinations name. Called without the MediaLive lock.
func (s *Server) mlvCheckDestinations(dests []any) *mlvErr {
	for i, d := range dests {
		dm, _ := d.(map[string]any)
		for j, raw := range rjdList(dm, "mediaPackageSettings") {
			mp, _ := raw.(map[string]any)
			group, name := rjdStr(mp, "channelGroup"), rjdStr(mp, "channelName")
			if group == "" && name == "" {
				continue // ponytail: MediaPackage v1 channel IDs aren't checked; Stackyard has no v1 live store
			}
			if group == "" || name == "" || !s.mediapackage.mlvHasChannel(group, name) {
				return mlvInvalid(fmt.Sprintf("destinations[%d].mediaPackageSettings[%d]", i, j),
					"MediaPackage channel %s/%s does not exist", group, name)
			}
		}
		for j, raw := range rjdList(dm, "settings") {
			set, _ := raw.(map[string]any)
			if id := mlvMediaStoreEndpoint(rjdStr(set, "url")); id != "" && !s.mediastore.mlvHasEndpoint(id) {
				return mlvInvalid(fmt.Sprintf("destinations[%d].settings[%d].url", i, j), "no MediaStore container has the endpoint %s", id)
			}
		}
	}
	return nil
}

// mlvDestinationRefs collects every destinationRefId in encoder settings.
func mlvDestinationRefs(v any, out map[string]bool) {
	switch t := v.(type) {
	case map[string]any:
		for k, item := range t {
			if s, ok := item.(string); ok && k == "destinationRefId" {
				out[s] = true
			} else {
				mlvDestinationRefs(item, out)
			}
		}
	case []any:
		for _, item := range t {
			mlvDestinationRefs(item, out)
		}
	}
}

// mlvMask copies v with static keys masked; mlvUnmask restores masked keys
// from the stored settings at the same path.
func mlvMask(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, item := range t {
			if _, ok := item.(string); ok && k == "staticKeyValue" {
				out[k] = mlvKeyMask
			} else {
				out[k] = mlvMask(item)
			}
		}
		return out
	case []any:
		out := []any{}
		for _, item := range t {
			out = append(out, mlvMask(item))
		}
		return out
	}
	return v
}

func mlvUnmask(v, old any) any {
	switch t := v.(type) {
	case map[string]any:
		om, _ := old.(map[string]any)
		out := map[string]any{}
		for k, item := range t {
			if item == mlvKeyMask && k == "staticKeyValue" {
				out[k] = om[k]
			} else {
				out[k] = mlvUnmask(item, om[k])
			}
		}
		return out
	case []any:
		ol, _ := old.([]any)
		out := []any{}
		for i, item := range t {
			var o any
			if i < len(ol) {
				o = ol[i]
			}
			out = append(out, mlvUnmask(item, o))
		}
		return out
	}
	return v
}

// channelDoc validates a channel request and returns its document. Called
// with the lock held; self is the channel being updated ("" on create).
func (st *mlvStore) channelDoc(self string, req map[string]any) (map[string]any, *mlvErr) {
	doc := mlvPick(req, mlvChannelMembers...)
	class := rjdStr(req, "channelClass")
	if class == "" {
		class = "STANDARD"
	}
	doc["channelClass"] = class
	pipelines := len(mlvPipelines(class))
	attachments := rjdList(req, "inputAttachments")
	if len(attachments) > mlvMaxRefs {
		return nil, mlvInvalid("inputAttachments", "a channel can attach at most %d inputs", mlvMaxRefs)
	}
	names := map[string]bool{}
	for i, a := range attachments {
		am, _ := a.(map[string]any)
		path := fmt.Sprintf("inputAttachments[%d]", i)
		in, err := st.live("input", "", rjdStr(am, "inputId"))
		if err != nil {
			return nil, mlvInvalid(path+".inputId", "input %q does not exist", rjdStr(am, "inputId"))
		}
		for _, ch := range st.attachedChannels(in.id) {
			if ch != self {
				return nil, mlvInvalid(path+".inputId", "input %s is already attached to channel %s", in.id, ch)
			}
		}
		if class == "STANDARD" && in.doc["inputClass"] == "SINGLE_PIPELINE" {
			return nil, mlvInvalid(path+".inputId", "STANDARD channels need STANDARD inputs; input %s is SINGLE_PIPELINE", in.id)
		}
		if name := rjdStr(am, "inputAttachmentName"); name != "" {
			if names[name] {
				return nil, mlvInvalid(path+".inputAttachmentName", "attachment name %q is used twice", name)
			}
			names[name] = true
		}
	}
	dests := rjdList(req, "destinations")
	if len(dests) > mlvMaxRefs {
		return nil, mlvInvalid("destinations", "a channel can have at most %d destinations", mlvMaxRefs)
	}
	ids := map[string]bool{}
	for i, d := range dests {
		dm, _ := d.(map[string]any)
		path := fmt.Sprintf("destinations[%d]", i)
		id := rjdStr(dm, "id")
		if id == "" || ids[id] {
			return nil, mlvInvalid(path+".id", "destination ids must be present and unique")
		}
		ids[id] = true
		if n := len(rjdList(dm, "settings")); n > 0 && n != pipelines {
			return nil, mlvInvalid(path+".settings", "%s channels need %d destination URLs, one per pipeline", class, pipelines)
		}
		if mx := rjdMap(dm, "multiplexSettings"); mx != nil {
			if _, err := st.live("program", rjdStr(mx, "multiplexId"), rjdStr(mx, "programName")); err != nil {
				return nil, mlvInvalid(path+".multiplexSettings", "multiplex program %s/%s does not exist", rjdStr(mx, "multiplexId"), rjdStr(mx, "programName"))
			}
			if user := st.programChannel(rjdStr(mx, "multiplexId"), rjdStr(mx, "programName")); user != "" && user != self {
				return nil, mlvInvalid(path+".multiplexSettings", "the multiplex program already has channel %s", user)
			}
		}
	}
	refs := map[string]bool{}
	mlvDestinationRefs(req["encoderSettings"], refs)
	for ref := range refs {
		if !ids[ref] {
			return nil, mlvInvalid("encoderSettings.outputGroups", "destination %q is not one of the channel's destinations", ref)
		}
	}
	if aw := rjdMap(req, "anywhereSettings"); aw != nil {
		cluster := rjdStr(aw, "clusterId")
		if _, err := st.live("cluster", "", cluster); err != nil {
			return nil, mlvInvalid("anywhereSettings.clusterId", "cluster %q does not exist", cluster)
		}
		if cpg := rjdStr(aw, "channelPlacementGroupId"); cpg != "" {
			if _, err := st.live("cpg", cluster, cpg); err != nil {
				return nil, mlvInvalid("anywhereSettings.channelPlacementGroupId", "channel placement group %q is not in cluster %s", cpg, cluster)
			}
		}
	}
	if v := rjdMap(req, "channelEngineVersion"); v != nil {
		version, found := rjdStr(v, "version"), map[string]any(nil)
		for _, raw := range mlvVersions {
			if vm, _ := raw.(map[string]any); vm["version"] == version {
				found = vm
			}
		}
		if found == nil {
			return nil, mlvInvalid("channelEngineVersion.version", "channel engine version %q does not exist", version)
		}
		doc["channelEngineVersion"] = found
	}
	if f := rjdMap(rjdMap(req, "linkedChannelSettings"), "followerChannelSettings"); f != nil {
		primary := st.byArn[rjdStr(f, "primaryChannelArn")]
		if primary == nil || primary.kind != "channel" || primary.deleted() || primary.id == self {
			return nil, mlvInvalid("linkedChannelSettings.followerChannelSettings.primaryChannelArn", "primary channel %q does not exist", rjdStr(f, "primaryChannelArn"))
		}
	}
	m := mlvMerge(map[string]any{"maintenanceDay": "TUESDAY", "maintenanceStartTime": "02:00"}, rjdMap(req, "maintenance"), "maintenanceDay", "maintenanceStartTime", "maintenanceScheduledDate")
	if !mlvHHMM.MatchString(rjdStr(m, "maintenanceStartTime")) {
		return nil, mlvInvalid("maintenance.maintenanceStartTime", "maintenance start times are HH:MM in UTC")
	}
	doc["maintenance"] = m
	return doc, nil
}

// programChannel returns the live channel sending to a multiplex program.
func (st *mlvStore) programChannel(multiplex, program string) string {
	for _, ch := range st.list("channel", "") {
		for _, d := range rjdList(ch.doc, "destinations") {
			dm, _ := d.(map[string]any)
			if mx := rjdMap(dm, "multiplexSettings"); rjdStr(mx, "multiplexId") == multiplex && rjdStr(mx, "programName") == program {
				return ch.id
			}
		}
	}
	return ""
}

func (st *mlvStore) shapeChannel(r *mlvRes) map[string]any {
	out := r.shape()
	out["encoderSettings"] = mlvMask(r.doc["encoderSettings"])
	pipes := mlvPipelines(rjdStr(r.doc, "channelClass"))
	out["pipelinesRunningCount"] = 0
	egress := []any{}
	for i := range pipes {
		egress = append(egress, map[string]any{"sourceIp": fmt.Sprintf("203.0.113.%d", 10+i)})
	}
	out["egressEndpoints"] = egress
	details := []any{}
	if r.state() == "RUNNING" {
		out["pipelinesRunningCount"] = len(pipes)
		active := ""
		if a := rjdList(r.doc, "inputAttachments"); len(a) > 0 {
			am, _ := a[0].(map[string]any)
			active = rjdStr(am, "inputAttachmentName")
		}
		for _, p := range pipes {
			details = append(details, map[string]any{"pipelineId": p, "activeInputAttachmentName": active, "channelEngineVersion": r.doc["channelEngineVersion"]})
		}
	}
	out["pipelineDetails"] = details
	if rjdMap(r.doc, "linkedChannelSettings") != nil {
		following := []string{}
		for _, ch := range st.list("channel", "") {
			f := rjdMap(rjdMap(ch.doc, "linkedChannelSettings"), "followerChannelSettings")
			if rjdStr(f, "primaryChannelArn") == r.arn {
				following = append(following, ch.arn)
			}
		}
		linked := mlvCopy(rjdMap(r.doc, "linkedChannelSettings"))
		if p := rjdMap(linked, "primaryChannelSettings"); p != nil {
			p = mlvCopy(p)
			p["followingChannelArns"] = following
			linked["primaryChannelSettings"] = p
		}
		out["linkedChannelSettings"] = linked
	}
	return out
}

func (s *Server) mlvCreateChannel(req mlvRequest) (map[string]any, *mlvErr) {
	in := req.in
	if err := s.mlvCheckDestinations(rjdList(in, "destinations")); err != nil {
		return nil, err
	}
	vpc, err := s.mlvCheckVpc("vpc", rjdMap(in, "vpc"))
	if err != nil {
		return nil, err
	}
	tags, err := mlvTagsIn(rjdMap(in, "tags"))
	if err != nil {
		return nil, err
	}
	st := s.mediaLive
	defer st.lock()()
	if r := st.token(req.op, rjdStr(in, "requestId")); r != nil {
		return map[string]any{"channel": st.shapeChannel(r)}, nil
	}
	doc, err := st.channelDoc("", in)
	if err != nil {
		return nil, err
	}
	if vpc != nil {
		enis := []string{}
		for range vpc.subnets {
			enis = append(enis, "eni-"+mlvDigits(17))
		}
		doc["vpc"] = map[string]any{"subnetIds": vpc.subnets, "securityGroupIds": vpc.groups, "availabilityZones": vpc.zones, "networkInterfaceIds": enis}
	}
	if dry, _ := in["dryRun"].(bool); dry {
		preview := &mlvRes{kind: "channel", id: "dry-run", arn: mlvArn("channel:dry-run"), doc: doc, tags: tags, states: map[string]*mlvState{"state": {status: "CREATING"}}}
		return map[string]any{"channel": st.shapeChannel(preview)}, nil
	}
	id := st.newID("channel", "")
	r, err := st.add("channel", "", id, mlvArn("channel:"+id), doc, tags)
	if err != nil {
		return nil, err
	}
	r.begin("state", "CREATING", "IDLE", time.Now().Add(st.settle))
	st.remember(req.op, rjdStr(in, "requestId"), r)
	return map[string]any{"channel": st.shapeChannel(r)}, nil
}

func (s *Server) mlvDescribeChannel(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.get("channel", "", rjdStr(req.in, "ChannelId"))
	if err != nil {
		return nil, err
	}
	return st.shapeChannel(r), nil
}

func (s *Server) mlvListChannels(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	var items []any
	for _, r := range st.list("channel", "") {
		out := st.shapeChannel(r)
		if v := r.doc["channelEngineVersion"]; v != nil {
			out["usedChannelEngineVersions"] = []any{v}
		}
		items = append(items, out)
	}
	return mlvPage(req.in, items, "channels")
}

// idleChannel finds a live channel that is IDLE (updates need one).
func (st *mlvStore) idleChannel(id string) (*mlvRes, *mlvErr) {
	r, err := st.live("channel", "", id)
	if err != nil {
		return nil, err
	}
	if r.state() != "IDLE" {
		return nil, mlvConflict("channel %s is %s; it must be IDLE", id, r.state())
	}
	return r, nil
}

func (s *Server) mlvUpdateChannel(req mlvRequest) (map[string]any, *mlvErr) {
	in := req.in
	if err := s.mlvCheckDestinations(rjdList(in, "destinations")); err != nil {
		return nil, err
	}
	st := s.mediaLive
	defer st.lock()()
	r, err := st.idleChannel(rjdStr(in, "ChannelId"))
	if err != nil {
		return nil, err
	}
	upd := mlvCopy(in)
	if es, ok := in["encoderSettings"]; ok {
		upd["encoderSettings"] = mlvUnmask(es, r.doc["encoderSettings"])
	}
	merged := mlvMerge(r.doc, upd, append(mlvChannelMembers, "maintenance", "channelEngineVersion")...)
	doc, err := st.channelDoc(r.id, merged)
	if err != nil {
		return nil, err
	}
	if v, ok := r.doc["vpc"]; ok {
		doc["vpc"] = v
	}
	if dry, _ := in["dryRun"].(bool); dry {
		preview := *r
		preview.doc = doc
		return map[string]any{"channel": st.shapeChannel(&preview)}, nil
	}
	if err := st.replace(r, doc); err != nil {
		return nil, err
	}
	r.begin("state", "UPDATING", "IDLE", time.Now().Add(st.settle))
	return map[string]any{"channel": st.shapeChannel(r)}, nil
}

func (s *Server) mlvUpdateChannelClass(req mlvRequest) (map[string]any, *mlvErr) {
	in := req.in
	if err := s.mlvCheckDestinations(rjdList(in, "destinations")); err != nil {
		return nil, err
	}
	st := s.mediaLive
	defer st.lock()()
	r, err := st.idleChannel(rjdStr(in, "ChannelId"))
	if err != nil {
		return nil, err
	}
	if rjdStr(in, "channelClass") == rjdStr(r.doc, "channelClass") {
		return nil, mlvBad("channel %s is already %s", r.id, rjdStr(r.doc, "channelClass"))
	}
	merged := mlvMerge(r.doc, in, "channelClass", "destinations")
	doc, err := st.channelDoc(r.id, merged)
	if err != nil {
		return nil, err
	}
	if v, ok := r.doc["vpc"]; ok {
		doc["vpc"] = v
	}
	if err := st.replace(r, doc); err != nil {
		return nil, err
	}
	r.begin("state", "UPDATING", "IDLE", time.Now().Add(st.settle))
	return map[string]any{"channel": st.shapeChannel(r)}, nil
}

func (st *mlvStore) startChannel(r *mlvRes) *mlvErr {
	if r.state() != "IDLE" {
		return mlvConflict("channel %s is %s; only IDLE channels can start", r.id, r.state())
	}
	if len(rjdList(r.doc, "inputAttachments")) == 0 {
		return mlvBad("channel %s has no inputs attached", r.id)
	}
	now := time.Now().UTC()
	r.begin("state", "STARTING", "RUNNING", now.Add(st.settle))
	r.started, r.stopped = now.Add(st.settle), time.Time{}
	return nil
}

func (st *mlvStore) stopChannel(r *mlvRes) *mlvErr {
	if s := r.state(); s != "RUNNING" && s != "STARTING" {
		return mlvConflict("channel %s is %s; only running channels can stop", r.id, s)
	}
	now := time.Now().UTC()
	r.begin("state", "STOPPING", "IDLE", now.Add(st.settle))
	r.stopped = now
	return nil
}

func (st *mlvStore) deleteChannel(r *mlvRes) *mlvErr {
	if s := r.state(); s != "IDLE" && s != "CREATE_FAILED" {
		return mlvConflict("channel %s is %s; stop it before deleting it", r.id, s)
	}
	r.begin("state", "DELETING", "DELETED", time.Now().Add(st.settle))
	return nil
}

// channelOp runs fn on a live channel and returns the channel.
func (s *Server) mlvChannelOp(req mlvRequest, fn func(*mlvStore, *mlvRes) *mlvErr) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.live("channel", "", rjdStr(req.in, "ChannelId"))
	if err != nil {
		return nil, err
	}
	if err := fn(st, r); err != nil {
		return nil, err
	}
	return st.shapeChannel(r), nil
}

func (s *Server) mlvStartChannel(req mlvRequest) (map[string]any, *mlvErr) {
	return s.mlvChannelOp(req, (*mlvStore).startChannel)
}

func (s *Server) mlvStopChannel(req mlvRequest) (map[string]any, *mlvErr) {
	return s.mlvChannelOp(req, (*mlvStore).stopChannel)
}

func (s *Server) mlvDeleteChannel(req mlvRequest) (map[string]any, *mlvErr) {
	return s.mlvChannelOp(req, (*mlvStore).deleteChannel)
}

func (s *Server) mlvRestartPipelines(req mlvRequest) (map[string]any, *mlvErr) {
	out, err := s.mlvChannelOp(req, func(_ *mlvStore, r *mlvRes) *mlvErr {
		if r.state() != "RUNNING" {
			return mlvConflict("channel %s is %s; only running pipelines can restart", r.id, r.state())
		}
		valid := mlvPipelines(rjdStr(r.doc, "channelClass"))
		for _, p := range rjdStrings(req.in, "pipelineIds") {
			if p != valid[0] && (len(valid) < 2 || p != valid[1]) {
				return mlvBad("channel %s has no pipeline %s", r.id, p)
			}
		}
		return nil
	})
	if out != nil {
		out["maintenanceStatus"] = ""
	}
	return out, err
}

// Schedules.

func (s *Server) mlvBatchUpdateSchedule(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.live("channel", "", rjdStr(req.in, "ChannelId"))
	if err != nil {
		return nil, err
	}
	current := st.schedule[r.id]
	byName := map[string]bool{}
	for _, a := range current {
		am, _ := a.(map[string]any)
		byName[rjdStr(am, "actionName")] = true
	}
	drop := map[string]bool{}
	deleted := []any{}
	for _, name := range rjdStrings(rjdMap(req.in, "deletes"), "actionNames") {
		if !byName[name] {
			return nil, mlvInvalid("deletes.actionNames", "schedule action %q does not exist", name)
		}
		drop[name] = true
	}
	next := []any{}
	for _, a := range current {
		am, _ := a.(map[string]any)
		if drop[rjdStr(am, "actionName")] {
			deleted = append(deleted, a)
			delete(byName, rjdStr(am, "actionName"))
		} else {
			next = append(next, a)
		}
	}
	attachments := map[string]bool{}
	for _, a := range rjdList(r.doc, "inputAttachments") {
		am, _ := a.(map[string]any)
		attachments[rjdStr(am, "inputAttachmentName")] = true
	}
	creates := rjdList(rjdMap(req.in, "creates"), "scheduleActions")
	if len(next)+len(creates) > mlvMaxSchedule {
		return nil, mlvBad("a channel schedule holds at most %d actions", mlvMaxSchedule)
	}
	for i, a := range creates {
		am, _ := a.(map[string]any)
		if err := mlvCheckAction(fmt.Sprintf("creates.scheduleActions[%d]", i), am, byName, attachments); err != nil {
			return nil, err
		}
		byName[rjdStr(am, "actionName")] = true
		next = append(next, a)
	}
	size := 0
	for _, a := range next {
		size += mlvSize(a)
	}
	if st.stored-st.schedSz[r.id]+size > mlvMaxStored {
		return nil, mlvBad("limit exceeded: MediaLive storage is full")
	}
	st.setSchedule(r.id, next, size)
	return map[string]any{"creates": map[string]any{"scheduleActions": append([]any{}, creates...)},
		"deletes": map[string]any{"scheduleActions": deleted}}, nil
}

func mlvCheckAction(path string, a map[string]any, names, attachments map[string]bool) *mlvErr {
	name := rjdStr(a, "actionName")
	if name == "" || len(name) > mlvMaxActionName {
		return mlvInvalid(path+".actionName", "action names are 1 to %d characters", mlvMaxActionName)
	}
	if mlvSize(a) > mlvMaxActionBytes {
		return mlvInvalid(path, "a schedule action holds at most %d bytes", mlvMaxActionBytes)
	}
	if names[name] {
		return mlvInvalid(path+".actionName", "schedule action %q already exists", name)
	}
	start := rjdMap(a, "scheduleActionStartSettings")
	modes := 0
	if fixed := rjdMap(start, "fixedModeScheduleActionStartSettings"); fixed != nil {
		modes++
		if _, err := time.Parse(time.RFC3339Nano, rjdStr(fixed, "time")); err != nil {
			return mlvInvalid(path+".scheduleActionStartSettings", "fixed start times are ISO 8601 UTC timestamps")
		}
	}
	if follow := rjdMap(start, "followModeScheduleActionStartSettings"); follow != nil {
		modes++
		if !names[rjdStr(follow, "referenceActionName")] {
			return mlvInvalid(path+".scheduleActionStartSettings", "reference action %q does not exist", rjdStr(follow, "referenceActionName"))
		}
	}
	if rjdMap(start, "immediateModeScheduleActionStartSettings") != nil {
		modes++
	}
	if modes != 1 {
		return mlvInvalid(path+".scheduleActionStartSettings", "set exactly one start mode")
	}
	settings := rjdMap(a, "scheduleActionSettings")
	if len(settings) != 1 {
		return mlvInvalid(path+".scheduleActionSettings", "set exactly one action")
	}
	for _, k := range []string{"inputSwitchSettings", "inputPrepareSettings"} {
		if sw := rjdMap(settings, k); sw != nil {
			if ref := rjdStr(sw, "inputAttachmentNameReference"); ref != "" && !attachments[ref] {
				return mlvInvalid(path+".scheduleActionSettings."+k, "the channel has no input attachment %q", ref)
			}
		}
	}
	return nil
}

func (s *Server) mlvDescribeSchedule(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.live("channel", "", rjdStr(req.in, "ChannelId"))
	if err != nil {
		return nil, err
	}
	return mlvPage(req.in, st.schedule[r.id], "scheduleActions")
}

func (s *Server) mlvDeleteSchedule(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.live("channel", "", rjdStr(req.in, "ChannelId"))
	if err != nil {
		return nil, err
	}
	st.setSchedule(r.id, nil, 0)
	return map[string]any{}, nil
}

func (s *Server) mlvDescribeThumbnails(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.live("channel", "", rjdStr(req.in, "ChannelId"))
	if err != nil {
		return nil, err
	}
	pipeline := rjdStr(req.in, "PipelineId")
	found := false
	for _, p := range mlvPipelines(rjdStr(r.doc, "channelClass")) {
		found = found || p == pipeline
	}
	if !found {
		return nil, mlvBad("channel %s has no pipeline %s", r.id, pipeline)
	}
	kind := rjdStr(req.in, "ThumbnailType")
	if kind != "UNSPECIFIED" && kind != "CURRENT_ACTIVE" {
		return nil, mlvBad("thumbnailType must be UNSPECIFIED or CURRENT_ACTIVE")
	}
	if r.state() != "RUNNING" {
		return nil, mlvConflict("channel %s is %s; thumbnails are taken while it runs", r.id, r.state())
	}
	thumb := map[string]any{"body": mlvThumbnailB64(), "contentType": "image/jpeg", "thumbnailType": kind, "timeStamp": mlvTime(time.Now())}
	return map[string]any{"thumbnailDetails": []any{map[string]any{"pipelineId": pipeline, "thumbnails": []any{thumb}}}}, nil
}

// mlvAlerts filters alerts by the stateFilter query member and pages them.
func mlvAlerts(in map[string]any, alerts []any) (map[string]any, *mlvErr) {
	filter := rjdStr(in, "StateFilter")
	if filter != "" && filter != "SET" && filter != "CLEARED" {
		return nil, mlvBad("stateFilter must be SET or CLEARED")
	}
	var kept []any
	for _, a := range alerts {
		if am, _ := a.(map[string]any); filter == "" || am["state"] == filter {
			kept = append(kept, a)
		}
	}
	return mlvPage(in, kept, "alerts")
}

// ListAlerts: a running channel raises an input-loss alert per pipeline
// (Stackyard sends no media); stopping clears it.
func (s *Server) mlvListChannelAlerts(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.get("channel", "", rjdStr(req.in, "ChannelId"))
	if err != nil {
		return nil, err
	}
	var alerts []any
	if !r.started.IsZero() && (r.state() == "RUNNING" || !r.stopped.IsZero()) {
		for _, p := range mlvPipelines(rjdStr(r.doc, "channelClass")) {
			a := map[string]any{"alertType": "VIDEO_NOT_DETECTED", "id": r.id + "-" + p, "pipelineId": p,
				"message": "Video not detected on the active input", "setTimestamp": mlvTime(r.started), "state": "SET"}
			if !r.stopped.IsZero() {
				a["state"], a["clearedTimestamp"] = "CLEARED", mlvTime(r.stopped)
			}
			alerts = append(alerts, a)
		}
	}
	return mlvAlerts(req.in, alerts)
}

// Batch operations.

type mlvBatchKind struct {
	member, kind string
	fn           func(*mlvStore, *mlvRes) *mlvErr
}

func (s *Server) mlvBatch(req mlvRequest, kinds []mlvBatchKind) (map[string]any, *mlvErr) {
	total := 0
	for _, k := range kinds {
		total += len(rjdStrings(req.in, k.member))
	}
	if total == 0 {
		return nil, mlvBad("specify at least one resource")
	}
	if total > 100 {
		return nil, mlvBad("a batch takes at most 100 resources")
	}
	st := s.mediaLive
	defer st.lock()()
	ok, failed := []any{}, []any{}
	for _, k := range kinds {
		for _, id := range rjdStrings(req.in, k.member) {
			r, err := st.live(k.kind, "", id)
			if err == nil {
				err = k.fn(st, r)
			}
			if err != nil {
				f := map[string]any{"id": id, "code": err.code, "message": err.msg}
				if r != nil {
					f["arn"] = r.arn
				}
				failed = append(failed, f)
				continue
			}
			state := r.state()
			if k.kind == "input" || k.kind == "isg" {
				state = "DELETING"
			}
			ok = append(ok, map[string]any{"arn": r.arn, "id": r.id, "state": state})
		}
	}
	return map[string]any{"successful": ok, "failed": failed}, nil
}

func (s *Server) mlvBatchDelete(req mlvRequest) (map[string]any, *mlvErr) {
	return s.mlvBatch(req, []mlvBatchKind{{"channelIds", "channel", (*mlvStore).deleteChannel},
		{"inputIds", "input", (*mlvStore).deleteInput}, {"inputSecurityGroupIds", "isg", (*mlvStore).deleteISG},
		{"multiplexIds", "multiplex", (*mlvStore).deleteMultiplex}})
}

func (s *Server) mlvBatchStart(req mlvRequest) (map[string]any, *mlvErr) {
	return s.mlvBatch(req, []mlvBatchKind{{"channelIds", "channel", (*mlvStore).startChannel},
		{"multiplexIds", "multiplex", (*mlvStore).startMultiplex}})
}

func (s *Server) mlvBatchStop(req mlvRequest) (map[string]any, *mlvErr) {
	return s.mlvBatch(req, []mlvBatchKind{{"channelIds", "channel", (*mlvStore).stopChannel},
		{"multiplexIds", "multiplex", (*mlvStore).stopMultiplex}})
}
