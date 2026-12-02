package server

import (
	"fmt"
	"net"
	"regexp"
	"strings"
	"time"
)

// MediaLive Anywhere: networks (CREATING -> ACTIVE, UPDATING -> ACTIVE,
// DELETING -> DELETED), clusters (CREATING -> ACTIVE, DELETING -> DELETED),
// nodes (REGISTERING -> ACTIVE, DEREGISTERING -> DEREGISTERED), channel
// placement groups (ASSIGNING -> ASSIGNED, UNASSIGNING -> UNASSIGNED,
// DELETING -> DELETED) and SDI sources (IDLE or IN_USE by an input).

var mlvAnywhereHandlers = map[string]mlvHandler{
	"CreateNetwork": (*Server).mlvCreateNetwork, "DescribeNetwork": (*Server).mlvDescribeNetwork,
	"ListNetworks": (*Server).mlvListNetworks, "UpdateNetwork": (*Server).mlvUpdateNetwork, "DeleteNetwork": (*Server).mlvDeleteNetwork,
	"CreateCluster": (*Server).mlvCreateCluster, "DescribeCluster": (*Server).mlvDescribeCluster,
	"ListClusters": (*Server).mlvListClusters, "UpdateCluster": (*Server).mlvUpdateCluster, "DeleteCluster": (*Server).mlvDeleteCluster,
	"ListClusterAlerts": (*Server).mlvListClusterAlerts, "CreateNodeRegistrationScript": (*Server).mlvNodeScript,
	"CreateNode": (*Server).mlvCreateNode, "DescribeNode": (*Server).mlvDescribeNode, "ListNodes": (*Server).mlvListNodes,
	"UpdateNode": (*Server).mlvUpdateNode, "UpdateNodeState": (*Server).mlvUpdateNodeState, "DeleteNode": (*Server).mlvDeleteNode,
	"CreateChannelPlacementGroup": (*Server).mlvCreateCPG, "DescribeChannelPlacementGroup": (*Server).mlvDescribeCPG,
	"ListChannelPlacementGroups": (*Server).mlvListCPGs, "UpdateChannelPlacementGroup": (*Server).mlvUpdateCPG,
	"DeleteChannelPlacementGroup": (*Server).mlvDeleteCPG,
	"CreateSdiSource":             (*Server).mlvCreateSdi, "DescribeSdiSource": (*Server).mlvDescribeSdi, "ListSdiSources": (*Server).mlvListSdi,
	"UpdateSdiSource": (*Server).mlvUpdateSdi, "DeleteSdiSource": (*Server).mlvDeleteSdi,
}

// mlvAnywhereCreate is the shared create path: idempotency, cap, ID and ARN.
func (st *mlvStore) anywhereCreate(op, kind, parent, arnRes string, in, doc map[string]any) (*mlvRes, bool, *mlvErr) {
	if r := st.token(op, rjdStr(in, "requestId")); r != nil {
		return r, true, nil
	}
	tags, err := mlvTagsIn(rjdMap(in, "tags"))
	if err != nil {
		return nil, false, err
	}
	id := st.newID(kind, parent)
	res := arnRes + ":" + id
	if parent != "" {
		res = arnRes + ":" + parent + "/" + id
	}
	r, err := st.add(kind, parent, id, mlvArn(res), doc, tags)
	if err != nil {
		return nil, false, err
	}
	st.remember(op, rjdStr(in, "requestId"), r)
	return r, false, nil
}

// Networks.

func mlvNetworkDoc(in map[string]any) (map[string]any, *mlvErr) {
	doc := mlvPick(in, "name")
	pools, routes := rjdList(in, "ipPools"), rjdList(in, "routes")
	if len(pools) > mlvMaxRefs || len(routes) > mlvMaxRefs {
		return nil, mlvBad("a network takes at most %d IP pools and %d routes", mlvMaxRefs, mlvMaxRefs)
	}
	for i, p := range pools {
		pm, _ := p.(map[string]any)
		if _, _, err := net.ParseCIDR(rjdStr(pm, "cidr")); err != nil {
			return nil, mlvInvalid(fmt.Sprintf("ipPools[%d].cidr", i), "%q is not a CIDR block", rjdStr(pm, "cidr"))
		}
	}
	for i, r := range routes {
		rm, _ := r.(map[string]any)
		if _, _, err := net.ParseCIDR(rjdStr(rm, "cidr")); err != nil || net.ParseIP(rjdStr(rm, "gateway")) == nil {
			return nil, mlvInvalid(fmt.Sprintf("routes[%d]", i), "routes need a CIDR block and a gateway IP address")
		}
	}
	doc["ipPools"], doc["routes"] = pools, routes
	return doc, nil
}

