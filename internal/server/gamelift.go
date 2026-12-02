package server

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/stackyard/stackyard/internal/awsmodels"
)

// Amazon GameLift Servers: smithy-rpc-v2-cbor and JSON (cbor_rpc.go), target
// prefix GameLift, signed gamelift. The AWS CLI speaks JSON 1.1 to it; the
// AWS SDKs that prefer rpc-v2-cbor reach the same handlers.
//
// One store and one lock hold every resource. Asynchronous work (fleet,
// location, container and game server group status, game sessions,
// placements, matchmaking) moves on in settleLocked, which every call runs
// before it reads or writes. Calls into the EC2 and S3 stores are made with
// this lock released.

const (
	glftAccount   = "123456789012"
	glftRegion    = "us-east-1"
	glftPrincipal = "gamelift.amazonaws.com"
	// ponytail: per-account caps keep every list, settle pass and match
	// search bounded; raise them if a test fleet ever needs more.
	glftMaxBuilds   = 100
	glftMaxScripts  = 100
	glftMaxFleets   = 50
	glftMaxAliases  = 100
	glftMaxSessions = 500 // live game sessions
	// ponytail: hard bounds on stored records, finished ones included; the
	// oldest finished records are evicted first (before glftGoneTTL if need be).
	glftMaxFleetRecords   = 2 * glftMaxFleets
	glftMaxGroupRecords   = 2 * glftMaxGroups
	glftMaxSessionRecords = 2 * glftMaxSessions
	glftMaxPlayers        = 200 // per game session
	glftMaxPlayerTotal    = 5000
	glftMaxSortHint       = 1024
	glftMatchScan         = 50 // tickets one seed considers per settle
	glftMaxQueues         = 50
	glftMaxDestinations   = 20
	glftMaxPlacements     = 500
	glftMaxConfigs        = 50
	glftMaxRuleSets       = 50
	glftMaxTickets        = 200
	glftMaxTicketPlayers  = 100
	glftMaxLocations      = 50
	glftMaxGroups         = 20
	glftMaxGroupLaunch    = 10 // instances launched per game server group
	glftMaxGameServers    = 200
	glftMaxCGDs           = 50
	glftMaxCGDVersions    = 20
	glftMaxEvents         = 100
	glftMaxPolicies       = 50
	glftMaxComputes       = 100
	glftMaxInstances      = 20 // active instances per fleet location
	glftMaxVpcAuths       = 50
	glftMaxTags           = 50
	glftMaxProcesses      = 50
	glftGoneTTL           = 10 * time.Minute
	glftUploadBucket      = "stackyard-gamelift-uploads-us-east-1"
	glftGone              = "-gone" // internal sentinel: drop the record
)

var glftAPI = &cborAPI{
	service: "GameLift", namespace: "com.amazonaws.gamelift", signing: "gamelift", host: "gamelift.",
	messageKey: "Message", invalid: glftInvalid, model: awsmodels.GameLiftModel,
}

