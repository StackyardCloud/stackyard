package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

var nsmTestWafRule = map[string]any{"Name": "g", "Capacity": 10, "Rules": []any{map[string]any{"Name": "r", "Priority": 0}}}

func TestNetworkSecurityManagerStage1VersionsAndSnapshots(t *testing.T) {
	_, ts := newCtmTestServer(t)
	rule := nsmOK(t, ts, http.MethodPost, "/rules", map[string]any{"ruleName": "waf", "firewallType": "WAF", "ruleType": "INSPECTION",
		"ruleDescription": "one", "configuration": nsmTestWafRule, "tags": map[string]any{"team": "a"}}, http.StatusCreated)
	id, arn := rule["ruleId"].(string), rule["ruleArn"].(string)
	if rule["status"] != "ACTIVE" || rule["version"] != "1" || rule["hasPublishedVersion"] != true {
		t.Fatalf("rule: %v", rule)
	}
	if out := nsmFail(t, ts, http.MethodPost, "/rules", map[string]any{"ruleName": "waf", "firewallType": "WAF", "ruleType": "INSPECTION",
		"configuration": nsmTestWafRule}, http.StatusConflict); out["resourceId"] != id {
		t.Fatalf("duplicate name: %v", out)
	}
	if out := nsmFail(t, ts, http.MethodPost, "/rules", map[string]any{"ruleName": "bad", "firewallType": "WAF", "ruleType": "INSPECTION",
		"configuration": map[string]any{"Name": "x"}}, http.StatusBadRequest); out["__code"] != "ValidationException" {
		t.Fatalf("rule group without Rules: %v", out)
	}

	snap := nsmOK(t, ts, http.MethodPost, "/rules/"+id+"/snapshots", map[string]any{"tags": map[string]any{"snap": "1"}}, http.StatusCreated)
	if snap["isSnapshot"] != true || snap["ruleArn"] != arn+":1" {
		t.Fatalf("snapshot: %v", snap)
	}
	nsmFail(t, ts, http.MethodPost, "/rules/"+id+"/snapshots", map[string]any{}, http.StatusConflict)

	// A stale updateToken is refused; a draft keeps the published version.
	nsmFail(t, ts, http.MethodPatch, "/rules/"+id, map[string]any{"updateToken": nsmUUID(), "isPublished": true}, http.StatusConflict)
	draft := nsmOK(t, ts, http.MethodPatch, "/rules/"+id, map[string]any{"updateToken": rule["updateToken"], "isPublished": false, "ruleDescription": "two"}, http.StatusOK)
	if draft["status"] != "DRAFT" || draft["version"] != "2" || draft["hasPublishedVersion"] != true {
		t.Fatalf("draft: %v", draft)
	}
	if got := nsmOK(t, ts, http.MethodGet, "/rules/"+url.PathEscape(arn+":DRAFT"), nil, http.StatusOK); got["ruleDescription"] != "two" {
		t.Fatalf("draft read: %v", got)
	}
	pub := nsmOK(t, ts, http.MethodPatch, "/rules/"+id, map[string]any{"updateToken": draft["updateToken"], "isPublished": true, "ruleDescription": "three"}, http.StatusOK)
	if pub["status"] != "ACTIVE" || pub["version"] != "2" {
		t.Fatalf("publish: %v", pub)
	}

	// The snapshot is an immutable copy of version 1.
	old := nsmOK(t, ts, http.MethodGet, "/rules/"+url.PathEscape(arn+":1"), nil, http.StatusOK)
	if old["ruleDescription"] != "one" || old["version"] != "1" || old["isSnapshot"] != true || old["updateToken"] != nil {
		t.Fatalf("snapshot read: %v", old)
	}
	nsmFail(t, ts, http.MethodPatch, "/rules/"+url.PathEscape(arn+":1"), map[string]any{"updateToken": pub["updateToken"], "isPublished": true}, http.StatusBadRequest)
	snaps := nsmOK(t, ts, http.MethodGet, "/rules/"+id+"/snapshots", nil, http.StatusOK)["snapshots"].([]any)
	if len(snaps) != 1 {
		t.Fatalf("snapshots: %v", snaps)
	}
	tags := nsmOK(t, ts, http.MethodGet, "/tags/"+url.PathEscape(arn+":1"), nil, http.StatusOK)["tags"].(map[string]any)
	if tags["snap"] != "1" {
		t.Fatalf("snapshot tags: %v", tags)
	}
	nsmOK(t, ts, http.MethodPost, "/tags/"+url.PathEscape(arn), map[string]any{"tags": map[string]any{"env": "x"}}, http.StatusNoContent)
	nsmOK(t, ts, http.MethodDelete, "/tags/"+url.PathEscape(arn)+"?tagKeys=team", nil, http.StatusNoContent)
	if tags := nsmOK(t, ts, http.MethodGet, "/tags/"+url.PathEscape(arn), nil, http.StatusOK)["tags"].(map[string]any); tags["env"] != "x" || tags["team"] != nil {
		t.Fatalf("tags: %v", tags)
	}

	// A template refers to the rule: the rule can't be deleted.
	tpl := nsmOK(t, ts, http.MethodPost, "/templates", map[string]any{"templateName": "t", "firewallType": "WAF",
		"associatedRuleList": []any{map[string]any{"ruleIdentifier": arn}}}, http.StatusCreated)
	if out := nsmFail(t, ts, http.MethodDelete, "/rules/"+id, nil, http.StatusConflict); out["resourceType"] != "Rule" {
		t.Fatalf("delete referenced rule: %v", out)
	}
	assoc := nsmOK(t, ts, http.MethodGet, "/resource-associations?resourceIdentifier="+url.QueryEscape(arn), nil, http.StatusOK)["resourceAssociations"].([]any)
	if len(assoc) != 1 || assoc[0].(map[string]any)["arn"] != tpl["templateArn"] {
		t.Fatalf("associations: %v", assoc)
	}
	nsmFail(t, ts, http.MethodPost, "/templates", map[string]any{"templateName": "t2", "firewallType": "IGW_FIREWALL",
		"associatedRuleList": []any{map[string]any{"ruleIdentifier": id}}}, http.StatusBadRequest)
	nsmOK(t, ts, http.MethodDelete, "/templates/"+tpl["templateId"].(string), nil, http.StatusNoContent)
	nsmOK(t, ts, http.MethodDelete, "/rules/"+id, nil, http.StatusNoContent)
	nsmFail(t, ts, http.MethodGet, "/tags/"+url.PathEscape(arn), nil, http.StatusNotFound)
}

