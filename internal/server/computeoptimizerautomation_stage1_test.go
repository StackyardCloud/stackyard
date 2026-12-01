package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stackyard/stackyard/internal/services/ec2"
)

func TestComputeOptimizerAutomationStage1EnrollmentGate(t *testing.T) {
	_, ts := newCBORTestServer(t)
	if code, _ := cborFail(t, ts, coaAPI, "ListAutomationRules", map[string]any{}, http.StatusForbidden); code != "OptInRequiredException" {
		t.Fatalf("before enrolling: %s", code)
	}
	if got := cborOK(t, ts, coaAPI, "GetEnrollmentConfiguration", map[string]any{}); got["status"] != "Inactive" {
		t.Fatalf("initial enrollment: %v", got)
	}
	if code, _ := cborFail(t, ts, coaAPI, "UpdateEnrollmentConfiguration", map[string]any{"status": "Pending"}, http.StatusBadRequest); code != "InvalidParameterValueException" {
		t.Fatalf("pending: %s", code)
	}
	out := cborOK(t, ts, coaAPI, "UpdateEnrollmentConfiguration", map[string]any{"status": "Active", "clientToken": "e1"})
	if _, ok := out["lastUpdatedTimestamp"].(time.Time); !ok || out["status"] != "Active" {
		t.Fatalf("timestamps go out as tag 1: %#v", out)
	}
	if code, _ := cborFail(t, ts, coaAPI, "UpdateEnrollmentConfiguration", map[string]any{"status": "Inactive", "clientToken": "e1"}, http.StatusConflict); code != "IdempotentParameterMismatchException" {
		t.Fatalf("token reuse: %s", code)
	}
	cborOK(t, ts, coaAPI, "ListAutomationRules", map[string]any{})
}

func coaEnrolledServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	srv, ts := newCBORTestServer(t)
	cborOK(t, ts, coaAPI, "UpdateEnrollmentConfiguration", map[string]any{"status": "Active"})
	return srv, ts
}

