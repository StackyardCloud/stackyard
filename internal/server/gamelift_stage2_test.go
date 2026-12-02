package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

const glftTestRules = `{"ruleLanguageVersion":"1.0",
 "playerAttributes":[{"name":"skill","type":"number","default":10},{"name":"mode","type":"string"}],
 "teams":[{"name":"red","minPlayers":1,"maxPlayers":2},{"name":"blue","minPlayers":1,"maxPlayers":2}],
 "rules":[{"name":"close","type":"batchDistance","batchAttribute":"skill","maxDistance":10},
          {"name":"sameMode","type":"comparison","operation":"=","measurements":["flatten(teams[*].players.attributes[mode])"]}]}`

func glftStartTicket(t *testing.T, ts *httptest.Server, config, id string, players ...map[string]any) {
	t.Helper()
	var list []any
	for _, p := range players {
		list = append(list, p)
	}
	glftOK(t, ts, "StartMatchmaking", map[string]any{"ConfigurationName": config, "TicketId": id, "Players": list})
}

func glftTestPlayer(id string, skill float64, mode string) map[string]any {
	return map[string]any{"PlayerId": id, "PlayerAttributes": map[string]any{"skill": map[string]any{"N": skill}, "mode": map[string]any{"S": mode}}}
}

func glftTicketStatus(t *testing.T, ts *httptest.Server, ids ...string) map[string]map[string]any {
	t.Helper()
	var list []any
	for _, id := range ids {
		list = append(list, id)
	}
	out := map[string]map[string]any{}
	for _, item := range glftItems(glftOK(t, ts, "DescribeMatchmaking", map[string]any{"TicketIds": list}), "TicketList") {
		tk := item.(map[string]any)
		out[tk["TicketId"].(string)] = tk
	}
	return out
}

func TestGameLiftStage2MatchmakingRules(t *testing.T) {
	_, ts, tick := glftTestServer(t)
	if name := glftFail(t, ts, "ValidateMatchmakingRuleSet", map[string]any{"RuleSetBody": `{"teams":[]}`}); name != "InvalidRequestException" {
		t.Fatalf("no teams: %s", name)
	}
	if name := glftFail(t, ts, "ValidateMatchmakingRuleSet", map[string]any{"RuleSetBody": `{"teams":[{"name":"a","minPlayers":1,"maxPlayers":1}],"rules":[{"name":"r","type":"batchDistance","batchAttribute":"nope"}]}`}); name != "InvalidRequestException" {
		t.Fatalf("undeclared attribute: %s", name)
	}
	if out := glftOK(t, ts, "ValidateMatchmakingRuleSet", map[string]any{"RuleSetBody": glftTestRules}); out["Valid"] != true {
		t.Fatalf("valid: %v", out)
	}
	glftOK(t, ts, "CreateMatchmakingRuleSet", map[string]any{"Name": "duel", "RuleSetBody": glftTestRules})
	glftOK(t, ts, "CreateMatchmakingConfiguration", map[string]any{"Name": "solo", "RuleSetName": "duel", "RequestTimeoutSeconds": 180,
		"AcceptanceRequired": false, "FlexMatchMode": "STANDALONE"})
	if name := glftFail(t, ts, "CreateMatchmakingConfiguration", map[string]any{"Name": "q", "RuleSetName": "duel", "RequestTimeoutSeconds": 60, "AcceptanceRequired": false}); name != "InvalidRequestException" {
		t.Fatalf("WITH_QUEUE without queues: %s", name)
	}
	// a and b satisfy the rules; c's skill is too far off and d plays another mode.
	glftStartTicket(t, ts, "solo", "a", glftTestPlayer("pa", 20, "ctf"))
	glftStartTicket(t, ts, "solo", "c", glftTestPlayer("pc", 90, "ctf"))
	glftStartTicket(t, ts, "solo", "d", glftTestPlayer("pd", 22, "dm"))
	glftStartTicket(t, ts, "solo", "b", glftTestPlayer("pb", 25, "ctf"))
	if name := glftFail(t, ts, "StartMatchmaking", map[string]any{"ConfigurationName": "solo", "Players": []any{glftTestPlayer("pa", 1, "ctf")}}); name != "InvalidRequestException" {
		t.Fatalf("player in two tickets: %s", name)
	}
	if got := glftTicketStatus(t, ts, "a")["a"]["Status"]; got != "QUEUED" {
		t.Fatalf("new ticket: %v", got)
	}
	tick()
	got := glftTicketStatus(t, ts, "a", "b", "c", "d")
	if got["a"]["Status"] != "COMPLETED" || got["b"]["Status"] != "COMPLETED" || got["c"]["Status"] != "SEARCHING" || got["d"]["Status"] != "SEARCHING" {
		t.Fatalf("after matching: a=%v b=%v c=%v d=%v", got["a"]["Status"], got["b"]["Status"], got["c"]["Status"], got["d"]["Status"])
	}
	teams := map[string]bool{}
	for _, id := range []string{"a", "b"} {
		teams[glftItems(got[id], "Players")[0].(map[string]any)["Team"].(string)] = true
	}
	if !teams["red"] || !teams["blue"] {
		t.Fatalf("teams: %v", teams)
	}
	// The unmatched rest time out after RequestTimeoutSeconds.
	tick()
	tick()
	got = glftTicketStatus(t, ts, "c", "d")
	if got["c"]["Status"] != "TIMED_OUT" || got["d"]["Status"] != "TIMED_OUT" {
		t.Fatalf("timeouts: %v %v", got["c"]["Status"], got["d"]["Status"])
	}
}

