package server

import (
	"testing"
	"time"
)

// Security-review hardening: exact EC2 matches, bounded records, placements.

func TestGameLiftStage3ExactEC2Matches(t *testing.T) {
	srv, ts, _ := glftTestServer(t)
	vpc, err := srv.ec2.CreateVpc("10.60.0.0/16", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"", " ", " " + vpc.ID, vpc.ID[:len(vpc.ID)-1], "vpc-missing"} {
		if srv.glftVpcExists(id) {
			t.Fatalf("VPC %q was accepted", id)
		}
	}
	if !srv.glftVpcExists(vpc.ID) {
		t.Fatalf("VPC %s was refused", vpc.ID)
	}
	// A blank PeerVpcId must not match "every VPC".
	if name := glftFail(t, ts, "CreateVpcPeeringAuthorization", map[string]any{"GameLiftAwsAccountId": glftAccount, "PeerVpcId": " "}); name != "NotFoundException" {
		t.Fatalf("blank VPC: %s", name)
	}
	lt, _, err := srv.ec2.CreateLaunchTemplate("gl-exact", true, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ id, name string }{{"", ""}, {" ", ""}, {"", " "}, {"", "gl-exac"}, {"", " gl-exact"}, {"lt-missing", ""}} {
		if srv.glftLaunchTemplateExists(c.id, c.name) {
			t.Fatalf("launch template %+v was accepted", c)
		}
	}
	if !srv.glftLaunchTemplateExists(lt.LaunchTemplateID, "") || !srv.glftLaunchTemplateExists("", "gl-exact") {
		t.Fatalf("launch template %s / gl-exact was refused", lt.LaunchTemplateID)
	}
	if name := glftFail(t, ts, "CreateGameServerGroup", map[string]any{"GameServerGroupName": "g", "RoleArn": "arn:aws:iam::123456789012:role/r",
		"MinSize": 0, "MaxSize": 1, "LaunchTemplate": map[string]any{"LaunchTemplateName": "gl-exac"},
		"InstanceDefinitions": []any{map[string]any{"InstanceType": "c5.large"}, map[string]any{"InstanceType": "c5.xlarge"}}}); name != "InvalidRequestException" {
		t.Fatalf("prefix of a launch template name: %s", name)
	}
}