func (st *mlvStore) shapeNetwork(r *mlvRes) map[string]any {
	out := r.shape()
	clusters := []string{}
	for _, c := range st.list("cluster", "") {
		for _, m := range rjdList(rjdMap(c.doc, "networkSettings"), "interfaceMappings") {
			if mm, _ := m.(map[string]any); rjdStr(mm, "networkId") == r.id {
				clusters = append(clusters, c.id)
				break
			}
		}
	}
	out["associatedClusterIds"] = clusters
	return out
}

func (s *Server) mlvCreateNetwork(req mlvRequest) (map[string]any, *mlvErr) {
	doc, err := mlvNetworkDoc(req.in)
	if err != nil {
		return nil, err
	}
	st := s.mediaLive
	defer st.lock()()
	r, seen, err := st.anywhereCreate(req.op, "network", "", "network", req.in, doc)
	if err != nil {
		return nil, err
	}
	if !seen {
		r.begin("state", "CREATING", "ACTIVE", time.Now().Add(st.settle))
	}
	return st.shapeNetwork(r), nil
}

func (s *Server) mlvDescribeNetwork(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.get("network", "", rjdStr(req.in, "NetworkId"))
	if err != nil {
		return nil, err
	}
	return st.shapeNetwork(r), nil
}

func (s *Server) mlvListNetworks(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	var items []any
	for _, r := range st.list("network", "") {
		items = append(items, st.shapeNetwork(r))
	}
	return mlvPage(req.in, items, "networks")
}

func (s *Server) mlvUpdateNetwork(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.live("network", "", rjdStr(req.in, "NetworkId"))
	if err != nil {
		return nil, err
	}
	if r.state() != "ACTIVE" {
		return nil, mlvConflict("network %s is %s", r.id, r.state())
	}
	doc, err := mlvNetworkDoc(mlvMerge(r.doc, req.in, "name", "ipPools", "routes"))
	if err != nil {
		return nil, err
	}
	if err := st.replace(r, doc); err != nil {
		return nil, err
	}
	r.begin("state", "UPDATING", "ACTIVE", time.Now().Add(st.settle))
	return st.shapeNetwork(r), nil
}

func (s *Server) mlvDeleteNetwork(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.live("network", "", rjdStr(req.in, "NetworkId"))
	if err != nil {
		return nil, err
	}
	if c := mlvStrs(st.shapeNetwork(r), "associatedClusterIds"); len(c) > 0 {
		return nil, mlvConflict("network %s is used by cluster %s", r.id, c[0])
	}
	r.begin("state", "DELETING", "DELETED", time.Now().Add(st.settle))
	return st.shapeNetwork(r), nil
}

// Clusters.

func (st *mlvStore) clusterNetwork(ns map[string]any) *mlvErr {
	maps := rjdList(ns, "interfaceMappings")
	if len(maps) > mlvMaxRefs {
		return mlvBad("a cluster takes at most %d interface mappings", mlvMaxRefs)
	}
	for i, m := range maps {
		mm, _ := m.(map[string]any)
		if _, err := st.live("network", "", rjdStr(mm, "networkId")); err != nil {
			return mlvInvalid(fmt.Sprintf("networkSettings.interfaceMappings[%d].networkId", i), "network %q does not exist", rjdStr(mm, "networkId"))
		}
	}
	return nil
}

func (st *mlvStore) shapeCluster(r *mlvRes) map[string]any {
	out := r.shape()
	ids := []string{}
	for _, ch := range st.list("channel", "") {
		if rjdStr(rjdMap(ch.doc, "anywhereSettings"), "clusterId") == r.id {
			ids = append(ids, ch.id)
		}
	}
	out["channelIds"] = ids
	return out
}

