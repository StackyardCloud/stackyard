package server

import (
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/stackyard/stackyard/internal/services/ec2"
)

// GameLift FleetIQ (game server groups and game servers) and VPC peering.
// A game server group launches its MinSize instances (at most
// glftMaxGroupLaunch) in the EC2 store from the caller's launch template
// (NEW -> ACTIVATING -> ACTIVE); deleting it (DELETE_SCHEDULED -> DELETING ->
// DELETED) terminates them unless the RETAIN option keeps them. Game servers
// register on those instances; a claim lasts 60 seconds unless the server is
// marked UTILIZED. VPC peering authorizations and connections check the peer
// VPC in the EC2 store. EC2 is always called with the GameLift lock released.

const (
	glftClaimTTL   = 60 * time.Second
	glftFleetIQAMI = "ami-0f1e2d3c4b5a69788"
	glftGroupTag   = "gamelift:GameServerGroup"
)

type glftGroup struct {
	name, arn, roleArn, reason, asgArn string
	spec                               map[string]any
	m                                  glftMachine
	suspended                          []string
	created, updated, deleted          time.Time
	instances                          []string
	servers                            map[string]*glftServer
}

type glftServer struct {
	id, instance, conn, data, claim, util string
	registered, lastClaim, lastHealth     time.Time
	claimUntil                            time.Time
}

// glftGSInstance is the FleetIQ form of an EC2 instance ID: GameLift's model
// requires i- plus 17 characters, so shorter Stackyard EC2 IDs are zero-padded.
func glftGSInstance(ec2ID string) string {
	rest := strings.TrimPrefix(ec2ID, "i-")
	if len(rest) < 17 {
		rest = strings.Repeat("0", 17-len(rest)) + rest
	}
	return "i-" + rest
}

func (g *glftGroup) payload() map[string]any {
	out := glftPick(g.spec, "InstanceDefinitions", "BalancingStrategy", "GameServerProtectionPolicy")
	out["GameServerGroupName"], out["GameServerGroupArn"], out["RoleArn"] = g.name, g.arn, g.roleArn
	out["AutoScalingGroupArn"], out["Status"], out["SuspendedActions"] = g.asgArn, g.m.state, cborAnyStrings(g.suspended)
	out["CreationTime"], out["LastUpdatedTime"] = glftEpoch(g.created), glftEpoch(g.updated)
	if g.reason != "" {
		out["StatusReason"] = g.reason
	}
	return out
}

func (g *glftGroup) serverPayload(sv *glftServer) map[string]any {
	out := map[string]any{
		"GameServerGroupName": g.name, "GameServerGroupArn": g.arn, "GameServerId": sv.id, "InstanceId": sv.instance,
		"UtilizationStatus": sv.util, "RegistrationTime": glftEpoch(sv.registered), "LastClaimTime": glftEpoch(sv.lastClaim),
		"LastHealthCheckTime": glftEpoch(sv.lastHealth),
	}
	if sv.conn != "" {
		out["ConnectionInfo"] = sv.conn
	}
	if sv.data != "" {
		out["GameServerData"] = sv.data
	}
	if sv.claim != "" {
		out["ClaimStatus"] = sv.claim
	}
	return out
}

func (st *glftStore) settleGroupsLocked(now time.Time) {
	for name, g := range st.groups {
		if slices.Contains(g.m.advance(now), "DELETED") {
			g.deleted = now
		}
		if g.m.state == "DELETED" && now.Sub(g.deleted) > glftGoneTTL {
			delete(st.groups, name)
			delete(st.tags, g.arn)
		}
		for _, sv := range g.servers {
			if sv.claim != "" && !now.Before(sv.claimUntil) {
				sv.claim = ""
			}
		}
	}
}

func (st *glftStore) groupLocked(nameOrArn string) (*glftGroup, *cborErr) {
	g := st.groups[glftTail(nameOrArn)]
	if g == nil {
		return nil, glftNotFound("game server group %s was not found", nameOrArn)
	}
	return g, nil
}

func (st *glftStore) liveGroupLocked(nameOrArn string) (*glftGroup, *cborErr) {
	g, err := st.groupLocked(nameOrArn)
	if err != nil {
		return nil, err
	}
	switch g.m.state {
	case "DELETE_SCHEDULED", "DELETING", "DELETED":
		return nil, glftBad("game server group %s is %s", g.name, g.m.state)
	}
	return g, nil
}

