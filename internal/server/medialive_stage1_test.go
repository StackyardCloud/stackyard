package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Stage 1: inputs, channels, schedules and batches.

func mlvNewISG(t *testing.T, ts *httptest.Server) string {
	t.Helper()
	out := mlvDo(t, ts, "POST", "/prod/inputSecurityGroups", `{"whitelistRules":[{"cidr":"10.0.0.0/16"}]}`, http.StatusOK)
	return out["securityGroup"].(map[string]any)["id"].(string)
}

func mlvNewInput(t *testing.T, ts *httptest.Server, isg string) string {
	t.Helper()
	out := mlvDo(t, ts, "POST", "/prod/inputs", `{"name":"cam","type":"RTMP_PUSH","inputSecurityGroups":["`+isg+`"],"destinations":[{"streamName":"live/a"},{"streamName":"live/b"}]}`, http.StatusCreated)
	in := out["input"].(map[string]any)
	if in["state"] != "CREATING" || in["inputClass"] != "STANDARD" || len(in["destinations"].([]any)) != 2 {
		t.Fatalf("new input: %v", in)
	}
	return in["id"].(string)
}

// mlvChannelBody is a STANDARD channel with one HLS output group.
func mlvChannelBody(name, input, extra string) string {
	return `{"name":"` + name + `","channelClass":"STANDARD","roleArn":"arn:aws:iam::123456789012:role/MediaLive",
	"inputAttachments":[{"inputId":"` + input + `","inputAttachmentName":"main"}],
	"destinations":[{"id":"out","settings":[{"url":"s3://bucket/a"},{"url":"s3://bucket/b"}]}],
	"encoderSettings":{"audioDescriptions":[],"videoDescriptions":[{"name":"v"}],"timecodeConfig":{"source":"EMBEDDED"},
	"outputGroups":[{"outputGroupSettings":{"hlsGroupSettings":{"destination":{"destinationRefId":"out"},
	"keyProviderSettings":{"staticKeySettings":{"staticKeyValue":"0123456789abcdef0123456789abcdef"}}}},"outputs":[]}]}` + extra + `}`
}

// mlvUpdateBody turns a create body into an UpdateChannel body that sends
// the masked key back.
func mlvUpdateBody(body string) string {
	body = strings.Replace(body, `"channelClass":"STANDARD",`, "", 1)
	return strings.Replace(body, "0123456789abcdef0123456789abcdef", mlvKeyMask, 1)
}