func TestGameLiftStage3FleetAndGroupRecordsAreBounded(t *testing.T) {
	srv, ts, tick := glftTestServer(t)
	script := glftObj(glftOK(t, ts, "CreateScript", map[string]any{"Name": "rt", "ZipFile": []byte("x")}), "Script")
	newFleet := func() string {
		out := glftOK(t, ts, "CreateFleet", map[string]any{"Name": "f", "ScriptId": script["ScriptId"], "EC2InstanceType": "c5.large"})
		return glftObj(out, "FleetAttributes")["FleetId"].(string)
	}
	// The live cap still holds.
	var live []string
	for i := 0; i < glftMaxFleets; i++ {
		live = append(live, newFleet())
	}
	if name := glftFail(t, ts, "CreateFleet", map[string]any{"Name": "f", "ScriptId": script["ScriptId"], "EC2InstanceType": "c5.large"}); name != "LimitExceededException" {
		t.Fatalf("live cap: %s", name)
	}
	for _, id := range live {
		glftOK(t, ts, "DeleteFleet", map[string]any{"FleetId": id})
	}
	tick()
	// Deleted fleets are evicted oldest first instead of piling up.
	for i := 0; i < glftMaxFleetRecords; i++ {
		glftOK(t, ts, "DeleteFleet", map[string]any{"FleetId": newFleet()})
		tick()
		srv.gamelift.mu.Lock()
		n := len(srv.gamelift.fleets)
		srv.gamelift.mu.Unlock()
		if n > glftMaxFleetRecords {
			t.Fatalf("%d fleet records stored", n)
		}
	}
	if _, _, err := srv.ec2.CreateLaunchTemplate("gl-bound", true, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < glftMaxGroupRecords+5; i++ {
		name := "g-" + glftItoa(i)
		glftOK(t, ts, "CreateGameServerGroup", map[string]any{"GameServerGroupName": name, "RoleArn": "arn:aws:iam::123456789012:role/r",
			"MinSize": 0, "MaxSize": 1, "LaunchTemplate": map[string]any{"LaunchTemplateName": "gl-bound"},
			"InstanceDefinitions": []any{map[string]any{"InstanceType": "c5.large"}, map[string]any{"InstanceType": "c5.xlarge"}}})
		glftOK(t, ts, "DeleteGameServerGroup", map[string]any{"GameServerGroupName": name})
		for j := 0; j < 3; j++ {
			tick()
		}
	}
	srv.gamelift.mu.Lock()
	defer srv.gamelift.mu.Unlock()
	if n := len(srv.gamelift.groups); n > glftMaxGroupRecords {
		t.Fatalf("%d game server group records stored", n)
	}
}

func TestGameLiftStage3SessionPlacementAndTicketRecordsAreBounded(t *testing.T) {
	srv, ts, tick := glftTestServer(t)
	fleet := glftActiveFleet(t, ts, tick, 4)
	st := srv.gamelift
	old := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	// Fill every record map with finished records (one session holding a player).
	st.mu.Lock()
	for i := 0; i < glftMaxSessionRecords; i++ {
		gs := &glftSession{arn: "arn:old/" + glftItoa(i), fleetID: fleet, terminated: old.Add(time.Duration(i) * time.Second)}
		gs.m.state = "TERMINATED"
		st.sessions[gs.arn] = gs
	}
	st.players["psess-old"] = &glftPlayer{id: "psess-old", session: "arn:old/0"}
	st.sessions["arn:old/0"].players = []string{"psess-old"}
	for i := 0; i < glftMaxPlacements; i++ {
		st.placements["old-"+glftItoa(i)] = &glftPlacement{id: "old-" + glftItoa(i), status: "TIMED_OUT", end: old}
	}
	for i := 0; i < glftMaxTickets; i++ {
		st.tickets["old-"+glftItoa(i)] = &glftTicket{id: "old-" + glftItoa(i), status: "TIMED_OUT", end: old}
	}
	st.mu.Unlock()

	// Terminated sessions don't count toward the live cap; the oldest is evicted with its players.
	glftOK(t, ts, "CreateGameSession", map[string]any{"FleetId": fleet, "MaximumPlayerSessionCount": 2})
	glftOK(t, ts, "CreateGameSessionQueue", map[string]any{"Name": "q", "Destinations": []any{map[string]any{"DestinationArn": glftArn("fleet", fleet)}}})
	glftOK(t, ts, "StartGameSessionPlacement", map[string]any{"PlacementId": "new", "GameSessionQueueName": "q", "MaximumPlayerSessionCount": 2})
	glftOK(t, ts, "CreateMatchmakingRuleSet", map[string]any{"Name": "r", "RuleSetBody": glftTestRules})
	glftOK(t, ts, "CreateMatchmakingConfiguration", map[string]any{"Name": "c", "RuleSetName": "r", "RequestTimeoutSeconds": 60,
		"AcceptanceRequired": false, "FlexMatchMode": "STANDALONE"})
	glftOK(t, ts, "StartMatchmaking", map[string]any{"ConfigurationName": "c", "TicketId": "new", "Players": []any{glftTestPlayer("pn", 1, "x")}})
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.sessions) > glftMaxSessionRecords || st.sessions["arn:old/0"] != nil || st.players["psess-old"] != nil {
		t.Fatalf("sessions %d, oldest kept %v, its player kept %v", len(st.sessions), st.sessions["arn:old/0"] != nil, st.players["psess-old"] != nil)
	}
	if len(st.placements) > glftMaxPlacements || st.placements["new"] == nil || len(st.tickets) > glftMaxTickets || st.tickets["new"] == nil {
		t.Fatalf("placements %d, tickets %d", len(st.placements), len(st.tickets))
	}
}

func TestGameLiftStage3PlacementPlayers(t *testing.T) {
	srv, ts, tick := glftTestServer(t)
	fleet := glftActiveFleet(t, ts, tick, 4)
	glftOK(t, ts, "CreateGameSessionQueue", map[string]any{"Name": "q", "Destinations": []any{map[string]any{"DestinationArn": glftArn("fleet", fleet)}}})
	for _, players := range [][]any{
		{map[string]any{"PlayerId": "a"}, map[string]any{"PlayerId": "a"}},
		{map[string]any{"PlayerId": " "}},
	} {
		if name := glftFail(t, ts, "StartGameSessionPlacement", map[string]any{"PlacementId": "bad", "GameSessionQueueName": "q",
			"MaximumPlayerSessionCount": 4, "DesiredPlayerSessions": players}); name != "InvalidRequestException" {
			t.Fatalf("players %v: %s", players, name)
		}
	}
	// When the players can't be stored, no game session is created for them.
	st := srv.gamelift
	st.mu.Lock()
	for i := 0; len(st.players) < glftMaxPlayerTotal; i++ {
		st.players["fake-"+glftItoa(i)] = &glftPlayer{id: "fake-" + glftItoa(i)}
	}
	before := len(st.sessions)
	st.mu.Unlock()
	glftOK(t, ts, "StartGameSessionPlacement", map[string]any{"PlacementId": "p", "GameSessionQueueName": "q", "MaximumPlayerSessionCount": 4,
		"DesiredPlayerSessions": []any{map[string]any{"PlayerId": "a"}}})
	tick()
	if p := glftObj(glftOK(t, ts, "DescribeGameSessionPlacement", map[string]any{"PlacementId": "p"}), "GameSessionPlacement"); p["Status"] != "PENDING" {
		t.Fatalf("placement: %v", p["Status"])
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.sessions) != before {
		t.Fatalf("a game session was left behind: %d -> %d", before, len(st.sessions))
	}
}