func (s *Server) mlvCreateCluster(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	if arn := rjdStr(req.in, "instanceRoleArn"); arn != "" && !mlvIAMRoleArn.MatchString(arn) {
		return nil, mlvBad("instanceRoleArn must be an IAM role ARN")
	}
	ns := rjdMap(req.in, "networkSettings")
	if err := st.clusterNetwork(ns); err != nil {
		return nil, err
	}
	doc := mlvPick(req.in, "name", "instanceRoleArn", "networkSettings")
	doc["clusterType"] = "ON_PREMISES"
	r, seen, err := st.anywhereCreate(req.op, "cluster", "", "cluster", req.in, doc)
	if err != nil {
		return nil, err
	}
	if !seen {
		r.begin("state", "CREATING", "ACTIVE", time.Now().Add(st.settle))
	}
	return st.shapeCluster(r), nil
}

func (s *Server) mlvDescribeCluster(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.get("cluster", "", rjdStr(req.in, "ClusterId"))
	if err != nil {
		return nil, err
	}
	return st.shapeCluster(r), nil
}

func (s *Server) mlvListClusters(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	var items []any
	for _, r := range st.list("cluster", "") {
		items = append(items, st.shapeCluster(r))
	}
	return mlvPage(req.in, items, "clusters")
}

// activeCluster finds a live cluster that has finished creating.
func (st *mlvStore) activeCluster(id string) (*mlvRes, *mlvErr) {
	r, err := st.live("cluster", "", id)
	if err != nil {
		return nil, err
	}
	if r.state() != "ACTIVE" {
		return nil, mlvConflict("cluster %s is %s", id, r.state())
	}
	return r, nil
}

func (s *Server) mlvUpdateCluster(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.activeCluster(rjdStr(req.in, "ClusterId"))
	if err != nil {
		return nil, err
	}
	doc := mlvMerge(r.doc, req.in, "name")
	if ns := rjdMap(req.in, "networkSettings"); ns != nil {
		merged := mlvMerge(rjdMap(r.doc, "networkSettings"), ns, "defaultRoute", "interfaceMappings")
		if err := st.clusterNetwork(merged); err != nil {
			return nil, err
		}
		doc["networkSettings"] = merged
	}
	if err := st.replace(r, doc); err != nil {
		return nil, err
	}
	return st.shapeCluster(r), nil
}

func (s *Server) mlvDeleteCluster(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.activeCluster(rjdStr(req.in, "ClusterId"))
	if err != nil {
		return nil, err
	}
	if n := len(st.list("node", r.id)); n > 0 {
		return nil, mlvConflict("cluster %s still has %d nodes", r.id, n)
	}
	if ch := mlvStrs(st.shapeCluster(r), "channelIds"); len(ch) > 0 {
		return nil, mlvConflict("channel %s runs on cluster %s", ch[0], r.id)
	}
	for _, cpg := range st.list("cpg", r.id) {
		cpg.set("state", "DELETED")
	}
	r.begin("state", "DELETING", "DELETED", time.Now().Add(st.settle))
	return st.shapeCluster(r), nil
}

// ListClusterAlerts: a node that isn't connected raises an alert.
func (s *Server) mlvListClusterAlerts(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.get("cluster", "", rjdStr(req.in, "ClusterId"))
	if err != nil {
		return nil, err
	}
	var alerts []any
	for _, n := range st.list("node", r.id) {
		if n.states["connectionState"].status == "DISCONNECTED" {
			alerts = append(alerts, map[string]any{"alertType": "NODE_DISCONNECTED", "id": r.id + "-" + n.id, "nodeId": n.id,
				"message": fmt.Sprintf("Node %s is not connected", n.id), "setTimestamp": mlvTime(n.created), "state": "SET"})
		}
	}
	return mlvAlerts(req.in, alerts)
}

// Nodes.

// nodeMappings checks node interface mappings against the cluster's logical
// interfaces.
func mlvNodeMappings(cluster *mlvRes, maps []any) *mlvErr {
	if len(maps) > mlvMaxRefs {
		return mlvBad("a node takes at most %d interface mappings", mlvMaxRefs)
	}
	logical := map[string]bool{}
	for _, m := range rjdList(rjdMap(cluster.doc, "networkSettings"), "interfaceMappings") {
		mm, _ := m.(map[string]any)
		logical[rjdStr(mm, "logicalInterfaceName")] = true
	}
	for i, m := range maps {
		if mm, _ := m.(map[string]any); !logical[rjdStr(mm, "logicalInterfaceName")] {
			return mlvInvalid(fmt.Sprintf("nodeInterfaceMappings[%d].logicalInterfaceName", i), "cluster %s has no logical interface %q", cluster.id, rjdStr(mm, "logicalInterfaceName"))
		}
	}
	return nil
}