func TestNetworkSecurityManagerStage1DeploymentAppliesToNetworkFirewall(t *testing.T) {
	srv, ts := newCtmTestServer(t)
	vpc := nsmEC2Arn("vpc", srv.ec2.DescribeVpcs(nil)[0].ID)
	nsmFail(t, ts, http.MethodPost, "/scopes", map[string]any{"scopeName": "bad", "scopeConfiguration": map[string]any{"resourceScopes": map[string]any{
		"AWS::EC2::VPC": map[string]any{"include": map[string]any{"explicitArns": []any{nsmEC2Arn("vpc", "vpc-00000000")}}}}}}, http.StatusBadRequest)
	scope := nsmOK(t, ts, http.MethodPost, "/scopes", map[string]any{"scopeName": "vpcs", "scopeConfiguration": map[string]any{"resourceScopes": map[string]any{
		"AWS::EC2::VPC": map[string]any{"include": map[string]any{"explicitArns": []any{vpc}}}}}}, http.StatusCreated)
	rule := nsmOK(t, ts, http.MethodPost, "/rules", map[string]any{"ruleName": "ssh", "firewallType": "IGW_FIREWALL", "ruleType": "INSPECTION",
		"configuration": map[string]any{"RulesString": "drop tcp any any -> any 22 (sid:1;)"}}, http.StatusCreated)
	igw := map[string]any{"remediationEnabled": true, "resourcesCleanUp": true, "igwFirewallConfig": map[string]any{"defaultSubnetConnectivity": "flexible"}}
	nsmFail(t, ts, http.MethodPost, "/policies", map[string]any{"policyName": "p", "priority": 1, "firewallType": "IGW_FIREWALL",
		"policyConfiguration": map[string]any{"remediationEnabled": true, "resourcesCleanUp": false, "igwFirewallConfig": igw["igwFirewallConfig"]}}, http.StatusBadRequest)
	pol := nsmOK(t, ts, http.MethodPost, "/policies", map[string]any{"policyName": "p", "priority": 1, "firewallType": "IGW_FIREWALL",
		"associatedTemplateAndRuleList": []any{map[string]any{"ruleIdentifier": rule["ruleId"]}}, "policyConfiguration": igw}, http.StatusCreated)
	low := nsmOK(t, ts, http.MethodPost, "/policies", map[string]any{"policyName": "p2", "priority": 9, "firewallType": "IGW_FIREWALL",
		"policyConfiguration": igw}, http.StatusCreated)

	draft := nsmOK(t, ts, http.MethodPost, "/deployments", map[string]any{"deploymentName": "d", "isPublished": false,
		"deploymentConfiguration": map[string]any{"enableCrossAccountVisibility": false},
		"associatedPolicyList":    []any{map[string]any{"policyIdentifier": pol["policyArn"]}},
		"associatedScopeList":     []any{map[string]any{"scopeIdentifier": scope["scopeId"]}}}, http.StatusCreated)
	did := draft["deploymentId"].(string)
	cov := draft["deploymentCoverage"].([]any)[0].(map[string]any)
	if draft["status"] != "DRAFT" || cov["inScopeResourceTypes"].([]any)[0] != "AWS::EC2::VPC" {
		t.Fatalf("draft deployment: %v", draft)
	}
	fwArn := networkFirewallPolicyARN("nsm-" + did + "-" + pol["policyId"].(string))
	if srv.networkfirewall.nsmExisting([]string{fwArn})[fwArn] {
		t.Fatal("a draft deployment was applied")
	}
	pub := nsmOK(t, ts, http.MethodPatch, "/deployments/"+did, map[string]any{"updateToken": draft["updateToken"], "isPublished": true}, http.StatusOK)
	if pub["status"] != "ACTIVE" {
		t.Fatalf("published deployment: %v", pub)
	}
	groupArn := networkFirewallRuleGroupARN("nsm-" + did + "-" + rule["ruleId"].(string))
	if got := srv.networkfirewall.nsmExisting([]string{fwArn, groupArn}); !got[fwArn] || !got[groupArn] {
		t.Fatalf("network firewall resources: %v", got)
	}
	sync := nsmOK(t, ts, http.MethodGet, "/resource-sync-statuses?deploymentIdentifier="+did, nil, http.StatusOK)["resourceSynchronizationStatuses"].([]any)
	if len(sync) != 1 || sync[0].(map[string]any)["synchronizationStatus"] != "IN_SYNC" || sync[0].(map[string]any)["resourceArn"] != vpc {
		t.Fatalf("sync: %v", sync)
	}
	// Deleting the firewall policy out of band leaves the VPC out of sync.
	srv.networkfirewall.Handle("DeleteFirewallPolicy", map[string]any{"FirewallPolicyArn": fwArn})
	agg := nsmOK(t, ts, http.MethodGet, "/aggregate-sync-statuses?synchronizationStatus=OUT_OF_SYNC", nil, http.StatusOK)["resourceSynchronizationStatuses"].([]any)
	if len(agg) != 1 || agg[0].(map[string]any)["deploymentArn"] != nil {
		t.Fatalf("aggregate: %v", agg)
	}

	// A second deployment with a lower-priority policy is superseded.
	nsmOK(t, ts, http.MethodPost, "/deployments", map[string]any{"deploymentName": "d2",
		"deploymentConfiguration": map[string]any{"enableCrossAccountVisibility": false},
		"associatedPolicyList":    []any{map[string]any{"policyIdentifier": low["policyId"]}},
		"associatedScopeList":     []any{map[string]any{"scopeIdentifier": scope["scopeId"]}}}, http.StatusCreated)
	rows := nsmOK(t, ts, http.MethodGet, "/resource-coverage/protected-resources?resourceArn="+url.QueryEscape(vpc), nil, http.StatusOK)["resourceCoverages"].([]any)
	if len(rows) != 2 || rows[0].(map[string]any)["coverageStatus"] != "IN_EFFECT" || rows[1].(map[string]any)["coverageStatus"] != "SUPERSEDED" {
		t.Fatalf("coverage: %v", rows)
	}
	ents := nsmOK(t, ts, http.MethodGet, "/resource-coverage/entities?entityArn="+url.QueryEscape(pol["policyArn"].(string)), nil, http.StatusOK)["resourceCoverages"].([]any)
	if len(ents) != 1 || ents[0].(map[string]any)["firewallType"] != "IGW_FIREWALL" {
		t.Fatalf("entity coverage: %v", ents)
	}
	nsmFail(t, ts, http.MethodDelete, "/policies/"+pol["policyId"].(string), nil, http.StatusConflict)
	nsmOK(t, ts, http.MethodDelete, "/deployments/"+did, nil, http.StatusNoContent)
	if got := srv.networkfirewall.nsmExisting([]string{groupArn}); got[groupArn] {
		t.Fatal("deleting the deployment left its rule group behind")
	}
}

