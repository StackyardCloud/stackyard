package server

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func icxConnection(out map[string]any) map[string]any {
	c, _ := out["connection"].(map[string]any)
	return c
}

func TestInterconnectStage1ConnectionLifecycle(t *testing.T) {
	srv, ts := newCBORTestServer(t)
	// A controllable clock: each transitional state lasts one minute.
	var now atomic.Int64
	now.Store(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Unix())
	srv.interconnect.mu.Lock()
	srv.interconnect.now = func() time.Time { return time.Unix(now.Load(), 0) }
	srv.interconnect.step = time.Minute
	srv.interconnect.mu.Unlock()
	tick := func() { now.Add(60) }

	attach := map[string]any{"directConnectGateway": icxGateways[0].id}
	c := icxConnection(cborOK(t, ts, icxAPI, "CreateConnection", map[string]any{
		"environmentId": "aws-gcp-us-east4", "bandwidth": "1Gbps", "attachPoint": attach,
		"description": "primary link", "tags": map[string]any{"team": "net"}, "clientToken": "t1",
	}))
	id := c["id"].(string)
	if c["state"] != "pending" || !strings.HasPrefix(id, "mcc-") || c["billingTier"] != int64(3) || c["ownerAccount"] != icxAccount {
		t.Fatalf("created: %v", c)
	}
	// The same token replays; a different request with it is refused.
	if again := icxConnection(cborOK(t, ts, icxAPI, "CreateConnection", map[string]any{
		"environmentId": "aws-gcp-us-east4", "bandwidth": "1Gbps", "attachPoint": attach,
		"description": "primary link", "tags": map[string]any{"team": "net"}, "clientToken": "t1",
	})); again["id"] != id {
		t.Fatalf("token replay made %v", again["id"])
	}
	if name, _ := cborFail(t, ts, icxAPI, "CreateConnection", map[string]any{
		"environmentId": "aws-gcp-us-east4", "bandwidth": "2Gbps", "attachPoint": attach, "clientToken": "t1",
	}, http.StatusBadRequest); name != "InterconnectValidationException" {
		t.Fatalf("token mismatch: %s", name)
	}

	// Updates wait for available.
	if name, _ := cborFail(t, ts, icxAPI, "UpdateConnection", map[string]any{"identifier": id, "bandwidth": "2Gbps"}, http.StatusBadRequest); name != "InterconnectClientException" {
		t.Fatalf("update while pending: %s", name)
	}
	tick()
	if c := icxConnection(cborJSONOK(t, ts, icxAPI, "GetConnection", `{"identifier":"`+id+`"}`)); c["state"] != "available" {
		t.Fatalf("after a step: %v", c["state"])
	}
	if name, _ := cborFail(t, ts, icxAPI, "UpdateConnection", map[string]any{"identifier": id, "bandwidth": "40Gbps"}, http.StatusBadRequest); name != "InterconnectValidationException" {
		t.Fatalf("unsupported bandwidth: %s", name)
	}
	c = icxConnection(cborOK(t, ts, icxAPI, "UpdateConnection", map[string]any{"identifier": id, "bandwidth": "5Gbps", "description": "faster"}))
	if c["state"] != "updating" || c["bandwidth"] != "5Gbps" || c["description"] != "faster" {
		t.Fatalf("update: %v", c)
	}
	tick()
	if c := icxConnection(cborOK(t, ts, icxAPI, "GetConnection", map[string]any{"identifier": id})); c["state"] != "available" || c["billingTier"] != int64(5) {
		t.Fatalf("after update: %v", c)
	}

	// Tags.
	arn := c["arn"].(string)
	cborOK(t, ts, icxAPI, "TagResource", map[string]any{"arn": arn, "tags": map[string]any{"env": "prod"}})
	cborOK(t, ts, icxAPI, "UntagResource", map[string]any{"arn": arn, "tagKeys": []any{"team"}})
	if tags := cborOK(t, ts, icxAPI, "ListTagsForResource", map[string]any{"arn": arn})["tags"].(map[string]any); len(tags) != 1 || tags["env"] != "prod" {
		t.Fatalf("tags: %v", tags)
	}
	many := map[string]any{}
	for i := 0; i < icxMaxTags; i++ {
		many["k"+string(rune('A'+i%26))+string(rune('a'+i/26))] = "v"
	}
	if name, _ := cborFail(t, ts, icxAPI, "TagResource", map[string]any{"arn": arn, "tags": many}, http.StatusBadRequest); name != "InterconnectValidationException" {
		t.Fatalf("tag cap: %s", name)
	}

	// Delete: deleting -> deleted; a second delete is refused.
	if c := icxConnection(cborOK(t, ts, icxAPI, "DeleteConnection", map[string]any{"identifier": id})); c["state"] != "deleting" {
		t.Fatalf("delete: %v", c["state"])
	}
	tick()
	if out := cborOK(t, ts, icxAPI, "ListConnections", map[string]any{"state": "deleted"}); len(out["connections"].([]any)) != 1 {
		t.Fatalf("deleted list: %v", out)
	}
	if name, _ := cborFail(t, ts, icxAPI, "DeleteConnection", map[string]any{"identifier": id}, http.StatusBadRequest); name != "InterconnectClientException" {
		t.Fatalf("second delete: %s", name)
	}
	// Deleted connections are forgotten after a while.
	now.Add(int64(icxDeletedTTL/time.Second) + 60)
	if name, _ := cborFail(t, ts, icxAPI, "GetConnection", map[string]any{"identifier": id}, http.StatusNotFound); name != "ResourceNotFoundException" {
		t.Fatalf("forgotten: %s", name)
	}
}