func (s *Server) glftCreateGameServerGroup(req cborRequest) (map[string]any, *cborErr) {
	in := req.in
	name := cborStr(in, "GameServerGroupName")
	minSize, maxSize := cborNum(in, "MinSize", 0), cborNum(in, "MaxSize", 1)
	if minSize > maxSize {
		return nil, glftBad("MinSize %d is above MaxSize %d", minSize, maxSize)
	}
	lt := cborObj(in, "LaunchTemplate")
	ltID, ltName := cborStr(lt, "LaunchTemplateId"), cborStr(lt, "LaunchTemplateName")
	if (ltID == "") == (ltName == "") {
		return nil, glftBad("LaunchTemplate needs exactly one of LaunchTemplateId and LaunchTemplateName")
	}
	tags, err := glftTagsIn(in)
	if err != nil {
		return nil, err
	}
	st := s.gamelift
	st.mu.Lock()
	st.settleLocked()
	if st.groups[name] != nil {
		st.mu.Unlock()
		return nil, glftConflict("game server group %s already exists", name)
	}
	live := 0
	for _, other := range st.groups {
		if other.m.state != "DELETED" {
			live++
		}
	}
	if live >= glftMaxGroups {
		st.mu.Unlock()
		return nil, glftLimit("an account can have at most %d game server groups", glftMaxGroups)
	}
	glftEvict(st.groups, glftMaxGroupRecords, func(g *glftGroup) (time.Time, bool) { return g.deleted, g.m.state == "DELETED" },
		func(name string) {
			delete(st.tags, st.groups[name].arn)
			delete(st.groups, name)
		})
	if len(st.groups) >= glftMaxGroupRecords {
		st.mu.Unlock()
		return nil, glftLimit("at most %d game server group records can be kept; wait for deletions to finish", glftMaxGroupRecords)
	}
	// Reserve the name before launching, so a concurrent create can't race the EC2 calls.
	now := st.now()
	g := &glftGroup{
		name: name, arn: glftArn("gameservergroup", name), roleArn: cborStr(in, "RoleArn"), created: now, updated: now,
		asgArn: "arn:aws:autoscaling:" + glftRegion + ":" + glftAccount + ":autoScalingGroup:" + glftNewID("asg") +
			":autoScalingGroupName/gamelift-gameservergroup-" + name,
		spec: glftPick(in, "InstanceDefinitions", "BalancingStrategy", "GameServerProtectionPolicy", "AutoScalingPolicy",
			"VpcSubnets", "LaunchTemplate", "MinSize", "MaxSize"),
		servers: map[string]*glftServer{}, suspended: []string{},
	}
	if g.spec["BalancingStrategy"] == nil {
		g.spec["BalancingStrategy"] = "SPOT_PREFERRED"
	}
	if g.spec["GameServerProtectionPolicy"] == nil {
		g.spec["GameServerProtectionPolicy"] = "NO_PROTECTION"
	}
	g.m.set(st, "NEW")
	st.groups[name] = g
	st.mu.Unlock()

	release := func(e *cborErr) (map[string]any, *cborErr) {
		st.mu.Lock()
		if st.groups[name] == g {
			delete(st.groups, name)
		}
		st.mu.Unlock()
		return nil, e
	}
	if !s.glftLaunchTemplateExists(ltID, ltName) {
		return release(glftBad("launch template %s%s was not found", ltID, ltName))
	}
	defs := cborList(in, "InstanceDefinitions")
	if len(defs) == 0 {
		return release(glftBad("InstanceDefinitions is required"))
	}
	def, _ := defs[0].(map[string]any)
	subnet := ""
	if subnets := cborStrings(in, "VpcSubnets"); len(subnets) > 0 {
		subnet = subnets[0]
	}
	var launched []string
	if n := min(minSize, glftMaxGroupLaunch); n > 0 {
		res, err := s.ec2.RunInstances(glftFleetIQAMI, cborStr(def, "InstanceType"), "", subnet, "", nil, int32(n), int32(n),
			[]ec2.Tag{{Key: glftGroupTag, Value: name}})
		if err != nil {
			return release(glftBad("instances could not be launched: %v", err))
		}
		for _, inst := range res.Instances {
			launched = append(launched, inst.ID)
		}
	}
	st.mu.Lock()
	if st.groups[name] != g || g.m.state != "NEW" {
		// Deleted while EC2 was launching: don't leave its instances behind.
		st.mu.Unlock()
		if len(launched) > 0 {
			_, _ = s.ec2.TerminateInstances(launched)
		}
		return nil, glftConflict("game server group %s was deleted while it was being created", name)
	}
	defer st.mu.Unlock()
	g.instances = launched
	g.m.set(st, "NEW", "ACTIVATING", "ACTIVE")
	st.setTagsLocked(g.arn, tags)
	return map[string]any{"GameServerGroup": g.payload()}, nil
}

