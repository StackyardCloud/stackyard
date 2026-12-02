package server

import (
	"fmt"
	"hash/fnv"
	"slices"
	"sort"
	"strings"
	"time"
)

// GameLift fleets: managed EC2 and Anywhere fleets (container fleets share
// this record; see gamelift_containers.go). Status and each location move
//
//	EC2/Anywhere: NEW -> DOWNLOADING -> VALIDATING -> BUILDING -> ACTIVATING -> ACTIVE
//	container:    PENDING -> CREATING -> CREATED -> ACTIVATING -> ACTIVE
//	delete:       DELETING -> TERMINATED (readable for glftGoneTTL)
//
// with a fleet event for every state entered. Instances are GameLift-owned:
// an ACTIVE location runs DesiredInstances of them (at most glftMaxInstances).

var (
	glftEC2Chain       = []string{"DOWNLOADING", "VALIDATING", "BUILDING", "ACTIVATING", "ACTIVE"}
	glftContainerChain = []string{"CREATING", "CREATED", "ACTIVATING", "ACTIVE"}
	glftFleetStateCode = map[string]bool{"DOWNLOADING": true, "VALIDATING": true, "BUILDING": true, "ACTIVATING": true,
		"ACTIVE": true, "ERROR": true, "PENDING": true, "CREATING": true, "CREATED": true, "UPDATING": true}
	glftLocationStateCode = map[string]bool{"PENDING": true, "CREATING": true, "CREATED": true, "ACTIVATING": true,
		"ACTIVE": true, "UPDATING": true, "ERROR": true, "DELETING": true, "DELETED": true}
)

type glftLoc struct {
	name                string
	m                   glftMachine
	desired, min, max   int
	stopped             bool
	managedCapacity     map[string]any
	pendingPortUpdate   bool
	pendingPolicyUpdate bool
}

type glftCompute struct {
	name, location, ip, dns, cert string
	created                       time.Time
}

type glftPeer struct {
	id, peerVpc, peerAccount, glVpc string
	m                               glftMachine
}

type glftFleet struct {
	id, arn     string
	container   bool
	computeType string // EC2 or ANYWHERE; "" for container fleets
	spec        map[string]any
	m           glftMachine
	created     time.Time
	terminated  time.Time
	buildID     string
	scriptID    string
	os          string
	locs        map[string]*glftLoc
	locOrder    []string // home first
	inbound     []any
	runtime     map[string]any
	policies    map[string]map[string]any
	events      []map[string]any
	computes    map[string]*glftCompute
	peers       []*glftPeer
	// container fleets
	gsDef, piDef string // container group definition ARNs (versioned)
	deployments  []*glftDeployment
}

func (f *glftFleet) live() bool { return f.m.state != "DELETING" && f.m.state != "TERMINATED" }

func (f *glftFleet) home() string { return f.locOrder[0] }

// fleetRoomLocked enforces the live-fleet cap and the bound on stored
// fleet records, evicting the oldest TERMINATED fleets first.
func (st *glftStore) fleetRoomLocked() *cborErr {
	if st.liveFleetCountLocked() >= glftMaxFleets {
		return glftLimit("an account can have at most %d fleets", glftMaxFleets)
	}
	glftEvict(st.fleets, glftMaxFleetRecords, func(f *glftFleet) (time.Time, bool) { return f.terminated, f.m.state == "TERMINATED" },
		func(id string) {
			delete(st.tags, st.fleets[id].arn)
			delete(st.fleets, id)
		})
	if len(st.fleets) >= glftMaxFleetRecords {
		return glftLimit("at most %d fleet records can be kept; wait for deleted fleets to finish", glftMaxFleetRecords)
	}
	return nil
}

// liveFleetCountLocked counts fleets toward the cap; deleted ones don't.
func (st *glftStore) liveFleetCountLocked() int {
	n := 0
	for _, f := range st.fleets {
		if f.live() {
			n++
		}
	}
	return n
}

func (st *glftStore) fleetLocked(idOrArn string) (*glftFleet, *cborErr) {
	f := st.fleets[glftTail(idOrArn)]
	if f == nil {
		return nil, glftNotFound("fleet %s was not found", idOrArn)
	}
	return f, nil
}

// liveFleetLocked finds a fleet that isn't being deleted.
func (st *glftStore) liveFleetLocked(idOrArn string) (*glftFleet, *cborErr) {
	f, err := st.fleetLocked(idOrArn)
	if err != nil {
		return nil, err
	}
	if !f.live() {
		return nil, glftErr("InvalidFleetStatusException", "fleet %s is %s", f.id, f.m.state)
	}
	return f, nil
}

func (st *glftStore) eventLocked(f *glftFleet, code, msg string) {
	f.events = append(f.events, map[string]any{
		"EventId": glftNewID("event"), "ResourceId": f.id, "EventCode": code, "Message": msg, "EventTime": cborEpoch(st.now()),
	})
	if over := len(f.events) - glftMaxEvents; over > 0 {
		f.events = f.events[over:]
	}
}

func (st *glftStore) newLocLocked(f *glftFleet, name string) *glftLoc {
	l := &glftLoc{name: name, desired: 1, max: 1}
	if f.computeType == "ANYWHERE" {
		l.desired, l.max = 0, 0
	}
	if f.container {
		l.m.set(st, "PENDING", glftContainerChain...)
	} else {
		l.m.set(st, "NEW", glftEC2Chain...)
	}
	f.locs[name] = l
	f.locOrder = append(f.locOrder, name)
	return l
}

