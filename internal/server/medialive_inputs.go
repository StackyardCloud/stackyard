package server

import (
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"
)

// Inputs and input security groups. Inputs go CREATING -> DETACHED and
// DELETING -> DELETED; they read ATTACHED while a channel that is not yet
// deleted attaches them. A security group reads IN_USE while an input uses
// it and UPDATING for a moment after an update.

var mlvInputHandlers = map[string]mlvHandler{
	"CreateInput": (*Server).mlvCreateInput, "DescribeInput": (*Server).mlvDescribeInput,
	"ListInputs": (*Server).mlvListInputs, "UpdateInput": (*Server).mlvUpdateInput,
	"DeleteInput": (*Server).mlvDeleteInput, "CreatePartnerInput": (*Server).mlvCreatePartnerInput,
	"CreateInputSecurityGroup": (*Server).mlvCreateISG, "DescribeInputSecurityGroup": (*Server).mlvDescribeISG,
	"ListInputSecurityGroups": (*Server).mlvListISGs, "UpdateInputSecurityGroup": (*Server).mlvUpdateISG,
	"DeleteInputSecurityGroup": (*Server).mlvDeleteISG,
}

var mlvPushTypes = map[string]bool{"UDP_PUSH": true, "RTP_PUSH": true, "RTMP_PUSH": true}

var mlvPullTypes = map[string]bool{"RTMP_PULL": true, "URL_PULL": true, "MP4_FILE": true, "TS_FILE": true}

// mlvInputMembers are the request members an input keeps as given.
var mlvInputMembers = []string{"name", "roleArn", "sources", "mediaConnectFlows", "inputDevices", "srtSettings",
	"inputNetworkLocation", "multicastSettings", "smpte2110ReceiverGroupSettings", "sdiSources", "routerSettings"}

// Accessors on neighbouring stores; each takes only its own store's lock.

func (s *mediaConnectStore) mlvHasFlow(arn string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.flows[arn]
	return ok
}

func (s *mediaPackageStore) mlvHasChannel(group, name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.channels[mpkgChannelKey(group, name)]
	return ok
}

func (st *mstStore) mlvHasEndpoint(id string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	name, ok := st.endpoints[id]
	return ok && st.containers[name] != nil
}

// mlvCheckFlows checks MediaConnect flow ARNs against the MediaConnect store.
// Called without the MediaLive lock.
func (s *Server) mlvCheckFlows(path string, flows []any) *mlvErr {
	for i, f := range flows {
		fm, _ := f.(map[string]any)
		arn := rjdStr(fm, "flowArn")
		if arn == "" || !s.mediaconnect.mlvHasFlow(arn) {
			return mlvInvalid(fmt.Sprintf("%s[%d].flowArn", path, i), "MediaConnect flow %q does not exist", arn)
		}
	}
	return nil
}

// mlvVpc is a checked VPC request: subnets with their zones, and groups.
type mlvVpc struct {
	subnets, zones, groups []string
}

// mlvCheckVpc checks subnets (one per pipeline) and security groups against
// the EC2 store. Called without the MediaLive lock.
func (s *Server) mlvCheckVpc(path string, vpc map[string]any) (*mlvVpc, *mlvErr) {
	if vpc == nil {
		return nil, nil
	}
	subnets, groups := rjdStrings(vpc, "subnetIds"), rjdStrings(vpc, "securityGroupIds")
	if len(subnets) < 1 || len(subnets) > 2 {
		return nil, mlvInvalid(path+".subnetIds", "specify one or two subnets, one per pipeline")
	}
	if len(groups) > 5 {
		return nil, mlvInvalid(path+".securityGroupIds", "specify at most five security groups")
	}
	found := s.ec2.DescribeSubnets(subnets, nil)
	if len(found) != len(subnets) {
		return nil, mlvInvalid(path+".subnetIds", "one or more subnets do not exist")
	}
	out := &mlvVpc{subnets: subnets, groups: groups}
	for _, sn := range found {
		if sn.VpcID != found[0].VpcID {
			return nil, mlvInvalid(path+".subnetIds", "subnets must be in the same VPC")
		}
		out.zones = append(out.zones, sn.AvailabilityZone)
	}
	if len(groups) > 0 {
		sgs := s.ec2.DescribeSecurityGroups(groups, nil, "")
		if len(sgs) != len(groups) {
			return nil, mlvInvalid(path+".securityGroupIds", "one or more security groups do not exist")
		}
		for _, g := range sgs {
			if g.VpcID != found[0].VpcID {
				return nil, mlvInvalid(path+".securityGroupIds", "security group %s is not in the subnets' VPC", g.ID)
			}
		}
	}
	return out, nil
}