func (st *mlvStore) shapeNode(r *mlvRes) map[string]any {
	out := r.shape()
	out["clusterId"] = r.parent
	cpgs := []string{}
	for _, cpg := range st.list("cpg", r.parent) {
		for _, n := range mlvStrs(cpg.doc, "nodes") {
			if n == r.id {
				cpgs = append(cpgs, cpg.id)
			}
		}
	}
	out["channelPlacementGroups"] = cpgs
	out["instanceArn"] = fmt.Sprintf("arn:aws:ssm:%s:%s:managed-instance/mi-%s", mlvRegion, mlvAccount, r.id+"0000000000")
	return out
}

func (s *Server) mlvCreateNode(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	cluster, err := st.activeCluster(rjdStr(req.in, "ClusterId"))
	if err != nil {
		return nil, err
	}
	maps := rjdList(req.in, "nodeInterfaceMappings")
	if err := mlvNodeMappings(cluster, maps); err != nil {
		return nil, err
	}
	doc := mlvPick(req.in, "name")
	doc["role"] = "ACTIVE"
	if role := rjdStr(req.in, "role"); role != "" {
		doc["role"] = role
	}
	mapped := []any{}
	for i, m := range maps {
		raw, _ := m.(map[string]any)
		mm := mlvCopy(raw)
		mm["physicalInterfaceIpAddresses"] = []any{fmt.Sprintf("192.168.10.%d", 10+i)}
		mapped = append(mapped, mm)
	}
	doc["nodeInterfaceMappings"], doc["sdiSourceMappings"] = mapped, []any{}
	r, seen, err := st.anywhereCreate(req.op, "node", cluster.id, "node", req.in, doc)
	if err != nil {
		return nil, err
	}
	if !seen {
		now := time.Now().Add(st.settle)
		r.begin("state", "REGISTERING", "ACTIVE", now)
		r.begin("connectionState", "DISCONNECTED", "CONNECTED", now)
	}
	return st.shapeNode(r), nil
}

func (s *Server) mlvDescribeNode(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.get("node", rjdStr(req.in, "ClusterId"), rjdStr(req.in, "NodeId"))
	if err != nil {
		return nil, err
	}
	return st.shapeNode(r), nil
}

func (s *Server) mlvListNodes(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	cluster, err := st.live("cluster", "", rjdStr(req.in, "ClusterId"))
	if err != nil {
		return nil, err
	}
	var items []any
	for _, r := range st.list("node", cluster.id) {
		out := st.shapeNode(r)
		out["managedInstanceId"] = "mi-" + r.id + "0000000000"
		items = append(items, out)
	}
	return mlvPage(req.in, items, "nodes")
}

func (s *Server) mlvUpdateNode(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.live("node", rjdStr(req.in, "ClusterId"), rjdStr(req.in, "NodeId"))
	if err != nil {
		return nil, err
	}
	doc := mlvMerge(r.doc, req.in, "name", "role")
	if raw, ok := req.in["sdiSourceMappings"]; ok {
		maps, _ := raw.([]any)
		if len(maps) > mlvMaxRefs {
			return nil, mlvBad("a node takes at most %d SDI source mappings", mlvMaxRefs)
		}
		for i, m := range maps {
			mm, _ := m.(map[string]any)
			if id := rjdStr(mm, "sdiSource"); id != "" {
				if _, err := st.live("sdi", "", id); err != nil {
					return nil, mlvInvalid(fmt.Sprintf("sdiSourceMappings[%d].sdiSource", i), "SDI source %q does not exist", id)
				}
			}
		}
		doc["sdiSourceMappings"] = maps
	}
	if err := st.replace(r, doc); err != nil {
		return nil, err
	}
	return st.shapeNode(r), nil
}

func (s *Server) mlvUpdateNodeState(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.live("node", rjdStr(req.in, "ClusterId"), rjdStr(req.in, "NodeId"))
	if err != nil {
		return nil, err
	}
	if cur := r.state(); cur != "ACTIVE" && cur != "DRAINING" {
		return nil, mlvConflict("node %s is %s", r.id, cur)
	}
	if want := rjdStr(req.in, "state"); want != "" {
		r.set("state", want)
	}
	return st.shapeNode(r), nil
}