func (st *glftStore) settleFleetsLocked(now time.Time) {
	for _, id := range glftSortedKeys(st.fleets) {
		f := st.fleets[id]
		for _, state := range f.m.advance(now) {
			if glftFleetStateCode[state] {
				st.eventLocked(f, "FLEET_STATE_"+state, "fleet "+f.id+" changed state to "+state)
			}
			if state == "TERMINATED" {
				f.terminated = now
			}
		}
		for _, name := range slices.Clone(f.locOrder) {
			l := f.locs[name]
			for _, state := range l.m.advance(now) {
				switch {
				case state == glftGone:
					delete(f.locs, name)
					f.locOrder = slices.DeleteFunc(f.locOrder, func(n string) bool { return n == name })
				case name != f.home() && glftLocationStateCode[state]:
					st.eventLocked(f, "LOCATION_STATE_"+state, "location "+name+" of fleet "+f.id+" changed state to "+state)
				}
			}
			if l.m.state == "ACTIVE" {
				l.pendingPortUpdate, l.pendingPolicyUpdate = false, false
			}
		}
		for _, p := range f.peers {
			if slices.Contains(p.m.advance(now), "active") {
				st.eventLocked(f, "FLEET_VPC_PEERING_SUCCEEDED", "VPC peering connection "+p.id+" to "+p.peerVpc+" is active")
			}
		}
		st.settleDeploymentsLocked(f, now)
		if f.m.state == "TERMINATED" && now.Sub(f.terminated) > glftGoneTTL {
			delete(st.fleets, id)
			delete(st.tags, f.arn)
		}
	}
}

// ---- hosts, capacity and utilization ----

type glftHost struct {
	name, instanceID, ip, dns, location string
}

func glftHash(parts ...string) uint64 {
	h := fnv.New64a()
	for _, p := range parts {
		_, _ = h.Write([]byte(p + "/"))
	}
	return h.Sum64()
}

func glftActive(l *glftLoc) bool {
	return l != nil && (l.m.state == "ACTIVE" || l.m.state == "UPDATING")
}

// hostsLocked lists the computes serving one location of a fleet.
func (f *glftFleet) hostsLocked(loc string) []glftHost {
	l := f.locs[loc]
	if !glftActive(l) {
		return nil
	}
	if f.computeType == "ANYWHERE" {
		var out []glftHost
		for _, name := range glftSortedKeys(f.computes) {
			if c := f.computes[name]; c.location == loc {
				out = append(out, glftHost{name: c.name, ip: c.ip, dns: c.dns, location: loc})
			}
		}
		return out
	}
	n := min(l.desired, glftMaxInstances)
	out := make([]glftHost, 0, glftMaxInstances)
	for i := 0; i < n; i++ {
		h := glftHash(f.id, loc, glftItoa(i))
		id := fmt.Sprintf("i-%017x", h&0xfffffffffffff)
		ip := fmt.Sprintf("10.%d.%d.%d", 100+h%100, (h>>8)%250, 10+i)
		out = append(out, glftHost{name: id, instanceID: id, ip: ip, dns: strings.ReplaceAll(ip, ".", "-") + "." + loc + ".gamelift.stackyard.local", location: loc})
	}
	return out
}

func (f *glftFleet) hostLocked(name string) (glftHost, bool) {
	for _, loc := range f.locOrder {
		for _, h := range f.hostsLocked(loc) {
			if h.name == name {
				return h, true
			}
		}
	}
	return glftHost{}, false
}

// processes is how many game sessions one compute can host at once.
func (f *glftFleet) processes() int {
	if f.container {
		n, _ := glftNum(f.spec["GameServerContainerGroupsPerInstance"])
		return max(n, 1)
	}
	total := 0
	for _, p := range cborList(f.runtime, "ServerProcesses") {
		pm, _ := p.(map[string]any)
		total += cborNum(pm, "ConcurrentExecutions", 0)
	}
	return max(total, 1)
}

// liveSessionsLocked lists a fleet location's game sessions that hold a process.
func (st *glftStore) liveSessionsLocked(f *glftFleet, loc string) []*glftSession {
	var out []*glftSession
	for _, gs := range st.sessions {
		if gs.fleetID == f.id && (loc == "" || gs.location == loc) && gs.live() {
			out = append(out, gs)
		}
	}
	return out
}

func (st *glftStore) capacityPayloadLocked(f *glftFleet, loc string) map[string]any {
	l := f.locs[loc]
	hosts := f.hostsLocked(loc)
	busy := map[string]bool{}
	for _, gs := range st.liveSessionsLocked(f, loc) {
		busy[gs.compute] = true
	}
	active := len(hosts)
	pending := 0
	if f.computeType != "ANYWHERE" && f.live() && !glftActive(l) {
		pending = l.desired
	}
	out := map[string]any{
		"FleetId": f.id, "FleetArn": f.arn, "Location": loc,
		"InstanceCounts": map[string]any{
			"DESIRED": float64(l.desired), "MINIMUM": float64(l.min), "MAXIMUM": float64(l.max), "PENDING": float64(pending),
			"ACTIVE": float64(active), "IDLE": float64(active - len(busy)), "TERMINATING": float64(0),
		},
	}
	if t, ok := f.spec["InstanceType"].(string); ok {
		out["InstanceType"] = t
	}
	if l.managedCapacity != nil {
		out["ManagedCapacityConfiguration"] = l.managedCapacity
	}
	if f.container {
		groups := active * f.processes()
		out["GameServerContainerGroupCounts"] = map[string]any{
			"PENDING": float64(pending * f.processes()), "ACTIVE": float64(groups),
			"IDLE": float64(groups - len(st.liveSessionsLocked(f, loc))), "TERMINATING": float64(0),
		}
	}
	return out
}

func (st *glftStore) utilizationPayloadLocked(f *glftFleet, loc string) map[string]any {
	sessions, players, maxPlayers := 0, 0, 0
	for _, gs := range st.liveSessionsLocked(f, loc) {
		sessions++
		players += st.playerCountLocked(gs)
		maxPlayers += gs.max
	}
	return map[string]any{
		"FleetId": f.id, "FleetArn": f.arn, "Location": loc,
		"ActiveServerProcessCount": float64(len(f.hostsLocked(loc)) * f.processes()),
		"ActiveGameSessionCount":   float64(sessions), "CurrentPlayerSessionCount": float64(players),
		"MaximumPlayerSessionCount": float64(maxPlayers),
	}
}

