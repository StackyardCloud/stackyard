package server

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// GameLift container group definitions (versioned; COPYING -> READY) and
// container fleets. A container fleet deploys its definitions: each deploy
// is a fleet deployment (IN_PROGRESS -> COMPLETE) and an update moves the
// fleet UPDATING -> ACTIVE. Instances host GameServerContainerGroupsPerInstance
// game server container groups each.

const glftMaxContainerGroups = 50 // game server container groups per instance

type glftCGD struct {
	name, arn string
	version   int
	spec      map[string]any
	m         glftMachine
	created   time.Time
}

func (d *glftCGD) payload() map[string]any {
	out := glftMerge(d.spec, nil)
	out["Name"], out["ContainerGroupDefinitionArn"], out["VersionNumber"] = d.name, d.arn, float64(d.version)
	out["Status"], out["CreationTime"] = d.m.state, glftEpoch(d.created)
	return out
}

func glftCGDName(nameOrArn string) string {
	if _, after, ok := strings.Cut(nameOrArn, "containergroupdefinition/"); ok {
		nameOrArn = after
	}
	name, _, _ := strings.Cut(nameOrArn, ":")
	return name
}

func glftCGDVersion(nameOrArn string) int {
	if _, after, ok := strings.Cut(nameOrArn, "containergroupdefinition/"); ok {
		if _, v, ok := strings.Cut(after, ":"); ok {
			n, err := strconv.ParseInt(v, 10, 32)
			if err == nil {
				return int(n)
			}
		}
	}
	return 0
}

// cgdLocked resolves a name (latest version), a versioned ARN, or a name
// with an explicit version.
func (st *glftStore) cgdLocked(nameOrArn string, version int) (*glftCGD, *cborErr) {
	versions := st.cgds[glftCGDName(nameOrArn)]
	if version == 0 {
		version = glftCGDVersion(nameOrArn)
	}
	for i := len(versions) - 1; i >= 0; i-- {
		if version == 0 || versions[i].version == version {
			return versions[i], nil
		}
	}
	return nil, glftNotFound("container group definition %s was not found", nameOrArn)
}

func (st *glftStore) settleCGDsLocked(now time.Time) {
	for _, versions := range st.cgds {
		for _, d := range versions {
			d.m.advance(now)
		}
	}
}

