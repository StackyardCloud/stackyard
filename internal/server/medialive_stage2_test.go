package server

import (
	"bytes"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// Stage 2: input devices, multiplexes and reservations, workflow monitor and
// MediaLive Anywhere.

func TestMediaLiveInputDevices(t *testing.T) {
	_, ts := newMlvTestServer(t)
	mlvDo(t, ts, "POST", "/prod/claimDevice", `{"id":"not-a-device"}`, http.StatusBadRequest)
	mlvDo(t, ts, "POST", "/prod/claimDevice", `{"id":"uhd-abc123def456"}`, http.StatusOK)
	mlvDo(t, ts, "POST", "/prod/claimDevice", `{"id":"uhd-abc123def456"}`, http.StatusConflict)
	dev := mlvDo(t, ts, "GET", "/prod/inputDevices/uhd-abc123def456", "", http.StatusOK)
	if dev["type"] != "UHD" || dev["connectionState"] != "CONNECTED" || dev["outputType"] != "NONE" {
		t.Fatalf("device: %v", dev)
	}
	// Thumbnails are a constant JPEG, never sniffed.
	resp := signedRequestWithService(t, "GET", ts.URL+"/prod/inputDevices/uhd-abc123def456/thumbnailData", nil, map[string]string{"Accept": "image/jpeg"}, "medialive")
	body := mustBody(t, resp)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/jpeg" || resp.Header.Get("X-Content-Type-Options") != "nosniff" || !bytes.HasPrefix(body, []byte{0xff, 0xd8}) {
		t.Fatalf("thumbnail: %d %v", resp.StatusCode, resp.Header)
	}
	mlvDo(t, ts, "PUT", "/prod/inputDevices/uhd-abc123def456", `{"hdDeviceSettings":{"maxBitrate":5000000}}`, http.StatusBadRequest)
	upd := mlvDo(t, ts, "PUT", "/prod/inputDevices/uhd-abc123def456", `{"name":"stage-left","uhdDeviceSettings":{"maxBitrate":20000000,"mediaconnectSettings":{"flowArn":"`+mcARN("flow", "flow-00000001")+`","roleArn":"arn:aws:iam::123456789012:role/r"}}}`, http.StatusOK)
	if upd["deviceSettingsSyncState"] != "SYNCING" || upd["outputType"] != "MEDIACONNECT_FLOW" {
		t.Fatalf("update: %v", upd)
	}
	mlvDo(t, ts, "PUT", "/prod/inputDevices/uhd-abc123def456", `{"uhdDeviceSettings":{"mediaconnectSettings":{"flowArn":"arn:aws:mediaconnect:us-east-1:123456789012:flow/none"}}}`, http.StatusUnprocessableEntity)
	mlvDo(t, ts, "POST", "/prod/inputDevices/uhd-abc123def456/start", "", http.StatusOK)
	mlvDo(t, ts, "POST", "/prod/inputDevices/uhd-abc123def456/start", "", http.StatusConflict)
	mlvDo(t, ts, "POST", "/prod/inputDevices/uhd-abc123def456/reboot", `{"force":"NO"}`, http.StatusConflict)
	mlvDo(t, ts, "POST", "/prod/inputDevices/uhd-abc123def456/reboot", `{"force":"YES"}`, http.StatusOK)
	if got := mlvDo(t, ts, "GET", "/prod/inputDevices/uhd-abc123def456", "", http.StatusOK); got["connectionState"] != "DISCONNECTED" {
		t.Fatalf("rebooting: %v", got)
	}
	mlvDo(t, ts, "GET", "/prod/inputDevices/uhd-abc123def456/thumbnailData", "", http.StatusConflict)
	mlvSettle()
	mlvDo(t, ts, "POST", "/prod/inputDevices/uhd-abc123def456/startInputDeviceMaintenanceWindow", "", http.StatusOK)
	if got := mlvDo(t, ts, "GET", "/prod/inputDevices/uhd-abc123def456", "", http.StatusOK); got["deviceUpdateStatus"] != "UPDATING" || got["connectionState"] != "CONNECTED" {
		t.Fatalf("maintenance: %v", got)
	}
	// Transfers to this account are incoming and can be accepted.
	mlvDo(t, ts, "POST", "/prod/claimDevice", `{"id":"hd-0001112223"}`, http.StatusOK)
	mlvDo(t, ts, "POST", "/prod/inputDevices/hd-0001112223/transfer", `{"targetCustomerId":"abc"}`, http.StatusBadRequest)
	mlvDo(t, ts, "POST", "/prod/inputDevices/hd-0001112223/transfer", `{"targetCustomerId":"123456789012","transferMessage":"to ops"}`, http.StatusOK)
	in := mlvDo(t, ts, "GET", "/prod/inputDeviceTransfers?transferType=INCOMING", "", http.StatusOK)["inputDeviceTransfers"].([]any)
	if len(in) != 1 || in[0].(map[string]any)["message"] != "to ops" {
		t.Fatalf("incoming: %v", in)
	}
	mlvDo(t, ts, "POST", "/prod/inputDevices/hd-0001112223/accept", "", http.StatusOK)
	mlvDo(t, ts, "POST", "/prod/inputDevices/hd-0001112223/cancel", "", http.StatusConflict)
	mlvDo(t, ts, "POST", "/prod/inputDevices/hd-0001112223/transfer", `{"targetCustomerId":"210987654321"}`, http.StatusOK)
	mlvDo(t, ts, "POST", "/prod/inputDevices/hd-0001112223/reject", "", http.StatusConflict)
	mlvDo(t, ts, "POST", "/prod/inputDevices/hd-0001112223/cancel", "", http.StatusOK)
	// An input device input makes the device a MediaLive input.
	mlvDo(t, ts, "POST", "/prod/inputs", `{"name":"link","type":"INPUT_DEVICE","inputDevices":[{"id":"hd-0001112223"}]}`, http.StatusCreated)
	if got := mlvDo(t, ts, "GET", "/prod/inputDevices/hd-0001112223", "", http.StatusOK); got["outputType"] != "MEDIALIVE_INPUT" || len(got["medialiveInputArns"].([]any)) != 1 {
		t.Fatalf("device input: %v", got)
	}
	mlvDo(t, ts, "POST", "/prod/inputs", `{"name":"link2","type":"INPUT_DEVICE","inputDevices":[{"id":"hd-0001112223"}]}`, http.StatusConflict)
}