// ---- payloads ----

func (st *glftStore) fleetAttributesLocked(f *glftFleet) map[string]any {
	out := glftMerge(f.spec, nil)
	out["FleetId"], out["FleetArn"], out["Status"] = f.id, f.arn, f.m.state
	out["CreationTime"], out["TerminationTime"] = glftEpoch(f.created), glftEpoch(f.terminated)
	out["ComputeType"], out["OperatingSystem"] = f.computeType, f.os
	if b := st.builds[f.buildID]; f.buildID != "" {
		out["BuildId"] = f.buildID
		if b != nil {
			out["BuildArn"] = b.arn
		}
	}
	if sc := st.scripts[f.scriptID]; f.scriptID != "" {
		out["ScriptId"] = f.scriptID
		if sc != nil {
			out["ScriptArn"] = sc.arn
		}
	}
	out["StoppedActions"] = glftStopped(f.locs[f.home()])
	return out
}

func glftStopped(l *glftLoc) []any {
	if l != nil && l.stopped {
		return []any{"AUTO_SCALING"}
	}
	return []any{}
}

func (f *glftFleet) locationStates(names []string) []any {
	out := []any{}
	for _, name := range names {
		if l := f.locs[name]; l != nil {
			out = append(out, map[string]any{"Location": name, "Status": l.m.state})
		}
	}
	return out
}

// ---- validation helpers ----

func glftRuntimeIn(rc map[string]any) (map[string]any, *cborErr) {
	total := 0
	for _, p := range cborList(rc, "ServerProcesses") {
		pm, _ := p.(map[string]any)
		total += cborNum(pm, "ConcurrentExecutions", 0)
		if total > glftMaxProcesses {
			return nil, glftLimit("a fleet can run at most %d concurrent server processes per instance", glftMaxProcesses)
		}
	}
	return glftPick(rc, "ServerProcesses", "MaxConcurrentGameSessionActivations", "GameSessionActivationTimeoutSeconds"), nil
}

// glftPermissions validates IpPermission lists and returns them keyed for dedupe.
func glftPermissions(items []any) ([]any, *cborErr) {
	var out []any
	for _, item := range items {
		p, _ := item.(map[string]any)
		from, to := cborNum(p, "FromPort", 0), cborNum(p, "ToPort", 0)
		if from > to {
			return nil, glftBad("FromPort %d is above ToPort %d", from, to)
		}
		out = append(out, glftPick(p, "FromPort", "ToPort", "IpRange", "Protocol"))
	}
	return out, nil
}

func glftPermKey(p any) string {
	pm, _ := p.(map[string]any)
	return glftJSON(glftPick(pm, "FromPort", "ToPort", "IpRange", "Protocol"))
}

// applyPermissions removes revoked and adds authorized permissions, capped at 50.
func glftApplyPermissions(current, add, remove []any) ([]any, *cborErr) {
	gone := map[string]bool{}
	for _, p := range remove {
		gone[glftPermKey(p)] = true
	}
	seen := map[string]bool{}
	out := []any{}
	for _, p := range append(slices.Clone(current), add...) {
		k := glftPermKey(p)
		if gone[k] || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, p)
	}
	if len(out) > 50 {
		return nil, glftLimit("a fleet can have at most 50 inbound permissions")
	}
	return out, nil
}

// ---- fleets ----