func (s *Server) mlvDeleteNode(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.live("node", rjdStr(req.in, "ClusterId"), rjdStr(req.in, "NodeId"))
	if err != nil {
		return nil, err
	}
	if s := r.state(); s == "DEREGISTERING" || s == "REGISTERING" {
		return nil, mlvConflict("node %s is %s", r.id, s)
	}
	if cpgs := mlvStrs(st.shapeNode(r), "channelPlacementGroups"); len(cpgs) > 0 {
		return nil, mlvConflict("node %s is in channel placement group %s", r.id, cpgs[0])
	}
	r.begin("state", "DEREGISTERING", "DEREGISTERED", time.Now().Add(st.settle))
	return st.shapeNode(r), nil
}

func (s *Server) mlvNodeScript(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	cluster, err := st.activeCluster(rjdStr(req.in, "ClusterId"))
	if err != nil {
		return nil, err
	}
	if err := mlvNodeMappings(cluster, rjdList(req.in, "nodeInterfaceMappings")); err != nil {
		return nil, err
	}
	name, role := rjdStr(req.in, "name"), rjdStr(req.in, "role")
	if role == "" {
		role = "ACTIVE"
	}
	if !mlvNodeName.MatchString(name) {
		return nil, mlvBad("node names are 1 to 128 letters, digits, '.', '_' or '-'")
	}
	if role != "ACTIVE" && role != "BACKUP" {
		return nil, mlvBad("role must be ACTIVE or BACKUP")
	}
	// Every caller-derived value is validated above and single-quoted here.
	script := "#!/bin/bash\n# MediaLive Anywhere node registration (Stackyard)\nset -euo pipefail\n" +
		"medialive-anywhere-register --region " + mlvShellQuote(mlvRegion) + " --cluster-id " + mlvShellQuote(cluster.id) +
		" --node-name " + mlvShellQuote(name) + " --role " + mlvShellQuote(role) + "\n"
	return map[string]any{"nodeRegistrationScript": script}, nil
}

// mlvNodeName is what a node name may hold in a registration script (the
// model gives no pattern).
var mlvNodeName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

// mlvIAMRoleArn matches an IAM role ARN (role paths allowed).
var mlvIAMRoleArn = regexp.MustCompile(`^arn:aws[a-z-]*:iam::[0-9]{12}:role/[A-Za-z0-9+=,.@_/-]{1,512}$`)

// mlvShellQuote single-quotes v for a POSIX shell: inside single quotes
// nothing is special, and each single quote becomes close-quote, backslash,
// quote, open-quote.
func mlvShellQuote(v string) string {
	return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'"
}

// Channel placement groups.

func (st *mlvStore) cpgNodes(cluster string, nodes []string) *mlvErr {
	if len(nodes) > mlvMaxRefs {
		return mlvBad("a channel placement group takes at most %d nodes", mlvMaxRefs)
	}
	for _, n := range nodes {
		if _, err := st.live("node", cluster, n); err != nil {
			return mlvInvalid("nodes", "cluster %s has no node %s", cluster, n)
		}
	}
	return nil
}

func (st *mlvStore) shapeCPG(r *mlvRes) map[string]any {
	out := r.shape()
	out["clusterId"] = r.parent
	ids := []string{}
	for _, ch := range st.list("channel", "") {
		if rjdStr(rjdMap(ch.doc, "anywhereSettings"), "channelPlacementGroupId") == r.id {
			ids = append(ids, ch.id)
		}
	}
	out["channels"] = ids
	return out
}

func (r *mlvRes) assign(st *mlvStore) {
	if len(mlvStrs(r.doc, "nodes")) > 0 {
		r.begin("state", "ASSIGNING", "ASSIGNED", time.Now().Add(st.settle))
	} else if r.state() == "" {
		r.set("state", "UNASSIGNED")
	} else {
		r.begin("state", "UNASSIGNING", "UNASSIGNED", time.Now().Add(st.settle))
	}
}

func (s *Server) mlvCreateCPG(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	cluster, err := st.activeCluster(rjdStr(req.in, "ClusterId"))
	if err != nil {
		return nil, err
	}
	if err := st.cpgNodes(cluster.id, rjdStrings(req.in, "nodes")); err != nil {
		return nil, err
	}
	doc := mlvPick(req.in, "name", "nodes")
	r, seen, err := st.anywhereCreate(req.op, "cpg", cluster.id, "channelPlacementGroup", req.in, doc)
	if err != nil {
		return nil, err
	}
	if !seen {
		r.assign(st)
	}
	return st.shapeCPG(r), nil
}