func init() {
	glftAPI.handlers = map[string]cborHandler{
		"AcceptMatch":                          glftWith(glftAcceptMatch),
		"ClaimGameServer":                      glftWith(glftClaimGameServer),
		"CreateAlias":                          glftWith(glftCreateAlias),
		"CreateBuild":                          (*Server).glftCreateBuild,
		"CreateContainerFleet":                 glftWith(glftCreateContainerFleet),
		"CreateContainerGroupDefinition":       glftWith(glftCreateCGD),
		"CreateFleet":                          glftWithUploads(glftCreateFleet),
		"CreateFleetLocations":                 glftWith(glftCreateFleetLocations),
		"CreateGameServerGroup":                (*Server).glftCreateGameServerGroup,
		"CreateGameSession":                    glftWith(glftCreateGameSession),
		"CreateGameSessionQueue":               glftWith(glftCreateGameSessionQueue),
		"CreateLocation":                       glftWith(glftCreateLocation),
		"CreateMatchmakingConfiguration":       glftWith(glftCreateConfig),
		"CreateMatchmakingRuleSet":             glftWith(glftCreateRuleSet),
		"CreatePlayerSession":                  glftWith(glftCreatePlayerSession),
		"CreatePlayerSessions":                 glftWith(glftCreatePlayerSessions),
		"CreateScript":                         (*Server).glftCreateScript,
		"CreateVpcPeeringAuthorization":        (*Server).glftCreateVpcPeeringAuthorization,
		"CreateVpcPeeringConnection":           (*Server).glftCreateVpcPeeringConnection,
		"DeleteAlias":                          glftWith(glftDeleteAlias),
		"DeleteBuild":                          glftWith(glftDeleteBuild),
		"DeleteContainerFleet":                 glftWith(glftDeleteContainerFleet),
		"DeleteContainerGroupDefinition":       glftWith(glftDeleteCGD),
		"DeleteFleet":                          glftWith(glftDeleteFleet),
		"DeleteFleetLocations":                 glftWith(glftDeleteFleetLocations),
		"DeleteGameServerGroup":                (*Server).glftDeleteGameServerGroup,
		"DeleteGameSessionQueue":               glftWith(glftDeleteGameSessionQueue),
		"DeleteLocation":                       glftWith(glftDeleteLocation),
		"DeleteMatchmakingConfiguration":       glftWith(glftDeleteConfig),
		"DeleteMatchmakingRuleSet":             glftWith(glftDeleteRuleSet),
		"DeleteScalingPolicy":                  glftWith(glftDeleteScalingPolicy),
		"DeleteScript":                         glftWith(glftDeleteScript),
		"DeleteVpcPeeringAuthorization":        glftWith(glftDeleteVpcPeeringAuthorization),
		"DeleteVpcPeeringConnection":           glftWith(glftDeleteVpcPeeringConnection),
		"DeregisterCompute":                    glftWith(glftDeregisterCompute),
		"DeregisterGameServer":                 glftWith(glftDeregisterGameServer),
		"DescribeAlias":                        glftWith(glftDescribeAlias),
		"DescribeBuild":                        glftWithUploads(glftDescribeBuild),
		"DescribeCompute":                      glftWith(glftDescribeCompute),
		"DescribeContainerFleet":               glftWith(glftDescribeContainerFleet),
		"DescribeContainerGroupDefinition":     glftWith(glftDescribeCGD),
		"DescribeContainerGroupPortMappings":   glftWith(glftDescribeContainerGroupPortMappings),
		"DescribeEC2InstanceLimits":            glftWith(glftDescribeEC2InstanceLimits),
		"DescribeFleetAttributes":              glftWith(glftDescribeFleetAttributes),
		"DescribeFleetCapacity":                glftWith(glftDescribeFleetCapacity),
		"DescribeFleetDeployment":              glftWith(glftDescribeFleetDeployment),
		"DescribeFleetEvents":                  glftWith(glftDescribeFleetEvents),
		"DescribeFleetLocationAttributes":      glftWith(glftDescribeFleetLocationAttributes),
		"DescribeFleetLocationCapacity":        glftWith(glftDescribeFleetLocationCapacity),
		"DescribeFleetLocationUtilization":     glftWith(glftDescribeFleetLocationUtilization),
		"DescribeFleetPortSettings":            glftWith(glftDescribeFleetPortSettings),
		"DescribeFleetUtilization":             glftWith(glftDescribeFleetUtilization),
		"DescribeGameServer":                   glftWith(glftDescribeGameServer),
		"DescribeGameServerGroup":              glftWith(glftDescribeGameServerGroup),
		"DescribeGameServerInstances":          (*Server).glftDescribeGameServerInstances,
		"DescribeGameSessionDetails":           glftWith(glftDescribeGameSessionDetails),
		"DescribeGameSessionPlacement":         glftWith(glftDescribeGameSessionPlacement),
		"DescribeGameSessionQueues":            glftWith(glftDescribeGameSessionQueues),
		"DescribeGameSessions":                 glftWith(glftDescribeGameSessions),
		"DescribeInstances":                    glftWith(glftDescribeInstances),
		"DescribeMatchmaking":                  glftWith(glftDescribeMatchmaking),
		"DescribeMatchmakingConfigurations":    glftWith(glftDescribeConfigs),
		"DescribeMatchmakingRuleSets":          glftWith(glftDescribeRuleSets),
		"DescribePlayerSessions":               glftWith(glftDescribePlayerSessions),
		"DescribeRuntimeConfiguration":         glftWith(glftDescribeRuntimeConfiguration),
		"DescribeScalingPolicies":              glftWith(glftDescribeScalingPolicies),
		"DescribeScript":                       glftWith(glftDescribeScript),
		"DescribeVpcPeeringAuthorizations":     glftWith(glftDescribeVpcPeeringAuthorizations),
		"DescribeVpcPeeringConnections":        glftWith(glftDescribeVpcPeeringConnections),
		"GetComputeAccess":                     glftWith(glftGetComputeAccess),
		"GetComputeAuthToken":                  glftWith(glftGetComputeAuthToken),
		"GetGameSessionLogUrl":                 glftWith(glftGetGameSessionLogUrl),
		"GetInstanceAccess":                    glftWith(glftGetInstanceAccess),
		"GetPlayerConnectionDetails":           glftWith(glftGetPlayerConnectionDetails),
		"ListAliases":                          glftWith(glftListAliases),
		"ListBuilds":                           glftWithUploads(glftListBuilds),
		"ListCompute":                          glftWith(glftListCompute),
		"ListContainerFleets":                  glftWith(glftListContainerFleets),
		"ListContainerGroupDefinitionVersions": glftWith(glftListCGDVersions),
		"ListContainerGroupDefinitions":        glftWith(glftListCGDs),
		"ListFleetDeployments":                 glftWith(glftListFleetDeployments),
		"ListFleets":                           glftWith(glftListFleets),
		"ListGameServerGroups":                 glftWith(glftListGameServerGroups),
		"ListGameServers":                      glftWith(glftListGameServers),
		"ListLocations":                        glftWith(glftListLocations),
		"ListScripts":                          glftWith(glftListScripts),
		"ListTagsForResource":                  glftWith(glftListTags),
		"PutScalingPolicy":                     glftWith(glftPutScalingPolicy),
		"RegisterCompute":                      glftWith(glftRegisterCompute),
		"RegisterGameServer":                   glftWith(glftRegisterGameServer),
		"RequestUploadCredentials":             glftWithUploads(glftRequestUploadCredentials),
		"ResolveAlias":                         glftWith(glftResolveAlias),
		"ResumeGameServerGroup":                glftWith(glftGroupActions(false)),
		"SearchGameSessions":                   glftWith(glftSearchGameSessions),
		"StartFleetActions":                    glftWith(glftFleetActions(false)),
		"StartGameSessionPlacement":            glftWith(glftStartGameSessionPlacement),
		"StartMatchBackfill":                   glftWith(glftStartMatchBackfill),
		"StartMatchmaking":                     glftWith(glftStartMatchmaking),
		"StopFleetActions":                     glftWith(glftFleetActions(true)),
		"StopGameSessionPlacement":             glftWith(glftStopGameSessionPlacement),
		"StopMatchmaking":                      glftWith(glftStopMatchmaking),
		"SuspendGameServerGroup":               glftWith(glftGroupActions(true)),
		"TagResource":                          glftWith(glftTagResource),
		"TerminateGameSession":                 glftWith(glftTerminateGameSession),
		"UntagResource":                        glftWith(glftUntagResource),
		"UpdateAlias":                          glftWith(glftUpdateAlias),
		"UpdateBuild":                          glftWith(glftUpdateBuild),
		"UpdateContainerFleet":                 glftWith(glftUpdateContainerFleet),
		"UpdateContainerGroupDefinition":       glftWith(glftUpdateCGD),
		"UpdateFleetAttributes":                glftWith(glftUpdateFleetAttributes),
		"UpdateFleetCapacity":                  glftWith(glftUpdateFleetCapacity),
		"UpdateFleetPortSettings":              glftWith(glftUpdateFleetPortSettings),
		"UpdateGameServer":                     glftWith(glftUpdateGameServer),
		"UpdateGameServerGroup":                glftWith(glftUpdateGameServerGroup),
		"UpdateGameSession":                    glftWith(glftUpdateGameSession),
		"UpdateGameSessionQueue":               glftWith(glftUpdateGameSessionQueue),
		"UpdateMatchmakingConfiguration":       glftWith(glftUpdateConfig),
		"UpdateRuntimeConfiguration":           glftWith(glftUpdateRuntimeConfiguration),
		"UpdateScript":                         (*Server).glftUpdateScript,
		"ValidateMatchmakingRuleSet":           glftWith(glftValidateRuleSet),
	}
}