func TestGameLiftStage2MatchmakingAcceptanceQueueAndBackfill(t *testing.T) {
	_, ts, tick := glftTestServer(t)
	fleet := glftActiveFleet(t, ts, tick, 4)
	glftOK(t, ts, "CreateGameSessionQueue", map[string]any{"Name": "mq", "Destinations": []any{map[string]any{
		"DestinationArn": glftArn("fleet", fleet)}}})
	glftOK(t, ts, "CreateMatchmakingRuleSet", map[string]any{"Name": "duel", "RuleSetBody": glftTestRules})
	glftOK(t, ts, "CreateMatchmakingConfiguration", map[string]any{"Name": "ranked", "RuleSetName": "duel", "RequestTimeoutSeconds": 600,
		"AcceptanceRequired": true, "AcceptanceTimeoutSeconds": 120, "AdditionalPlayerCount": 2,
		"GameSessionQueueArns": []any{glftArn("gamesessionqueue", "mq")}})
	if name := glftFail(t, ts, "DeleteGameSessionQueue", map[string]any{"Name": "mq"}); name != "InvalidRequestException" {
		t.Fatalf("queue in use: %s", name)
	}
	glftStartTicket(t, ts, "ranked", "a", glftTestPlayer("pa", 20, "ctf"))
	glftStartTicket(t, ts, "ranked", "b", glftTestPlayer("pb", 21, "ctf"))
	tick()
	if got := glftTicketStatus(t, ts, "a", "b"); got["a"]["Status"] != "REQUIRES_ACCEPTANCE" {
		t.Fatalf("acceptance: %v", got["a"]["Status"])
	}
	// b rejects: a searches again and b is cancelled.
	glftOK(t, ts, "AcceptMatch", map[string]any{"TicketId": "a", "PlayerIds": []any{"pa"}, "AcceptanceType": "ACCEPT"})
	glftOK(t, ts, "AcceptMatch", map[string]any{"TicketId": "b", "PlayerIds": []any{"pb"}, "AcceptanceType": "REJECT"})
	got := glftTicketStatus(t, ts, "a", "b")
	if got["b"]["Status"] != "CANCELLED" {
		t.Fatalf("rejected: a=%v b=%v", got["a"]["Status"], got["b"]["Status"])
	}
	glftStartTicket(t, ts, "ranked", "c", glftTestPlayer("pc", 22, "ctf"))
	tick()
	for _, id := range []string{"a", "c"} {
		pid := map[string]string{"a": "pa", "c": "pc"}[id]
		glftOK(t, ts, "AcceptMatch", map[string]any{"TicketId": id, "PlayerIds": []any{pid}, "AcceptanceType": "ACCEPT"})
	}
	if got := glftTicketStatus(t, ts, "a", "c"); got["a"]["Status"] != "PLACING" {
		t.Fatalf("placing: %v", got["a"]["Status"])
	}
	tick()
	got = glftTicketStatus(t, ts, "a", "c")
	conn := glftObj(got["a"], "GameSessionConnectionInfo")
	if got["a"]["Status"] != "COMPLETED" || conn["GameSessionArn"] == nil || len(glftItems(conn, "MatchedPlayerSessions")) != 1 {
		t.Fatalf("completed: %v", got["a"])
	}
	arn := conn["GameSessionArn"].(string)
	gs := glftItems(glftOK(t, ts, "DescribeGameSessions", map[string]any{"GameSessionId": arn}), "GameSessions")[0].(map[string]any)
	var data map[string]any
	_ = json.Unmarshal([]byte(gs["MatchmakerData"].(string)), &data)
	if gs["MaximumPlayerSessionCount"] != int64(4) || len(data["teams"].([]any)) != 2 {
		t.Fatalf("matched game session: %v", gs)
	}
	// Backfill adds a player to the running game session.
	tick()
	glftOK(t, ts, "StartMatchBackfill", map[string]any{"ConfigurationName": "ranked", "TicketId": "fill", "GameSessionArn": arn,
		"Players": []any{map[string]any{"PlayerId": "pa", "Team": "red", "PlayerAttributes": map[string]any{"skill": map[string]any{"N": 20}, "mode": map[string]any{"S": "ctf"}}},
			map[string]any{"PlayerId": "pc", "Team": "blue", "PlayerAttributes": map[string]any{"skill": map[string]any{"N": 22}, "mode": map[string]any{"S": "ctf"}}}}})
	glftStartTicket(t, ts, "ranked", "late", glftTestPlayer("pl", 24, "ctf"))
	tick()
	got = glftTicketStatus(t, ts, "fill", "late")
	if got["fill"]["Status"] != "COMPLETED" || got["late"]["Status"] != "COMPLETED" {
		t.Fatalf("backfill: fill=%v late=%v", got["fill"]["Status"], got["late"]["Status"])
	}
	if ps := glftItems(glftOK(t, ts, "DescribePlayerSessions", map[string]any{"GameSessionId": arn}), "PlayerSessions"); len(ps) != 3 {
		t.Fatalf("players after backfill: %d", len(ps))
	}
	glftStartTicket(t, ts, "ranked", "gone", glftTestPlayer("px", 1, "x"))
	glftOK(t, ts, "StopMatchmaking", map[string]any{"TicketId": "gone"})
	if name := glftFail(t, ts, "StopMatchmaking", map[string]any{"TicketId": "gone"}); name != "InvalidRequestException" {
		t.Fatalf("stop twice: %s", name)
	}
}