func TestComputeOptimizerAutomationStage1ActionsFollowEC2(t *testing.T) {
	srv, ts := coaEnrolledServer(t)
	gp2, err := srv.ec2.CreateVolume(100, "us-east-1a", "gp2", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.ec2.CreateVolume(50, "us-east-1a", "sc1", "", nil); err != nil { // snapshot costs more than sc1: nothing to do
		t.Fatal(err)
	}
	actions := cborOK(t, ts, coaAPI, "ListRecommendedActions", map[string]any{})["recommendedActions"].([]any)
	if len(actions) != 2 {
		t.Fatalf("actions: %v", actions)
	}
	byType := map[string]map[string]any{}
	for _, a := range actions {
		m := a.(map[string]any)
		byType[m["recommendedActionType"].(string)] = m
	}
	upgrade, del := byType["UpgradeEbsVolumeType"], byType["SnapshotAndDeleteUnattachedEbsVolume"]
	if upgrade["estimatedMonthlySavings"].(map[string]any)["beforeDiscountSavings"] != 2.0 || del["estimatedMonthlySavings"].(map[string]any)["beforeDiscountSavings"] != 5.0 {
		t.Fatalf("savings: %v / %v", upgrade, del)
	}
	if upgrade["recommendedActionId"] != coaActionID(gp2.ID, "UpgradeEbsVolumeType") {
		t.Fatalf("action ids must be stable: %v", upgrade["recommendedActionId"])
	}
	filtered := cborOK(t, ts, coaAPI, "ListRecommendedActions", map[string]any{"filters": []any{
		map[string]any{"name": "RecommendedActionType", "values": []any{"Upgrade*"}}}})["recommendedActions"].([]any)
	if len(filtered) != 1 {
		t.Fatalf("filtered: %v", filtered)
	}
	sum := cborOK(t, ts, coaAPI, "ListRecommendedActionSummaries", map[string]any{})["recommendedActionSummaries"].([]any)
	if len(sum) != 2 || sum[1].(map[string]any)["total"].(map[string]any)["recommendedActionCount"] != int64(1) {
		t.Fatalf("summaries: %v", sum)
	}

	// Upgrade: EC2 becomes gp3, the event completes, and rollback restores gp2.
	started := cborOK(t, ts, coaAPI, "StartAutomationEvent", map[string]any{"recommendedActionId": upgrade["recommendedActionId"], "clientToken": "s1"})
	event := started["eventId"].(string)
	if started["eventStatus"] != "Ready" || srv.ec2.DescribeVolumes([]string{gp2.ID})[0].VolumeType != "gp3" {
		t.Fatalf("start: %v", started)
	}
	if replay := cborOK(t, ts, coaAPI, "StartAutomationEvent", map[string]any{"recommendedActionId": upgrade["recommendedActionId"], "clientToken": "s1"}); replay["eventId"] != event {
		t.Fatalf("token replay: %v", replay)
	}
	if got := cborOK(t, ts, coaAPI, "GetAutomationEvent", map[string]any{"eventId": event}); got["eventStatus"] != "Complete" || got["completedTimestamp"] == nil {
		t.Fatalf("event: %v", got)
	}
	steps := cborOK(t, ts, coaAPI, "ListAutomationEventSteps", map[string]any{"eventId": event})["automationEventSteps"].([]any)
	if len(steps) != 1 || steps[0].(map[string]any)["stepType"] != "ModifyEbsVolume" || steps[0].(map[string]any)["stepStatus"] != "Complete" {
		t.Fatalf("steps: %v", steps)
	}
	if rb := cborOK(t, ts, coaAPI, "RollbackAutomationEvent", map[string]any{"eventId": event}); rb["eventStatus"] != "RollbackReady" {
		t.Fatalf("rollback: %v", rb)
	}
	if v := srv.ec2.DescribeVolumes([]string{gp2.ID})[0]; v.VolumeType != "gp2" {
		t.Fatalf("rolled back volume: %+v", v)
	}
	if got := cborOK(t, ts, coaAPI, "GetAutomationEvent", map[string]any{"eventId": event}); got["eventStatus"] != "RollbackComplete" {
		t.Fatalf("after rollback: %v", got)
	}
	if code, _ := cborFail(t, ts, coaAPI, "RollbackAutomationEvent", map[string]any{"eventId": event}, http.StatusBadRequest); code != "InvalidParameterValueException" {
		t.Fatalf("second rollback: %s", code)
	}

	// Snapshot and delete: the volume goes, a snapshot stays, rollback recreates it.
	ev := cborOK(t, ts, coaAPI, "StartAutomationEvent", map[string]any{"recommendedActionId": del["recommendedActionId"]})["eventId"].(string)
	if len(srv.ec2.DescribeVolumes([]string{gp2.ID})) != 0 {
		t.Fatal("volume not deleted")
	}
	steps = cborOK(t, ts, coaAPI, "ListAutomationEventSteps", map[string]any{"eventId": ev})["automationEventSteps"].([]any)
	snap := steps[0].(map[string]any)["resourceId"].(string)
	if len(steps) != 2 || len(srv.ec2.DescribeSnapshots([]string{snap})) != 1 {
		t.Fatalf("snapshot steps: %v", steps)
	}
	if code, _ := cborFail(t, ts, coaAPI, "StartAutomationEvent", map[string]any{"recommendedActionId": del["recommendedActionId"]}, http.StatusNotFound); code != "ResourceNotFoundException" {
		t.Fatalf("action of a deleted volume: %s", code)
	}
	cborOK(t, ts, coaAPI, "GetAutomationEvent", map[string]any{"eventId": ev})
	before := len(srv.ec2.DescribeVolumes(nil))
	cborOK(t, ts, coaAPI, "RollbackAutomationEvent", map[string]any{"eventId": ev})
	if len(srv.ec2.DescribeVolumes(nil)) != before+1 {
		t.Fatal("rollback did not recreate the volume")
	}

	// Event listings and summaries.
	if out := cborOK(t, ts, coaAPI, "ListAutomationEvents", map[string]any{"filters": []any{
		map[string]any{"name": "EventType", "values": []any{"UpgradeEbsVolumeType"}}}}); len(out["automationEvents"].([]any)) != 1 {
		t.Fatalf("events: %v", out)
	}
	if out := cborOK(t, ts, coaAPI, "ListAutomationEvents", map[string]any{"endTimeExclusive": time.Now().Add(-time.Hour)}); len(out["automationEvents"].([]any)) != 0 {
		t.Fatalf("time window: %v", out)
	}
	today := time.Now().UTC().Format("2006-01-02")
	summaries := cborOK(t, ts, coaAPI, "ListAutomationEventSummaries", map[string]any{"startDateInclusive": today})["automationEventSummaries"].([]any)
	if len(summaries) != 1 || summaries[0].(map[string]any)["total"].(map[string]any)["automationEventCount"] != int64(2) {
		t.Fatalf("event summaries: %v", summaries)
	}
	if code, _ := cborFail(t, ts, coaAPI, "ListAutomationEventSummaries", map[string]any{"startDateInclusive": "yesterday"}, http.StatusBadRequest); code != "InvalidParameterValueException" {
		t.Fatalf("bad date: %s", code)
	}
}

func TestComputeOptimizerAutomationStage1RulesAndPreview(t *testing.T) {
	srv, ts := coaEnrolledServer(t)
	if _, err := srv.ec2.CreateVolume(200, "us-east-1a", "gp2", "", []ec2.Tag{{Key: "env", Value: "prod"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.ec2.CreateVolume(5, "us-east-1a", "gp2", "", nil); err != nil {
		t.Fatal(err)
	}
	criteria := map[string]any{
		"ebsVolumeSizeInGib": []any{map[string]any{"comparison": "NumericGreaterThan", "values": []any{int64(100)}}},
		"resourceTag":        []any{map[string]any{"comparison": "StringEquals", "key": "env", "values": []any{"prod"}}},
	}
	preview := cborOK(t, ts, coaAPI, "ListAutomationRulePreview", map[string]any{"ruleType": "AccountRule",
		"recommendedActionTypes": []any{"UpgradeEbsVolumeType"}, "criteria": criteria})["previewResults"].([]any)
	if len(preview) != 1 || preview[0].(map[string]any)["currentResourceDetails"].(map[string]any)["ebsVolume"].(map[string]any)["configuration"].(map[string]any)["sizeInGib"] != int64(200) {
		t.Fatalf("preview: %v", preview)
	}
	if code, _ := cborFail(t, ts, coaAPI, "ListAutomationRulePreview", map[string]any{"ruleType": "AccountRule", "recommendedActionTypes": []any{"UpgradeEbsVolumeType"},
		"criteria": map[string]any{"ebsVolumeType": []any{map[string]any{"comparison": "NumericEquals", "values": []any{"gp2"}}}}}, http.StatusBadRequest); code != "InvalidParameterValueException" {
		t.Fatalf("numeric comparison on a string: %s", code)
	}
	if out := cborOK(t, ts, coaAPI, "ListAutomationRulePreviewSummaries", map[string]any{"ruleType": "AccountRule",
		"recommendedActionTypes": []any{"UpgradeEbsVolumeType", "SnapshotAndDeleteUnattachedEbsVolume"},
		"criteria":               map[string]any{"resourceTag": []any{map[string]any{"comparison": "StringNotEqualsIfExists", "key": "env", "values": []any{"prod"}}}}}); len(out["previewResultSummaries"].([]any)) != 2 {
		t.Fatalf("preview summaries: %v", out)
	}

	rule := map[string]any{
		"name": "upgrade-gp2", "ruleType": "AccountRule", "recommendedActionTypes": []any{"UpgradeEbsVolumeType"}, "status": "Active",
		"schedule": map[string]any{"scheduleExpression": "cron(0 3 ? * SUN *)", "scheduleExpressionTimezone": "America/New_York", "executionWindowInMinutes": int64(120)},
		"criteria": criteria, "priority": "1", "tags": []any{map[string]any{"key": "team", "value": "finops"}}, "clientToken": "r1",
	}
	created := cborOK(t, ts, coaAPI, "CreateAutomationRule", rule)
	arn := created["ruleArn"].(string)
	if created["ruleRevision"] != int64(1) || created["criteria"] == nil {
		t.Fatalf("create: %v", created)
	}
	rule["description"] = "changed"
	if code, _ := cborFail(t, ts, coaAPI, "CreateAutomationRule", rule, http.StatusConflict); code != "IdempotentParameterMismatchException" {
		t.Fatalf("token mismatch: %s", code)
	}
	delete(rule, "clientToken")
	if code, _ := cborFail(t, ts, coaAPI, "CreateAutomationRule", rule, http.StatusBadRequest); code != "InvalidParameterValueException" {
		t.Fatalf("duplicate name: %s", code)
	}
	for name, schedule := range map[string]map[string]any{
		"bad expression": {"scheduleExpression": "every day"},
		"bad timezone":   {"scheduleExpression": "rate(1 day)", "scheduleExpressionTimezone": "Mars/Olympus"},
	} {
		if code, _ := cborFail(t, ts, coaAPI, "CreateAutomationRule", map[string]any{"name": "x", "ruleType": "AccountRule", "status": "Active",
			"recommendedActionTypes": []any{"UpgradeEbsVolumeType"}, "schedule": schedule}, http.StatusBadRequest); code != "InvalidParameterValueException" {
			t.Fatalf("%s: %s", name, code)
		}
	}

	// Revisions: every change bumps it, and stale revisions are refused.
	cborOK(t, ts, coaAPI, "TagResource", map[string]any{"resourceArn": arn, "ruleRevision": int64(1), "tags": []any{map[string]any{"key": "env", "value": "prod"}}})
	if code, out := cborFail(t, ts, coaAPI, "UpdateAutomationRule", map[string]any{"ruleArn": arn, "ruleRevision": int64(1), "status": "Inactive"}, http.StatusBadRequest); code != "InvalidParameterValueException" || !strings.Contains(out["message"].(string), "current revision 2") {
		t.Fatalf("stale revision: %s %v", code, out)
	}
	updated := cborOK(t, ts, coaAPI, "UpdateAutomationRule", map[string]any{"ruleArn": arn, "ruleRevision": int64(2), "status": "Inactive"})
	if updated["ruleRevision"] != int64(3) || updated["status"] != "Inactive" || updated["name"] != "upgrade-gp2" {
		t.Fatalf("update: %v", updated)
	}
	cborOK(t, ts, coaAPI, "UntagResource", map[string]any{"resourceArn": arn, "ruleRevision": int64(3), "tagKeys": []any{"team"}})
	if tags := cborOK(t, ts, coaAPI, "ListTagsForResource", map[string]any{"resourceArn": arn})["tags"].([]any); len(tags) != 1 {
		t.Fatalf("tags: %v", tags)
	}
	if out := cborOK(t, ts, coaAPI, "ListAutomationRules", map[string]any{"filters": []any{map[string]any{"name": "Status", "values": []any{"Inactive"}}}}); len(out["automationRules"].([]any)) != 1 {
		t.Fatalf("filtered rules: %v", out)
	}
	cborOK(t, ts, coaAPI, "DeleteAutomationRule", map[string]any{"ruleArn": arn, "ruleRevision": int64(4)})
	if code, _ := cborFail(t, ts, coaAPI, "GetAutomationRule", map[string]any{"ruleArn": arn}, http.StatusNotFound); code != "ResourceNotFoundException" {
		t.Fatalf("deleted rule: %s", code)
	}
}

func TestComputeOptimizerAutomationStage1Organization(t *testing.T) {
	_, ts := coaEnrolledServer(t)
	out := cborOK(t, ts, coaAPI, "AssociateAccounts", map[string]any{"accountIds": []any{"111111111111", coaAccount, "222222222222"}})
	if len(out["accountIds"].([]any)) != 2 || len(out["errors"].([]any)) != 1 {
		t.Fatalf("associate: %v", out)
	}
	if out := cborOK(t, ts, coaAPI, "AssociateAccounts", map[string]any{"accountIds": []any{"111111111111"}}); len(out["errors"].([]any)) != 1 {
		t.Fatalf("already associated: %v", out)
	}
	cborOK(t, ts, coaAPI, "DisassociateAccounts", map[string]any{"accountIds": []any{"222222222222"}})
	cborOK(t, ts, coaAPI, "PutOrganizationEnrollmentConfiguration", map[string]any{"target": map[string]any{"accountId": "111111111111"}, "organizationRuleMode": "NoneAllowed"})
	accounts := cborOK(t, ts, coaAPI, "ListAccounts", map[string]any{})["accounts"].([]any)
	acct := accounts[0].(map[string]any)
	if len(accounts) != 1 || acct["organizationRuleMode"] != "NoneAllowed" || acct["organizationRuleModeSource"].(map[string]any)["sourceType"] != "Direct" {
		t.Fatalf("accounts: %v", accounts)
	}
	ou := map[string]any{"organizationalUnitId": "ou-ab12-cdefgh34"}
	cborOK(t, ts, coaAPI, "PutOrganizationEnrollmentConfiguration", map[string]any{"target": ou})
	if code, _ := cborFail(t, ts, coaAPI, "PutOrganizationEnrollmentConfiguration", map[string]any{"target": map[string]any{"organizationalUnitId": "nope"}}, http.StatusBadRequest); code != "InvalidParameterValueException" {
		t.Fatalf("bad OU: %s", code)
	}
	if out := cborOK(t, ts, coaAPI, "ListOrganizationEnrollmentConfigurations", map[string]any{"targetType": "OrganizationalUnit"}); len(out["organizationEnrollmentConfigurations"].([]any)) != 1 {
		t.Fatalf("org configs: %v", out)
	}
	if out := cborOK(t, ts, coaAPI, "ListOrganizationalUnits", map[string]any{}); out["organizationalUnits"].([]any)[0].(map[string]any)["organizationRuleModeSource"].(map[string]any)["sourceType"] != "Direct" {
		t.Fatalf("OUs: %v", out)
	}
	cborOK(t, ts, coaAPI, "DeleteOrganizationEnrollmentConfiguration", map[string]any{"target": ou, "configurationTypes": []any{"OrganizationRuleMode"}})
	if code, _ := cborFail(t, ts, coaAPI, "DeleteOrganizationEnrollmentConfiguration", map[string]any{"target": ou, "configurationTypes": []any{"OrganizationRuleMode"}}, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("second delete: %s", code)
	}
}