func (s *Server) handleGameLiftRouter(w http.ResponseWriter, r *http.Request) bool {
	op, _, ok := cborClaims(r, glftAPI)
	if !ok {
		return false
	}
	// Builds and scripts read S3 for the caller, so every handler gets the
	// caller next to its conformed input (JSON can't produce an s3Caller).
	api := *glftAPI
	if h := glftAPI.handlers[op]; h != nil {
		caller := s.s3CallerOf(r)
		api.handlers = map[string]cborHandler{op: func(s *Server, req cborRequest) (map[string]any, *cborErr) {
			in := maps.Clone(req.in)
			in[s3CallerKey] = caller
			return h(s, cborRequest{in: in})
		}}
	}
	return s.cborServe(w, r, &api)
}

// ---- errors ----

func glftErr(code, format string, args ...any) *cborErr {
	return cborErrorf(http.StatusBadRequest, code, format, args...)
}

func glftInvalid(msg string) *cborErr { return glftErr("InvalidRequestException", "%s", msg) }

func glftBad(format string, args ...any) *cborErr {
	return glftErr("InvalidRequestException", format, args...)
}

func glftNotFound(format string, args ...any) *cborErr {
	return glftErr("NotFoundException", format, args...)
}

func glftLimit(format string, args ...any) *cborErr {
	return glftErr("LimitExceededException", format, args...)
}