func glftCreateFleet(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	computeType := cborStr(in, "ComputeType")
	if computeType == "" {
		computeType = "EC2"
	}
	f := &glftFleet{computeType: computeType, created: st.now(), locs: map[string]*glftLoc{}, computes: map[string]*glftCompute{},
		policies: map[string]map[string]any{}}
	buildID, scriptID := cborStr(in, "BuildId"), cborStr(in, "ScriptId")
	locations := []string{glftRegion}
	for _, item := range cborList(in, "Locations") {
		lc, _ := item.(map[string]any)
		if name := cborStr(lc, "Location"); !slices.Contains(locations, name) {
			locations = append(locations, name)
		}
	}
	switch computeType {
	case "EC2":
		if (buildID == "") == (scriptID == "") {
			return nil, glftBad("an EC2 fleet needs exactly one of BuildId and ScriptId")
		}
		if cborStr(in, "EC2InstanceType") == "" {
			return nil, glftBad("EC2InstanceType is required for an EC2 fleet")
		}
		for _, name := range locations {
			if !glftIsAWSLocation(name) {
				return nil, glftErr("UnsupportedRegionException", "location %s is not a supported AWS Region", name)
			}
		}
	case "ANYWHERE":
		if buildID != "" || scriptID != "" || cborStr(in, "EC2InstanceType") != "" {
			return nil, glftBad("an Anywhere fleet takes no build, script or instance type")
		}
		if len(locations) < 2 {
			return nil, glftBad("an Anywhere fleet needs at least one custom location")
		}
		for _, name := range locations[1:] {
			if st.locations[name] == nil {
				return nil, glftNotFound("custom location %s was not found", name)
			}
		}
	}
	if buildID != "" {
		b, err := st.buildLocked(buildID)
		if err != nil {
			return nil, err
		}
		if b.status != "READY" {
			return nil, glftErr("NotReadyException", "build %s is %s", b.id, b.status)
		}
		f.buildID, f.os = b.id, b.os
	}
	if scriptID != "" {
		sc, err := st.scriptLocked(scriptID)
		if err != nil {
			return nil, err
		}
		f.scriptID, f.os = sc.id, "AMAZON_LINUX_2"
	}
	if f.os == "" {
		f.os = "AMAZON_LINUX_2023"
	}
	rc := cborObj(in, "RuntimeConfiguration")
	switch {
	case rc == nil && cborStr(in, "ServerLaunchPath") != "":
		rc = map[string]any{"ServerProcesses": []any{glftPick(map[string]any{
			"LaunchPath": cborStr(in, "ServerLaunchPath"), "Parameters": in["ServerLaunchParameters"], "ConcurrentExecutions": float64(1),
		}, "LaunchPath", "Parameters", "ConcurrentExecutions")}}
	case rc == nil && buildID != "":
		return nil, glftBad("a build fleet needs a RuntimeConfiguration or a ServerLaunchPath")
	case rc == nil:
		launch := "/local/game/server"
		if scriptID != "" {
			launch = "/local/game/index.js"
		}
		rc = map[string]any{"ServerProcesses": []any{map[string]any{"LaunchPath": launch, "ConcurrentExecutions": float64(1)}}}
	}
	runtime, err := glftRuntimeIn(rc)
	if err != nil {
		return nil, err
	}
	inbound, err := glftPermissions(cborList(in, "EC2InboundPermissions"))
	if err != nil {
		return nil, err
	}
	if f.inbound, err = glftApplyPermissions(nil, inbound, nil); err != nil {
		return nil, err
	}
	peerVpc, peerAccount := cborStr(in, "PeerVpcId"), cborStr(in, "PeerVpcAwsAccountId")
	if (peerVpc == "") != (peerAccount == "") {
		return nil, glftBad("PeerVpcId and PeerVpcAwsAccountId go together")
	}
	if peerVpc != "" && st.vpcAuthLocked(peerAccount, peerVpc) == nil {
		return nil, glftBad("no valid VPC peering authorization for %s", peerVpc)
	}
	tags, err := glftTagsIn(in)
	if err != nil {
		return nil, err
	}
	if err := st.fleetRoomLocked(); err != nil {
		return nil, err
	}
	f.id = glftNewID("fleet")
	f.arn = glftArn("fleet", f.id)
	f.runtime = runtime
	f.spec = glftPick(in, "Name", "Description", "FleetType", "ServerLaunchPath", "ServerLaunchParameters", "LogPaths",
		"NewGameSessionProtectionPolicy", "ResourceCreationLimitPolicy", "MetricGroups", "InstanceRoleArn",
		"CertificateConfiguration", "AnywhereConfiguration", "InstanceRoleCredentialsProvider", "PlayerGatewayMode",
		"PlayerGatewayConfiguration")
	if t := cborStr(in, "EC2InstanceType"); t != "" {
		f.spec["InstanceType"] = t
	}
	if computeType == "EC2" && f.spec["FleetType"] == nil {
		f.spec["FleetType"] = "ON_DEMAND"
	}
	if f.spec["NewGameSessionProtectionPolicy"] == nil {
		f.spec["NewGameSessionProtectionPolicy"] = "NoProtection"
	}
	if f.spec["CertificateConfiguration"] == nil {
		f.spec["CertificateConfiguration"] = map[string]any{"CertificateType": "DISABLED"}
	}
	f.m.set(st, "NEW", glftEC2Chain...)
	for _, name := range locations {
		st.newLocLocked(f, name)
	}
	st.fleets[f.id] = f
	st.setTagsLocked(f.arn, tags)
	st.eventLocked(f, "FLEET_CREATED", "fleet "+f.id+" was created")
	if peerVpc != "" {
		st.newPeerLocked(f, peerAccount, peerVpc)
	}
	return map[string]any{"FleetAttributes": st.fleetAttributesLocked(f), "LocationStates": f.locationStates(f.locOrder)}, nil
}

func glftDeleteFleet(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, err := st.liveFleetLocked(cborStr(in, "FleetId"))
	if err != nil {
		return nil, err
	}
	if f.container {
		return nil, glftBad("fleet %s is a container fleet; use DeleteContainerFleet", f.id)
	}
	st.deleteFleetLocked(f)
	return map[string]any{}, nil
}

func (st *glftStore) deleteFleetLocked(f *glftFleet) {
	f.m.set(st, "DELETING", "TERMINATED")
	for _, l := range f.locs {
		l.m.set(st, "DELETING", "TERMINATED")
	}
	for _, gs := range st.liveSessionsLocked(f, "") {
		st.terminateSessionLocked(gs, "FORCE_TERMINATE")
	}
	f.peers = nil
	st.eventLocked(f, "FLEET_DELETED", "fleet "+f.id+" is being deleted")
}

// fleetsByIDsLocked returns the named fleets (unknown IDs are skipped), or
// every fleet when ids is empty, sorted by ID.
func (st *glftStore) fleetsByIDsLocked(ids []string, container bool) []*glftFleet {
	var out []*glftFleet
	if len(ids) == 0 {
		for _, id := range glftSortedKeys(st.fleets) {
			if f := st.fleets[id]; container || !f.container {
				out = append(out, f)
			}
		}
		return out
	}
	for _, id := range ids {
		if f := st.fleets[glftTail(id)]; f != nil && (container || !f.container) {
			out = append(out, f)
		}
	}
	return out
}

func glftDescribeFleetAttributes(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	items := []any{}
	for _, f := range st.fleetsByIDsLocked(cborStrings(in, "FleetIds"), false) {
		items = append(items, st.fleetAttributesLocked(f))
	}
	page, next, err := glftPage(in, items)
	if err != nil {
		return nil, err
	}
	return map[string]any{"FleetAttributes": page, "NextToken": next}, nil
}

func glftDescribeFleetCapacity(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	items := []any{}
	for _, f := range st.fleetsByIDsLocked(cborStrings(in, "FleetIds"), true) {
		items = append(items, st.capacityPayloadLocked(f, f.home()))
	}
	page, next, err := glftPage(in, items)
	if err != nil {
		return nil, err
	}
	return map[string]any{"FleetCapacity": page, "NextToken": next}, nil
}

