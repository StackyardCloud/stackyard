package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

const ebv2TestRole = "arn:aws:iam::123456789012:role/Invoke"

func TestEventBridgeV2Stage1BusesAndPolicies(t *testing.T) {
	srv, ts := newOmniTestServer(t)
	call := func(op string, in map[string]any) map[string]any { return cborOK(t, ts, ebv2API, op, in) }
	fail := func(op string, in map[string]any, status int) string {
		name, _ := cborFail(t, ts, ebv2API, op, in, status)
		return name
	}

	b := call("CreateEventBus", map[string]any{"Name": "orders", "StorageConfiguration": map[string]any{"RetentionPeriodInDays": 7}, "ClientToken": "t1", "Tags": map[string]any{"team": "shop"}})
	arn := b["EventBusArn"].(string)
	if b["State"] != "CREATING" || !strings.Contains(arn, ":event-busv2/orders/") || b["StorageConfiguration"].(map[string]any)["RetentionPeriodInDays"] != int64(7) {
		t.Fatalf("created: %v", b)
	}
	if call("DescribeEventBus", map[string]any{"EventBusArn": arn})["State"] != "ACTIVE" {
		t.Fatal("bus never became ACTIVE")
	}
	if again := call("CreateEventBus", map[string]any{"Name": "orders", "StorageConfiguration": map[string]any{"RetentionPeriodInDays": 7}, "ClientToken": "t1", "Tags": map[string]any{"team": "shop"}}); again["EventBusArn"] != arn {
		t.Fatalf("token replay: %v", again)
	}
	if n := fail("CreateEventBus", map[string]any{"Name": "other", "ClientToken": "t1"}, http.StatusConflict); n != "IdempotentParameterMismatchException" {
		t.Fatalf("token reuse: %s", n)
	}
	if n := fail("CreateEventBus", map[string]any{"Name": "orders"}, http.StatusConflict); n != "ResourceAlreadyExistsException" {
		t.Fatalf("duplicate: %s", n)
	}

	// Updates go through UPDATING; a second one waits for ACTIVE.
	srv.eventBridgeV2.mu.Lock()
	srv.eventBridgeV2.step = time.Hour
	srv.eventBridgeV2.mu.Unlock()
	if u := call("UpdateEventBus", map[string]any{"EventBusArn": arn, "Description": "orders bus"}); u["State"] != "UPDATING" || u["Description"] != "orders bus" {
		t.Fatalf("update: %v", u)
	}
	if n := fail("UpdateEventBus", map[string]any{"EventBusArn": arn, "Description": "again"}, http.StatusConflict); n != "InvalidStateException" {
		t.Fatalf("update while updating: %s", n)
	}
	srv.eventBridgeV2.mu.Lock()
	srv.eventBridgeV2.step = 0
	srv.eventBridgeV2.buses[arn].schedule(time.Now(), 0, "ACTIVE")
	srv.eventBridgeV2.mu.Unlock()

	// Resource policies: named, revisioned, never public.
	public := `{"Statement":[{"Effect":"Allow","Principal":"*","Action":"events:PutEvents","Resource":"*"}]}`
	private := `{"Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::111122223333:root"},"Action":"events:PutEvents","Resource":"*"}]}`
	if n := fail("PutResourcePolicy", map[string]any{"ResourceArn": arn, "PolicyDocument": public}, http.StatusBadRequest); n != "PublicPolicyException" {
		t.Fatalf("public policy: %s", n)
	}
	if n := fail("PutResourcePolicy", map[string]any{"ResourceArn": arn, "PolicyDocument": "not json"}, http.StatusBadRequest); n != "InvalidInputException" {
		t.Fatalf("bad policy: %s", n)
	}
	if n := fail("PutResourcePolicy", map[string]any{"ResourceArn": arn, "PolicyDocument": private, "PolicyName": "AWS_RAM"}, http.StatusForbidden); n != "AccessDeniedException" {
		t.Fatalf("AWS_RAM: %s", n)
	}
	if n := fail("PutResourcePolicy", map[string]any{"ResourceArn": arn, "PolicyDocument": `{"Statement":[]}` + strings.Repeat(" ", ebv2MaxPolicyBytes)}, http.StatusBadRequest); n != "PolicyLengthExceededException" {
		t.Fatalf("long policy: %s", n)
	}
	rev := call("PutResourcePolicy", map[string]any{"ResourceArn": arn, "PolicyDocument": private})["RevisionId"].(string)
	if n := fail("PutResourcePolicy", map[string]any{"ResourceArn": arn, "PolicyDocument": private, "ExpectedRevisionId": rev + "0"}, http.StatusConflict); n != "ConflictException" {
		t.Fatalf("stale revision: %s", n)
	}
	got := call("GetResourcePolicy", map[string]any{"ResourceArn": arn})
	if got["PolicyName"] != "default" || got["PolicyDocument"] != private || got["RevisionId"] != rev {
		t.Fatalf("policy: %v", got)
	}
	if list := call("ListResourcePolicies", map[string]any{"ResourceArn": arn})["PolicySummaries"].([]any); len(list) != 1 {
		t.Fatalf("policies: %v", list)
	}
	call("DeleteResourcePolicy", map[string]any{"ResourceArn": arn, "ExpectedRevisionId": rev})
	if n := fail("GetResourcePolicy", map[string]any{"ResourceArn": arn}, http.StatusNotFound); n != "ResourceNotFoundException" {
		t.Fatalf("deleted policy: %s", n)
	}

	// Tags.
	call("TagResource", map[string]any{"ResourceArn": arn, "Tags": map[string]any{"env": "prod"}})
	call("UntagResource", map[string]any{"ResourceArn": arn, "TagKeys": []any{"team"}})
	if tags := call("ListTagsForResource", map[string]any{"ResourceArn": arn})["Tags"].(map[string]any); len(tags) != 1 || tags["env"] != "prod" {
		t.Fatalf("tags: %v", tags)
	}
	many := map[string]any{}
	for i := 0; i < ebv2MaxTags; i++ {
		many[fmt.Sprintf("k%d", i)] = "v"
	}
	if n := fail("TagResource", map[string]any{"ResourceArn": arn, "Tags": many}, http.StatusBadRequest); n != "LimitExceededException" {
		t.Fatalf("tag cap: %s", n)
	}

	// Listing and deletion through DELETING.
	call("CreateEventBus", map[string]any{"Name": "audit"})
	if list := call("ListEventBuses", map[string]any{"NamePrefix": "ord"})["EventBuses"].([]any); len(list) != 1 {
		t.Fatalf("prefix: %v", list)
	}
	if d := call("DeleteEventBus", map[string]any{"EventBusArn": arn}); d == nil {
		t.Fatal("delete")
	}
	if n := fail("DescribeEventBus", map[string]any{"EventBusArn": arn}, http.StatusNotFound); n != "ResourceNotFoundException" {
		t.Fatalf("after delete: %s", n)
	}
}