func glftConflict(format string, args ...any) *cborErr {
	return glftErr("ConflictException", format, args...)
}

// ---- store ----

type glftStep struct {
	state string
	at    time.Time
}

// glftMachine is a status that moves through queued states by itself.
type glftMachine struct {
	state string
	steps []glftStep
}

func (m *glftMachine) set(st *glftStore, state string, next ...string) {
	m.state, m.steps = state, nil
	at := st.now()
	for _, n := range next {
		at = at.Add(st.step)
		m.steps = append(m.steps, glftStep{state: n, at: at})
	}
}

// advance applies due steps and returns the states entered, in order.
func (m *glftMachine) advance(now time.Time) []string {
	var entered []string
	for len(m.steps) > 0 && !now.Before(m.steps[0].at) {
		m.state = m.steps[0].state
		m.steps = m.steps[1:]
		entered = append(entered, m.state)
	}
	return entered
}

type glftStore struct {
	mu   sync.Mutex
	now  func() time.Time
	step time.Duration // time each transitional state lasts

	builds     map[string]*glftBuild
	scripts    map[string]*glftScript
	fleets     map[string]*glftFleet
	aliases    map[string]*glftAlias
	sessions   map[string]*glftSession // by game session ARN
	players    map[string]*glftPlayer  // by player session ID
	queues     map[string]*glftQueue
	placements map[string]*glftPlacement
	configs    map[string]*glftConfig
	ruleSets   map[string]*glftRuleSet
	tickets    map[string]*glftTicket
	matches    map[string]*glftMatch
	locations  map[string]*glftLocation // custom locations
	groups     map[string]*glftGroup
	cgds       map[string][]*glftCGD // versions, oldest first
	vpcAuths   []*glftVpcAuth
	tags       map[string]map[string]string // by resource ARN
}

