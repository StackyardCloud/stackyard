package server

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// Stage 3: hardening. Registration scripts never carry caller text a shell
// would interpret, and schedules, tags and request tokens count toward the
// store's caps.

func TestMediaLiveNodeScriptRejectsShellText(t *testing.T) {
	_, ts := newMlvTestServer(t)
	mlvDo(t, ts, "POST", "/prod/clusters", `{"name":"c","instanceRoleArn":"arn:aws:iam::123456789012:role/x; rm -rf /"}`, http.StatusBadRequest)
	cid := mlvDo(t, ts, "POST", "/prod/clusters", `{"name":"c","instanceRoleArn":"arn:aws:iam::123456789012:role/service/Node"}`, http.StatusCreated)["id"].(string)
	mlvSettle()
	path := "/prod/clusters/" + cid + "/nodeRegistrationScript"
	for _, name := range []string{`$(touch /tmp/x)`, "a`id`", "a;b", `a'b`, `a\"b`, "a b", strings.Repeat("n", 129), ""} {
		status, out := rjdCall(t, ts, "medialive", "POST", path, `{"name":"`+name+`"}`)
		if status != http.StatusBadRequest {
			t.Fatalf("name %q: %d %v", name, status, out)
		}
	}
	script := mlvDo(t, ts, "POST", path, `{"name":"edge-01.a_b","role":"BACKUP"}`, http.StatusOK)["nodeRegistrationScript"].(string)
	if !strings.Contains(script, "--node-name 'edge-01.a_b' --role 'BACKUP'") || !strings.Contains(script, "--cluster-id '"+cid+"'") {
		t.Fatalf("script: %s", script)
	}
	if got := mlvShellQuote(`it's $(x)`); got != `'it'\''s $(x)'` {
		t.Fatalf("quote: %s", got)
	}
}

func TestMediaLiveScheduleCountsTowardStorage(t *testing.T) {
	srv, ts := newMlvTestServer(t)
	input := mlvNewInput(t, ts, mlvNewISG(t, ts))
	id := mlvDo(t, ts, "POST", "/prod/channels", mlvChannelBody("bytes", input, ""), http.StatusCreated)["channel"].(map[string]any)["id"].(string)
	path := "/prod/channels/" + id + "/schedule"
	action := func(name, extra string) string {
		return `{"creates":{"scheduleActions":[{"actionName":"` + name + `","scheduleActionStartSettings":{"immediateModeScheduleActionStartSettings":{}},"scheduleActionSettings":{"pauseStateSettings":{"pipelines":[` + extra + `]}}}]}}`
	}
	stored := func() int {
		st := srv.mediaLive
		defer st.lock()()
		return st.stored
	}
	mlvDo(t, ts, "PUT", path, action(strings.Repeat("a", 257), ""), http.StatusUnprocessableEntity)
	big := strings.TrimSuffix(strings.Repeat(`{"pipelineId":"PIPELINE_0"},`, 700), ",")
	mlvDo(t, ts, "PUT", path, action("big", big), http.StatusUnprocessableEntity)
	before := stored()
	mlvDo(t, ts, "PUT", path, action("one", ""), http.StatusOK)
	if stored() <= before {
		t.Fatal("a schedule action took no storage")
	}
	mlvDo(t, ts, "DELETE", path, "", http.StatusOK)
	if stored() != before {
		t.Fatalf("DeleteSchedule left %d bytes", stored()-before)
	}
	st := srv.mediaLive
	unlock := st.lock()
	st.stored = mlvMaxStored - 100
	unlock()
	mlvDo(t, ts, "PUT", path, action("full", ""), http.StatusBadRequest)
}

func TestMediaLiveTagsAndTokensAreBounded(t *testing.T) {
	srv, ts := newMlvTestServer(t)
	arn := mlvDo(t, ts, "POST", "/prod/inputSecurityGroups", `{}`, http.StatusOK)["securityGroup"].(map[string]any)["arn"].(string)
	tagPath := "/prod/tags/" + strings.ReplaceAll(arn, ":", "%3A")
	mlvDo(t, ts, "POST", tagPath, `{"tags":{"`+strings.Repeat("k", 129)+`":"v"}}`, http.StatusBadRequest)
	mlvDo(t, ts, "POST", tagPath, `{"tags":{"k":"`+strings.Repeat("v", 257)+`"}}`, http.StatusBadRequest)
	mlvDo(t, ts, "POST", "/prod/inputSecurityGroups", `{"tags":{"k":"`+strings.Repeat("v", 257)+`"}}`, http.StatusBadRequest)
	st := srv.mediaLive
	stored := func() int {
		defer st.lock()()
		return st.stored
	}
	before := stored()
	mlvDo(t, ts, "POST", tagPath, `{"tags":{"team":"`+strings.Repeat("v", 256)+`"}}`, http.StatusNoContent)
	if stored()-before < 256 {
		t.Fatal("tags took no storage")
	}
	mlvDo(t, ts, "DELETE", tagPath+"?tagKeys=team", "", http.StatusNoContent)
	if stored() != before {
		t.Fatalf("DeleteTags left %d bytes", stored()-before)
	}
	unlock := st.lock()
	st.stored = mlvMaxStored - 10
	unlock()
	mlvDo(t, ts, "POST", tagPath, `{"tags":{"team":"news"}}`, http.StatusBadRequest)
	unlock = st.lock()
	st.stored = before
	unlock()

	// Request tokens: capped, stored hashed, dropped with their resource.
	mx := `{"name":"m","availabilityZones":["us-east-1a","us-east-1b"],"multiplexSettings":{"transportStreamBitrate":5000000,"transportStreamId":1},"requestId":"`
	mlvDo(t, ts, "POST", "/prod/multiplexes", mx+strings.Repeat("r", 257)+`"}`, http.StatusBadRequest)
	id := mlvDo(t, ts, "POST", "/prod/multiplexes", mx+`secret-looking-token"}`, http.StatusCreated)["multiplex"].(map[string]any)["id"].(string)
	hex64 := regexp.MustCompile(`^[0-9a-f]{64}$`)
	unlock = st.lock()
	for k := range st.tokens {
		if !hex64.MatchString(k) || strings.Contains(k, "secret") {
			t.Fatalf("token key stored in the clear: %q", k)
		}
	}
	st.retain = 0
	unlock()
	mlvSettle()
	mlvDo(t, ts, "DELETE", "/prod/multiplexes/"+id, "", http.StatusAccepted)
	mlvSettle()
	unlock = st.lock() // settles to DELETED
	unlock()
	unlock = st.lock() // purges
	left := len(st.tokens)
	unlock()
	if left != 0 {
		t.Fatalf("%d tokens outlived their resource", left)
	}
}