func (s *Server) mlvDescribeCPG(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.get("cpg", rjdStr(req.in, "ClusterId"), rjdStr(req.in, "ChannelPlacementGroupId"))
	if err != nil {
		return nil, err
	}
	return st.shapeCPG(r), nil
}

func (s *Server) mlvListCPGs(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	cluster, err := st.live("cluster", "", rjdStr(req.in, "ClusterId"))
	if err != nil {
		return nil, err
	}
	var items []any
	for _, r := range st.list("cpg", cluster.id) {
		items = append(items, st.shapeCPG(r))
	}
	return mlvPage(req.in, items, "channelPlacementGroups")
}

func (s *Server) mlvUpdateCPG(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.live("cpg", rjdStr(req.in, "ClusterId"), rjdStr(req.in, "ChannelPlacementGroupId"))
	if err != nil {
		return nil, err
	}
	doc := mlvMerge(r.doc, req.in, "name", "nodes")
	if _, ok := req.in["nodes"]; ok {
		if err := st.cpgNodes(r.parent, rjdStrings(req.in, "nodes")); err != nil {
			return nil, err
		}
	}
	if err := st.replace(r, doc); err != nil {
		return nil, err
	}
	if _, ok := req.in["nodes"]; ok {
		r.assign(st)
	}
	return st.shapeCPG(r), nil
}

func (s *Server) mlvDeleteCPG(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.live("cpg", rjdStr(req.in, "ClusterId"), rjdStr(req.in, "ChannelPlacementGroupId"))
	if err != nil {
		return nil, err
	}
	if ch := mlvStrs(st.shapeCPG(r), "channels"); len(ch) > 0 {
		return nil, mlvConflict("channel %s uses channel placement group %s", ch[0], r.id)
	}
	r.begin("state", "DELETING", "DELETED", time.Now().Add(st.settle))
	return st.shapeCPG(r), nil
}

// SDI sources.

func (st *mlvStore) shapeSdi(r *mlvRes) map[string]any {
	out := r.shape()
	inputs := []string{}
	for _, in := range st.list("input", "") {
		for _, id := range mlvStrs(in.doc, "sdiSources") {
			if id == r.id {
				inputs = append(inputs, in.id)
			}
		}
	}
	out["inputs"] = inputs
	if out["state"] == "IDLE" && len(inputs) > 0 {
		out["state"] = "IN_USE"
	}
	return out
}

func (s *Server) mlvCreateSdi(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	doc := mlvMerge(map[string]any{"mode": "QUADRANT", "type": "SINGLE"}, req.in, "name", "mode", "type")
	r, seen, err := st.anywhereCreate(req.op, "sdi", "", "sdiSource", req.in, doc)
	if err != nil {
		return nil, err
	}
	if !seen {
		r.set("state", "IDLE")
	}
	return map[string]any{"sdiSource": st.shapeSdi(r)}, nil
}

func (s *Server) mlvDescribeSdi(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.get("sdi", "", rjdStr(req.in, "SdiSourceId"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"sdiSource": st.shapeSdi(r)}, nil
}

func (s *Server) mlvListSdi(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	var items []any
	for _, r := range st.list("sdi", "") {
		items = append(items, st.shapeSdi(r))
	}
	return mlvPage(req.in, items, "sdiSources")
}

func (s *Server) mlvUpdateSdi(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.live("sdi", "", rjdStr(req.in, "SdiSourceId"))
	if err != nil {
		return nil, err
	}
	if err := st.replace(r, mlvMerge(r.doc, req.in, "name", "mode", "type")); err != nil {
		return nil, err
	}
	return map[string]any{"sdiSource": st.shapeSdi(r)}, nil
}

func (s *Server) mlvDeleteSdi(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.live("sdi", "", rjdStr(req.in, "SdiSourceId"))
	if err != nil {
		return nil, err
	}
	if in := mlvStrs(st.shapeSdi(r), "inputs"); len(in) > 0 {
		return nil, mlvConflict("SDI source %s is used by input %s", r.id, in[0])
	}
	r.set("state", "DELETED")
	return map[string]any{"sdiSource": st.shapeSdi(r)}, nil
}