func TestNetworkSecurityManagerStage1SyncTransitions(t *testing.T) {
	srv, ts := newCtmTestServer(t)
	srv.networkSecurityManager.delay = 60 * time.Millisecond
	scope := nsmOK(t, ts, http.MethodPost, "/scopes", map[string]any{"scopeName": "all", "scopeConfiguration": map[string]any{"resourceScopes": map[string]any{
		"AWS::EC2::VPC": map[string]any{"includeAll": true}}}}, http.StatusCreated)
	pol := nsmOK(t, ts, http.MethodPost, "/policies", map[string]any{"policyName": "p", "priority": 1, "firewallType": "IGW_FIREWALL",
		"policyConfiguration": map[string]any{"remediationEnabled": true, "resourcesCleanUp": true, "igwFirewallConfig": map[string]any{"defaultSubnetConnectivity": "bidirectional"}}}, http.StatusCreated)
	dep := nsmOK(t, ts, http.MethodPost, "/deployments", map[string]any{"deploymentName": "d", "deploymentConfiguration": map[string]any{"enableCrossAccountVisibility": true},
		"associatedPolicyList": []any{map[string]any{"policyIdentifier": pol["policyId"]}},
		"associatedScopeList":  []any{map[string]any{"scopeIdentifier": scope["scopeId"]}}}, http.StatusCreated)
	path := "/resource-sync-statuses?deploymentIdentifier=" + dep["deploymentId"].(string)
	first := nsmOK(t, ts, http.MethodGet, path, nil, http.StatusOK)["resourceSynchronizationStatuses"].([]any)
	if len(first) == 0 || first[0].(map[string]any)["synchronizationStatus"] != "OUT_OF_SYNC" {
		t.Fatalf("just applied: %v", first)
	}
	time.Sleep(120 * time.Millisecond)
	later := nsmOK(t, ts, http.MethodGet, path, nil, http.StatusOK)["resourceSynchronizationStatuses"].([]any)
	if later[0].(map[string]any)["synchronizationStatus"] != "IN_SYNC" {
		t.Fatalf("settled: %v", later)
	}
}