func TestMediaLiveChannelLifecycle(t *testing.T) {
	_, ts := newMlvTestServer(t)
	isg := mlvNewISG(t, ts)
	input := mlvNewInput(t, ts, isg)
	mlvSettle()
	if got := mlvDo(t, ts, "GET", "/prod/inputs/"+input, "", http.StatusOK); got["state"] != "DETACHED" {
		t.Fatalf("input: %v", got)
	}
	// Validation: unknown destination refs and inputs fail with 422.
	for _, bad := range []string{
		strings.Replace(mlvChannelBody("x", input, ""), `"destinationRefId":"out"`, `"destinationRefId":"nope"`, 1),
		mlvChannelBody("x", "9999999", ""),
		strings.Replace(mlvChannelBody("x", input, ""), `{"url":"s3://bucket/a"},`, "", 1),
	} {
		status, out := rjdCall(t, ts, "medialive", "POST", "/prod/channels", bad)
		if status != http.StatusUnprocessableEntity || out["__code"] != "UnprocessableEntityException" || out["validationErrors"] == nil {
			t.Fatalf("bad channel: %d %v", status, out)
		}
	}
	ch := mlvDo(t, ts, "POST", "/prod/channels", mlvChannelBody("news", input, `,"tags":{"team":"news"}`), http.StatusCreated)["channel"].(map[string]any)
	id := ch["id"].(string)
	if ch["state"] != "CREATING" || len(ch["egressEndpoints"].([]any)) != 2 {
		t.Fatalf("new channel: %v", ch)
	}
	// The static key is stored but never returned.
	if strings.Contains(fmt.Sprint(ch), "0123456789abcdef") || !strings.Contains(fmt.Sprint(ch), mlvKeyMask) {
		t.Fatalf("static key leaked or missing: %v", ch["encoderSettings"])
	}
	// One input attaches to one channel.
	status, _ := rjdCall(t, ts, "medialive", "POST", "/prod/channels", mlvChannelBody("dup", input, ""))
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("second attachment: %d", status)
	}
	if got := mlvDo(t, ts, "GET", "/prod/inputs/"+input, "", http.StatusOK); got["state"] != "ATTACHED" {
		t.Fatalf("attached input: %v", got)
	}
	mlvDo(t, ts, "POST", "/prod/channels/"+id+"/start", "", http.StatusConflict) // still CREATING
	mlvSettle()
	// Updating with the masked key keeps the stored key.
	upd := mlvDo(t, ts, "PUT", "/prod/channels/"+id, mlvUpdateBody(mlvChannelBody("news2", input, "")), http.StatusOK)
	if upd["channel"].(map[string]any)["state"] != "UPDATING" {
		t.Fatalf("update: %v", upd)
	}
	mlvSettle()
	started := mlvDo(t, ts, "POST", "/prod/channels/"+id+"/start", "", http.StatusOK)
	if started["state"] != "STARTING" {
		t.Fatalf("start: %v", started)
	}
	mlvDo(t, ts, "GET", "/prod/channels/"+id+"/thumbnails?pipelineId=PIPELINE_0&thumbnailType=CURRENT_ACTIVE", "", http.StatusConflict)
	mlvSettle()
	got := mlvDo(t, ts, "GET", "/prod/channels/"+id, "", http.StatusOK)
	if got["state"] != "RUNNING" || got["pipelinesRunningCount"] != float64(2) || got["name"] != "news2" {
		t.Fatalf("running: %v", got)
	}
	thumbs := mlvDo(t, ts, "GET", "/prod/channels/"+id+"/thumbnails?pipelineId=PIPELINE_1&thumbnailType=CURRENT_ACTIVE", "", http.StatusOK)
	if d := thumbs["thumbnailDetails"].([]any)[0].(map[string]any); d["pipelineId"] != "PIPELINE_1" {
		t.Fatalf("thumbnails: %v", thumbs)
	}
	alerts := mlvDo(t, ts, "GET", "/prod/channels/"+id+"/alerts?stateFilter=SET", "", http.StatusOK)["alerts"].([]any)
	if len(alerts) != 2 {
		t.Fatalf("alerts: %v", alerts)
	}
	mlvDo(t, ts, "PUT", "/prod/channels/"+id, `{"name":"x"}`, http.StatusConflict)
	mlvDo(t, ts, "DELETE", "/prod/channels/"+id, "", http.StatusConflict)
	mlvDo(t, ts, "POST", "/prod/channels/"+id+"/restartChannelPipelines", `{"pipelineIds":["PIPELINE_0"]}`, http.StatusOK)
	if got := mlvDo(t, ts, "POST", "/prod/channels/"+id+"/stop", "", http.StatusOK); got["state"] != "STOPPING" {
		t.Fatalf("stop: %v", got)
	}
	mlvSettle()
	if a := mlvDo(t, ts, "GET", "/prod/channels/"+id+"/alerts?stateFilter=CLEARED", "", http.StatusOK)["alerts"].([]any); len(a) != 2 {
		t.Fatalf("cleared alerts: %v", a)
	}
	// Class change: SINGLE_PIPELINE takes one destination URL.
	mlvDo(t, ts, "PUT", "/prod/channels/"+id+"/channelClass", `{"channelClass":"SINGLE_PIPELINE"}`, http.StatusUnprocessableEntity)
	cls := mlvDo(t, ts, "PUT", "/prod/channels/"+id+"/channelClass", `{"channelClass":"SINGLE_PIPELINE","destinations":[{"id":"out","settings":[{"url":"s3://bucket/a"}]}]}`, http.StatusOK)
	if cls["channel"].(map[string]any)["channelClass"] != "SINGLE_PIPELINE" {
		t.Fatalf("class: %v", cls)
	}
	mlvSettle()
	mlvDo(t, ts, "DELETE", "/prod/inputs/"+input, "", http.StatusConflict)
	tags := mlvDo(t, ts, "GET", "/prod/tags/"+strings.ReplaceAll(ch["arn"].(string), ":", "%3A"), "", http.StatusOK)
	if tags["tags"].(map[string]any)["team"] != "news" {
		t.Fatalf("tags: %v", tags)
	}
	if got := mlvDo(t, ts, "DELETE", "/prod/channels/"+id, "", http.StatusOK); got["state"] != "DELETING" {
		t.Fatalf("delete: %v", got)
	}
	mlvSettle()
	if got := mlvDo(t, ts, "GET", "/prod/channels/"+id, "", http.StatusOK); got["state"] != "DELETED" {
		t.Fatalf("deleted: %v", got)
	}
	if got := mlvDo(t, ts, "GET", "/prod/inputs/"+input, "", http.StatusOK); got["state"] != "DETACHED" {
		t.Fatalf("detached input: %v", got)
	}
	mlvDo(t, ts, "DELETE", "/prod/inputSecurityGroups/"+isg, "", http.StatusConflict)
	res := mlvDo(t, ts, "POST", "/prod/batch/delete", `{"inputIds":["`+input+`","1234"]}`, http.StatusOK)
	if len(res["successful"].([]any)) != 1 || len(res["failed"].([]any)) != 1 {
		t.Fatalf("batch delete: %v", res)
	}
}