// mlvInputDoc validates an input request (create, update or partner) and
// returns the document to store. Called with the lock held; self is the
// input being updated ("" on create).
func (st *mlvStore) mlvInputDoc(typ, self string, req map[string]any, vpc *mlvVpc) (map[string]any, *mlvErr) {
	doc := mlvPick(req, mlvInputMembers...)
	doc["type"] = typ
	groups := mlvStrs(req, "inputSecurityGroups")
	if len(groups) > 5 {
		return nil, mlvInvalid("inputSecurityGroups", "an input can use at most five input security groups")
	}
	for _, g := range groups {
		if _, err := st.live("isg", "", g); err != nil {
			return nil, mlvInvalid("inputSecurityGroups", "input security group %s does not exist", g)
		}
	}
	pipelines := 0
	count := func(member string, n int) *mlvErr {
		if n < 1 || n > 2 {
			return mlvInvalid(member, "%s inputs need one or two %s, one per pipeline", typ, member)
		}
		pipelines = n
		return nil
	}
	var err *mlvErr
	switch {
	case mlvPushTypes[typ]:
		pipelines = 2
		if dests := rjdList(req, "destinations"); len(dests) > 0 || typ == "RTMP_PUSH" {
			err = count("destinations", len(dests))
		}
		if vpc != nil {
			pipelines = len(vpc.subnets)
			if len(groups) > 0 {
				err = mlvInvalid("inputSecurityGroups", "VPC inputs take security groups in vpc, not input security groups")
			}
		} else if err == nil && len(groups) != 1 {
			err = mlvInvalid("inputSecurityGroups", "%s inputs need exactly one input security group", typ)
		}
		for i, d := range rjdList(req, "destinations") {
			if dm, _ := d.(map[string]any); typ == "RTMP_PUSH" && !strings.Contains(rjdStr(dm, "streamName"), "/") {
				err = mlvInvalid(fmt.Sprintf("destinations[%d].streamName", i), "RTMP stream names take the form application/instance")
			}
		}
	case mlvPullTypes[typ]:
		err = count("sources", len(rjdList(req, "sources")))
		for i, src := range rjdList(req, "sources") {
			sm, _ := src.(map[string]any)
			if u, perr := url.Parse(rjdStr(sm, "url")); perr != nil || u.Scheme == "" || u.Host == "" {
				err = mlvInvalid(fmt.Sprintf("sources[%d].url", i), "source URLs must be absolute")
			}
		}
	case typ == "MEDIACONNECT":
		err = count("mediaConnectFlows", len(rjdList(req, "mediaConnectFlows")))
		if err == nil && rjdStr(req, "roleArn") == "" {
			err = mlvInvalid("roleArn", "MediaConnect inputs need a role that MediaLive can assume")
		}
	case typ == "INPUT_DEVICE":
		devices := rjdList(req, "inputDevices")
		err = count("inputDevices", len(devices))
		for _, d := range devices {
			dm, _ := d.(map[string]any)
			id := rjdStr(dm, "id")
			if _, derr := st.live("device", "", id); derr != nil {
				return nil, mlvInvalid("inputDevices", "input device %s has not been claimed", id)
			}
			if user := st.deviceInput(id); user != "" && user != self {
				return nil, mlvConflict("input device %s is already used by input %s", id, user)
			}
		}
	case typ == "SDI":
		sources := mlvStrs(req, "sdiSources")
		err = count("sdiSources", len(sources))
		for _, id := range sources {
			if _, derr := st.live("sdi", "", id); derr != nil {
				return nil, mlvInvalid("sdiSources", "SDI source %s does not exist", id)
			}
		}
	default:
		pipelines = 1
	}
	if err != nil {
		return nil, err
	}
	doc["inputClass"] = "SINGLE_PIPELINE"
	if pipelines == 2 {
		doc["inputClass"] = "STANDARD"
	}
	doc["inputSourceType"] = "STATIC"
	if typ == "URL_PULL" {
		for _, src := range rjdList(req, "sources") {
			if sm, _ := src.(map[string]any); strings.Contains(rjdStr(sm, "url"), "$urlPath$") {
				doc["inputSourceType"] = "DYNAMIC"
			}
		}
	}
	doc["securityGroups"] = append([]string{}, groups...)
	if mlvPushTypes[typ] {
		doc["destinations"] = mlvInputDestinations(typ, rjdList(req, "destinations"), pipelines, vpc)
		doc["destinationRequests"] = rjdList(req, "destinations") // internal: not in any output shape
	}
	return doc, nil
}