func TestGameLiftStage2FleetIQUsesEC2(t *testing.T) {
	srv, ts, tick := glftTestServer(t)
	if name := glftFail(t, ts, "CreateGameServerGroup", map[string]any{"GameServerGroupName": "g", "RoleArn": "arn:aws:iam::123456789012:role/r",
		"MinSize": 1, "MaxSize": 2, "LaunchTemplate": map[string]any{"LaunchTemplateName": "missing"},
		"InstanceDefinitions": []any{map[string]any{"InstanceType": "c5.large"}, map[string]any{"InstanceType": "c5.xlarge"}}}); name != "InvalidRequestException" {
		t.Fatalf("unknown launch template: %s", name)
	}
	if _, _, err := srv.ec2.CreateLaunchTemplate("gl-template", true, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	g := glftObj(glftOK(t, ts, "CreateGameServerGroup", map[string]any{"GameServerGroupName": "g", "RoleArn": "arn:aws:iam::123456789012:role/r",
		"MinSize": 2, "MaxSize": 4, "LaunchTemplate": map[string]any{"LaunchTemplateName": "gl-template"},
		"InstanceDefinitions": []any{map[string]any{"InstanceType": "c5.large"}, map[string]any{"InstanceType": "c5.xlarge"}}}), "GameServerGroup")
	if g["Status"] != "NEW" {
		t.Fatalf("group: %v", g)
	}
	tick()
	tick()
	instances := glftItems(glftOK(t, ts, "DescribeGameServerInstances", map[string]any{"GameServerGroupName": "g"}), "GameServerInstances")
	if len(instances) != 2 {
		t.Fatalf("instances: %v", instances)
	}
	inst := instances[0].(map[string]any)["InstanceId"].(string)
	running := 0
	for _, res := range srv.ec2.DescribeInstances(nil) {
		for _, i := range res.Instances {
			if i.Tags[glftGroupTag] == "g" && i.StateName == "running" {
				running++
			}
		}
	}
	if running != 2 {
		t.Fatalf("EC2 instances tagged for the group: %d", running)
	}
	for _, id := range []string{"gs-1", "gs-2"} {
		glftOK(t, ts, "RegisterGameServer", map[string]any{"GameServerGroupName": "g", "GameServerId": id, "InstanceId": inst})
	}
	if name := glftFail(t, ts, "RegisterGameServer", map[string]any{"GameServerGroupName": "g", "GameServerId": "gs-3", "InstanceId": "i-0123456789abcdef0"}); name != "InvalidRequestException" {
		t.Fatalf("foreign instance: %s", name)
	}
	first := glftObj(glftOK(t, ts, "ClaimGameServer", map[string]any{"GameServerGroupName": "g"}), "GameServer")
	glftOK(t, ts, "UpdateGameServer", map[string]any{"GameServerGroupName": "g", "GameServerId": "gs-2", "UtilizationStatus": "UTILIZED"})
	if name := glftFail(t, ts, "ClaimGameServer", map[string]any{"GameServerGroupName": "g"}); name != "OutOfCapacityException" {
		t.Fatalf("no free server (claimed %v): %s", first["GameServerId"], name)
	}
	if name := glftFail(t, ts, "DeleteGameServerGroup", map[string]any{"GameServerGroupName": "g"}); name != "InvalidRequestException" {
		t.Fatalf("safe delete with servers in use: %s", name)
	}
	tick() // the claim expires after 60 seconds
	if again := glftObj(glftOK(t, ts, "ClaimGameServer", map[string]any{"GameServerGroupName": "g"}), "GameServer"); again["GameServerId"] != first["GameServerId"] {
		t.Fatalf("reclaim: %v", again)
	}
	glftOK(t, ts, "DeleteGameServerGroup", map[string]any{"GameServerGroupName": "g", "DeleteOption": "FORCE_DELETE"})
	for _, res := range srv.ec2.DescribeInstances(nil) {
		for _, i := range res.Instances {
			if i.Tags[glftGroupTag] == "g" && i.StateName != "terminated" && i.StateName != "shutting-down" {
				t.Fatalf("instance %s still %s", i.ID, i.StateName)
			}
		}
	}
}

func TestGameLiftStage2VpcPeeringChecksEC2(t *testing.T) {
	srv, ts, tick := glftTestServer(t)
	fleet := glftActiveFleet(t, ts, tick, 1)
	if name := glftFail(t, ts, "CreateVpcPeeringAuthorization", map[string]any{"GameLiftAwsAccountId": glftAccount, "PeerVpcId": "vpc-missing"}); name != "NotFoundException" {
		t.Fatalf("unknown VPC: %s", name)
	}
	vpc, err := srv.ec2.CreateVpc("10.50.0.0/16", nil)
	if err != nil {
		t.Fatal(err)
	}
	peer := map[string]any{"FleetId": fleet, "PeerVpcAwsAccountId": glftAccount, "PeerVpcId": vpc.ID}
	if name := glftFail(t, ts, "CreateVpcPeeringConnection", peer); name != "InvalidRequestException" {
		t.Fatalf("without authorization: %s", name)
	}
	glftOK(t, ts, "CreateVpcPeeringAuthorization", map[string]any{"GameLiftAwsAccountId": glftAccount, "PeerVpcId": vpc.ID})
	glftOK(t, ts, "CreateVpcPeeringConnection", peer)
	conns := glftItems(glftOK(t, ts, "DescribeVpcPeeringConnections", map[string]any{"FleetId": fleet}), "VpcPeeringConnections")
	if len(conns) != 1 || glftObj(conns[0].(map[string]any), "Status")["Code"] != "initiating-request" {
		t.Fatalf("connection: %v", conns)
	}
	tick()
	conn := glftItems(glftOK(t, ts, "DescribeVpcPeeringConnections", map[string]any{}), "VpcPeeringConnections")[0].(map[string]any)
	if glftObj(conn, "Status")["Code"] != "active" {
		t.Fatalf("after a tick: %v", conn)
	}
	glftOK(t, ts, "DeleteVpcPeeringConnection", map[string]any{"FleetId": fleet, "VpcPeeringConnectionId": conn["VpcPeeringConnectionId"]})
	glftOK(t, ts, "DeleteVpcPeeringAuthorization", map[string]any{"GameLiftAwsAccountId": glftAccount, "PeerVpcId": vpc.ID})
	if auths := glftItems(glftOK(t, ts, "DescribeVpcPeeringAuthorizations", map[string]any{}), "VpcPeeringAuthorizations"); len(auths) != 0 {
		t.Fatalf("authorizations: %v", auths)
	}
}

func TestGameLiftStage2AnywhereAndContainers(t *testing.T) {
	_, ts, tick := glftTestServer(t)
	glftOK(t, ts, "CreateLocation", map[string]any{"LocationName": "custom-home-lab"})
	fleet := glftObj(glftOK(t, ts, "CreateFleet", map[string]any{"Name": "lab", "ComputeType": "ANYWHERE",
		"Locations": []any{map[string]any{"Location": "custom-home-lab"}}}), "FleetAttributes")["FleetId"].(string)
	reg := map[string]any{"FleetId": fleet, "ComputeName": "box-1", "IpAddress": "192.168.1.10", "Location": "custom-home-lab"}
	if name := glftFail(t, ts, "RegisterCompute", reg); name != "NotReadyException" {
		t.Fatalf("register before ACTIVE: %s", name)
	}
	for i := 0; i < 5; i++ {
		tick()
	}
	glftOK(t, ts, "RegisterCompute", reg)
	tok1 := glftOK(t, ts, "GetComputeAuthToken", map[string]any{"FleetId": fleet, "ComputeName": "box-1"})
	tok2 := glftOK(t, ts, "GetComputeAuthToken", map[string]any{"FleetId": fleet, "ComputeName": "box-1"})
	if tok1["AuthToken"] == tok2["AuthToken"] || tok1["ExpirationTimestamp"] == nil {
		t.Fatalf("auth tokens: %v %v", tok1, tok2)
	}
	raw, _ := json.Marshal(glftOK(t, ts, "ListCompute", map[string]any{"FleetId": fleet}))
	if strings.Contains(string(raw), tok1["AuthToken"].(string)) || !strings.Contains(string(raw), "box-1") {
		t.Fatalf("ListCompute: %s", raw)
	}
	gs := glftObj(glftOK(t, ts, "CreateGameSession", map[string]any{"FleetId": fleet, "Location": "custom-home-lab", "MaximumPlayerSessionCount": 4}), "GameSession")
	if gs["IpAddress"] != "192.168.1.10" || gs["ComputeName"] != "box-1" {
		t.Fatalf("anywhere session: %v", gs)
	}
	if name := glftFail(t, ts, "DeleteLocation", map[string]any{"LocationName": "custom-home-lab"}); name != "InvalidRequestException" {
		t.Fatalf("location in use: %s", name)
	}

	// Containers: definitions are versioned and deploy to container fleets.
	def := map[string]any{"Name": "game", "TotalMemoryLimitMebibytes": 1024, "OperatingSystem": "AMAZON_LINUX_2023",
		"GameServerContainerDefinition": map[string]any{"ContainerName": "server", "ImageUri": "img:1", "ServerSdkVersion": "5.2.0",
			"PortConfiguration": map[string]any{"ContainerPortRanges": []any{map[string]any{"FromPort": 7777, "ToPort": 7778, "Protocol": "UDP"}}}}}
	cgd := glftObj(glftOK(t, ts, "CreateContainerGroupDefinition", def), "ContainerGroupDefinition")
	if cgd["Status"] != "COPYING" || !strings.HasSuffix(cgd["ContainerGroupDefinitionArn"].(string), ":1") {
		t.Fatalf("definition: %v", cgd)
	}
	if name := glftFail(t, ts, "CreateContainerFleet", map[string]any{"FleetRoleArn": "arn:aws:iam::123456789012:role/r", "GameServerContainerGroupDefinitionName": "game"}); name != "NotReadyException" {
		t.Fatalf("fleet from a COPYING definition: %s", name)
	}
	tick()
	cf := glftObj(glftOK(t, ts, "CreateContainerFleet", map[string]any{"FleetRoleArn": "arn:aws:iam::123456789012:role/r",
		"GameServerContainerGroupDefinitionName": "game", "GameServerContainerGroupsPerInstance": 2}), "ContainerFleet")
	cfID := cf["FleetId"].(string)
	if cf["Status"] != "PENDING" || !strings.HasPrefix(cfID, "containerfleet-") {
		t.Fatalf("container fleet: %v", cf)
	}
	for i := 0; i < 4; i++ {
		tick()
	}
	glftOK(t, ts, "UpdateContainerGroupDefinition", map[string]any{"Name": "game", "VersionDescription": "v2"})
	if name := glftFail(t, ts, "DeleteContainerGroupDefinition", map[string]any{"Name": "game", "VersionNumber": 1}); name != "InvalidRequestException" {
		t.Fatalf("delete a deployed version: %s", name)
	}
	tick()
	cf = glftObj(glftOK(t, ts, "UpdateContainerFleet", map[string]any{"FleetId": cfID, "GameServerContainerGroupDefinitionName": "game"}), "ContainerFleet")
	if cf["Status"] != "UPDATING" || !strings.HasSuffix(cf["GameServerContainerGroupDefinitionArn"].(string), ":2") {
		t.Fatalf("redeploy: %v", cf)
	}
	tick()
	deps := glftItems(glftOK(t, ts, "ListFleetDeployments", map[string]any{"FleetId": cfID}), "FleetDeployments")
	if len(deps) != 2 || deps[0].(map[string]any)["DeploymentStatus"] != "COMPLETE" || deps[0].(map[string]any)["RollbackGameServerBinaryArn"] == nil {
		t.Fatalf("deployments: %v", deps)
	}
	maps := glftOK(t, ts, "DescribeContainerGroupPortMappings", map[string]any{"FleetId": cfID, "ContainerGroupType": "GAME_SERVER"})
	ports := glftItems(glftItems(maps, "ContainerGroupPortMappings")[0].(map[string]any), "ContainerPortMappings")
	if len(ports) != 2 || ports[0].(map[string]any)["ConnectionPort"] != int64(4192) {
		t.Fatalf("port mappings: %v", maps)
	}
	capacity := glftItems(glftOK(t, ts, "DescribeFleetCapacity", map[string]any{"FleetIds": []any{cfID}}), "FleetCapacity")[0].(map[string]any)
	if glftObj(capacity, "GameServerContainerGroupCounts")["ACTIVE"] != int64(2) {
		t.Fatalf("container capacity: %v", capacity)
	}
	glftOK(t, ts, "DeleteContainerFleet", map[string]any{"FleetId": cfID})
	tick()
	if name := glftFail(t, ts, "DescribeContainerFleet", map[string]any{"FleetId": cfID}); name != "NotFoundException" {
		t.Fatalf("deleted container fleet: %s", name)
	}
	glftOK(t, ts, "DeleteContainerGroupDefinition", map[string]any{"Name": "game", "VersionCountToRetain": 1})
	if vs := glftItems(glftOK(t, ts, "ListContainerGroupDefinitionVersions", map[string]any{"Name": "game"}), "ContainerGroupDefinitions"); len(vs) != 1 {
		t.Fatalf("versions kept: %d", len(vs))
	}
}