func TestMediaLiveStaticKeyKeptOnMaskedUpdate(t *testing.T) {
	srv, ts := newMlvTestServer(t)
	input := mlvNewInput(t, ts, mlvNewISG(t, ts))
	id := mlvDo(t, ts, "POST", "/prod/channels", mlvChannelBody("keys", input, ""), http.StatusCreated)["channel"].(map[string]any)["id"].(string)
	mlvSettle()
	mlvDo(t, ts, "PUT", "/prod/channels/"+id, mlvUpdateBody(mlvChannelBody("keys", input, "")), http.StatusOK)
	st := srv.mediaLive
	unlock := st.lock()
	r, _ := st.get("channel", "", id)
	stored := fmt.Sprint(r.doc["encoderSettings"])
	unlock()
	if !strings.Contains(stored, "0123456789abcdef0123456789abcdef") {
		t.Fatalf("a masked update overwrote the stored key: %s", stored)
	}
}

func TestMediaLiveInputValidationAndNeighbours(t *testing.T) {
	srv, ts := newMlvTestServer(t)
	isg := mlvNewISG(t, ts)
	for _, c := range []struct{ body, why string }{
		{`{"name":"a","type":"RTMP_PUSH","destinations":[{"streamName":"live/a"}]}`, "push input without a security group"},
		{`{"name":"a","type":"RTMP_PUSH","inputSecurityGroups":["` + isg + `"],"destinations":[{"streamName":"nostream"}]}`, "bad RTMP stream name"},
		{`{"name":"a","type":"URL_PULL","sources":[{"url":"not a url"}]}`, "relative source URL"},
		{`{"name":"a","type":"MEDIACONNECT","roleArn":"arn:aws:iam::123456789012:role/r","mediaConnectFlows":[{"flowArn":"arn:aws:mediaconnect:us-east-1:123456789012:flow/none"}]}`, "missing flow"},
		{`{"name":"a","type":"UDP_PUSH","vpc":{"subnetIds":["subnet-missing"]}}`, "missing subnet"},
		{`{"name":"a","type":"INPUT_DEVICE","inputDevices":[{"id":"hd-unclaimed1"}]}`, "unclaimed device"},
	} {
		if status, out := rjdCall(t, ts, "medialive", "POST", "/prod/inputs", c.body); status != http.StatusUnprocessableEntity {
			t.Fatalf("%s: %d %v", c.why, status, out)
		}
	}
	mlvDo(t, ts, "POST", "/prod/inputSecurityGroups", `{"whitelistRules":[{"cidr":"10.0.0.300/8"}]}`, http.StatusUnprocessableEntity)
	mlvDo(t, ts, "POST", "/prod/inputs", `{"type":42}`, http.StatusBadRequest)

	// A MediaConnect input uses a flow the MediaConnect store holds.
	flow := mcARN("flow", "flow-00000001")
	mc := mlvDo(t, ts, "POST", "/prod/inputs", `{"name":"mc","type":"MEDIACONNECT","roleArn":"arn:aws:iam::123456789012:role/r","mediaConnectFlows":[{"flowArn":"`+flow+`"}]}`, http.StatusCreated)
	if in := mc["input"].(map[string]any); in["inputClass"] != "SINGLE_PIPELINE" {
		t.Fatalf("mediaconnect input: %v", in)
	}
	// A VPC push input gets its zones from the EC2 subnets.
	vpc, err := srv.ec2.CreateVpc("10.77.0.0/16", nil)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := srv.ec2.CreateSubnet(vpc.ID, "10.77.1.0/24", "us-east-1a", nil)
	b, _ := srv.ec2.CreateSubnet(vpc.ID, "10.77.2.0/24", "us-east-1b", nil)
	in := mlvDo(t, ts, "POST", "/prod/inputs", `{"name":"v","type":"UDP_PUSH","vpc":{"subnetIds":["`+a.ID+`","`+b.ID+`"]}}`, http.StatusCreated)["input"].(map[string]any)
	dests := in["destinations"].([]any)
	if len(dests) != 2 || dests[1].(map[string]any)["vpc"].(map[string]any)["availabilityZone"] != "us-east-1b" {
		t.Fatalf("vpc input: %v", in)
	}
	// A channel destination naming a missing MediaPackage channel or MediaStore container is refused.
	pull := mlvDo(t, ts, "POST", "/prod/inputs", `{"name":"p","type":"URL_PULL","sources":[{"url":"https://example.com/a.m3u8"},{"url":"https://example.com/b.m3u8"}]}`, http.StatusCreated)["input"].(map[string]any)["id"].(string)
	body := `{"name":"mp","inputAttachments":[{"inputId":"` + pull + `"}],"destinations":[{"id":"d","mediaPackageSettings":[{"channelGroup":"nope","channelName":"nope"}]}]}`
	mlvDo(t, ts, "POST", "/prod/channels", body, http.StatusUnprocessableEntity)
	body = `{"name":"mp","inputAttachments":[{"inputId":"` + pull + `"}],"destinations":[{"id":"d","mediaPackageSettings":[{"channelGroup":"channel-group-00000001","channelName":"channel-00000001"}]},{"id":"s","settings":[{"url":"mediastoressl://missing123.data.mediastore.us-east-1.amazonaws.com/a"},{"url":"mediastoressl://missing123.data.mediastore.us-east-1.amazonaws.com/b"}]}]}`
	mlvDo(t, ts, "POST", "/prod/channels", body, http.StatusUnprocessableEntity)
	srv.mediastore.mu.Lock()
	srv.mediastore.containers["live"] = &mstContainer{name: "live"}
	srv.mediastore.endpoints["missing123"] = "live"
	srv.mediastore.mu.Unlock()
	mlvDo(t, ts, "POST", "/prod/channels", body, http.StatusCreated)
}