// mlvInputDestinations gives each pipeline of a push input an endpoint.
func mlvInputDestinations(typ string, reqs []any, pipelines int, vpc *mlvVpc) []any {
	out := make([]any, 0, 2)
	for i := 0; i < pipelines && i < 2; i++ {
		var dm map[string]any
		if i < len(reqs) {
			dm, _ = reqs[i].(map[string]any)
		}
		ip := fmt.Sprintf("198.51.100.%d", 10+i)
		if vpc != nil {
			ip = fmt.Sprintf("10.0.%d.%d", i, 20+i)
		}
		if static := rjdStr(dm, "staticIpAddress"); static != "" {
			ip = static
		}
		d := map[string]any{"ip": ip, "port": "5000"}
		switch typ {
		case "RTMP_PUSH":
			d["port"], d["url"] = "1935", fmt.Sprintf("rtmp://%s:1935/%s", ip, rjdStr(dm, "streamName"))
		case "RTP_PUSH":
			d["url"] = fmt.Sprintf("rtp://%s:5000", ip)
		default:
			d["url"] = fmt.Sprintf("udp://%s:5000", ip)
		}
		if vpc != nil && i < len(vpc.zones) {
			d["vpc"] = map[string]any{"availabilityZone": vpc.zones[i], "networkInterfaceId": "eni-" + mlvDigits(17)}
		}
		if n := rjdStr(dm, "network"); n != "" {
			d["network"] = n
		}
		out = append(out, d)
	}
	return out
}

// deviceInput returns the live input that uses device id ("" if none).
func (st *mlvStore) deviceInput(id string) string {
	for _, in := range st.list("input", "") {
		for _, d := range rjdList(in.doc, "inputDevices") {
			if dm, _ := d.(map[string]any); rjdStr(dm, "id") == id {
				return in.id
			}
		}
	}
	return ""
}

// attachedChannels lists the channels (not yet deleted) attaching input id.
func (st *mlvStore) attachedChannels(id string) []string {
	out := []string{}
	for _, ch := range st.list("channel", "") {
		for _, a := range rjdList(ch.doc, "inputAttachments") {
			if am, _ := a.(map[string]any); rjdStr(am, "inputId") == id {
				out = append(out, ch.id)
				break
			}
		}
	}
	return out
}

func (st *mlvStore) shapeInput(r *mlvRes) map[string]any {
	out := r.shape()
	attached := st.attachedChannels(r.id)
	out["attachedChannels"] = attached
	if len(attached) > 0 && out["state"] == "DETACHED" {
		out["state"] = "ATTACHED"
	}
	return out
}

func (s *Server) mlvCreateInput(req mlvRequest) (map[string]any, *mlvErr) {
	in := req.in
	typ := rjdStr(in, "type")
	if typ == "" {
		return nil, mlvBad("type is required")
	}
	if typ == "MEDIACONNECT" {
		if err := s.mlvCheckFlows("mediaConnectFlows", rjdList(in, "mediaConnectFlows")); err != nil {
			return nil, err
		}
	}
	vpc, err := s.mlvCheckVpc("vpc", rjdMap(in, "vpc"))
	if err != nil {
		return nil, err
	}
	if vpc != nil && !mlvPushTypes[typ] {
		return nil, mlvInvalid("vpc", "only push inputs can be VPC inputs")
	}
	tags, err := mlvTagsIn(rjdMap(in, "tags"))
	if err != nil {
		return nil, err
	}
	st := s.mediaLive
	defer st.lock()()
	if r := st.token(req.op, rjdStr(in, "requestId")); r != nil {
		return map[string]any{"input": st.shapeInput(r)}, nil
	}
	doc, err := st.mlvInputDoc(typ, "", in, vpc)
	if err != nil {
		return nil, err
	}
	if vpc != nil {
		doc["vpc"] = rjdMap(in, "vpc")
	}
	id := st.newID("input", "")
	r, err := st.add("input", "", id, mlvArn("input:"+id), doc, tags)
	if err != nil {
		return nil, err
	}
	r.begin("state", "CREATING", "DETACHED", time.Now().Add(st.settle))
	st.remember(req.op, rjdStr(in, "requestId"), r)
	return map[string]any{"input": st.shapeInput(r)}, nil
}