func TestNetworkSecurityManagerStage1AdminsAndGenerate(t *testing.T) {
	_, ts := newCtmTestServer(t)
	put := nsmOK(t, ts, http.MethodPut, "/admin-account", map[string]any{"accountId": "111122223333", "priority": 2,
		"adminScope": map[string]any{"scopeFilter": map[string]any{"includeOnly": map[string]any{"accounts": []any{"444455556666"}}}}}, http.StatusOK)
	sel := put["adminAccountDetails"].(map[string]any)["adminScope"].(map[string]any)["scopeFilter"].(map[string]any)["includeOnly"].(map[string]any)
	if sel["accounts"].([]any)[0].(map[string]any)["accountId"] != "444455556666" {
		t.Fatalf("admin scope: %v", put)
	}
	nsmFail(t, ts, http.MethodPut, "/admin-account", map[string]any{"accountId": "111122223333", "priority": 2,
		"adminScope": map[string]any{"scopeFilter": map[string]any{"includeAll": map[string]any{}, "excludeOnly": map[string]any{}}}}, http.StatusBadRequest)
	if list := nsmOK(t, ts, http.MethodGet, "/admin-accounts", nil, http.StatusOK)["adminAccounts"].([]any); len(list) != 1 {
		t.Fatalf("admins: %v", list)
	}
	nsmOK(t, ts, http.MethodDelete, "/admin-account/111122223333", nil, http.StatusNoContent)
	nsmFail(t, ts, http.MethodGet, "/admin-account/111122223333", nil, http.StatusNotFound)

	gen := nsmOK(t, ts, http.MethodPost, "/GenerateRuleConfiguration", map[string]any{"prompt": "Block SQL injection and limit to 500 requests per IP",
		"ruleFirewallType": "WAF", "ruleType": "INSPECTION"}, http.StatusOK)
	var cfg map[string]any
	if err := json.Unmarshal([]byte(gen["configuration"].(string)), &cfg); err != nil {
		t.Fatal(err)
	}
	rules := cfg["Rules"].([]any)
	if len(rules) != 2 || !strings.Contains(gen["configuration"].(string), `"Limit":500`) {
		t.Fatalf("generated: %v", cfg)
	}
	merged := nsmOK(t, ts, http.MethodPost, "/GenerateRuleConfiguration", map[string]any{"prompt": "block xss", "ruleFirewallType": "WAF",
		"ruleType": "INSPECTION", "currentConfiguration": gen["configuration"]}, http.StatusOK)
	var mergedCfg map[string]any
	if err := json.Unmarshal([]byte(merged["configuration"].(string)), &mergedCfg); err != nil || len(mergedCfg["Rules"].([]any)) != 3 {
		t.Fatalf("merged: %v %v", merged, err)
	}
	nsmFail(t, ts, http.MethodPost, "/GenerateRuleConfiguration", map[string]any{"prompt": "x", "ruleFirewallType": "WAF", "ruleType": "CONFIGURATION"}, http.StatusBadRequest)
	ports := nsmOK(t, ts, http.MethodPost, "/GenerateRuleConfiguration", map[string]any{"prompt": "drop port 22 and port 3389",
		"ruleFirewallType": "IGW_FIREWALL", "ruleType": "INSPECTION"}, http.StatusOK)
	if !strings.Contains(ports["configuration"].(string), "any 3389") {
		t.Fatalf("suricata: %v", ports)
	}
}