func glftDescribeGameServerGroup(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	g, err := st.groupLocked(cborStr(in, "GameServerGroupName"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"GameServerGroup": g.payload()}, nil
}

func glftListGameServerGroups(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	items := []any{}
	for _, name := range glftSortedKeys(st.groups) {
		items = append(items, st.groups[name].payload())
	}
	page, next, err := glftPage(in, items)
	if err != nil {
		return nil, err
	}
	return map[string]any{"GameServerGroups": page, "NextToken": next}, nil
}

func glftUpdateGameServerGroup(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	g, err := st.liveGroupLocked(cborStr(in, "GameServerGroupName"))
	if err != nil {
		return nil, err
	}
	g.spec = glftMerge(g.spec, in, "InstanceDefinitions", "GameServerProtectionPolicy", "BalancingStrategy")
	if v := cborStr(in, "RoleArn"); v != "" {
		g.roleArn = v
	}
	g.updated = st.now()
	return map[string]any{"GameServerGroup": g.payload()}, nil
}

func glftGroupActions(suspend bool) glftFn {
	return func(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
		g, err := st.liveGroupLocked(cborStr(in, "GameServerGroupName"))
		if err != nil {
			return nil, err
		}
		key := "ResumeActions"
		if suspend {
			key = "SuspendActions"
		}
		next := slices.Clone(g.suspended)
		for _, a := range cborStrings(in, key) {
			if suspend && !slices.Contains(next, a) {
				next = append(next, a)
			} else if !suspend {
				next = slices.DeleteFunc(next, func(x string) bool { return x == a })
			}
		}
		g.suspended, g.updated = next, st.now()
		return map[string]any{"GameServerGroup": g.payload()}, nil
	}
}

func (s *Server) glftDeleteGameServerGroup(req cborRequest) (map[string]any, *cborErr) {
	st := s.gamelift
	st.mu.Lock()
	st.settleLocked()
	g, err := st.liveGroupLocked(cborStr(req.in, "GameServerGroupName"))
	if err != nil {
		st.mu.Unlock()
		return nil, err
	}
	option := cborStr(req.in, "DeleteOption")
	if option == "" {
		option = "SAFE_DELETE"
	}
	if option == "SAFE_DELETE" {
		for _, sv := range g.servers {
			if sv.claim != "" || sv.util == "UTILIZED" {
				st.mu.Unlock()
				return nil, glftBad("game server %s is in use; SAFE_DELETE waits for idle game servers", sv.id)
			}
		}
	}
	g.m.set(st, "DELETE_SCHEDULED", "DELETING", "DELETED")
	g.updated = st.now()
	var terminate []string
	if option != "RETAIN" {
		terminate = slices.Clone(g.instances)
	}
	out := map[string]any{"GameServerGroup": g.payload()}
	st.mu.Unlock()
	if len(terminate) > 0 {
		// Instances already gone from EC2 need no termination.
		_, _ = s.ec2.TerminateInstances(terminate)
	}
	return out, nil
}

func (s *Server) glftDescribeGameServerInstances(req cborRequest) (map[string]any, *cborErr) {
	st := s.gamelift
	st.mu.Lock()
	st.settleLocked()
	g, err := st.groupLocked(cborStr(req.in, "GameServerGroupName"))
	if err != nil {
		st.mu.Unlock()
		return nil, err
	}
	name, arn, ids := g.name, g.arn, slices.Clone(g.instances)
	st.mu.Unlock()
	if want := cborStrings(req.in, "InstanceIds"); len(want) > 0 {
		ids = slices.DeleteFunc(ids, func(id string) bool { return !slices.Contains(want, glftGSInstance(id)) })
	}
	state := map[string]string{}
	if len(ids) > 0 {
		for _, res := range s.ec2.DescribeInstances(ids) {
			for _, inst := range res.Instances {
				state[inst.ID] = inst.StateName
			}
		}
	}
	items := []any{}
	sort.Strings(ids)
	for _, id := range ids {
		status := "ACTIVE"
		switch state[id] {
		case "", "terminated":
			continue
		case "stopping", "stopped", "shutting-down":
			status = "DRAINING"
		}
		items = append(items, map[string]any{"GameServerGroupName": name, "GameServerGroupArn": arn, "InstanceId": glftGSInstance(id), "InstanceStatus": status})
	}
	page, next, perr := glftPage(req.in, items)
	if perr != nil {
		return nil, perr
	}
	return map[string]any{"GameServerInstances": page, "NextToken": next}, nil
}

// ---- game servers ----

func glftRegisterGameServer(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	g, err := st.liveGroupLocked(cborStr(in, "GameServerGroupName"))
	if err != nil {
		return nil, err
	}
	if g.m.state != "ACTIVE" {
		return nil, glftBad("game server group %s is %s", g.name, g.m.state)
	}
	id, instance := cborStr(in, "GameServerId"), cborStr(in, "InstanceId")
	if g.servers[id] != nil {
		return nil, glftConflict("game server %s is already registered", id)
	}
	if !slices.ContainsFunc(g.instances, func(id string) bool { return glftGSInstance(id) == instance }) {
		return nil, glftBad("instance %s is not part of game server group %s", instance, g.name)
	}
	if len(g.servers) >= glftMaxGameServers {
		return nil, glftLimit("a game server group can have at most %d game servers", glftMaxGameServers)
	}
	sv := &glftServer{id: id, instance: instance, conn: cborStr(in, "ConnectionInfo"), data: cborStr(in, "GameServerData"),
		util: "AVAILABLE", registered: st.now()}
	g.servers[id] = sv
	return map[string]any{"GameServer": g.serverPayload(sv)}, nil
}

func (st *glftStore) serverLocked(in map[string]any) (*glftGroup, *glftServer, *cborErr) {
	g, err := st.groupLocked(cborStr(in, "GameServerGroupName"))
	if err != nil {
		return nil, nil, err
	}
	id := cborStr(in, "GameServerId")
	sv := g.servers[id]
	if sv == nil {
		return nil, nil, glftNotFound("game server %s was not found in %s", id, g.name)
	}
	return g, sv, nil
}

func glftDescribeGameServer(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	g, sv, err := st.serverLocked(in)
	if err != nil {
		return nil, err
	}
	return map[string]any{"GameServer": g.serverPayload(sv)}, nil
}

func glftDeregisterGameServer(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	g, sv, err := st.serverLocked(in)
	if err != nil {
		return nil, err
	}
	delete(g.servers, sv.id)
	return map[string]any{}, nil
}

func glftUpdateGameServer(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	g, sv, err := st.serverLocked(in)
	if err != nil {
		return nil, err
	}
	if v := cborStr(in, "GameServerData"); v != "" {
		sv.data = v
	}
	if v := cborStr(in, "UtilizationStatus"); v != "" {
		sv.util = v
	}
	if cborStr(in, "HealthCheck") == "HEALTHY" {
		sv.lastHealth = st.now()
	}
	return map[string]any{"GameServer": g.serverPayload(sv)}, nil
}

func glftClaimGameServer(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	g, err := st.liveGroupLocked(cborStr(in, "GameServerGroupName"))
	if err != nil {
		return nil, err
	}
	if statuses := cborStrings(cborObj(in, "FilterOption"), "InstanceStatuses"); len(statuses) > 0 && !slices.Contains(statuses, "ACTIVE") {
		return nil, glftBad("FilterOption.InstanceStatuses must include ACTIVE")
	}
	var sv *glftServer
	if id := cborStr(in, "GameServerId"); id != "" {
		sv = g.servers[id]
		if sv == nil {
			return nil, glftNotFound("game server %s was not found in %s", id, g.name)
		}
		if sv.claim != "" || sv.util == "UTILIZED" {
			return nil, glftConflict("game server %s is already claimed or utilized", id)
		}
	} else {
		for _, id := range glftSortedKeys(g.servers) {
			if c := g.servers[id]; c.claim == "" && c.util == "AVAILABLE" && (sv == nil || c.registered.Before(sv.registered)) {
				sv = c
			}
		}
		if sv == nil {
			return nil, glftErr("OutOfCapacityException", "game server group %s has no available game server", g.name)
		}
	}
	now := st.now()
	sv.claim, sv.lastClaim, sv.claimUntil = "CLAIMED", now, now.Add(glftClaimTTL)
	if v := cborStr(in, "GameServerData"); v != "" {
		sv.data = v
	}
	return map[string]any{"GameServer": g.serverPayload(sv)}, nil
}

func glftListGameServers(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	g, err := st.groupLocked(cborStr(in, "GameServerGroupName"))
	if err != nil {
		return nil, err
	}
	servers := make([]*glftServer, 0, glftMaxGameServers)
	for _, id := range glftSortedKeys(g.servers) {
		servers = append(servers, g.servers[id])
	}
	desc := cborStr(in, "SortOrder") == "DESCENDING"
	sort.SliceStable(servers, func(i, j int) bool {
		if desc {
			return servers[j].registered.Before(servers[i].registered)
		}
		return servers[i].registered.Before(servers[j].registered)
	})
	items := []any{}
	for _, sv := range servers {
		items = append(items, g.serverPayload(sv))
	}
	page, next, err := glftPage(in, items)
	if err != nil {
		return nil, err
	}
	return map[string]any{"GameServers": page, "NextToken": next}, nil
}

// ---- VPC peering ----

type glftVpcAuth struct {
	glAccount, peerVpc string
	created, expires   time.Time
}

func (a *glftVpcAuth) payload() map[string]any {
	return map[string]any{"GameLiftAwsAccountId": a.glAccount, "PeerVpcAwsAccountId": glftAccount, "PeerVpcId": a.peerVpc,
		"CreationTime": glftEpoch(a.created), "ExpirationTime": glftEpoch(a.expires)}
}

// vpcAuthLocked finds a live authorization for this account's fleets to peer
// with peerVpc owned by peerAccount.
func (st *glftStore) vpcAuthLocked(peerAccount, peerVpc string) *glftVpcAuth {
	if peerAccount != glftAccount {
		return nil
	}
	for _, a := range st.vpcAuths {
		if a.glAccount == glftAccount && a.peerVpc == peerVpc && st.now().Before(a.expires) {
			return a
		}
	}
	return nil
}

// glftVpcExists reports whether id names exactly one VPC in the EC2 store.
// A blank id is refused: EC2 treats an empty filter as "every VPC".
func (s *Server) glftVpcExists(id string) bool {
	if strings.TrimSpace(id) == "" || strings.TrimSpace(id) != id {
		return false
	}
	vpcs := s.ec2.DescribeVpcs([]string{id})
	return len(vpcs) == 1 && vpcs[0].ID == id
}

// glftLaunchTemplateExists requires an exact ID or name match in the EC2 store.
func (s *Server) glftLaunchTemplateExists(id, name string) bool {
	var ids, names []string
	switch {
	case strings.TrimSpace(id) != "" && strings.TrimSpace(id) == id:
		ids = []string{id}
	case strings.TrimSpace(name) != "" && strings.TrimSpace(name) == name:
		names = []string{name}
	default:
		return false
	}
	found, _, err := s.ec2.DescribeLaunchTemplates(ids, names, nil, nil, nil)
	if err != nil {
		return false
	}
	for _, lt := range found {
		if (id != "" && lt.LaunchTemplateID == id) || (id == "" && lt.LaunchTemplateName == name) {
			return true
		}
	}
	return false
}

func (s *Server) glftCreateVpcPeeringAuthorization(req cborRequest) (map[string]any, *cborErr) {
	vpc := cborStr(req.in, "PeerVpcId")
	if !s.glftVpcExists(vpc) {
		return nil, glftNotFound("VPC %s was not found", vpc)
	}
	st := s.gamelift
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	account := cborStr(req.in, "GameLiftAwsAccountId")
	st.vpcAuths = slices.DeleteFunc(slices.Clone(st.vpcAuths), func(a *glftVpcAuth) bool { return a.glAccount == account && a.peerVpc == vpc })
	if len(st.vpcAuths) >= glftMaxVpcAuths {
		return nil, glftLimit("at most %d VPC peering authorizations can be live", glftMaxVpcAuths)
	}
	now := st.now()
	a := &glftVpcAuth{glAccount: account, peerVpc: vpc, created: now, expires: now.Add(24 * time.Hour)}
	st.vpcAuths = append(st.vpcAuths, a)
	return map[string]any{"VpcPeeringAuthorization": a.payload()}, nil
}

func glftDescribeVpcPeeringAuthorizations(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	items := []any{}
	for _, a := range st.vpcAuths {
		items = append(items, a.payload())
	}
	return map[string]any{"VpcPeeringAuthorizations": items}, nil
}

func glftDeleteVpcPeeringAuthorization(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	account, vpc := cborStr(in, "GameLiftAwsAccountId"), cborStr(in, "PeerVpcId")
	kept := slices.DeleteFunc(slices.Clone(st.vpcAuths), func(a *glftVpcAuth) bool { return a.glAccount == account && a.peerVpc == vpc })
	if len(kept) == len(st.vpcAuths) {
		return nil, glftNotFound("no VPC peering authorization for %s and %s", account, vpc)
	}
	st.vpcAuths = kept
	return map[string]any{}, nil
}

func (st *glftStore) newPeerLocked(f *glftFleet, account, vpc string) *glftPeer {
	p := &glftPeer{id: "pcx-" + cborRandomID(17), peerVpc: vpc, peerAccount: account, glVpc: "vpc-" + cborRandomID(17)}
	p.m.set(st, "initiating-request", "active")
	f.peers = append(slices.Clone(f.peers), p)
	return p
}

func (s *Server) glftCreateVpcPeeringConnection(req cborRequest) (map[string]any, *cborErr) {
	vpc := cborStr(req.in, "PeerVpcId")
	if !s.glftVpcExists(vpc) {
		return nil, glftNotFound("VPC %s was not found", vpc)
	}
	st := s.gamelift
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	f, err := st.liveFleetLocked(cborStr(req.in, "FleetId"))
	if err != nil {
		return nil, err
	}
	if f.computeType != "EC2" || f.container {
		return nil, glftBad("only managed EC2 fleets can peer with a VPC")
	}
	if st.vpcAuthLocked(cborStr(req.in, "PeerVpcAwsAccountId"), vpc) == nil {
		return nil, glftBad("no valid VPC peering authorization for %s", vpc)
	}
	if len(f.peers) > 0 {
		return nil, glftBad("fleet %s already has a VPC peering connection", f.id)
	}
	st.newPeerLocked(f, cborStr(req.in, "PeerVpcAwsAccountId"), vpc)
	return map[string]any{}, nil
}

func (f *glftFleet) peerPayload(p *glftPeer) map[string]any {
	msg := "Initiating Request to " + p.peerVpc
	if p.m.state == "active" {
		msg = "Active"
	}
	return map[string]any{"FleetId": f.id, "FleetArn": f.arn, "IpV4CidrBlock": "10.254.0.0/16", "VpcPeeringConnectionId": p.id,
		"Status": map[string]any{"Code": p.m.state, "Message": msg}, "PeerVpcId": p.peerVpc, "GameLiftVpcId": p.glVpc}
}

func glftDescribeVpcPeeringConnections(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	fleets := st.fleetsByIDsLocked(nil, false)
	if id := cborStr(in, "FleetId"); id != "" {
		f, err := st.fleetLocked(id)
		if err != nil {
			return nil, err
		}
		fleets = []*glftFleet{f}
	}
	items := []any{}
	for _, f := range fleets {
		for _, p := range f.peers {
			items = append(items, f.peerPayload(p))
		}
	}
	return map[string]any{"VpcPeeringConnections": items}, nil
}

func glftDeleteVpcPeeringConnection(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, err := st.fleetLocked(cborStr(in, "FleetId"))
	if err != nil {
		return nil, err
	}
	id := cborStr(in, "VpcPeeringConnectionId")
	kept := slices.DeleteFunc(slices.Clone(f.peers), func(p *glftPeer) bool { return p.id == id })
	if len(kept) == len(f.peers) {
		return nil, glftNotFound("VPC peering connection %s was not found on fleet %s", id, f.id)
	}
	f.peers = kept
	st.eventLocked(f, "FLEET_VPC_PEERING_DELETED", "VPC peering connection "+id+" was deleted")
	return map[string]any{}, nil
}