func glftDescribeFleetUtilization(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	items := []any{}
	for _, f := range st.fleetsByIDsLocked(cborStrings(in, "FleetIds"), true) {
		items = append(items, st.utilizationPayloadLocked(f, f.home()))
	}
	page, next, err := glftPage(in, items)
	if err != nil {
		return nil, err
	}
	return map[string]any{"FleetUtilization": page, "NextToken": next}, nil
}

func glftListFleets(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	buildID, scriptID := glftTail(cborStr(in, "BuildId")), glftTail(cborStr(in, "ScriptId"))
	items := []any{}
	for _, f := range st.fleetsByIDsLocked(nil, true) {
		if (buildID != "" && f.buildID != buildID) || (scriptID != "" && f.scriptID != scriptID) {
			continue
		}
		items = append(items, f.id)
	}
	page, next, err := glftPage(in, items)
	if err != nil {
		return nil, err
	}
	return map[string]any{"FleetIds": page, "NextToken": next}, nil
}

func glftUpdateFleetAttributes(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, err := st.liveFleetLocked(cborStr(in, "FleetId"))
	if err != nil {
		return nil, err
	}
	if in["AnywhereConfiguration"] != nil && f.computeType != "ANYWHERE" {
		return nil, glftBad("AnywhereConfiguration applies to Anywhere fleets only")
	}
	before := f.spec["NewGameSessionProtectionPolicy"]
	f.spec = glftMerge(f.spec, in, "Name", "Description", "NewGameSessionProtectionPolicy", "ResourceCreationLimitPolicy",
		"MetricGroups", "AnywhereConfiguration")
	if after := f.spec["NewGameSessionProtectionPolicy"]; after != before {
		st.eventLocked(f, "FLEET_NEW_GAME_SESSION_PROTECTION_POLICY_UPDATED", fmt.Sprintf("new game session protection policy is %v", after))
	}
	return map[string]any{"FleetId": f.id, "FleetArn": f.arn}, nil
}

// locLocked resolves an optional Location input to a fleet location.
func (f *glftFleet) locLocked(name string) (*glftLoc, *cborErr) {
	if name == "" {
		name = f.home()
	}
	l := f.locs[name]
	if l == nil {
		return nil, glftNotFound("fleet %s has no location %s", f.id, name)
	}
	return l, nil
}

func glftUpdateFleetCapacity(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, err := st.liveFleetLocked(cborStr(in, "FleetId"))
	if err != nil {
		return nil, err
	}
	if f.computeType == "ANYWHERE" {
		return nil, glftBad("Anywhere fleets scale by registering computes")
	}
	l, err := f.locLocked(cborStr(in, "Location"))
	if err != nil {
		return nil, err
	}
	desired, minSize, maxSize := cborNum(in, "DesiredInstances", l.desired), cborNum(in, "MinSize", l.min), cborNum(in, "MaxSize", l.max)
	switch {
	case maxSize > glftMaxInstances:
		return nil, glftLimit("a fleet location can run at most %d instances", glftMaxInstances)
	case minSize > maxSize || desired < minSize || desired > maxSize:
		return nil, glftBad("capacity must satisfy MinSize <= DesiredInstances <= MaxSize")
	}
	l.desired, l.min, l.max = desired, minSize, maxSize
	if mc := cborObj(in, "ManagedCapacityConfiguration"); mc != nil {
		l.managedCapacity = glftPick(mc, "ZeroCapacityStrategy", "ScaleInAfterInactivityMinutes")
	}
	st.eventLocked(f, "FLEET_SCALING_EVENT", fmt.Sprintf("location %s: desired %d, min %d, max %d", l.name, desired, minSize, maxSize))
	out := map[string]any{"FleetId": f.id, "FleetArn": f.arn, "Location": l.name}
	if l.managedCapacity != nil {
		out["ManagedCapacityConfiguration"] = l.managedCapacity
	}
	return out, nil
}

func glftDescribeFleetEvents(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, err := st.fleetLocked(cborStr(in, "FleetId"))
	if err != nil {
		return nil, err
	}
	start, hasStart := in["StartTime"].(float64)
	end, hasEnd := in["EndTime"].(float64)
	items := []any{}
	for i := len(f.events) - 1; i >= 0; i-- { // newest first
		e := f.events[i]
		at, _ := e["EventTime"].(float64)
		if (hasStart && at < start) || (hasEnd && at > end) {
			continue
		}
		items = append(items, e)
	}
	page, next, err := glftPage(in, items)
	if err != nil {
		return nil, err
	}
	return map[string]any{"Events": page, "NextToken": next}, nil
}

// ---- locations ----

func glftCreateFleetLocations(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, err := st.liveFleetLocked(cborStr(in, "FleetId"))
	if err != nil {
		return nil, err
	}
	if f.computeType == "ANYWHERE" {
		return nil, glftBad("Anywhere fleets add custom locations through CreateFleet")
	}
	if f.m.state != "ACTIVE" {
		return nil, glftErr("InvalidFleetStatusException", "fleet %s is %s; locations can be added to ACTIVE fleets", f.id, f.m.state)
	}
	var added []string
	for _, item := range cborList(in, "Locations") {
		lc, _ := item.(map[string]any)
		name := cborStr(lc, "Location")
		switch {
		case !glftIsAWSLocation(name):
			return nil, glftErr("UnsupportedRegionException", "location %s is not a supported AWS Region", name)
		case f.locs[name] != nil || slices.Contains(added, name):
			return nil, glftConflict("fleet %s already has location %s", f.id, name)
		}
		added = append(added, name)
	}
	if len(f.locs)+len(added) > 100 {
		return nil, glftLimit("a fleet can have at most 100 locations")
	}
	for _, name := range added {
		st.newLocLocked(f, name)
	}
	return map[string]any{"FleetId": f.id, "FleetArn": f.arn, "LocationStates": f.locationStates(added)}, nil
}