func (s *Server) mlvCreatePartnerInput(req mlvRequest) (map[string]any, *mlvErr) {
	tags, err := mlvTagsIn(rjdMap(req.in, "tags"))
	if err != nil {
		return nil, err
	}
	st := s.mediaLive
	defer st.lock()()
	if r := st.token(req.op, rjdStr(req.in, "requestId")); r != nil {
		return map[string]any{"input": st.shapeInput(r)}, nil
	}
	src, err := st.live("input", "", rjdStr(req.in, "InputId"))
	if err != nil {
		return nil, err
	}
	if !mlvPushTypes[rjdStr(src.doc, "type")] || src.doc["inputClass"] != "SINGLE_PIPELINE" {
		return nil, mlvBad("only single-pipeline push inputs can have a partner input")
	}
	if len(mlvStrs(src.doc, "inputPartnerIds")) > 0 {
		return nil, mlvConflict("input %s already has a partner input", src.id)
	}
	id := st.newID("input", "")
	doc := mlvCopy(src.doc)
	doc["inputPartnerIds"] = []string{src.id}
	doc["destinations"] = mlvInputDestinations(rjdStr(src.doc, "type"), nil, 1, nil)
	r, err := st.add("input", "", id, mlvArn("input:"+id), doc, tags)
	if err != nil {
		return nil, err
	}
	srcDoc := mlvCopy(src.doc)
	srcDoc["inputPartnerIds"] = []string{id}
	_ = st.replace(src, srcDoc)
	r.begin("state", "CREATING", "DETACHED", time.Now().Add(st.settle))
	st.remember(req.op, rjdStr(req.in, "requestId"), r)
	return map[string]any{"input": st.shapeInput(r)}, nil
}

func (s *Server) mlvDescribeInput(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.get("input", "", rjdStr(req.in, "InputId"))
	if err != nil {
		return nil, err
	}
	return st.shapeInput(r), nil
}

func (s *Server) mlvListInputs(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	var items []any
	for _, r := range st.list("input", "") {
		items = append(items, st.shapeInput(r))
	}
	return mlvPage(req.in, items, "inputs")
}

func (s *Server) mlvUpdateInput(req mlvRequest) (map[string]any, *mlvErr) {
	in := req.in
	if flows := rjdList(in, "mediaConnectFlows"); flows != nil {
		if err := s.mlvCheckFlows("mediaConnectFlows", flows); err != nil {
			return nil, err
		}
	}
	st := s.mediaLive
	unlock := st.lock()
	r, err := st.live("input", "", rjdStr(in, "InputId"))
	if err != nil {
		unlock()
		return nil, err
	}
	vpcReq := rjdMap(r.doc, "vpc")
	unlock()
	vpc, err := s.mlvCheckVpc("vpc", vpcReq)
	if err != nil {
		return nil, err
	}
	defer st.lock()()
	if r, err = st.live("input", "", rjdStr(in, "InputId")); err != nil {
		return nil, err
	}
	for _, chID := range st.attachedChannels(r.id) {
		if ch, _ := st.get("channel", "", chID); ch != nil && ch.state() != "IDLE" {
			return nil, mlvConflict("input %s is attached to channel %s, which is %s", r.id, chID, ch.state())
		}
	}
	merged := mlvCopy(r.doc)
	merged["inputSecurityGroups"] = r.doc["securityGroups"]
	merged = mlvMerge(merged, in, append(mlvInputMembers, "inputSecurityGroups", "destinations")...)
	if _, ok := in["destinations"]; !ok {
		merged["destinations"] = r.doc["destinationRequests"]
	}
	typ := rjdStr(r.doc, "type")
	doc, err := st.mlvInputDoc(typ, r.id, merged, vpc)
	if err != nil {
		return nil, err
	}
	if _, ok := in["destinations"]; !ok && r.doc["destinations"] != nil {
		doc["destinations"] = r.doc["destinations"]
	}
	for _, k := range []string{"vpc", "inputPartnerIds"} {
		if v, ok := r.doc[k]; ok {
			doc[k] = v
		}
	}
	if err := st.replace(r, doc); err != nil {
		return nil, err
	}
	return map[string]any{"input": st.shapeInput(r)}, nil
}