func TestMediaLiveMultiplexesAndReservations(t *testing.T) {
	_, ts := newMlvTestServer(t)
	mlvDo(t, ts, "POST", "/prod/multiplexes", `{"name":"m","requestId":"r0","availabilityZones":["us-east-1a","us-east-1a"],"multiplexSettings":{"transportStreamBitrate":1000000,"transportStreamId":1}}`, http.StatusUnprocessableEntity)
	body := `{"name":"m","requestId":"r1","availabilityZones":["us-east-1a","us-east-1b"],"multiplexSettings":{"transportStreamBitrate":5000000,"transportStreamId":1}}`
	mx := mlvDo(t, ts, "POST", "/prod/multiplexes", body, http.StatusCreated)["multiplex"].(map[string]any)
	again := mlvDo(t, ts, "POST", "/prod/multiplexes", body, http.StatusCreated)["multiplex"].(map[string]any)
	if mx["id"] != again["id"] || mx["state"] != "CREATING" {
		t.Fatalf("idempotent create: %v %v", mx, again)
	}
	id := mx["id"].(string)
	mlvSettle()
	mlvDo(t, ts, "POST", "/prod/multiplexes/"+id+"/start", "", http.StatusBadRequest) // no programs
	prog := `{"programName":"p1","requestId":"p1","multiplexProgramSettings":{"programNumber":1}}`
	mlvDo(t, ts, "POST", "/prod/multiplexes/"+id+"/programs", prog, http.StatusCreated)
	mlvDo(t, ts, "POST", "/prod/multiplexes/"+id+"/programs", `{"programName":"p2","requestId":"p2","multiplexProgramSettings":{"programNumber":1}}`, http.StatusConflict)
	if got := mlvDo(t, ts, "POST", "/prod/multiplexes/"+id+"/start", "", http.StatusAccepted); got["state"] != "STARTING" {
		t.Fatalf("start: %v", got)
	}
	mlvSettle()
	if got := mlvDo(t, ts, "GET", "/prod/multiplexes/"+id, "", http.StatusOK); got["state"] != "RUNNING" || got["programCount"] != float64(1) {
		t.Fatalf("running: %v", got)
	}
	if a := mlvDo(t, ts, "GET", "/prod/multiplexes/"+id+"/alerts", "", http.StatusOK)["alerts"].([]any); len(a) != 2 {
		t.Fatalf("multiplex alerts: %v", a)
	}
	mlvDo(t, ts, "DELETE", "/prod/multiplexes/"+id+"/programs/p1", "", http.StatusConflict)
	res := mlvDo(t, ts, "POST", "/prod/batch/stop", `{"multiplexIds":["`+id+`"]}`, http.StatusOK)
	if len(res["successful"].([]any)) != 1 {
		t.Fatalf("batch stop: %v", res)
	}
	mlvSettle()
	mlvDo(t, ts, "DELETE", "/prod/multiplexes/"+id, "", http.StatusConflict) // still has a program
	mlvDo(t, ts, "DELETE", "/prod/multiplexes/"+id+"/programs/p1", "", http.StatusOK)
	if got := mlvDo(t, ts, "DELETE", "/prod/multiplexes/"+id, "", http.StatusAccepted); got["state"] != "DELETING" {
		t.Fatalf("delete: %v", got)
	}

	offers := mlvDo(t, ts, "GET", "/prod/offerings?codec=HEVC&resolution=UHD&channelClass=STANDARD", "", http.StatusOK)["offerings"].([]any)
	if len(offers) != 1 {
		t.Fatalf("offerings: %v", offers)
	}
	offer := offers[0].(map[string]any)["offeringId"].(string)
	mlvDo(t, ts, "POST", "/prod/offerings/"+offer+"/purchase", `{"count":0}`, http.StatusBadRequest)
	active := mlvDo(t, ts, "POST", "/prod/offerings/"+offer+"/purchase", `{"count":2,"name":"uhd"}`, http.StatusCreated)["reservation"].(map[string]any)
	if active["state"] != "ACTIVE" || active["count"] != float64(2) {
		t.Fatalf("reservation: %v", active)
	}
	mlvDo(t, ts, "DELETE", "/prod/reservations/"+active["reservationId"].(string), "", http.StatusConflict)
	old := mlvDo(t, ts, "POST", "/prod/offerings/"+offer+"/purchase", `{"count":1,"start":"2020-01-01T00:00:00Z"}`, http.StatusCreated)["reservation"].(map[string]any)
	if old["state"] != "EXPIRED" || old["end"] != "2021-01-01T00:00:00Z" {
		t.Fatalf("expired: %v", old)
	}
	if got := mlvDo(t, ts, "DELETE", "/prod/reservations/"+old["reservationId"].(string), "", http.StatusOK); got["state"] != "DELETED" {
		t.Fatalf("delete reservation: %v", got)
	}
	upd := mlvDo(t, ts, "PUT", "/prod/reservations/"+active["reservationId"].(string), `{"renewalSettings":{"automaticRenewal":"ENABLED","renewalCount":2}}`, http.StatusOK)
	if upd["reservation"].(map[string]any)["renewalSettings"].(map[string]any)["automaticRenewal"] != "ENABLED" {
		t.Fatalf("update reservation: %v", upd)
	}
	mlvDo(t, ts, "PUT", "/prod/accountConfiguration", `{"accountConfiguration":{"kmsKeyId":"missing-key"}}`, http.StatusBadRequest)
	if v := mlvDo(t, ts, "GET", "/prod/versions", "", http.StatusOK)["versions"].([]any); len(v) != 2 {
		t.Fatalf("versions: %v", v)
	}
}