func TestEventBridgeV2Stage1SourcesAndSubscribersDeliver(t *testing.T) {
	srv, ts := newOmniTestServer(t)
	call := func(op string, in map[string]any) map[string]any { return cborOK(t, ts, ebv2API, op, in) }
	fail := func(op string, in map[string]any, status int) string {
		name, _ := cborFail(t, ts, ebv2API, op, in, status)
		return name
	}
	bus := call("CreateEventBus", map[string]any{"Name": "orders"})["EventBusArn"].(string)
	call("DescribeEventBus", map[string]any{"EventBusArn": bus})
	mirror := call("CreateEventBus", map[string]any{"Name": "mirror"})["EventBusArn"].(string)
	call("DescribeEventBus", map[string]any{"EventBusArn": mirror})

	// Partner sources must be EventBridge partner event sources.
	partner := map[string]any{"PartnerEventsConfiguration": map[string]any{"PartnerEventSourceArn": "arn:aws:events:us-east-1::event-source/aws.partner/acme.com/orders"}}
	if n := fail("CreateEventSource", map[string]any{"Name": "acme", "EventBusArn": bus, "Configuration": partner}, http.StatusNotFound); n != "ResourceNotFoundException" {
		t.Fatalf("missing partner source: %s", n)
	}
	if _, err := srv.eventbridge.CreatePartnerEventSource("aws.partner/acme.com/orders", "123456789012", ""); err != nil {
		t.Fatal(err)
	}
	if src := call("CreateEventSource", map[string]any{"Name": "acme", "EventBusArn": bus, "Configuration": partner}); !strings.Contains(src["EventSourceArn"].(string), "event-sourcev2/aws.partner/acme/") {
		t.Fatalf("partner source: %v", src)
	}

	// Webhook secrets are never returned; rotation is checked and limited.
	hook := call("CreateEventSource", map[string]any{"Name": "hook", "EventBusArn": bus, "Configuration": map[string]any{"WebhookEventsConfiguration": map[string]any{
		"RoleArn": ebv2TestRole, "AuthConfiguration": map[string]any{"BasicHttpAuthConfiguration": map[string]any{"Username": "u", "Password": "hunter22"}},
	}}})
	hookArn := hook["EventSourceArn"].(string)
	described := call("DescribeEventSource", map[string]any{"EventSourceArn": hookArn})
	raw, _ := json.Marshal(described)
	if strings.Contains(string(raw), "hunter22") || described["State"] != "ACTIVE" ||
		!strings.Contains(described["EventSourceDetails"].(map[string]any)["WebhookDetails"].(map[string]any)["SecretArn"].(string), ":secret:events-webhook/") {
		t.Fatalf("webhook source: %s", raw)
	}
	if n := fail("RotateWebhookCredentials", map[string]any{"EventSourceArn": hookArn, "Credential": map[string]any{"HmacSecretValue": "abcdefgh"}}, http.StatusBadRequest); n != "InvalidInputException" {
		t.Fatalf("wrong credential kind: %s", n)
	}
	for i := 0; i < ebv2MaxRotates; i++ {
		call("RotateWebhookCredentials", map[string]any{"EventSourceArn": hookArn, "Credential": map[string]any{"BasicHttpPassword": fmt.Sprintf("pass-%d", i)}})
	}
	if n := fail("RotateWebhookCredentials", map[string]any{"EventSourceArn": hookArn}, http.StatusBadRequest); n != "LimitExceededException" {
		t.Fatalf("rotation limit: %s", n)
	}
	srv.eventBridgeV2.mu.Lock()
	secret := srv.eventBridgeV2.sources[hookArn].secret
	srv.eventBridgeV2.mu.Unlock()
	if secret != fmt.Sprintf("pass-%d", ebv2MaxRotates-1) {
		t.Fatalf("rotated secret: %q", secret)
	}
	// Revoked sources refuse changes but can be deleted.
	call("RevokeResource", map[string]any{"Arn": hookArn})
	if n := fail("UpdateEventSource", map[string]any{"EventSourceArn": hookArn, "Description": "x"}, http.StatusConflict); n != "InvalidStateException" {
		t.Fatalf("update revoked source: %s", n)
	}
	call("DeleteEventSource", map[string]any{"EventSourceArn": hookArn})
	if list := call("ListEventSources", map[string]any{"EventBusArn": bus})["EventSources"].([]any); len(list) != 1 || list[0].(map[string]any)["Type"] != "PARTNER_EVENTS" {
		t.Fatalf("sources: %v", list)
	}

	// Subscriber targets must exist and match their parameters.
	queue := "arn:aws:sqs:us-east-1:123456789012:orders-big"
	sub := func(name, target string, extra map[string]any) (int, map[string]any) {
		invoke := map[string]any{"RoleArn": ebv2TestRole, "TargetArn": target}
		for k, v := range extra {
			invoke[k] = v
		}
		return cborCall(t, ts, ebv2API, "CreateSubscriber", map[string]any{"Name": name, "EventBusArn": bus, "InvokeConfiguration": invoke,
			"FilterConfiguration": map[string]any{"Filters": []any{map[string]any{"Pattern": `{"size":["big"]}`, "Scope": "DATA"}, map[string]any{"Pattern": `{"source":[{"prefix":"shop"}]}`, "Scope": "METADATA"}}}})
	}
	if status, out := sub("big", queue, nil); status != http.StatusNotFound {
		t.Fatalf("missing queue: %d %v", status, out)
	}
	if _, err := srv.sqs.CreateQueue("orders-big", nil); err != nil {
		t.Fatal(err)
	}
	if status, out := sub("big", queue, map[string]any{"LambdaParameters": map[string]any{"InvocationType": "EVENT"}}); status != http.StatusBadRequest {
		t.Fatalf("lambda parameters on sqs: %d %v", status, out)
	}
	status, out := sub("big", queue, map[string]any{"SqsParameters": map[string]any{"MessageGroupId": "g"}})
	if status != http.StatusOK || out["State"] != "RUNNING" || out["Type"] != "UNORDERED" {
		t.Fatalf("subscriber: %d %v", status, out)
	}
	subArn := out["SubscriberArn"].(string)
	if status, _ := sub("v1", "arn:aws:events:us-east-1:123456789012:event-bus/none", nil); status != http.StatusNotFound {
		t.Fatalf("missing v1 bus target: %d", status)
	}
	if status, out := sub("v1", "arn:aws:events:us-east-1:123456789012:event-bus/default", nil); status != http.StatusOK {
		t.Fatalf("v1 bus target: %d %v", status, out)
	}
	if status, out := sub("fwd", mirror, map[string]any{"EventBusV2Parameters": map[string]any{}}); status != http.StatusOK {
		t.Fatalf("v2 bus target: %d %v", status, out)
	}

	// Matching events reach the queue and the mirror bus; others don't.
	put := call("PutEvents", map[string]any{"EventBusArn": bus, "Entries": []any{
		map[string]any{"Source": "shop.web", "DetailType": "Order", "Detail": `{"size":"big","id":1}`, "SystemMetadata": map[string]any{"DeduplicationId": "order-1"}},
		map[string]any{"Source": "shop.web", "DetailType": "Order", "Detail": `{"size":"small"}`},
		map[string]any{"Source": "other", "DetailType": "Order", "Detail": `{"size":"big"}`},
		map[string]any{"Source": "shop.web", "DetailType": "Order", "Detail": `[1,2]`},
	}})
	entries := put["Entries"].([]any)
	if put["FailedEntryCount"] != int64(1) || entries[3].(map[string]any)["ErrorCode"] != "MalformedDetail" || entries[1].(map[string]any)["SequenceNumber"] != "00000000000000000002" {
		t.Fatalf("put: %v", put)
	}
	msgs, _ := srv.sqs.ReceiveMessages("orders-big", 10)
	if len(msgs) != 1 || !strings.Contains(msgs[0].Body, `"id":1`) || !strings.Contains(msgs[0].Body, `"detail-type":"Order"`) {
		t.Fatalf("delivered: %v", msgs)
	}
	srv.eventBridgeV2.mu.Lock()
	mirrored := len(srv.eventBridgeV2.buses[mirror].events)
	srv.eventBridgeV2.mu.Unlock()
	if mirrored != 1 {
		t.Fatalf("mirror bus events: %d", mirrored)
	}
	// The same deduplication ID within five minutes is not published again.
	again := call("PutEvents", map[string]any{"EventBusArn": bus, "Entries": []any{
		map[string]any{"Source": "shop.web", "DetailType": "Order", "Detail": `{"size":"big","id":1}`, "SystemMetadata": map[string]any{"DeduplicationId": "order-1"}},
	}})["Entries"].([]any)[0].(map[string]any)
	if again["SuccessCode"] != "DEDUPLICATED" || again["EventId"] != entries[0].(map[string]any)["EventId"] {
		t.Fatalf("dedup: %v", again)
	}
	if msgs, _ := srv.sqs.ReceiveMessages("orders-big", 10); len(msgs) != 0 {
		t.Fatalf("deduplicated event delivered: %v", msgs)
	}
	// Raw events: JSON data is the event's detail.
	raw2 := call("PutRawEvents", map[string]any{"EventBusArn": bus, "Entries": []any{
		map[string]any{"Data": []byte(`{"size":"big","raw":true}`), "Metadata": map[string]any{"source": "shop.raw"}, "SystemMetadata": map[string]any{"ContentType": "application/json"}},
		map[string]any{"Data": []byte(`{broken`), "SystemMetadata": map[string]any{"ContentType": "application/json"}},
	}})
	if raw2["FailedEntryCount"] != int64(1) {
		t.Fatalf("raw: %v", raw2)
	}
	if msgs, _ := srv.sqs.ReceiveMessages("orders-big", 10); len(msgs) != 1 || !strings.Contains(msgs[0].Body, `"raw":true`) {
		t.Fatalf("raw delivered: %v", msgs)
	}

	// Stopped and revoked subscribers receive nothing.
	call("UpdateSubscriber", map[string]any{"SubscriberArn": subArn, "State": "STOPPED", "Description": "paused"})
	bigEvent := []any{map[string]any{"Source": "shop.web", "DetailType": "Order", "Detail": `{"size":"big"}`}}
	call("PutEvents", map[string]any{"EventBusArn": bus, "Entries": bigEvent})
	if msgs, _ := srv.sqs.ReceiveMessages("orders-big", 10); len(msgs) != 0 {
		t.Fatalf("stopped subscriber delivered: %v", msgs)
	}
	call("UpdateSubscriber", map[string]any{"SubscriberArn": subArn, "State": "RUNNING", "ResumePosition": "LATEST"})
	call("RevokeResource", map[string]any{"Arn": subArn})
	call("PutEvents", map[string]any{"EventBusArn": bus, "Entries": bigEvent})
	if msgs, _ := srv.sqs.ReceiveMessages("orders-big", 10); len(msgs) != 0 {
		t.Fatalf("revoked subscriber delivered: %v", msgs)
	}
	if n := fail("UpdateSubscriber", map[string]any{"SubscriberArn": subArn, "Description": "x"}, http.StatusConflict); n != "InvalidStateException" {
		t.Fatalf("update revoked subscriber: %s", n)
	}
	if d := call("DescribeSubscriber", map[string]any{"SubscriberArn": subArn}); d["Revoked"] != true || d["Description"] != "paused" {
		t.Fatalf("revoked subscriber: %v", d)
	}

	// A bus in use can't be deleted.
	if n := fail("DeleteEventBus", map[string]any{"EventBusArn": bus}, http.StatusConflict); n != "ResourceInUseException" {
		t.Fatalf("delete busy bus: %s", n)
	}
	if list := call("ListSubscribers", map[string]any{"EventBusArn": bus})["Subscribers"].([]any); len(list) != 3 {
		t.Fatalf("subscribers: %v", list)
	}
}

func TestEventBridgeV2Stage1PatternMatching(t *testing.T) {
	p := &ebv2Pub{detail: map[string]any{"kind": "order", "total": 42.0, "tags": []any{"vip", "eu"}, "nested": map[string]any{"ok": true}}}
	for pattern, want := range map[string]bool{
		`{"kind":["order"]}`:                        true,
		`{"kind":["refund"]}`:                       false,
		`{"tags":["eu"]}`:                           true,
		`{"nested":{"ok":[true]}}`:                  true,
		`{"kind":[{"prefix":"ord"}]}`:               true,
		`{"kind":[{"suffix":"der"}]}`:               true,
		`{"kind":[{"anything-but":["order"]}]}`:     false,
		`{"missing":[{"exists":false}]}`:            true,
		`{"kind":[{"exists":false}]}`:               false,
		`{"kind":[{"equals-ignore-case":"ORDER"}]}`: true,
		`{"total":[42]}`:                            true,
	} {
		filter := map[string]any{"Filters": []any{map[string]any{"Pattern": pattern, "Scope": "DATA"}}}
		if got := ebv2Matches(filter, p); got != want {
			t.Errorf("%s: got %v", pattern, got)
		}
	}
}