func newGameLiftStore() *glftStore {
	return &glftStore{
		now: time.Now, step: 500 * time.Millisecond,
		builds: map[string]*glftBuild{}, scripts: map[string]*glftScript{}, fleets: map[string]*glftFleet{},
		aliases: map[string]*glftAlias{}, sessions: map[string]*glftSession{}, players: map[string]*glftPlayer{},
		queues: map[string]*glftQueue{}, placements: map[string]*glftPlacement{}, configs: map[string]*glftConfig{},
		ruleSets: map[string]*glftRuleSet{}, tickets: map[string]*glftTicket{}, matches: map[string]*glftMatch{},
		locations: map[string]*glftLocation{}, groups: map[string]*glftGroup{}, cgds: map[string][]*glftCGD{},
		tags: map[string]map[string]string{},
	}
}

type glftFn func(st *glftStore, in map[string]any) (map[string]any, *cborErr)

// glftWith runs fn under the store lock after settling due transitions.
func glftWith(fn glftFn) cborHandler {
	return func(s *Server, req cborRequest) (map[string]any, *cborErr) {
		st := s.gamelift
		st.mu.Lock()
		defer st.mu.Unlock()
		st.settleLocked()
		return fn(st, req.in)
	}
}

// settleLocked applies every due transition. Work is bounded by the caps.
func (st *glftStore) settleLocked() {
	now := st.now()
	st.settleFleetsLocked(now)
	st.settleSessionsLocked(now)
	st.settlePlacementsLocked(now)
	st.settleMatchmakingLocked(now)
	st.settleGroupsLocked(now)
	st.settleCGDsLocked(now)
	kept := st.vpcAuths[:0:0]
	for _, a := range st.vpcAuths {
		if now.Before(a.expires) {
			kept = append(kept, a)
		}
	}
	st.vpcAuths = kept
}

// ---- shared helpers ----

func glftNewID(prefix string) string { return prefix + "-" + uuid.NewString() }

func glftArn(kind, id string) string {
	return "arn:aws:gamelift:" + glftRegion + ":" + glftAccount + ":" + kind + "/" + id
}

// glftTail returns the resource ID of an ID-or-ARN input.
func glftTail(idOrArn string) string {
	if strings.HasPrefix(idOrArn, "arn:") {
		if i := strings.LastIndex(idOrArn, "/"); i >= 0 {
			return idOrArn[i+1:]
		}
	}
	return idOrArn
}

func glftEpoch(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return cborEpoch(t)
}

// glftPick copies the named members of a conformed input into a new map.
// Stored maps are never mutated afterwards (updates replace them), so
// replies built from them can be conformed after the lock is released.
func glftPick(in map[string]any, keys ...string) map[string]any {
	out := map[string]any{}
	for _, k := range keys {
		if v, ok := in[k]; ok && v != nil {
			out[k] = v
		}
	}
	return out
}

// glftMerge returns base overlaid with the named members present in in.
func glftMerge(base, in map[string]any, keys ...string) map[string]any {
	out := maps.Clone(base)
	if out == nil {
		out = map[string]any{}
	}
	for k, v := range glftPick(in, keys...) {
		out[k] = v
	}
	return out
}

// glftPage slices items by NextToken and Limit.
func glftPage(in map[string]any, items []any) ([]any, string, *cborErr) {
	start, end, next, err := cborPage(cborStr(in, "NextToken"), len(items), cborNum(in, "Limit", 100), glftInvalid)
	if err != nil {
		return nil, "", err
	}
	return items[start:end], next, nil
}

func glftNum(v any) (int, bool) {
	f, ok := v.(float64)
	if !ok || f < -1<<31 || f > 1<<31-1 {
		return 0, false
	}
	return int(f), true
}