func glftDeleteFleetLocations(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, err := st.liveFleetLocked(cborStr(in, "FleetId"))
	if err != nil {
		return nil, err
	}
	names := cborStrings(in, "Locations")
	for _, name := range names {
		if name == f.home() {
			return nil, glftBad("the home Region %s can't be removed", name)
		}
		if f.locs[name] == nil {
			return nil, glftNotFound("fleet %s has no location %s", f.id, name)
		}
	}
	for _, name := range names {
		for _, gs := range st.liveSessionsLocked(f, name) {
			st.terminateSessionLocked(gs, "FORCE_TERMINATE")
		}
		f.locs[name].m.set(st, "DELETING", glftGone)
	}
	return map[string]any{"FleetId": f.id, "FleetArn": f.arn, "LocationStates": f.locationStates(names)}, nil
}

func glftDescribeFleetLocationAttributes(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, err := st.fleetLocked(cborStr(in, "FleetId"))
	if err != nil {
		return nil, err
	}
	names := cborStrings(in, "Locations")
	if len(names) == 0 {
		names = f.locOrder
	}
	items := []any{}
	for _, name := range names {
		l := f.locs[name]
		if l == nil {
			continue
		}
		attr := map[string]any{"LocationState": map[string]any{"Location": name, "Status": l.m.state}, "StoppedActions": glftStopped(l)}
		if l.pendingPortUpdate || l.pendingPolicyUpdate {
			attr["UpdateStatus"] = "PENDING_UPDATE"
		}
		items = append(items, attr)
	}
	page, next, err := glftPage(in, items)
	if err != nil {
		return nil, err
	}
	return map[string]any{"FleetId": f.id, "FleetArn": f.arn, "LocationAttributes": page, "NextToken": next}, nil
}