func glftDigest(image string) string {
	sum := sha256.Sum256([]byte(image))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// glftContainer copies a container definition input and resolves its image digest.
func glftContainer(c map[string]any, gameServer bool) map[string]any {
	keys := []string{"ContainerName", "DependsOn", "MountPoints", "EnvironmentOverride", "ImageUri", "PortConfiguration", "LinuxCapabilities", "Vcpu"}
	if gameServer {
		keys = append(keys, "ServerSdkVersion")
	} else {
		keys = append(keys, "Essential", "HealthCheck", "MemoryHardLimitMebibytes")
	}
	out := glftPick(c, keys...)
	out["ResolvedImageDigest"] = glftDigest(cborStr(c, "ImageUri"))
	return out
}

// cgdSpec validates and normalizes a definition (base overlaid with in).
func glftCGDSpec(base, in map[string]any) (map[string]any, *cborErr) {
	spec := glftMerge(base, in, "ContainerGroupType", "TotalMemoryLimitMebibytes", "TotalVcpuLimit", "OperatingSystem", "VersionDescription")
	if spec["ContainerGroupType"] == nil {
		spec["ContainerGroupType"] = "GAME_SERVER"
	}
	if gs := cborObj(in, "GameServerContainerDefinition"); gs != nil {
		spec["GameServerContainerDefinition"] = glftContainer(gs, true)
	}
	if in["SupportContainerDefinitions"] != nil {
		var supports []any
		for _, item := range cborList(in, "SupportContainerDefinitions") {
			c, _ := item.(map[string]any)
			supports = append(supports, glftContainer(c, false))
		}
		spec["SupportContainerDefinitions"] = supports
	}
	if slices.Contains(cborStrings(in, "RemoveAttributes"), "TOTAL_VCPU_LIMIT") {
		delete(spec, "TotalVcpuLimit")
	}
	gs, supports := cborObj(spec, "GameServerContainerDefinition"), cborList(spec, "SupportContainerDefinitions")
	switch spec["ContainerGroupType"] {
	case "GAME_SERVER":
		if gs == nil {
			return nil, glftBad("a GAME_SERVER container group needs a GameServerContainerDefinition")
		}
	case "PER_INSTANCE":
		if gs != nil || len(supports) == 0 {
			return nil, glftBad("a PER_INSTANCE container group has support containers only")
		}
	}
	containers := slices.Clone(supports)
	if gs != nil {
		containers = append(containers, gs)
	}
	names := map[string]bool{}
	vcpu, memory := 0.0, 0
	for _, item := range containers {
		c, _ := item.(map[string]any)
		name := cborStr(c, "ContainerName")
		if names[name] {
			return nil, glftBad("container name %s is used twice", name)
		}
		names[name] = true
		v, _ := c["Vcpu"].(float64)
		vcpu += v
		memory += cborNum(c, "MemoryHardLimitMebibytes", 0)
	}
	for _, item := range containers {
		c, _ := item.(map[string]any)
		for _, dep := range cborList(c, "DependsOn") {
			d, _ := dep.(map[string]any)
			if target := cborStr(d, "ContainerName"); !names[target] || target == cborStr(c, "ContainerName") {
				return nil, glftBad("container %s depends on unknown container %s", cborStr(c, "ContainerName"), target)
			}
		}
	}
	if limit, ok := spec["TotalVcpuLimit"].(float64); ok && vcpu > limit {
		return nil, glftBad("containers ask for %.3f vCPU, above TotalVcpuLimit %.3f", vcpu, limit)
	}
	if memory > cborNum(spec, "TotalMemoryLimitMebibytes", 0) {
		return nil, glftBad("containers ask for %d MiB, above TotalMemoryLimitMebibytes", memory)
	}
	return spec, nil
}

func (st *glftStore) addCGDVersionLocked(name string, spec map[string]any) *glftCGD {
	versions := st.cgds[name]
	version := 1
	if len(versions) > 0 {
		version = versions[len(versions)-1].version + 1
	}
	d := &glftCGD{name: name, arn: glftArn("containergroupdefinition", name) + ":" + strconv.Itoa(version), version: version,
		spec: spec, created: st.now()}
	d.m.set(st, "COPYING", "READY")
	st.cgds[name] = append(slices.Clone(versions), d)
	return d
}

func glftCreateCGD(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	name := cborStr(in, "Name")
	if len(st.cgds[name]) > 0 {
		return nil, glftConflict("container group definition %s already exists", name)
	}
	if len(st.cgds) >= glftMaxCGDs {
		return nil, glftLimit("an account can have at most %d container group definitions", glftMaxCGDs)
	}
	spec, err := glftCGDSpec(nil, in)
	if err != nil {
		return nil, err
	}
	tags, err := glftTagsIn(in)
	if err != nil {
		return nil, err
	}
	d := st.addCGDVersionLocked(name, spec)
	st.setTagsLocked(glftArn("containergroupdefinition", name), tags)
	return map[string]any{"ContainerGroupDefinition": d.payload()}, nil
}

func glftUpdateCGD(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	src, err := st.cgdLocked(cborStr(in, "Name"), cborNum(in, "SourceVersionNumber", 0))
	if err != nil {
		return nil, err
	}
	if len(st.cgds[src.name]) >= glftMaxCGDVersions {
		return nil, glftLimit("a container group definition can have at most %d versions", glftMaxCGDVersions)
	}
	if t := cborStr(in, "ContainerGroupType"); t != "" && t != src.spec["ContainerGroupType"] {
		return nil, glftBad("the container group type can't change")
	}
	base := glftMerge(src.spec, nil)
	delete(base, "VersionDescription")
	spec, err := glftCGDSpec(base, in)
	if err != nil {
		return nil, err
	}
	d := st.addCGDVersionLocked(src.name, spec)
	return map[string]any{"ContainerGroupDefinition": d.payload()}, nil
}

func glftDescribeCGD(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	d, err := st.cgdLocked(cborStr(in, "Name"), cborNum(in, "VersionNumber", 0))
	if err != nil {
		return nil, err
	}
	return map[string]any{"ContainerGroupDefinition": d.payload()}, nil
}

func glftListCGDs(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	typ := cborStr(in, "ContainerGroupType")
	items := []any{}
	for _, name := range glftSortedKeys(st.cgds) {
		versions := st.cgds[name]
		if d := versions[len(versions)-1]; typ == "" || d.spec["ContainerGroupType"] == typ {
			items = append(items, d.payload())
		}
	}
	page, next, err := glftPage(in, items)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ContainerGroupDefinitions": page, "NextToken": next}, nil
}

func glftListCGDVersions(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	name := glftCGDName(cborStr(in, "Name"))
	versions := st.cgds[name]
	if len(versions) == 0 {
		return nil, glftNotFound("container group definition %s was not found", name)
	}
	items := []any{}
	for i := len(versions) - 1; i >= 0; i-- {
		items = append(items, versions[i].payload())
	}
	page, next, err := glftPage(in, items)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ContainerGroupDefinitions": page, "NextToken": next}, nil
}

func glftDeleteCGD(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	name := glftCGDName(cborStr(in, "Name"))
	versions := st.cgds[name]
	if len(versions) == 0 {
		return nil, glftNotFound("container group definition %s was not found", name)
	}
	keep := func(d *glftCGD) bool { return false }
	if v := cborNum(in, "VersionNumber", 0); v > 0 {
		if !slices.ContainsFunc(versions, func(d *glftCGD) bool { return d.version == v }) {
			return nil, glftNotFound("container group definition %s has no version %d", name, v)
		}
		keep = func(d *glftCGD) bool { return d.version != v }
	} else if n, ok := glftNum(in["VersionCountToRetain"]); ok && n > 0 {
		cut := versions[max(len(versions)-min(n, len(versions)), 0)].version
		keep = func(d *glftCGD) bool { return d.version >= cut }
	}
	var kept []*glftCGD
	for _, d := range versions {
		if keep(d) {
			kept = append(kept, d)
			continue
		}
		for _, f := range st.fleets {
			if f.live() && (f.gsDef == d.arn || f.piDef == d.arn) {
				return nil, glftBad("version %d of %s is used by container fleet %s", d.version, name, f.id)
			}
		}
	}
	if len(kept) == 0 {
		delete(st.cgds, name)
		delete(st.tags, glftArn("containergroupdefinition", name))
	} else {
		st.cgds[name] = kept
	}
	return map[string]any{}, nil
}

// ---- container fleets ----

type glftDeployment struct {
	id                 string
	m                  glftMachine
	config             map[string]any
	gs, pi, rbGs, rbPi string
	created            time.Time
}

func (st *glftStore) settleDeploymentsLocked(f *glftFleet, now time.Time) {
	for _, d := range f.deployments {
		d.m.advance(now)
	}
	if f.container && f.m.state == "TERMINATED" {
		f.terminated = now.Add(-glftGoneTTL - time.Second) // container fleets are gone once deleted
	}
}

func (f *glftFleet) deploymentPayload(d *glftDeployment) map[string]any {
	out := map[string]any{"DeploymentId": d.id, "FleetId": f.id, "DeploymentStatus": d.m.state, "CreationTime": glftEpoch(d.created)}
	for k, v := range map[string]string{"GameServerBinaryArn": d.gs, "PerInstanceBinaryArn": d.pi,
		"RollbackGameServerBinaryArn": d.rbGs, "RollbackPerInstanceBinaryArn": d.rbPi} {
		if v != "" {
			out[k] = v
		}
	}
	if d.config != nil {
		out["DeploymentConfiguration"] = d.config
	}
	return out
}

// readyCGDLocked resolves a definition a container fleet deploys.
func (st *glftStore) readyCGDLocked(nameOrArn, wantType string) (string, *cborErr) {
	if nameOrArn == "" {
		return "", nil
	}
	d, err := st.cgdLocked(nameOrArn, 0)
	if err != nil {
		return "", err
	}
	if d.m.state != "READY" {
		return "", glftErr("NotReadyException", "container group definition %s is %s", d.arn, d.m.state)
	}
	if d.spec["ContainerGroupType"] != wantType {
		return "", glftBad("container group definition %s is not of type %s", d.name, wantType)
	}
	return d.arn, nil
}

func (st *glftStore) deployLocked(f *glftFleet, gs, pi string, config map[string]any) {
	d := &glftDeployment{id: glftNewID("depl"), gs: gs, pi: pi, rbGs: f.gsDef, rbPi: f.piDef, config: config, created: st.now()}
	d.m.set(st, "IN_PROGRESS", "COMPLETE")
	f.deployments = append(slices.Clone(f.deployments), d)
	if over := len(f.deployments) - glftMaxEvents; over > 0 {
		f.deployments = f.deployments[over:]
	}
	f.gsDef, f.piDef = gs, pi
}

func (st *glftStore) containerFleetPayloadLocked(f *glftFleet) map[string]any {
	out := glftMerge(f.spec, nil)
	out["FleetId"], out["FleetArn"], out["Status"], out["CreationTime"] = f.id, f.arn, f.m.state, glftEpoch(f.created)
	out["InstanceInboundPermissions"] = f.inbound
	out["MaximumGameServerContainerGroupsPerInstance"] = float64(glftMaxContainerGroups)
	for prefix, ref := range map[string]string{"GameServerContainerGroupDefinition": f.gsDef, "PerInstanceContainerGroupDefinition": f.piDef} {
		if ref != "" {
			out[prefix+"Name"], out[prefix+"Arn"] = glftCGDName(ref), ref
		}
	}
	if n := len(f.deployments); n > 0 {
		out["DeploymentDetails"] = map[string]any{"LatestDeploymentId": f.deployments[n-1].id}
	}
	locs := []any{}
	for _, name := range f.locOrder {
		locs = append(locs, map[string]any{"Location": name, "Status": f.locs[name].m.state})
	}
	out["LocationAttributes"] = locs
	return out
}

func glftCreateContainerFleet(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	gs, err := st.readyCGDLocked(cborStr(in, "GameServerContainerGroupDefinitionName"), "GAME_SERVER")
	if err != nil {
		return nil, err
	}
	pi, err := st.readyCGDLocked(cborStr(in, "PerInstanceContainerGroupDefinitionName"), "PER_INSTANCE")
	if err != nil {
		return nil, err
	}
	if cborNum(in, "GameServerContainerGroupsPerInstance", 1) > glftMaxContainerGroups {
		return nil, glftBad("at most %d game server container groups fit on an instance", glftMaxContainerGroups)
	}
	locations := []string{glftRegion}
	for _, item := range cborList(in, "Locations") {
		lc, _ := item.(map[string]any)
		name := cborStr(lc, "Location")
		if !glftIsAWSLocation(name) {
			return nil, glftErr("UnsupportedRegionException", "location %s is not a supported AWS Region", name)
		}
		if !slices.Contains(locations, name) {
			locations = append(locations, name)
		}
	}
	portRange := cborObj(in, "InstanceConnectionPortRange")
	if portRange == nil {
		portRange = map[string]any{"FromPort": float64(4192), "ToPort": float64(4200)}
	}
	if cborNum(portRange, "FromPort", 0) > cborNum(portRange, "ToPort", 0) {
		return nil, glftBad("InstanceConnectionPortRange.FromPort is above ToPort")
	}
	perms, err := glftPermissions(cborList(in, "InstanceInboundPermissions"))
	if err != nil {
		return nil, err
	}
	if perms == nil {
		perms = []any{map[string]any{"FromPort": portRange["FromPort"], "ToPort": portRange["ToPort"], "IpRange": "0.0.0.0/0", "Protocol": "UDP"}}
	}
	inbound, err := glftApplyPermissions(nil, perms, nil)
	if err != nil {
		return nil, err
	}
	tags, err := glftTagsIn(in)
	if err != nil {
		return nil, err
	}
	if st.liveFleetCountLocked() >= glftMaxFleets {
		return nil, glftLimit("an account can have at most %d fleets", glftMaxFleets)
	}
	id := glftNewID("containerfleet")
	f := &glftFleet{id: id, arn: glftArn("containerfleet", id), container: true, created: st.now(), os: "AMAZON_LINUX_2023",
		locs: map[string]*glftLoc{}, computes: map[string]*glftCompute{}, policies: map[string]map[string]any{}, inbound: inbound}
	f.spec = glftPick(in, "FleetRoleArn", "Description", "GameServerContainerGroupsPerInstance", "InstanceType", "BillingType",
		"MetricGroups", "NewGameSessionProtectionPolicy", "GameSessionCreationLimitPolicy", "LogConfiguration", "PlayerGatewayMode")
	f.spec["InstanceConnectionPortRange"] = glftPick(portRange, "FromPort", "ToPort")
	for k, v := range map[string]any{"GameServerContainerGroupsPerInstance": float64(1), "InstanceType": "c5.large",
		"BillingType": "ON_DEMAND", "NewGameSessionProtectionPolicy": "NoProtection"} {
		if f.spec[k] == nil {
			f.spec[k] = v
		}
	}
	f.m.set(st, "PENDING", glftContainerChain...)
	for _, name := range locations {
		st.newLocLocked(f, name)
	}
	if gs != "" || pi != "" {
		st.deployLocked(f, gs, pi, nil)
	}
	st.fleets[id] = f
	st.setTagsLocked(f.arn, tags)
	st.eventLocked(f, "FLEET_CREATED", "container fleet "+id+" was created")
	return map[string]any{"ContainerFleet": st.containerFleetPayloadLocked(f)}, nil
}

func (st *glftStore) containerFleetLocked(idOrArn string) (*glftFleet, *cborErr) {
	f, err := st.fleetLocked(idOrArn)
	if err != nil {
		return nil, err
	}
	if !f.container {
		return nil, glftNotFound("container fleet %s was not found", idOrArn)
	}
	return f, nil
}

func glftDescribeContainerFleet(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, err := st.containerFleetLocked(cborStr(in, "FleetId"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"ContainerFleet": st.containerFleetPayloadLocked(f)}, nil
}

func glftListContainerFleets(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	def := glftCGDName(cborStr(in, "ContainerGroupDefinitionName"))
	items := []any{}
	for _, f := range st.fleetsByIDsLocked(nil, true) {
		if !f.container || (def != "" && glftCGDName(f.gsDef) != def && glftCGDName(f.piDef) != def) {
			continue
		}
		items = append(items, st.containerFleetPayloadLocked(f))
	}
	page, next, err := glftPage(in, items)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ContainerFleets": page, "NextToken": next}, nil
}

func glftDeleteContainerFleet(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, err := st.containerFleetLocked(cborStr(in, "FleetId"))
	if err != nil {
		return nil, err
	}
	if !f.live() {
		return nil, glftBad("container fleet %s is already %s", f.id, f.m.state)
	}
	st.deleteFleetLocked(f)
	return map[string]any{}, nil
}

func glftUpdateContainerFleet(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, err := st.containerFleetLocked(cborStr(in, "FleetId"))
	if err != nil {
		return nil, err
	}
	if !f.live() {
		return nil, glftBad("container fleet %s is %s", f.id, f.m.state)
	}
	gs, pi := f.gsDef, f.piDef
	if ref := cborStr(in, "GameServerContainerGroupDefinitionName"); ref != "" {
		if gs, err = st.readyCGDLocked(ref, "GAME_SERVER"); err != nil {
			return nil, err
		}
	}
	if ref := cborStr(in, "PerInstanceContainerGroupDefinitionName"); ref != "" {
		if pi, err = st.readyCGDLocked(ref, "PER_INSTANCE"); err != nil {
			return nil, err
		}
	}
	if slices.Contains(cborStrings(in, "RemoveAttributes"), "PER_INSTANCE_CONTAINER_GROUP_DEFINITION") {
		pi = ""
	}
	if cborNum(in, "GameServerContainerGroupsPerInstance", 1) > glftMaxContainerGroups {
		return nil, glftBad("at most %d game server container groups fit on an instance", glftMaxContainerGroups)
	}
	add, err := glftPermissions(cborList(in, "InstanceInboundPermissionAuthorizations"))
	if err != nil {
		return nil, err
	}
	remove, err := glftPermissions(cborList(in, "InstanceInboundPermissionRevocations"))
	if err != nil {
		return nil, err
	}
	inbound, err := glftApplyPermissions(f.inbound, add, remove)
	if err != nil {
		return nil, err
	}
	redeploy := gs != f.gsDef || pi != f.piDef || in["GameServerContainerGroupsPerInstance"] != nil
	if redeploy && f.m.state != "ACTIVE" {
		return nil, glftErr("NotReadyException", "container fleet %s is %s; deployments need an ACTIVE fleet", f.id, f.m.state)
	}
	f.inbound = inbound
	f.spec = glftMerge(f.spec, in, "GameServerContainerGroupsPerInstance", "InstanceConnectionPortRange", "Description",
		"MetricGroups", "NewGameSessionProtectionPolicy", "GameSessionCreationLimitPolicy", "LogConfiguration")
	if redeploy {
		st.deployLocked(f, gs, pi, cborObj(in, "DeploymentConfiguration"))
		f.m.set(st, "UPDATING", "ACTIVE")
		st.eventLocked(f, "FLEET_STATE_UPDATING", "container fleet "+f.id+" is deploying")
	}
	return map[string]any{"ContainerFleet": st.containerFleetPayloadLocked(f)}, nil
}

func glftDescribeFleetDeployment(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, err := st.containerFleetLocked(cborStr(in, "FleetId"))
	if err != nil {
		return nil, err
	}
	id := cborStr(in, "DeploymentId")
	for i := len(f.deployments) - 1; i >= 0; i-- {
		d := f.deployments[i]
		if id != "" && d.id != id {
			continue
		}
		locs := map[string]any{}
		for _, name := range f.locOrder {
			locs[name] = map[string]any{"DeploymentStatus": d.m.state}
		}
		return map[string]any{"FleetDeployment": f.deploymentPayload(d), "LocationalDeployments": locs}, nil
	}
	return nil, glftNotFound("fleet %s has no deployment %s", f.id, id)
}

func glftListFleetDeployments(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	fleets := st.fleetsByIDsLocked(nil, true)
	if id := cborStr(in, "FleetId"); id != "" {
		f, err := st.containerFleetLocked(id)
		if err != nil {
			return nil, err
		}
		fleets = []*glftFleet{f}
	}
	items := []any{}
	for _, f := range fleets {
		for i := len(f.deployments) - 1; i >= 0; i-- {
			items = append(items, f.deploymentPayload(f.deployments[i]))
		}
	}
	page, next, err := glftPage(in, items)
	if err != nil {
		return nil, err
	}
	return map[string]any{"FleetDeployments": page, "NextToken": next}, nil
}

// containersLocked lists the containers of a fleet's definitions of one type.
func (st *glftStore) containersLocked(ref string) []map[string]any {
	d, err := st.cgdLocked(ref, 0)
	if err != nil {
		return nil
	}
	var out []map[string]any
	if gs := cborObj(d.spec, "GameServerContainerDefinition"); gs != nil {
		out = append(out, gs)
	}
	for _, item := range cborList(d.spec, "SupportContainerDefinitions") {
		c, _ := item.(map[string]any)
		out = append(out, c)
	}
	return out
}

func glftRuntimeID(h glftHost, container string) string {
	return fmt.Sprintf("%016x", glftHash(h.name, container))
}

func (st *glftStore) containerIdentifiersLocked(f *glftFleet, h glftHost) []any {
	out := []any{}
	for _, c := range st.containersLocked(f.gsDef) {
		if len(out) == 10 {
			break
		}
		out = append(out, map[string]any{"ContainerName": cborStr(c, "ContainerName"), "ContainerRuntimeId": glftRuntimeID(h, cborStr(c, "ContainerName"))})
	}
	return out
}

func glftDescribeContainerGroupPortMappings(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, err := st.containerFleetLocked(cborStr(in, "FleetId"))
	if err != nil {
		return nil, err
	}
	typ := cborStr(in, "ContainerGroupType")
	ref := f.gsDef
	if typ == "PER_INSTANCE" {
		ref = f.piDef
	}
	if ref == "" {
		return nil, glftNotFound("container fleet %s deploys no %s container group", f.id, typ)
	}
	name := cborStr(in, "ComputeName")
	if name == "" {
		name = cborStr(in, "InstanceId")
	}
	var host glftHost
	if name != "" {
		h, ok := f.hostLocked(glftComputeName(name))
		if !ok {
			return nil, glftNotFound("compute %s was not found in fleet %s", name, f.id)
		}
		host = h
	} else if hosts := f.hostsLocked(f.home()); len(hosts) > 0 {
		host = hosts[0]
	} else {
		host = glftHost{location: f.home()}
	}
	connection := cborNum(cborObj(f.spec, "InstanceConnectionPortRange"), "FromPort", 4192)
	mappings := []any{}
	for _, c := range st.containersLocked(ref) {
		ports := []any{}
		for _, item := range cborList(cborObj(c, "PortConfiguration"), "ContainerPortRanges") {
			r, _ := item.(map[string]any)
			// ponytail: at most 10 ports per range are mapped.
			for p := cborNum(r, "FromPort", 0); p <= cborNum(r, "ToPort", 0) && p < cborNum(r, "FromPort", 0)+10; p++ {
				ports = append(ports, map[string]any{"ContainerPort": float64(p), "ConnectionPort": float64(min(connection, 60000)), "Protocol": r["Protocol"]})
				connection++
			}
		}
		mappings = append(mappings, map[string]any{"ContainerName": cborStr(c, "ContainerName"),
			"ContainerRuntimeId": glftRuntimeID(host, cborStr(c, "ContainerName")), "ContainerPortMappings": ports})
	}
	out := map[string]any{"FleetId": f.id, "FleetArn": f.arn, "Location": host.location, "ContainerGroupDefinitionArn": ref,
		"ContainerGroupType": typ, "ContainerGroupPortMappings": mappings}
	if host.name != "" {
		out["ComputeName"], out["InstanceId"] = host.name, host.instanceID
	}
	return out, nil
}