func (s *Server) mlvDeleteInput(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.live("input", "", rjdStr(req.in, "InputId"))
	if err != nil {
		return nil, err
	}
	if err := st.deleteInput(r); err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (st *mlvStore) deleteInput(r *mlvRes) *mlvErr {
	if chans := st.attachedChannels(r.id); len(chans) > 0 {
		return mlvConflict("input %s is attached to channel %s", r.id, chans[0])
	}
	if s := r.state(); s == "DELETING" || s == "CREATING" {
		return mlvConflict("input %s is %s", r.id, s)
	}
	r.begin("state", "DELETING", "DELETED", time.Now().Add(st.settle))
	return nil
}

// Input security groups.

func mlvWhitelist(rules []any) ([]any, *mlvErr) {
	if len(rules) > 10 {
		return nil, mlvInvalid("whitelistRules", "an input security group takes at most 10 rules")
	}
	out := []any{}
	for i, raw := range rules {
		rm, _ := raw.(map[string]any)
		cidr := rjdStr(rm, "cidr")
		if _, _, err := net.ParseCIDR(cidr); err != nil {
			return nil, mlvInvalid(fmt.Sprintf("whitelistRules[%d].cidr", i), "%q is not a valid CIDR block", cidr)
		}
		out = append(out, map[string]any{"cidr": cidr})
	}
	return out, nil
}

func (st *mlvStore) shapeISG(r *mlvRes) map[string]any {
	out := r.shape()
	inputs, channels := []string{}, []string{}
	for _, in := range st.list("input", "") {
		for _, g := range mlvStrs(in.doc, "securityGroups") {
			if g == r.id {
				inputs = append(inputs, in.id)
				channels = append(channels, st.attachedChannels(in.id)...)
			}
		}
	}
	out["inputs"], out["channels"] = inputs, channels
	if out["state"] == "IDLE" && len(inputs) > 0 {
		out["state"] = "IN_USE"
	}
	return out
}

func (s *Server) mlvCreateISG(req mlvRequest) (map[string]any, *mlvErr) {
	rules, err := mlvWhitelist(rjdList(req.in, "whitelistRules"))
	if err != nil {
		return nil, err
	}
	tags, err := mlvTagsIn(rjdMap(req.in, "tags"))
	if err != nil {
		return nil, err
	}
	st := s.mediaLive
	defer st.lock()()
	id := st.newID("isg", "")
	r, err := st.add("isg", "", id, mlvArn("inputSecurityGroup:"+id), map[string]any{"whitelistRules": rules}, tags)
	if err != nil {
		return nil, err
	}
	r.set("state", "IDLE")
	return map[string]any{"securityGroup": st.shapeISG(r)}, nil
}

func (s *Server) mlvDescribeISG(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.get("isg", "", rjdStr(req.in, "InputSecurityGroupId"))
	if err != nil {
		return nil, err
	}
	return st.shapeISG(r), nil
}

func (s *Server) mlvListISGs(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	var items []any
	for _, r := range st.list("isg", "") {
		items = append(items, st.shapeISG(r))
	}
	return mlvPage(req.in, items, "inputSecurityGroups")
}

func (s *Server) mlvUpdateISG(req mlvRequest) (map[string]any, *mlvErr) {
	var rules []any
	if raw, ok := req.in["whitelistRules"]; ok {
		list, _ := raw.([]any)
		var err *mlvErr
		if rules, err = mlvWhitelist(list); err != nil {
			return nil, err
		}
	}
	tags, err := mlvTagsIn(rjdMap(req.in, "tags"))
	if err != nil {
		return nil, err
	}
	st := s.mediaLive
	defer st.lock()()
	r, err := st.live("isg", "", rjdStr(req.in, "InputSecurityGroupId"))
	if err != nil {
		return nil, err
	}
	if rules != nil {
		if err := st.replace(r, map[string]any{"whitelistRules": rules}); err != nil {
			return nil, err
		}
	}
	if _, ok := req.in["tags"]; ok {
		if err := st.setTags(r, tags); err != nil {
			return nil, err
		}
	}
	r.begin("state", "UPDATING", "IDLE", time.Now().Add(st.settle))
	return map[string]any{"securityGroup": st.shapeISG(r)}, nil
}

func (s *Server) mlvDeleteISG(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.live("isg", "", rjdStr(req.in, "InputSecurityGroupId"))
	if err != nil {
		return nil, err
	}
	if err := st.deleteISG(r); err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (st *mlvStore) deleteISG(r *mlvRes) *mlvErr {
	if inputs, _ := st.shapeISG(r)["inputs"].([]string); len(inputs) > 0 {
		return mlvConflict("input security group %s is used by input %s", r.id, inputs[0])
	}
	r.set("state", "DELETED")
	return nil
}