func glftDescribeFleetLocationCapacity(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, err := st.fleetLocked(cborStr(in, "FleetId"))
	if err != nil {
		return nil, err
	}
	l, err := f.locLocked(cborStr(in, "Location"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"FleetCapacity": st.capacityPayloadLocked(f, l.name)}, nil
}

func glftDescribeFleetLocationUtilization(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, err := st.fleetLocked(cborStr(in, "FleetId"))
	if err != nil {
		return nil, err
	}
	l, err := f.locLocked(cborStr(in, "Location"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"FleetUtilization": st.utilizationPayloadLocked(f, l.name)}, nil
}

// ---- actions, ports, runtime ----

func glftFleetActions(stop bool) glftFn {
	return func(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
		f, err := st.liveFleetLocked(cborStr(in, "FleetId"))
		if err != nil {
			return nil, err
		}
		targets := f.locOrder
		if name := cborStr(in, "Location"); name != "" {
			l, err := f.locLocked(name)
			if err != nil {
				return nil, err
			}
			targets = []string{l.name}
		}
		for _, name := range targets {
			f.locs[name].stopped = stop
		}
		return map[string]any{"FleetId": f.id, "FleetArn": f.arn}, nil
	}
}

func glftDescribeFleetPortSettings(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, err := st.fleetLocked(cborStr(in, "FleetId"))
	if err != nil {
		return nil, err
	}
	out := map[string]any{"FleetId": f.id, "FleetArn": f.arn, "InboundPermissions": f.inbound}
	if name := cborStr(in, "Location"); name != "" {
		l, err := f.locLocked(name)
		if err != nil {
			return nil, err
		}
		out["Location"] = l.name
		if l.pendingPortUpdate {
			out["UpdateStatus"] = "PENDING_UPDATE"
		}
	}
	return out, nil
}

func glftUpdateFleetPortSettings(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, err := st.liveFleetLocked(cborStr(in, "FleetId"))
	if err != nil {
		return nil, err
	}
	add, err := glftPermissions(cborList(in, "InboundPermissionAuthorizations"))
	if err != nil {
		return nil, err
	}
	remove, err := glftPermissions(cborList(in, "InboundPermissionRevocations"))
	if err != nil {
		return nil, err
	}
	next, err := glftApplyPermissions(f.inbound, add, remove)
	if err != nil {
		return nil, err
	}
	f.inbound = next
	for _, l := range f.locs {
		l.pendingPortUpdate = !glftActive(l)
	}
	return map[string]any{"FleetId": f.id, "FleetArn": f.arn}, nil
}

func glftDescribeRuntimeConfiguration(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, err := st.fleetLocked(cborStr(in, "FleetId"))
	if err != nil {
		return nil, err
	}
	if f.container {
		return nil, glftBad("container fleets have no runtime configuration")
	}
	return map[string]any{"RuntimeConfiguration": f.runtime}, nil
}

func glftUpdateRuntimeConfiguration(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, err := st.liveFleetLocked(cborStr(in, "FleetId"))
	if err != nil {
		return nil, err
	}
	if f.container {
		return nil, glftBad("container fleets have no runtime configuration")
	}
	rc, err := glftRuntimeIn(cborObj(in, "RuntimeConfiguration"))
	if err != nil {
		return nil, err
	}
	if len(cborList(rc, "ServerProcesses")) == 0 {
		return nil, glftBad("RuntimeConfiguration needs at least one server process")
	}
	f.runtime = rc
	return map[string]any{"RuntimeConfiguration": f.runtime}, nil
}

// ---- scaling policies ----

func glftPutScalingPolicy(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, err := st.liveFleetLocked(cborStr(in, "FleetId"))
	if err != nil {
		return nil, err
	}
	name := cborStr(in, "Name")
	policyType := cborStr(in, "PolicyType")
	if policyType == "" {
		policyType = "RuleBased"
	}
	switch policyType {
	case "TargetBased":
		if cborObj(in, "TargetConfiguration") == nil || cborStr(in, "MetricName") != "PercentAvailableGameSessions" {
			return nil, glftBad("a TargetBased policy needs a TargetConfiguration and the PercentAvailableGameSessions metric")
		}
	default:
		for _, k := range []string{"ScalingAdjustment", "ScalingAdjustmentType", "Threshold", "ComparisonOperator", "EvaluationPeriods"} {
			if in[k] == nil {
				return nil, glftBad("a RuleBased policy needs %s", k)
			}
		}
	}
	if f.policies[name] == nil && len(f.policies) >= glftMaxPolicies {
		return nil, glftLimit("a fleet can have at most %d scaling policies", glftMaxPolicies)
	}
	p := glftPick(in, "Name", "ScalingAdjustment", "ScalingAdjustmentType", "Threshold", "ComparisonOperator",
		"EvaluationPeriods", "MetricName", "TargetConfiguration")
	p["PolicyType"], p["Status"] = policyType, "ACTIVE"
	f.policies[name] = p
	for _, l := range f.locs {
		l.pendingPolicyUpdate = !glftActive(l)
	}
	return map[string]any{"Name": name}, nil
}

func glftDeleteScalingPolicy(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, err := st.fleetLocked(cborStr(in, "FleetId"))
	if err != nil {
		return nil, err
	}
	name := cborStr(in, "Name")
	if f.policies[name] == nil {
		return nil, glftNotFound("fleet %s has no scaling policy %s", f.id, name)
	}
	delete(f.policies, name)
	return map[string]any{}, nil
}

func glftDescribeScalingPolicies(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, err := st.fleetLocked(cborStr(in, "FleetId"))
	if err != nil {
		return nil, err
	}
	l, err := f.locLocked(cborStr(in, "Location"))
	if err != nil {
		return nil, err
	}
	status := cborStr(in, "StatusFilter")
	items := []any{}
	for _, name := range glftSortedKeys(f.policies) {
		p := f.policies[name]
		if status != "" && p["Status"] != status {
			continue
		}
		out := glftMerge(p, nil)
		out["FleetId"], out["FleetArn"], out["Location"] = f.id, f.arn, l.name
		if l.pendingPolicyUpdate {
			out["UpdateStatus"] = "PENDING_UPDATE"
		}
		items = append(items, out)
	}
	page, next, err := glftPage(in, items)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ScalingPolicies": page, "NextToken": next}, nil
}

// ---- instances, computes and access ----

func (f *glftFleet) instancePayload(h glftHost) map[string]any {
	t, _ := f.spec["InstanceType"].(string)
	return map[string]any{
		"FleetId": f.id, "FleetArn": f.arn, "InstanceId": h.instanceID, "IpAddress": h.ip, "DnsName": h.dns,
		"OperatingSystem": f.os, "Type": t, "Status": "ACTIVE", "CreationTime": glftEpoch(f.created), "Location": h.location,
	}
}

func glftDescribeInstances(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, err := st.fleetLocked(cborStr(in, "FleetId"))
	if err != nil {
		return nil, err
	}
	if f.computeType == "ANYWHERE" {
		return nil, glftBad("Anywhere fleets have computes, not instances; use ListCompute")
	}
	want, loc := cborStr(in, "InstanceId"), cborStr(in, "Location")
	items := []any{}
	for _, name := range f.locOrder {
		if loc != "" && name != loc {
			continue
		}
		for _, h := range f.hostsLocked(name) {
			if want == "" || h.instanceID == want {
				items = append(items, f.instancePayload(h))
			}
		}
	}
	page, next, err := glftPage(in, items)
	if err != nil {
		return nil, err
	}
	return map[string]any{"Instances": page, "NextToken": next}, nil
}

func glftGetInstanceAccess(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, err := st.fleetLocked(cborStr(in, "FleetId"))
	if err != nil {
		return nil, err
	}
	id := cborStr(in, "InstanceId")
	h, ok := f.hostLocked(id)
	if !ok || f.computeType == "ANYWHERE" {
		return nil, glftNotFound("instance %s was not found in fleet %s", id, f.id)
	}
	// Fresh, random credentials on every call; never stored.
	return map[string]any{"InstanceAccess": map[string]any{
		"FleetId": f.id, "InstanceId": h.instanceID, "IpAddress": h.ip, "OperatingSystem": f.os,
		"Credentials": map[string]any{"UserName": "gl-user-remote", "Secret": cborRandomID(48)},
	}}, nil
}

func glftComputeArn(name string) string { return glftArn("compute", name) }

// glftComputeName accepts a compute name or ARN.
func glftComputeName(nameOrArn string) string {
	if _, after, ok := strings.Cut(nameOrArn, ":compute/"); ok && strings.HasPrefix(nameOrArn, "arn:") {
		return after
	}
	return nameOrArn
}

func (st *glftStore) computePayloadLocked(f *glftFleet, h glftHost) map[string]any {
	out := map[string]any{
		"FleetId": f.id, "FleetArn": f.arn, "ComputeName": h.name, "ComputeArn": glftComputeArn(h.name), "IpAddress": h.ip,
		"DnsName": h.dns, "ComputeStatus": "ACTIVE", "Location": h.location, "OperatingSystem": f.os,
		"GameLiftServiceSdkEndpoint": "wss://" + h.location + ".gamelift-sdk.stackyard.local",
	}
	if c := f.computes[h.name]; c != nil {
		out["CreationTime"] = glftEpoch(c.created)
		out["GameLiftAgentEndpoint"] = "https://" + h.location + ".gamelift-agent.stackyard.local"
	} else {
		out["CreationTime"] = glftEpoch(f.created)
		out["InstanceId"] = h.instanceID
		if t, ok := f.spec["InstanceType"].(string); ok && !f.container {
			out["Type"] = t
		}
	}
	if f.container {
		out["ContainerAttributes"] = st.containerIdentifiersLocked(f, h)
		out["GameServerContainerGroupDefinitionArn"] = f.gsDef
		delete(out, "OperatingSystem")
	}
	return out
}

func glftListCompute(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, err := st.fleetLocked(cborStr(in, "FleetId"))
	if err != nil {
		return nil, err
	}
	loc, status, cgd := cborStr(in, "Location"), cborStr(in, "ComputeStatus"), cborStr(in, "ContainerGroupDefinitionName")
	items := []any{}
	for _, name := range f.locOrder {
		if loc != "" && name != loc {
			continue
		}
		for _, h := range f.hostsLocked(name) {
			if (status != "" && status != "ACTIVE") || (cgd != "" && glftCGDName(f.gsDef) != glftCGDName(cgd)) {
				continue
			}
			items = append(items, st.computePayloadLocked(f, h))
		}
	}
	page, next, err := glftPage(in, items)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ComputeList": page, "NextToken": next}, nil
}

func (st *glftStore) computeLocked(in map[string]any) (*glftFleet, glftHost, *cborErr) {
	f, err := st.fleetLocked(cborStr(in, "FleetId"))
	if err != nil {
		return nil, glftHost{}, err
	}
	name := glftComputeName(cborStr(in, "ComputeName"))
	if c := f.computes[name]; c != nil && f.computeType == "ANYWHERE" {
		return f, glftHost{name: c.name, ip: c.ip, dns: c.dns, location: c.location}, nil
	}
	if h, ok := f.hostLocked(name); ok {
		return f, h, nil
	}
	return nil, glftHost{}, glftNotFound("compute %s was not found in fleet %s", name, f.id)
}

func glftDescribeCompute(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, h, err := st.computeLocked(in)
	if err != nil {
		return nil, err
	}
	return map[string]any{"Compute": st.computePayloadLocked(f, h)}, nil
}

func glftRegisterCompute(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, err := st.liveFleetLocked(cborStr(in, "FleetId"))
	if err != nil {
		return nil, err
	}
	if f.computeType != "ANYWHERE" {
		return nil, glftBad("computes can be registered with Anywhere fleets only")
	}
	if f.m.state != "ACTIVE" {
		return nil, glftErr("NotReadyException", "fleet %s is %s", f.id, f.m.state)
	}
	loc := cborStr(in, "Location")
	if loc == "" && len(f.locOrder) > 1 {
		loc = f.locOrder[1]
	}
	if loc == f.home() || f.locs[loc] == nil {
		return nil, glftBad("location %s is not a custom location of fleet %s", loc, f.id)
	}
	ip, dns := cborStr(in, "IpAddress"), cborStr(in, "DnsName")
	if ip == "" && dns == "" {
		return nil, glftBad("a compute needs an IpAddress or a DnsName")
	}
	name := cborStr(in, "ComputeName")
	if f.computes[name] != nil {
		return nil, glftConflict("compute %s is already registered with fleet %s", name, f.id)
	}
	if len(f.computes) >= glftMaxComputes {
		return nil, glftLimit("a fleet can have at most %d computes", glftMaxComputes)
	}
	c := &glftCompute{name: name, location: loc, ip: ip, dns: dns, cert: cborStr(in, "CertificatePath"), created: st.now()}
	f.computes[name] = c
	return map[string]any{"Compute": st.computePayloadLocked(f, glftHost{name: name, ip: ip, dns: dns, location: loc})}, nil
}

func glftDeregisterCompute(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, err := st.fleetLocked(cborStr(in, "FleetId"))
	if err != nil {
		return nil, err
	}
	name := glftComputeName(cborStr(in, "ComputeName"))
	if f.computes[name] == nil {
		return nil, glftNotFound("compute %s is not registered with fleet %s", name, f.id)
	}
	for _, gs := range st.liveSessionsLocked(f, "") {
		if gs.compute == name {
			st.terminateSessionLocked(gs, "FORCE_TERMINATE")
		}
	}
	delete(f.computes, name)
	return map[string]any{}, nil
}

// glftGetComputeAuthToken issues a fresh, random token valid for 15 minutes.
// It is returned only here and never stored.
func glftGetComputeAuthToken(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, h, err := st.computeLocked(in)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"FleetId": f.id, "FleetArn": f.arn, "ComputeName": h.name, "ComputeArn": glftComputeArn(h.name),
		"AuthToken": "glat-" + cborRandomID(40), "ExpirationTimestamp": cborEpoch(st.now().Add(15 * time.Minute)),
	}, nil
}

func glftGetComputeAccess(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, h, err := st.computeLocked(in)
	if err != nil {
		return nil, err
	}
	if f.computeType == "ANYWHERE" {
		return nil, glftBad("Anywhere computes are reached directly, not through GetComputeAccess")
	}
	out := map[string]any{
		"FleetId": f.id, "FleetArn": f.arn, "ComputeName": h.name, "ComputeArn": glftComputeArn(h.name),
		"Credentials": glftUploadCredentials(), "Target": h.instanceID,
	}
	if f.container {
		out["ContainerIdentifiers"] = st.containerIdentifiersLocked(f, h)
	}
	return out, nil
}

func glftDescribeEC2InstanceLimits(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	loc := cborStr(in, "Location")
	if loc == "" {
		loc = glftRegion
	}
	if !glftIsAWSLocation(loc) {
		return nil, glftErr("UnsupportedRegionException", "location %s is not a supported AWS Region", loc)
	}
	used := map[string]int{}
	for _, f := range st.fleets {
		if t, ok := f.spec["InstanceType"].(string); ok && !f.container {
			used[t] += len(f.hostsLocked(loc))
		}
	}
	types := []string{"c5.large"}
	if t := cborStr(in, "EC2InstanceType"); t != "" {
		types = []string{t}
	} else {
		for t := range used {
			if !slices.Contains(types, t) {
				types = append(types, t)
			}
		}
		sort.Strings(types)
	}
	items := []any{}
	for _, t := range types {
		items = append(items, map[string]any{"EC2InstanceType": t, "CurrentInstances": float64(used[t]),
			"InstanceLimit": float64(glftMaxInstances * glftMaxFleets), "Location": loc})
	}
	return map[string]any{"EC2InstanceLimits": items}, nil
}