func TestInterconnectStage1ProposalsAndCatalog(t *testing.T) {
	srv, ts := newCBORTestServer(t)
	attach := map[string]any{"directConnectGateway": icxGateways[1].id}
	key := "ICX1:aws-azure-eastus:2Gbps:partner-1"
	p := cborOK(t, ts, icxAPI, "DescribeConnectionProposal", map[string]any{"activationKey": key})
	if p["environmentId"] != "aws-azure-eastus" || p["bandwidth"] != "2Gbps" || p["provider"].(map[string]any)["cloudServiceProvider"] != "azure" {
		t.Fatalf("proposal: %v", p)
	}
	c := icxConnection(cborOK(t, ts, icxAPI, "AcceptConnectionProposal", map[string]any{"activationKey": key, "attachPoint": attach}))
	if c["activationKey"] != key || c["environmentId"] != "aws-azure-eastus" {
		t.Fatalf("accepted: %v", c)
	}
	if name, _ := cborFail(t, ts, icxAPI, "AcceptConnectionProposal", map[string]any{"activationKey": key, "attachPoint": attach}, http.StatusBadRequest); name != "InterconnectClientException" {
		t.Fatalf("reused key: %s", name)
	}
	// The ARN form of an attach point names an existing connection.
	viaArn := map[string]any{"arn": c["arn"]}
	if chained := icxConnection(cborOK(t, ts, icxAPI, "CreateConnection", map[string]any{"environmentId": "aws-gcp-us-east4", "bandwidth": "1Gbps", "attachPoint": viaArn})); chained["attachPoint"].(map[string]any)["arn"] != c["arn"] {
		t.Fatalf("arn attach point: %v", chained)
	}
	missing := map[string]any{"arn": "arn:aws:interconnect:us-east-1:" + icxAccount + ":connection/mcc-zzzzzzzz"}
	if name, _ := cborFail(t, ts, icxAPI, "CreateConnection", map[string]any{"environmentId": "aws-gcp-us-east4", "bandwidth": "1Gbps", "attachPoint": missing}, http.StatusNotFound); name != "ResourceNotFoundException" {
		t.Fatalf("unknown arn attach point: %s", name)
	}
	for _, bad := range []string{"nope", "ICX1:unknown-env:1Gbps:x", "ICX1:aws-azure-eastus:3Gbps:x"} {
		if name, _ := cborFail(t, ts, icxAPI, "DescribeConnectionProposal", map[string]any{"activationKey": bad}, http.StatusBadRequest); name != "InterconnectValidationException" {
			t.Fatalf("%s: %s", bad, name)
		}
	}

	// Attach points must be this account's gateways; unions need one member.
	for _, ap := range []map[string]any{
		{"directConnectGateway": "00000000-0000-0000-0000-000000000000"},
	} {
		if name, _ := cborFail(t, ts, icxAPI, "CreateConnection", map[string]any{"environmentId": "aws-gcp-us-east4", "bandwidth": "1Gbps", "attachPoint": ap}, http.StatusNotFound); name != "ResourceNotFoundException" {
			t.Fatalf("unknown gateway: %s", name)
		}
	}
	if name, _ := cborFail(t, ts, icxAPI, "CreateConnection", map[string]any{"environmentId": "aws-gcp-us-east4", "bandwidth": "1Gbps",
		"attachPoint": map[string]any{"directConnectGateway": icxGateways[0].id, "arn": c["arn"]}}, http.StatusBadRequest); name != "InterconnectValidationException" {
		t.Fatalf("two-member union: %s", name)
	}
	// Last-mile environments need an email remote account and start requested.
	gw := map[string]any{"directConnectGateway": icxGateways[0].id}
	if name, _ := cborFail(t, ts, icxAPI, "CreateConnection", map[string]any{"environmentId": "lumen-us-east-1", "bandwidth": "100Mbps", "attachPoint": gw}, http.StatusBadRequest); name != "InterconnectValidationException" {
		t.Fatalf("last mile without remote: %s", name)
	}
	srv.interconnect.mu.Lock()
	srv.interconnect.step = time.Hour
	srv.interconnect.mu.Unlock()
	lm := icxConnection(cborOK(t, ts, icxAPI, "CreateConnection", map[string]any{"environmentId": "lumen-us-east-1", "bandwidth": "100Mbps",
		"attachPoint": gw, "remoteAccount": map[string]any{"identifier": "noc@example.com"}}))
	if lm["state"] != "requested" || lm["type"] != "LastMile" {
		t.Fatalf("last mile: %v", lm)
	}
	// OCI only has 1Gbps available.
	if name, _ := cborFail(t, ts, icxAPI, "CreateConnection", map[string]any{"environmentId": "aws-oci-us-ashburn-1", "bandwidth": "10Gbps", "attachPoint": gw}, http.StatusBadRequest); name != "InterconnectValidationException" {
		t.Fatalf("unavailable bandwidth: %s", name)
	}

	// Catalog reads, filters and pagination.
	if env := cborOK(t, ts, icxAPI, "GetEnvironment", map[string]any{"id": "lumen-us-east-1"})["environment"].(map[string]any); env["remoteIdentifierType"] != "email" {
		t.Fatalf("environment: %v", env)
	}
	if name, out := cborFail(t, ts, icxAPI, "GetEnvironment", map[string]any{"id": "nope"}, http.StatusNotFound); name != "ResourceNotFoundException" || out["message"] != "environment nope was not found" {
		t.Fatalf("unknown environment: %s %v", name, out)
	}
	page := cborOK(t, ts, icxAPI, "ListEnvironments", map[string]any{"maxResults": int64(3)})
	if len(page["environments"].([]any)) != 3 || page["nextToken"] != "3" {
		t.Fatalf("page 1: %v", page)
	}
	if rest := cborOK(t, ts, icxAPI, "ListEnvironments", map[string]any{"nextToken": "3"}); len(rest["environments"].([]any)) != 1 {
		t.Fatalf("page 2: %v", rest)
	}
	if name, _ := cborFail(t, ts, icxAPI, "ListEnvironments", map[string]any{"nextToken": "999"}, http.StatusBadRequest); name != "InterconnectValidationException" {
		t.Fatalf("bad token: %s", name)
	}
	if out := cborOK(t, ts, icxAPI, "ListEnvironments", map[string]any{"provider": map[string]any{"lastMileProvider": "lumen"}}); len(out["environments"].([]any)) != 1 {
		t.Fatalf("provider filter: %v", out)
	}
	if out := cborOK(t, ts, icxAPI, "ListAttachPoints", map[string]any{"environmentId": "aws-gcp-us-east4"}); len(out["attachPoints"].([]any)) != len(icxGateways) {
		t.Fatalf("attach points: %v", out)
	}
	if out := cborOK(t, ts, icxAPI, "ListConnections", map[string]any{"attachPoint": attach}); len(out["connections"].([]any)) != 1 {
		t.Fatalf("attach point filter: %v", out)
	}
}

func TestInterconnectStage1Quota(t *testing.T) {
	srv, ts := newCBORTestServer(t)
	srv.interconnect.mu.Lock()
	srv.interconnect.step = time.Hour
	srv.interconnect.mu.Unlock()
	gw := map[string]any{"directConnectGateway": icxGateways[0].id}
	for i := 0; i < icxMaxConnections; i++ {
		cborOK(t, ts, icxAPI, "CreateConnection", map[string]any{"environmentId": "aws-gcp-us-east4", "bandwidth": "1Gbps", "attachPoint": gw})
	}
	if name, _ := cborFail(t, ts, icxAPI, "CreateConnection", map[string]any{"environmentId": "aws-gcp-us-east4", "bandwidth": "1Gbps", "attachPoint": gw}, http.StatusPaymentRequired); name != "ServiceQuotaExceededException" {
		t.Fatalf("quota: %s", name)
	}
}