func TestMediaLiveSchedule(t *testing.T) {
	_, ts := newMlvTestServer(t)
	input := mlvNewInput(t, ts, mlvNewISG(t, ts))
	id := mlvDo(t, ts, "POST", "/prod/channels", mlvChannelBody("sched", input, ""), http.StatusCreated)["channel"].(map[string]any)["id"].(string)
	path := "/prod/channels/" + id + "/schedule"
	ok := `{"creates":{"scheduleActions":[
		{"actionName":"switch","scheduleActionStartSettings":{"fixedModeScheduleActionStartSettings":{"time":"2030-01-01T00:00:00.000Z"}},"scheduleActionSettings":{"inputSwitchSettings":{"inputAttachmentNameReference":"main"}}},
		{"actionName":"pause","scheduleActionStartSettings":{"followModeScheduleActionStartSettings":{"followPoint":"END","referenceActionName":"switch"}},"scheduleActionSettings":{"pauseStateSettings":{"pipelines":[]}}}]}}`
	out := mlvDo(t, ts, "PUT", path, ok, http.StatusOK)
	if len(out["creates"].(map[string]any)["scheduleActions"].([]any)) != 2 {
		t.Fatalf("creates: %v", out)
	}
	for _, bad := range []string{
		strings.Replace(ok, `"main"`, `"other"`, 1),
		`{"creates":{"scheduleActions":[{"actionName":"switch","scheduleActionStartSettings":{"immediateModeScheduleActionStartSettings":{}},"scheduleActionSettings":{"pauseStateSettings":{}}}]}}`,
		`{"deletes":{"actionNames":["missing"]}}`,
	} {
		mlvDo(t, ts, "PUT", path, bad, http.StatusUnprocessableEntity)
	}
	page := mlvDo(t, ts, "GET", path+"?maxResults=1", "", http.StatusOK)
	if len(page["scheduleActions"].([]any)) != 1 || page["nextToken"] != "1" {
		t.Fatalf("page: %v", page)
	}
	del := mlvDo(t, ts, "PUT", path, `{"deletes":{"actionNames":["pause"]}}`, http.StatusOK)
	if len(del["deletes"].(map[string]any)["scheduleActions"].([]any)) != 1 {
		t.Fatalf("deletes: %v", del)
	}
	mlvDo(t, ts, "DELETE", path, "", http.StatusOK)
	if got := mlvDo(t, ts, "GET", path, "", http.StatusOK); len(got["scheduleActions"].([]any)) != 0 {
		t.Fatalf("cleared: %v", got)
	}
}
