package server

import (
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

// glftActiveFleet creates a script fleet with the given processes per
// instance and ticks it to ACTIVE.
func glftActiveFleet(t *testing.T, ts *httptest.Server, tick func(), processes int) string {
	t.Helper()
	script := glftObj(glftOK(t, ts, "CreateScript", map[string]any{"Name": "rt", "ZipFile": []byte("console.log(1)")}), "Script")
	out := glftOK(t, ts, "CreateFleet", map[string]any{
		"Name": "arena", "ScriptId": script["ScriptId"], "EC2InstanceType": "c5.large",
		"RuntimeConfiguration":  map[string]any{"ServerProcesses": []any{map[string]any{"LaunchPath": "/local/game/index.js", "ConcurrentExecutions": processes}}},
		"EC2InboundPermissions": []any{map[string]any{"FromPort": 7000, "ToPort": 7100, "IpRange": "0.0.0.0/0", "Protocol": "UDP"}},
	})
	id, _ := glftObj(out, "FleetAttributes")["FleetId"].(string)
	for i := 0; i < 5; i++ {
		tick()
	}
	return id
}

func TestGameLiftStage1FleetLifecycleAndEvents(t *testing.T) {
	_, ts, tick := glftTestServer(t)
	script := glftObj(glftOK(t, ts, "CreateScript", map[string]any{"Name": "rt", "ZipFile": []byte("x")}), "Script")
	if script["SizeOnDisk"] != int64(1) {
		t.Fatalf("script size: %v", script)
	}
	if name := glftFail(t, ts, "CreateFleet", map[string]any{"Name": "f", "EC2InstanceType": "c5.large"}); name != "InvalidRequestException" {
		t.Fatalf("fleet without build or script: %s", name)
	}
	out := glftOK(t, ts, "CreateFleet", map[string]any{"Name": "f", "ScriptId": script["ScriptId"], "EC2InstanceType": "c5.large",
		"Locations": []any{map[string]any{"Location": "us-west-2"}}})
	fleet := glftObj(out, "FleetAttributes")
	id := fleet["FleetId"].(string)
	if fleet["Status"] != "NEW" || len(glftItems(out, "LocationStates")) != 2 {
		t.Fatalf("created: %v", out)
	}
	want := []string{"DOWNLOADING", "VALIDATING", "BUILDING", "ACTIVATING", "ACTIVE"}
	for _, state := range want {
		tick()
		attrs := glftItems(glftOK(t, ts, "DescribeFleetAttributes", map[string]any{"FleetIds": []any{id}}), "FleetAttributes")[0].(map[string]any)
		if attrs["Status"] != state {
			t.Fatalf("after a tick: %v, want %s", attrs["Status"], state)
		}
	}
	var codes []string
	for _, e := range glftItems(glftOK(t, ts, "DescribeFleetEvents", map[string]any{"FleetId": id}), "Events") {
		codes = append(codes, e.(map[string]any)["EventCode"].(string))
	}
	joined := strings.Join(codes, ",")
	for _, s := range want {
		if !strings.Contains(joined, "FLEET_STATE_"+s) {
			t.Fatalf("events %v lack FLEET_STATE_%s", codes, s)
		}
	}
	if !strings.Contains(joined, "LOCATION_STATE_ACTIVE") || codes[len(codes)-1] != "FLEET_CREATED" {
		t.Fatalf("events (newest first): %v", codes)
	}
	// Capacity, instances and utilization.
	capacity := glftItems(glftOK(t, ts, "DescribeFleetCapacity", map[string]any{"FleetIds": []any{id}}), "FleetCapacity")[0].(map[string]any)
	if counts := glftObj(capacity, "InstanceCounts"); counts["ACTIVE"] != int64(1) || counts["DESIRED"] != int64(1) {
		t.Fatalf("capacity: %v", capacity)
	}
	if name := glftFail(t, ts, "UpdateFleetCapacity", map[string]any{"FleetId": id, "MaxSize": 21}); name != "LimitExceededException" {
		t.Fatalf("capacity cap: %s", name)
	}
	if name := glftFail(t, ts, "UpdateFleetCapacity", map[string]any{"FleetId": id, "DesiredInstances": 3, "MaxSize": 2}); name != "InvalidRequestException" {
		t.Fatalf("desired above max: %s", name)
	}
	glftOK(t, ts, "UpdateFleetCapacity", map[string]any{"FleetId": id, "DesiredInstances": 3, "MaxSize": 3, "Location": "us-west-2"})
	if n := len(glftItems(glftOK(t, ts, "DescribeInstances", map[string]any{"FleetId": id, "Location": "us-west-2"}), "Instances")); n != 3 {
		t.Fatalf("instances in us-west-2: %d", n)
	}
	// Runtime and port caps are re-checked on update.
	if name := glftFail(t, ts, "UpdateRuntimeConfiguration", map[string]any{"FleetId": id, "RuntimeConfiguration": map[string]any{
		"ServerProcesses": []any{map[string]any{"LaunchPath": "/a", "ConcurrentExecutions": 51}}}}); name != "LimitExceededException" {
		t.Fatalf("runtime cap: %s", name)
	}
	var perms []any
	for i := 0; i < 51; i++ {
		perms = append(perms, map[string]any{"FromPort": 1000 + i, "ToPort": 1000 + i, "IpRange": "0.0.0.0/0", "Protocol": "TCP"})
	}
	glftOK(t, ts, "UpdateFleetPortSettings", map[string]any{"FleetId": id, "InboundPermissionAuthorizations": perms[:50]})
	if name := glftFail(t, ts, "UpdateFleetPortSettings", map[string]any{"FleetId": id, "InboundPermissionAuthorizations": perms[50:]}); name != "LimitExceededException" {
		t.Fatalf("port cap: %s", name)
	}
}

func TestGameLiftStage1SessionsAndPlayers(t *testing.T) {
	_, ts, tick := glftTestServer(t)
	fleet := glftActiveFleet(t, ts, tick, 2)
	newSession := func() map[string]any {
		return glftObj(glftOK(t, ts, "CreateGameSession", map[string]any{"FleetId": fleet, "MaximumPlayerSessionCount": 2,
			"GameProperties": []any{map[string]any{"Key": "mode", "Value": "ctf"}}}), "GameSession")
	}
	gs := newSession()
	arn := gs["GameSessionId"].(string)
	if gs["Status"] != "ACTIVATING" || gs["Port"] != int64(7000) {
		t.Fatalf("session: %v", gs)
	}
	if name := glftFail(t, ts, "CreatePlayerSession", map[string]any{"GameSessionId": arn, "PlayerId": "p1"}); name != "InvalidGameSessionStatusException" {
		t.Fatalf("players before ACTIVE: %s", name)
	}
	tick()
	players := glftItems(glftOK(t, ts, "CreatePlayerSessions", map[string]any{"GameSessionId": arn, "PlayerIds": []any{"p1", "p2"}}), "PlayerSessions")
	if len(players) != 2 || players[0].(map[string]any)["Status"] != "RESERVED" {
		t.Fatalf("players: %v", players)
	}
	if name := glftFail(t, ts, "CreatePlayerSession", map[string]any{"GameSessionId": arn, "PlayerId": "p3"}); name != "GameSessionFullException" {
		t.Fatalf("full: %s", name)
	}
	// Two processes per instance: the third session doesn't fit.
	newSession()
	if name := glftFail(t, ts, "CreateGameSession", map[string]any{"FleetId": fleet, "MaximumPlayerSessionCount": 2}); name != "FleetCapacityExceededException" {
		t.Fatalf("capacity: %s", name)
	}
	tick()
	util := glftItems(glftOK(t, ts, "DescribeFleetUtilization", map[string]any{"FleetIds": []any{fleet}}), "FleetUtilization")[0].(map[string]any)
	if util["ActiveGameSessionCount"] != int64(2) || util["CurrentPlayerSessionCount"] != int64(2) || util["ActiveServerProcessCount"] != int64(2) {
		t.Fatalf("utilization: %v", util)
	}
	if ps := glftItems(glftOK(t, ts, "DescribePlayerSessions", map[string]any{"GameSessionId": arn}), "PlayerSessions"); ps[0].(map[string]any)["Status"] != "ACTIVE" {
		t.Fatalf("players after a tick: %v", ps)
	}
	// Search: filter and sort expressions.
	found := glftItems(glftOK(t, ts, "SearchGameSessions", map[string]any{"FleetId": fleet,
		"FilterExpression": "gameSessionProperties.mode = 'ctf' AND playerSessionCount >= 2", "SortExpression": "creationTimeMillis DESC"}), "GameSessions")
	if len(found) != 1 || found[0].(map[string]any)["GameSessionId"] != arn {
		t.Fatalf("search: %v", found)
	}
	if name := glftFail(t, ts, "SearchGameSessions", map[string]any{"FleetId": fleet, "FilterExpression": "(nonsense"}); name != "InvalidRequestException" {
		t.Fatalf("bad filter: %s", name)
	}
	if out := glftOK(t, ts, "GetPlayerConnectionDetails", map[string]any{"GameSessionId": arn, "PlayerIds": []any{"p1", "nobody"}}); len(glftItems(out, "PlayerConnectionDetails")) != 1 {
		t.Fatalf("connection details: %v", out)
	}
	// Terminating frees the process and completes player sessions.
	if name := glftFail(t, ts, "GetGameSessionLogUrl", map[string]any{"GameSessionId": arn}); name != "NotFoundException" {
		t.Fatalf("log of a live session: %s", name)
	}
	glftOK(t, ts, "TerminateGameSession", map[string]any{"GameSessionId": arn, "TerminationMode": "TRIGGER_ON_PROCESS_TERMINATE"})
	tick()
	if ps := glftItems(glftOK(t, ts, "DescribePlayerSessions", map[string]any{"PlayerId": "p1"}), "PlayerSessions"); ps[0].(map[string]any)["Status"] != "COMPLETED" {
		t.Fatalf("players after terminate: %v", ps)
	}
	if url, _ := glftOK(t, ts, "GetGameSessionLogUrl", map[string]any{"GameSessionId": arn})["PreSignedUrl"].(string); !strings.HasPrefix(url, "https://") {
		t.Fatalf("log url: %q", url)
	}
	// The freed process takes a new session; idempotency tokens replay.
	first := glftObj(glftOK(t, ts, "CreateGameSession", map[string]any{"FleetId": fleet, "MaximumPlayerSessionCount": 2, "IdempotencyToken": "tok"}), "GameSession")
	if again := glftObj(glftOK(t, ts, "CreateGameSession", map[string]any{"FleetId": fleet, "MaximumPlayerSessionCount": 2, "IdempotencyToken": "tok"}), "GameSession"); again["GameSessionId"] != first["GameSessionId"] {
		t.Fatalf("token replay made %v", again["GameSessionId"])
	}
	// Deleting the fleet ends its sessions.
	glftOK(t, ts, "DeleteFleet", map[string]any{"FleetId": fleet})
	tick()
	sessions := glftItems(glftOK(t, ts, "DescribeGameSessions", map[string]any{"FleetId": fleet, "StatusFilter": "ACTIVE"}), "GameSessions")
	attrs := glftItems(glftOK(t, ts, "DescribeFleetAttributes", map[string]any{"FleetIds": []any{fleet}}), "FleetAttributes")[0].(map[string]any)
	if len(sessions) != 0 || attrs["Status"] != "TERMINATED" {
		t.Fatalf("after delete: %d sessions, %v", len(sessions), attrs["Status"])
	}
}

func TestGameLiftStage1BuildsReadS3AsGameLift(t *testing.T) {
	srv, ts, _ := glftTestServer(t)
	if _, err := srv.s3.CreateBucket("glft-builds"); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.s3.PutObject("glft-builds", "server.zip", "application/zip", []byte("0123456789"), nil, "", ""); err != nil {
		t.Fatal(err)
	}
	loc := map[string]any{"Bucket": "glft-builds", "Key": "server.zip", "RoleArn": "arn:aws:iam::123456789012:role/gl"}
	out := glftOK(t, ts, "CreateBuild", map[string]any{"Name": "b", "StorageLocation": loc})
	if b := glftObj(out, "Build"); b["Status"] != "READY" || b["SizeOnDisk"] != int64(10) || out["UploadCredentials"] != nil {
		t.Fatalf("S3 build: %v", out)
	}
	// A bucket policy denying the GameLift service principal is honoured, and
	// looks the same as a missing object.
	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":{"Service":"gamelift.amazonaws.com"},"Action":"s3:GetObject","Resource":"arn:aws:s3:::glft-builds/*"}]}`
	if err := srv.s3.SetBucketPolicy("glft-builds", policy); err != nil {
		t.Fatal(err)
	}
	_, denied := cborFail(t, ts, glftAPI, "CreateBuild", map[string]any{"Name": "b", "StorageLocation": loc}, 400)
	missing := map[string]any{"Bucket": "glft-builds", "Key": "server.zip", "RoleArn": "arn:aws:iam::123456789012:role/gl"}
	if err := srv.s3.SetBucketPolicy("glft-builds", ""); err != nil {
		t.Fatal(err)
	}
	missing["Key"] = "absent.zip"
	_, absent := cborFail(t, ts, glftAPI, "CreateBuild", map[string]any{"Name": "b", "StorageLocation": missing}, 400)
	if denied["__type"] != absent["__type"] || strings.Replace(absent["Message"].(string), "absent.zip", "server.zip", 1) != denied["Message"] {
		t.Fatalf("denied %v vs missing %v", denied, absent)
	}

	// Managed uploads: credentials come only from CreateBuild and RequestUploadCredentials.
	out = glftOK(t, ts, "CreateBuild", map[string]any{"Name": "uploaded"})
	build := glftObj(out, "Build")
	creds := glftObj(out, "UploadCredentials")
	again := glftObj(glftOK(t, ts, "RequestUploadCredentials", map[string]any{"BuildId": build["BuildId"]}), "UploadCredentials")
	if build["Status"] != "INITIALIZED" || creds["SecretAccessKey"] == "" || creds["SecretAccessKey"] == again["SecretAccessKey"] {
		t.Fatalf("upload credentials: %v / %v", creds, again)
	}
	for op, in := range map[string]map[string]any{"DescribeBuild": {"BuildId": build["BuildId"]}, "ListBuilds": {}} {
		raw, _ := json.Marshal(glftOK(t, ts, op, in))
		if strings.Contains(string(raw), creds["SecretAccessKey"].(string)) || strings.Contains(string(raw), "SessionToken") {
			t.Fatalf("%s leaks upload credentials: %s", op, raw)
		}
	}
	storage := glftObj(out, "StorageLocation")
	if _, err := srv.s3.PutObject(storage["Bucket"].(string), storage["Key"].(string), "application/zip", []byte("abc"), nil, "", ""); err != nil {
		t.Fatal(err)
	}
	if b := glftObj(glftOK(t, ts, "DescribeBuild", map[string]any{"BuildId": build["BuildId"]}), "Build"); b["Status"] != "READY" || b["SizeOnDisk"] != int64(3) {
		t.Fatalf("after upload: %v", b)
	}
	if name := glftFail(t, ts, "RequestUploadCredentials", map[string]any{"BuildId": build["BuildId"]}); name != "InvalidRequestException" {
		t.Fatalf("credentials for a READY build: %s", name)
	}
	// Scripts: ZipFile bytes or S3.
	zip := base64.StdEncoding.EncodeToString([]byte("abcd"))
	resp := cborJSONOK(t, ts, glftAPI, "CreateScript", `{"Name":"s","ZipFile":"`+zip+`"}`)
	if sc := glftObj(resp, "Script"); sc["SizeOnDisk"] != float64(4) {
		t.Fatalf("json script: %v", sc)
	}
	if name := glftFail(t, ts, "CreateScript", map[string]any{"Name": "s"}); name != "InvalidRequestException" {
		t.Fatalf("script without source: %s", name)
	}
}

func TestGameLiftStage1AliasesQueuesAndPlacements(t *testing.T) {
	_, ts, tick := glftTestServer(t)
	fleet := glftActiveFleet(t, ts, tick, 1)
	alias := glftObj(glftOK(t, ts, "CreateAlias", map[string]any{"Name": "live", "RoutingStrategy": map[string]any{"Type": "SIMPLE", "FleetId": fleet}}), "Alias")
	if out := glftOK(t, ts, "ResolveAlias", map[string]any{"AliasId": alias["AliasArn"]}); out["FleetId"] != fleet {
		t.Fatalf("resolve: %v", out)
	}
	closed := glftObj(glftOK(t, ts, "CreateAlias", map[string]any{"Name": "closed", "RoutingStrategy": map[string]any{"Type": "TERMINAL", "Message": "bye"}}), "Alias")
	if name := glftFail(t, ts, "CreateGameSession", map[string]any{"AliasId": closed["AliasId"], "MaximumPlayerSessionCount": 2}); name != "TerminalRoutingStrategyException" {
		t.Fatalf("terminal alias: %s", name)
	}
	q := glftObj(glftOK(t, ts, "CreateGameSessionQueue", map[string]any{"Name": "q", "TimeoutInSeconds": 120,
		"Destinations": []any{map[string]any{"DestinationArn": alias["AliasArn"]}}}), "GameSessionQueue")
	if name := glftFail(t, ts, "CreateGameSessionQueue", map[string]any{"Name": "bad", "Destinations": []any{map[string]any{"DestinationArn": "arn:aws:gamelift:us-east-1:123456789012:fleet/fleet-none"}}}); name != "NotFoundException" {
		t.Fatalf("unknown destination: %s", name)
	}
	p := glftObj(glftOK(t, ts, "StartGameSessionPlacement", map[string]any{"PlacementId": "p1", "GameSessionQueueName": q["Name"],
		"MaximumPlayerSessionCount": 4, "DesiredPlayerSessions": []any{map[string]any{"PlayerId": "ann"}}}), "GameSessionPlacement")
	if p["Status"] != "PENDING" {
		t.Fatalf("placement: %v", p)
	}
	tick()
	p = glftObj(glftOK(t, ts, "DescribeGameSessionPlacement", map[string]any{"PlacementId": "p1"}), "GameSessionPlacement")
	if p["Status"] != "FULFILLED" || len(glftItems(p, "PlacedPlayerSessions")) != 1 || p["GameSessionArn"] == nil {
		t.Fatalf("fulfilled: %v", p)
	}
	// The only process is taken: the next placement waits, then times out.
	glftOK(t, ts, "StartGameSessionPlacement", map[string]any{"PlacementId": "p2", "GameSessionQueueName": "q", "MaximumPlayerSessionCount": 4})
	glftOK(t, ts, "StartGameSessionPlacement", map[string]any{"PlacementId": "p3", "GameSessionQueueName": "q", "MaximumPlayerSessionCount": 4})
	tick()
	if out := glftObj(glftOK(t, ts, "StopGameSessionPlacement", map[string]any{"PlacementId": "p3"}), "GameSessionPlacement"); out["Status"] != "CANCELLED" {
		t.Fatalf("stopped: %v", out)
	}
	tick()
	if st := glftObj(glftOK(t, ts, "DescribeGameSessionPlacement", map[string]any{"PlacementId": "p2"}), "GameSessionPlacement")["Status"]; st != "TIMED_OUT" {
		t.Fatalf("p2: %v", st)
	}
	if name := glftFail(t, ts, "StopGameSessionPlacement", map[string]any{"PlacementId": "p2"}); name != "InvalidRequestException" {
		t.Fatalf("stop a finished placement: %s", name)
	}
	// Tags follow the resource.
	glftOK(t, ts, "TagResource", map[string]any{"ResourceARN": q["GameSessionQueueArn"], "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}})
	if tags := glftItems(glftOK(t, ts, "ListTagsForResource", map[string]any{"ResourceARN": q["GameSessionQueueArn"]}), "Tags"); len(tags) != 1 {
		t.Fatalf("tags: %v", tags)
	}
	var many []any
	for i := 0; i < 51; i++ {
		many = append(many, map[string]any{"Key": "k" + glftItoa(i), "Value": "v"})
	}
	if name := glftFail(t, ts, "TagResource", map[string]any{"ResourceARN": q["GameSessionQueueArn"], "Tags": many}); name != "TaggingFailedException" {
		t.Fatalf("tag cap: %s", name)
	}
	glftOK(t, ts, "DeleteGameSessionQueue", map[string]any{"Name": "q"})
	if name := glftFail(t, ts, "ListTagsForResource", map[string]any{"ResourceARN": q["GameSessionQueueArn"]}); name != "NotFoundException" {
		t.Fatalf("tags of a deleted queue: %s", name)
	}
}