func TestMediaLiveWorkflowMonitorDeploysAlarms(t *testing.T) {
	srv, ts := newMlvTestServer(t)
	input := mlvNewInput(t, ts, mlvNewISG(t, ts))
	ch := mlvDo(t, ts, "POST", "/prod/channels", mlvChannelBody("watched", input, ""), http.StatusCreated)["channel"].(map[string]any)
	group := mlvDo(t, ts, "POST", "/prod/cloudwatch-alarm-template-groups", `{"name":"live-alarms"}`, http.StatusCreated)["id"].(string)
	mlvDo(t, ts, "POST", "/prod/cloudwatch-alarm-template-groups", `{"name":"live-alarms"}`, http.StatusConflict)
	tmpl := `{"name":"errors","groupIdentifier":"live-alarms","metricName":"OutputErrors","period":60,"evaluationPeriods":1,"datapointsToAlarm":1,"statistic":"Sum","comparisonOperator":"GreaterThanThreshold","threshold":0,"treatMissingData":"notBreaching","targetResourceType":"MEDIALIVE_CHANNEL"}`
	mlvDo(t, ts, "POST", "/prod/cloudwatch-alarm-templates", strings.Replace(tmpl, `"period":60`, `"period":45`, 1), http.StatusBadRequest)
	mlvDo(t, ts, "POST", "/prod/cloudwatch-alarm-templates", tmpl, http.StatusCreated)
	eb := mlvDo(t, ts, "POST", "/prod/eventbridge-rule-template-groups", `{"name":"live-events"}`, http.StatusCreated)["id"].(string)
	mlvDo(t, ts, "POST", "/prod/eventbridge-rule-templates", `{"name":"state","groupIdentifier":"`+eb+`","eventType":"MEDIALIVE_CHANNEL_STATE_CHANGE","eventTargets":[{"arn":"arn:aws:sns:us-east-1:123456789012:ops"}]}`, http.StatusCreated)
	if g := mlvDo(t, ts, "GET", "/prod/cloudwatch-alarm-template-groups", "", http.StatusOK)["cloudWatchAlarmTemplateGroups"].([]any); g[0].(map[string]any)["templateCount"] != float64(1) {
		t.Fatalf("groups: %v", g)
	}
	mlvDo(t, ts, "DELETE", "/prod/cloudwatch-alarm-template-groups/"+group, "", http.StatusConflict)

	bad := mlvDo(t, ts, "POST", "/prod/signal-maps", `{"name":"lost","discoveryEntryPointArn":"arn:aws:medialive:us-east-1:123456789012:channel:0"}`, http.StatusCreated)
	sm := mlvDo(t, ts, "POST", "/prod/signal-maps", `{"name":"news","discoveryEntryPointArn":"`+ch["arn"].(string)+`","cloudWatchAlarmTemplateGroupIdentifiers":["`+group+`"],"eventBridgeRuleTemplateGroupIdentifiers":["live-events"]}`, http.StatusCreated)
	if sm["status"] != "CREATE_IN_PROGRESS" {
		t.Fatalf("signal map: %v", sm)
	}
	id := sm["id"].(string)
	mlvDo(t, ts, "POST", "/prod/signal-maps/"+id+"/monitor-deployment", `{}`, http.StatusConflict)
	mlvSettle()
	if got := mlvDo(t, ts, "GET", "/prod/signal-maps/"+bad["id"].(string), "", http.StatusOK); got["status"] != "CREATE_FAILED" || got["errorMessage"] == nil {
		t.Fatalf("failed discovery: %v", got)
	}
	got := mlvDo(t, ts, "GET", "/prod/signal-maps/news", "", http.StatusOK)
	if got["status"] != "CREATE_COMPLETE" || len(got["mediaResourceMap"].(map[string]any)) != 2 {
		t.Fatalf("discovered: %v", got)
	}
	alarmCount := func() int {
		out := srv.cloudwatch.Handle("DescribeAlarms", url.Values{})
		n := 0
		for _, a := range out["MetricAlarms"].([]any) {
			if strings.HasPrefix(a.(map[string]any)["AlarmName"].(string), "MediaLive-"+id) {
				n++
			}
		}
		return n
	}
	mlvDo(t, ts, "POST", "/prod/signal-maps/"+id+"/monitor-deployment", `{"dryRun":true}`, http.StatusAccepted)
	if alarmCount() != 0 {
		t.Fatal("a dry run created alarms")
	}
	mlvSettle()
	dep := mlvDo(t, ts, "POST", "/prod/signal-maps/"+id+"/monitor-deployment", `{}`, http.StatusAccepted)
	if dep["monitorDeployment"].(map[string]any)["status"] != "DEPLOYMENT_IN_PROGRESS" || alarmCount() != 1 {
		t.Fatalf("deploy: %v, %d alarms", dep, alarmCount())
	}
	mlvSettle()
	mlvDo(t, ts, "PATCH", "/prod/cloudwatch-alarm-templates/errors", `{"threshold":5}`, http.StatusOK)
	if got := mlvDo(t, ts, "GET", "/prod/signal-maps/"+id, "", http.StatusOK); got["monitorChangesPendingDeployment"] != true {
		t.Fatalf("pending changes: %v", got)
	}
	list := mlvDo(t, ts, "GET", "/prod/cloudwatch-alarm-templates?signalMapIdentifier="+id, "", http.StatusOK)["cloudWatchAlarmTemplates"].([]any)
	if len(list) != 1 {
		t.Fatalf("templates for map: %v", list)
	}
	mlvDo(t, ts, "DELETE", "/prod/signal-maps/"+id+"/monitor-deployment", "", http.StatusAccepted)
	if alarmCount() != 0 {
		t.Fatal("deleting the deployment left alarms")
	}
	mlvSettle()
	mlvDo(t, ts, "DELETE", "/prod/signal-maps/"+id, "", http.StatusNoContent)
	mlvDo(t, ts, "GET", "/prod/signal-maps/"+id, "", http.StatusNotFound)
}