func glftJSON(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func glftSortedKeys[V any](m map[string]V) []string {
	n := len(m)
	if n > glftMaxSortHint {
		n = glftMaxSortHint
	}
	keys := make([]string, 0, n)
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// glftEvict makes room for one more record in m by dropping the oldest
// finished ones (finished reports whether a record is finished, and since
// when). It stops when only unfinished records remain.
func glftEvict[V any](m map[string]V, limit int, finished func(V) (time.Time, bool), drop func(string)) {
	for len(m) >= limit {
		oldest, at := "", time.Time{}
		for k, v := range m {
			if t, ok := finished(v); ok && (oldest == "" || t.Before(at) || (t.Equal(at) && k < oldest)) {
				oldest, at = k, t
			}
		}
		if oldest == "" {
			return
		}
		before := len(m)
		drop(oldest)
		if len(m) >= before {
			return // drop must shrink m; never spin
		}
	}
}

// ---- tags ----

func glftTagsIn(in map[string]any) (map[string]string, *cborErr) {
	out := map[string]string{}
	for _, item := range cborList(in, "Tags") {
		tag, _ := item.(map[string]any)
		out[cborStr(tag, "Key")] = cborStr(tag, "Value")
		if len(out) > glftMaxTags {
			return nil, glftErr("TaggingFailedException", "a resource can have at most %d tags", glftMaxTags)
		}
	}
	return out, nil
}

// arnExistsLocked reports whether arn names a taggable resource.
func (st *glftStore) arnExistsLocked(arn string) bool {
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) != 6 || parts[2] != "gamelift" {
		return false
	}
	kind, id, _ := strings.Cut(parts[5], "/")
	switch kind {
	case "build":
		return st.builds[id] != nil
	case "script":
		return st.scripts[id] != nil
	case "fleet", "containerfleet":
		f := st.fleets[id]
		return f != nil && f.m.state != "TERMINATED"
	case "alias":
		return st.aliases[id] != nil
	case "gamesessionqueue":
		return st.queues[id] != nil
	case "matchmakingconfiguration":
		return st.configs[id] != nil
	case "matchmakingruleset":
		return st.ruleSets[id] != nil
	case "gameservergroup":
		return st.groups[id] != nil
	case "location":
		return st.locations[id] != nil
	case "containergroupdefinition":
		name, _, _ := strings.Cut(id, ":")
		return len(st.cgds[name]) > 0
	}
	return false
}

func (st *glftStore) setTagsLocked(arn string, tags map[string]string) {
	if len(tags) > 0 {
		st.tags[arn] = tags
	}
}

// glftTagArn keys container group definition tags by the unversioned ARN.
func glftTagArn(arn string) string {
	if i := strings.Index(arn, ":containergroupdefinition/"); i >= 0 {
		name, _, _ := strings.Cut(arn[i+len(":containergroupdefinition/"):], ":")
		return arn[:i] + ":containergroupdefinition/" + name
	}
	return arn
}

func glftListTags(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	arn := glftTagArn(cborStr(in, "ResourceARN"))
	if !st.arnExistsLocked(arn) {
		return nil, glftNotFound("resource %s was not found", arn)
	}
	items := []any{}
	for _, k := range glftSortedKeys(st.tags[arn]) {
		items = append(items, map[string]any{"Key": k, "Value": st.tags[arn][k]})
	}
	return map[string]any{"Tags": items}, nil
}

func glftTagResource(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	arn := glftTagArn(cborStr(in, "ResourceARN"))
	if !st.arnExistsLocked(arn) {
		return nil, glftNotFound("resource %s was not found", arn)
	}
	add, err := glftTagsIn(in)
	if err != nil {
		return nil, err
	}
	merged := maps.Clone(st.tags[arn])
	if merged == nil {
		merged = map[string]string{}
	}
	maps.Copy(merged, add)
	if len(merged) > glftMaxTags {
		return nil, glftErr("TaggingFailedException", "a resource can have at most %d tags", glftMaxTags)
	}
	st.tags[arn] = merged
	return map[string]any{}, nil
}

func glftUntagResource(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	arn := glftTagArn(cborStr(in, "ResourceARN"))
	if !st.arnExistsLocked(arn) {
		return nil, glftNotFound("resource %s was not found", arn)
	}
	kept := maps.Clone(st.tags[arn])
	for _, k := range cborStrings(in, "TagKeys") {
		delete(kept, k)
	}
	st.tags[arn] = kept
	return map[string]any{}, nil
}

// ---- locations ----

// glftAWSLocations are the AWS Regions fleets can be placed in.
var glftAWSLocations = []string{
	"us-east-1", "us-east-2", "us-west-1", "us-west-2", "ca-central-1", "sa-east-1", "eu-west-1", "eu-west-2",
	"eu-central-1", "eu-north-1", "ap-northeast-1", "ap-northeast-2", "ap-southeast-1", "ap-southeast-2", "ap-south-1",
}

type glftLocation struct {
	name, arn string
	created   time.Time
}

func glftIsAWSLocation(name string) bool { return slices.Contains(glftAWSLocations, name) }

func glftLocationPayload(name, arn string) map[string]any {
	out := map[string]any{"LocationName": name}
	if arn != "" {
		out["LocationArn"] = arn
	} else {
		out["PingBeacon"] = map[string]any{"UDPEndpoint": map[string]any{"Domain": "gamelift-ping." + name + ".stackyard.local", "Port": float64(7770)}}
	}
	return out
}

func glftCreateLocation(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	name := cborStr(in, "LocationName")
	if !strings.HasPrefix(name, "custom-") {
		return nil, glftBad("custom location names must start with custom-")
	}
	if st.locations[name] != nil {
		return nil, glftConflict("location %s already exists", name)
	}
	if len(st.locations) >= glftMaxLocations {
		return nil, glftLimit("an account can have at most %d custom locations", glftMaxLocations)
	}
	tags, err := glftTagsIn(in)
	if err != nil {
		return nil, err
	}
	l := &glftLocation{name: name, arn: glftArn("location", name), created: st.now()}
	st.locations[name] = l
	st.setTagsLocked(l.arn, tags)
	return map[string]any{"Location": glftLocationPayload(l.name, l.arn)}, nil
}

func glftDeleteLocation(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	name := glftTail(cborStr(in, "LocationName"))
	l := st.locations[name]
	if l == nil {
		return nil, glftNotFound("location %s was not found", name)
	}
	for _, f := range st.fleets {
		if f.locs[name] != nil {
			return nil, glftBad("location %s is in use by fleet %s", name, f.id)
		}
	}
	delete(st.locations, name)
	delete(st.tags, l.arn)
	return map[string]any{}, nil
}

func glftListLocations(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	filters := cborStrings(in, "Filters")
	want := func(kind string) bool { return len(filters) == 0 || slices.Contains(filters, kind) }
	items := []any{}
	if want("AWS") {
		for _, name := range glftAWSLocations {
			items = append(items, glftLocationPayload(name, ""))
		}
	}
	if want("CUSTOM") {
		for _, name := range glftSortedKeys(st.locations) {
			items = append(items, glftLocationPayload(name, st.locations[name].arn))
		}
	}
	page, next, err := glftPage(in, items)
	if err != nil {
		return nil, err
	}
	return map[string]any{"Locations": page, "NextToken": next}, nil
}

// ---- aliases ----

type glftAlias struct {
	id, arn, name, description string
	routing                    map[string]any
	created, updated           time.Time
}

func (a *glftAlias) payload() map[string]any {
	return map[string]any{
		"AliasId": a.id, "AliasArn": a.arn, "Name": a.name, "Description": a.description, "RoutingStrategy": a.routing,
		"CreationTime": glftEpoch(a.created), "LastUpdatedTime": glftEpoch(a.updated),
	}
}

func (st *glftStore) routingLocked(in map[string]any) (map[string]any, *cborErr) {
	r := cborObj(in, "RoutingStrategy")
	switch cborStr(r, "Type") {
	case "SIMPLE":
		f, err := st.fleetLocked(cborStr(r, "FleetId"))
		if err != nil {
			return nil, err
		}
		return map[string]any{"Type": "SIMPLE", "FleetId": f.id}, nil
	case "TERMINAL":
		if cborStr(r, "FleetId") != "" {
			return nil, glftBad("a TERMINAL routing strategy can't name a fleet")
		}
		return glftPick(r, "Type", "Message"), nil
	}
	return nil, glftBad("RoutingStrategy.Type must be SIMPLE or TERMINAL")
}

func (st *glftStore) aliasLocked(idOrArn string) (*glftAlias, *cborErr) {
	a := st.aliases[glftTail(idOrArn)]
	if a == nil {
		return nil, glftNotFound("alias %s was not found", idOrArn)
	}
	return a, nil
}

// resolveAliasLocked returns the fleet a SIMPLE alias routes to.
func (st *glftStore) resolveAliasLocked(idOrArn string) (*glftFleet, *cborErr) {
	a, err := st.aliasLocked(idOrArn)
	if err != nil {
		return nil, err
	}
	if cborStr(a.routing, "Type") == "TERMINAL" {
		return nil, glftErr("TerminalRoutingStrategyException", "alias %s is terminal: %s", a.id, cborStr(a.routing, "Message"))
	}
	return st.fleetLocked(cborStr(a.routing, "FleetId"))
}

func glftCreateAlias(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	routing, err := st.routingLocked(in)
	if err != nil {
		return nil, err
	}
	if len(st.aliases) >= glftMaxAliases {
		return nil, glftLimit("an account can have at most %d aliases", glftMaxAliases)
	}
	tags, err := glftTagsIn(in)
	if err != nil {
		return nil, err
	}
	id := glftNewID("alias")
	now := st.now()
	a := &glftAlias{id: id, arn: glftArn("alias", id), name: cborStr(in, "Name"), description: cborStr(in, "Description"),
		routing: routing, created: now, updated: now}
	st.aliases[id] = a
	st.setTagsLocked(a.arn, tags)
	return map[string]any{"Alias": a.payload()}, nil
}

func glftDescribeAlias(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	a, err := st.aliasLocked(cborStr(in, "AliasId"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"Alias": a.payload()}, nil
}

func glftUpdateAlias(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	a, err := st.aliasLocked(cborStr(in, "AliasId"))
	if err != nil {
		return nil, err
	}
	if cborObj(in, "RoutingStrategy") != nil {
		routing, err := st.routingLocked(in)
		if err != nil {
			return nil, err
		}
		a.routing = routing
	}
	if v, ok := in["Name"].(string); ok {
		a.name = v
	}
	if v, ok := in["Description"].(string); ok {
		a.description = v
	}
	a.updated = st.now()
	return map[string]any{"Alias": a.payload()}, nil
}

func glftDeleteAlias(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	a, err := st.aliasLocked(cborStr(in, "AliasId"))
	if err != nil {
		return nil, err
	}
	delete(st.aliases, a.id)
	delete(st.tags, a.arn)
	return map[string]any{}, nil
}

func glftResolveAlias(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	f, err := st.resolveAliasLocked(cborStr(in, "AliasId"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"FleetId": f.id, "FleetArn": f.arn}, nil
}

func glftListAliases(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	typ, name := cborStr(in, "RoutingStrategyType"), cborStr(in, "Name")
	items := []any{}
	for _, id := range glftSortedKeys(st.aliases) {
		a := st.aliases[id]
		if (typ != "" && cborStr(a.routing, "Type") != typ) || (name != "" && a.name != name) {
			continue
		}
		items = append(items, a.payload())
	}
	page, next, err := glftPage(in, items)
	if err != nil {
		return nil, err
	}
	return map[string]any{"Aliases": page, "NextToken": next}, nil
}

// glftItoa formats a small count for messages and IDs.
func glftItoa(n int) string { return strconv.Itoa(n) }