func TestMediaLiveAnywhere(t *testing.T) {
	_, ts := newMlvTestServer(t)
	mlvDo(t, ts, "POST", "/prod/networks", `{"name":"n","ipPools":[{"cidr":"bad"}]}`, http.StatusUnprocessableEntity)
	net := mlvDo(t, ts, "POST", "/prod/networks", `{"name":"studio","ipPools":[{"cidr":"10.1.0.0/24"}],"routes":[{"cidr":"0.0.0.0/0","gateway":"10.1.0.1"}]}`, http.StatusCreated)["id"].(string)
	mlvSettle()
	mlvDo(t, ts, "POST", "/prod/clusters", `{"name":"c","networkSettings":{"interfaceMappings":[{"logicalInterfaceName":"eth","networkId":"0000000"}]}}`, http.StatusUnprocessableEntity)
	cluster := mlvDo(t, ts, "POST", "/prod/clusters", `{"name":"onprem","instanceRoleArn":"arn:aws:iam::123456789012:role/node","networkSettings":{"defaultRoute":"eth","interfaceMappings":[{"logicalInterfaceName":"eth","networkId":"`+net+`"}]}}`, http.StatusCreated)
	cid := cluster["id"].(string)
	mlvDo(t, ts, "POST", "/prod/clusters/"+cid+"/nodes", `{"name":"n1"}`, http.StatusConflict) // cluster still CREATING
	mlvSettle()
	if n := mlvDo(t, ts, "GET", "/prod/networks/"+net, "", http.StatusOK); len(n["associatedClusterIds"].([]any)) != 1 {
		t.Fatalf("network: %v", n)
	}
	mlvDo(t, ts, "DELETE", "/prod/networks/"+net, "", http.StatusConflict)
	mlvDo(t, ts, "POST", "/prod/clusters/"+cid+"/nodes", `{"name":"n1","nodeInterfaceMappings":[{"logicalInterfaceName":"wifi","physicalInterfaceName":"eno1"}]}`, http.StatusUnprocessableEntity)
	node := mlvDo(t, ts, "POST", "/prod/clusters/"+cid+"/nodes", `{"name":"n1","nodeInterfaceMappings":[{"logicalInterfaceName":"eth","physicalInterfaceName":"eno1","networkInterfaceMode":"NAT"}]}`, http.StatusCreated)
	nid := node["id"].(string)
	if node["state"] != "REGISTERING" {
		t.Fatalf("node: %v", node)
	}
	if a := mlvDo(t, ts, "GET", "/prod/clusters/"+cid+"/alerts", "", http.StatusOK)["alerts"].([]any); len(a) != 1 {
		t.Fatalf("cluster alerts: %v", a)
	}
	script := mlvDo(t, ts, "POST", "/prod/clusters/"+cid+"/nodeRegistrationScript", `{"name":"n2"}`, http.StatusOK)
	if !strings.Contains(script["nodeRegistrationScript"].(string), cid) {
		t.Fatalf("script: %v", script)
	}
	mlvSettle()
	cpg := mlvDo(t, ts, "POST", "/prod/clusters/"+cid+"/channelplacementgroups", `{"name":"g","nodes":["`+nid+`"]}`, http.StatusCreated)
	if cpg["state"] != "ASSIGNING" {
		t.Fatalf("cpg: %v", cpg)
	}
	mlvDo(t, ts, "DELETE", "/prod/clusters/"+cid+"/nodes/"+nid, "", http.StatusConflict)
	mlvSettle()
	if n := mlvDo(t, ts, "GET", "/prod/clusters/"+cid+"/nodes/"+nid, "", http.StatusOK); n["state"] != "ACTIVE" || len(n["channelPlacementGroups"].([]any)) != 1 {
		t.Fatalf("node active: %v", n)
	}
	mlvDo(t, ts, "PUT", "/prod/clusters/"+cid+"/nodes/"+nid+"/state", `{"state":"DRAINING"}`, http.StatusCreated)
	sdi := mlvDo(t, ts, "POST", "/prod/sdiSources", `{"name":"cam1","mode":"INTERLEAVE","type":"SINGLE"}`, http.StatusOK)["sdiSource"].(map[string]any)["id"].(string)
	mlvDo(t, ts, "PUT", "/prod/clusters/"+cid+"/nodes/"+nid, `{"sdiSourceMappings":[{"cardNumber":0,"channelNumber":1,"sdiSource":"missing"}]}`, http.StatusUnprocessableEntity)
	mlvDo(t, ts, "PUT", "/prod/clusters/"+cid+"/nodes/"+nid, `{"sdiSourceMappings":[{"cardNumber":0,"channelNumber":1,"sdiSource":"`+sdi+`"}]}`, http.StatusCreated)
	mlvDo(t, ts, "POST", "/prod/inputs", `{"name":"sdi","type":"SDI","sdiSources":["`+sdi+`"]}`, http.StatusCreated)
	if s := mlvDo(t, ts, "GET", "/prod/sdiSources/"+sdi, "", http.StatusOK)["sdiSource"].(map[string]any); s["state"] != "IN_USE" {
		t.Fatalf("sdi: %v", s)
	}
	mlvDo(t, ts, "DELETE", "/prod/sdiSources/"+sdi, "", http.StatusConflict)
	mlvDo(t, ts, "PUT", "/prod/clusters/"+cid+"/channelplacementgroups/"+cpg["id"].(string), `{"nodes":[]}`, http.StatusOK)
	mlvDo(t, ts, "DELETE", "/prod/clusters/"+cid+"/channelplacementgroups/"+cpg["id"].(string), "", http.StatusOK)
	mlvDo(t, ts, "DELETE", "/prod/clusters/"+cid, "", http.StatusConflict) // still has a node
	if got := mlvDo(t, ts, "DELETE", "/prod/clusters/"+cid+"/nodes/"+nid, "", http.StatusAccepted); got["state"] != "DEREGISTERING" {
		t.Fatalf("delete node: %v", got)
	}
	mlvSettle()
	if got := mlvDo(t, ts, "DELETE", "/prod/clusters/"+cid, "", http.StatusAccepted); got["state"] != "DELETING" {
		t.Fatalf("delete cluster: %v", got)
	}
}
