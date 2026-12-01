package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func r53grNewResolver(t *testing.T, ts *httptest.Server, name string) map[string]any {
	t.Helper()
	return r53grOK(t, ts, "POST", "/global-resolver", `{"name":"`+name+`","regions":["us-east-1","us-west-2"],"tags":{"team":"dns"}}`)
}

func r53grNewView(t *testing.T, ts *httptest.Server, gr, name string) map[string]any {
	t.Helper()
	return r53grOK(t, ts, "POST", "/dns-views/"+gr, `{"name":"`+name+`"}`)
}

func TestRoute53GlobalResolverStage1Lifecycle(t *testing.T) {
	srv, ts := newR53grTestServer(t, 50*time.Millisecond)
	gr := r53grNewResolver(t, ts, "main")
	id, _ := gr["id"].(string)
	if gr["status"] != "CREATING" || gr["clientToken"] == nil || len(gr["ipv4Addresses"].([]any)) != 2 {
		t.Fatalf("CreateGlobalResolver: %v", gr)
	}
	if code := r53grFail(t, ts, "POST", "/global-resolver", `{"name":"main","regions":["us-east-1"]}`, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("duplicate name: %s", code)
	}
	if code := r53grFail(t, ts, "POST", "/global-resolver", `{"name":"x","regions":[]}`, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("no regions: %s", code)
	}
	time.Sleep(80 * time.Millisecond)
	if got := r53grOK(t, ts, "GET", "/global-resolver/"+id, ""); got["status"] != "OPERATIONAL" {
		t.Fatalf("settled resolver: %v", got)
	}
	// Idempotent create by clientToken.
	a := r53grOK(t, ts, "POST", "/global-resolver", `{"name":"tok","regions":["us-east-1"],"clientToken":"t-1"}`)
	b := r53grOK(t, ts, "POST", "/global-resolver", `{"name":"tok2","regions":["us-east-1"],"clientToken":"t-1"}`)
	if a["id"] != b["id"] {
		t.Fatalf("clientToken: %v vs %v", a["id"], b["id"])
	}

	// DNS view: enable/disable transitions.
	view := r53grNewView(t, ts, id, "corp")
	vid, _ := view["id"].(string)
	if view["dnssecValidation"] != "ENABLED" || view["globalResolverId"] != id {
		t.Fatalf("CreateDNSView: %v", view)
	}
	r53grFail(t, ts, "PATCH", "/dns-views/"+vid+"/enable", "", http.StatusConflict)
	if out := r53grOK(t, ts, "PATCH", "/dns-views/"+vid+"/disable", ""); out["status"] != "DISABLING" {
		t.Fatalf("DisableDNSView: %v", out)
	}
	r53grFail(t, ts, "PATCH", "/dns-views/"+vid+"/disable", "", http.StatusConflict)
	time.Sleep(80 * time.Millisecond)
	if out := r53grOK(t, ts, "GET", "/dns-views/"+vid, ""); out["status"] != "DISABLED" {
		t.Fatalf("disabled view: %v", out)
	}
	if out := r53grOK(t, ts, "PATCH", "/dns-views/"+vid+"/enable", ""); out["status"] != "ENABLING" {
		t.Fatalf("EnableDNSView: %v", out)
	}
	if out := r53grOK(t, ts, "GET", "/dns-views/resolver/"+id+"?max_results=1", ""); len(out["dnsViews"].([]any)) != 1 {
		t.Fatalf("ListDNSViews: %v", out)
	}
	if out := r53grOK(t, ts, "GET", "/shared-dns-views", ""); len(out["dnsViews"].([]any)) != 0 {
		t.Fatalf("ListSharedDNSViews: %v", out)
	}

	// Tags.
	arn, _ := gr["arn"].(string)
	r53grOK(t, ts, "POST", "/tag-resource", `{"resourceArn":"`+arn+`","tags":{"env":"dev"}}`)
	r53grOK(t, ts, "POST", "/untag-resource", `{"resourceArn":"`+arn+`","tagKeys":["team"]}`)
	if tags := r53grOK(t, ts, "POST", "/get-all-tags", `{"resourceArn":"`+arn+`"}`)["tags"].(map[string]any); tags["env"] != "dev" || tags["team"] != nil {
		t.Fatalf("tags: %v", tags)
	}
	r53grFail(t, ts, "POST", "/tag-resource", `{"resourceArn":"`+arn+`","tags":{"aws:x":"y"}}`, http.StatusBadRequest)
	r53grFail(t, ts, "POST", "/get-all-tags", `{"resourceArn":"arn:aws:route53globalresolver::1:dns-view/none"}`, http.StatusNotFound)

	// Deleting the resolver removes its views once it settles.
	if out := r53grOK(t, ts, "DELETE", "/global-resolver/"+id, ""); out["status"] != "DELETING" {
		t.Fatalf("DeleteGlobalResolver: %v", out)
	}
	r53grFail(t, ts, "POST", "/dns-views/"+id, `{"name":"late"}`, http.StatusConflict)
	time.Sleep(80 * time.Millisecond)
	r53grFail(t, ts, "GET", "/global-resolver/"+id, "", http.StatusNotFound)
	r53grFail(t, ts, "GET", "/dns-views/"+vid, "", http.StatusNotFound)
	srv.r53gr.mu.Lock()
	defer srv.r53gr.mu.Unlock()
	if srv.r53gr.arns[arn] != "" {
		t.Fatalf("deleted resolver's ARN is still indexed")
	}
}

func TestRoute53GlobalResolverStage1FirewallAndImport(t *testing.T) {
	srv, ts := newR53grTestServer(t, 0)
	gr, _ := r53grNewResolver(t, ts, "fw")["id"].(string)
	vid, _ := r53grNewView(t, ts, gr, "v")["id"].(string)
	list := r53grOK(t, ts, "POST", "/firewall-domain-lists/"+gr, `{"name":"bad"}`)
	lid, _ := list["id"].(string)
	r53grOK(t, ts, "PATCH", "/firewall-domain-lists/"+lid+"/domains", `{"operation":"ADD","domains":["Evil.example.com","evil.example.com","*.bad.example"]}`)
	if out := r53grOK(t, ts, "GET", "/firewall-domain-lists/"+lid, ""); out["domainCount"] != float64(2) {
		t.Fatalf("domain count after ADD: %v", out)
	}
	r53grFail(t, ts, "PATCH", "/firewall-domain-lists/"+lid+"/domains", `{"operation":"ADD","domains":["not a domain"]}`, http.StatusBadRequest)
	r53grFail(t, ts, "PATCH", "/firewall-domain-lists/"+lid+"/domains", `{"operation":"MERGE","domains":["a.example"]}`, http.StatusBadRequest)

	// Import from Stackyard S3: REPLACE only, bucket readable by the caller.
	if _, err := srv.s3.CreateBucket("r53gr-lists"); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.s3.PutObject("r53gr-lists", "list.txt", "text/plain", []byte("# comment\na.example\nb.example\n\na.example\n"), nil, "", ""); err != nil {
		t.Fatal(err)
	}
	if out := r53grOK(t, ts, "PATCH", "/firewall-domain-lists/"+lid+"/domains/s3_file_url", `{"operation":"REPLACE","domainFileUrl":"s3://r53gr-lists/list.txt"}`); out["status"] != "UPDATING" && out["status"] != "OPERATIONAL" {
		t.Fatalf("ImportFirewallDomains: %v", out)
	}
	if out := r53grOK(t, ts, "GET", "/firewall-domain-lists/"+lid+"/domains", ""); fmt.Sprint(out["domains"]) != "[a.example. b.example.]" && fmt.Sprint(out["domains"]) != "[a.example b.example]" {
		t.Fatalf("imported domains: %v", out)
	}
	r53grFail(t, ts, "PATCH", "/firewall-domain-lists/"+lid+"/domains/s3_file_url", `{"operation":"ADD","domainFileUrl":"s3://r53gr-lists/list.txt"}`, http.StatusBadRequest)
	r53grFail(t, ts, "PATCH", "/firewall-domain-lists/"+lid+"/domains/s3_file_url", `{"operation":"REPLACE","domainFileUrl":"s3://r53gr-lists/missing.txt"}`, http.StatusBadRequest)
	big := strings.Repeat("x.example\n", r53grMaxImportBytes/10+1)
	if _, err := srv.s3.PutObject("r53gr-lists", "big.txt", "text/plain", []byte(big), nil, "", ""); err != nil {
		t.Fatal(err)
	}
	r53grFail(t, ts, "PATCH", "/firewall-domain-lists/"+lid+"/domains/s3_file_url", `{"operation":"REPLACE","domainFileUrl":"s3://r53gr-lists/big.txt"}`, http.StatusBadRequest)
	// A bucket policy denying the service principal refuses the import.
	policy := `{"Statement":[{"Effect":"Deny","Principal":{"Service":"route53globalresolver.amazonaws.com"},"Action":"s3:GetObject","Resource":"arn:aws:s3:::r53gr-lists/*"}]}`
	if err := srv.s3.SetBucketPolicy("r53gr-lists", policy); err != nil {
		t.Fatal(err)
	}
	if code := r53grFail(t, ts, "PATCH", "/firewall-domain-lists/"+lid+"/domains/s3_file_url", `{"operation":"REPLACE","domainFileUrl":"s3://r53gr-lists/list.txt"}`, http.StatusForbidden); code != "AccessDeniedException" {
		t.Fatalf("denied import: %s", code)
	}

	// Rules: BLOCK needs a response; OVERRIDE needs its settings.
	r53grFail(t, ts, "POST", "/firewall-rules", `{"name":"r","action":"BLOCK","dnsViewId":"`+vid+`","firewallDomainListId":"`+lid+`"}`, http.StatusBadRequest)
	r53grFail(t, ts, "POST", "/firewall-rules", `{"name":"r","action":"BLOCK","blockResponse":"OVERRIDE","dnsViewId":"`+vid+`","firewallDomainListId":"`+lid+`"}`, http.StatusBadRequest)
	r53grFail(t, ts, "POST", "/firewall-rules", `{"name":"r","action":"ALLOW","dnsViewId":"`+vid+`"}`, http.StatusBadRequest)
	rule := r53grOK(t, ts, "POST", "/firewall-rules", `{"name":"r","action":"BLOCK","blockResponse":"NXDOMAIN","dnsViewId":"`+vid+`","firewallDomainListId":"`+lid+`","priority":10,"qType":"A"}`)
	rid, _ := rule["id"].(string)
	if rule["queryType"] != "A" || rule["priority"] != float64(10) {
		t.Fatalf("CreateFirewallRule: %v", rule)
	}
	r53grFail(t, ts, "POST", "/firewall-rules", `{"name":"r2","action":"ALERT","dnsViewId":"`+vid+`","firewallDomainListId":"`+lid+`","priority":10}`, http.StatusConflict)
	managed := r53grOK(t, ts, "POST", "/firewall-rules", `{"name":"m","action":"ALERT","dnsViewId":"`+vid+`","firewallDomainListId":"mdl-threat-malware"}`)
	if managed["priority"] != float64(11) {
		t.Fatalf("default priority: %v", managed)
	}
	// Moving off BLOCK clears the block settings.
	if out := r53grOK(t, ts, "PATCH", "/firewall-rules/"+rid, `{"clientToken":"u1","action":"ALLOW"}`); out["action"] != "ALLOW" || out["blockResponse"] != nil {
		t.Fatalf("UpdateFirewallRule: %v", out)
	}
	if code := r53grFail(t, ts, "DELETE", "/firewall-domain-lists/"+lid, "", http.StatusConflict); code != "ConflictException" {
		t.Fatalf("delete list in use: %s", code)
	}
	// Batch calls report each item.
	batch := r53grOK(t, ts, "POST", "/firewall-rules/batch-create", `{"firewallRules":[
		{"name":"b1","action":"ALLOW","clientToken":"b1","dnsViewId":"`+vid+`","dnsAdvancedProtection":"DGA","confidenceThreshold":"HIGH"},
		{"name":"b2","action":"ALLOW","clientToken":"b2","dnsViewId":"dv-none","firewallDomainListId":"`+lid+`"}]}`)
	if len(batch["successes"].([]any)) != 1 || len(batch["failures"].([]any)) != 1 {
		t.Fatalf("BatchCreateFirewallRule: %v", batch)
	}
	if f := batch["failures"].([]any)[0].(map[string]any); f["code"] != float64(404) {
		t.Fatalf("batch failure: %v", f)
	}
	upd := r53grOK(t, ts, "POST", "/firewall-rules/batch-update", `{"firewallRules":[{"firewallRuleId":"`+rid+`","description":"d"},{"firewallRuleId":"nope"}]}`)
	if len(upd["successes"].([]any)) != 1 || len(upd["failures"].([]any)) != 1 {
		t.Fatalf("BatchUpdateFirewallRule: %v", upd)
	}
	del := r53grOK(t, ts, "POST", "/firewall-rules/batch-delete", `{"firewallRules":[{"firewallRuleId":"`+rid+`"}]}`)
	if len(del["successes"].([]any)) != 1 {
		t.Fatalf("BatchDeleteFirewallRule: %v", del)
	}
	if out := r53grOK(t, ts, "GET", "/firewall-rules?dnsview_id="+vid+"&action=ALERT", ""); len(out["firewallRules"].([]any)) != 1 {
		t.Fatalf("ListFirewallRules filter: %v", out)
	}
	r53grFail(t, ts, "GET", "/firewall-rules?dnsview_id="+vid+"&colour=red", "", http.StatusBadRequest)
	r53grFail(t, ts, "GET", "/firewall-rules?dnsview_id="+vid+"&next_token=zz", "", http.StatusBadRequest)
	if out := r53grOK(t, ts, "GET", "/list-managed-firewall-domain-lists/THREAT", ""); len(out["managedFirewallDomainLists"].([]any)) == 0 {
		t.Fatalf("ListManagedFirewallDomainLists: %v", out)
	}
	r53grFail(t, ts, "GET", "/list-managed-firewall-domain-lists/OTHER", "", http.StatusBadRequest)
	r53grFail(t, ts, "GET", "/managed-firewall-domain-lists/none", "", http.StatusNotFound)
	if code := r53grFail(t, ts, "POST", "/firewall-rules/batch-create", `{"firewallRules":[]}`, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("empty batch: %s", code)
	}
}

func TestRoute53GlobalResolverStage1AccessAndZones(t *testing.T) {
	srv, ts := newR53grTestServer(t, 0)
	gr := r53grNewResolver(t, ts, "acc")
	grID, _ := gr["id"].(string)
	view := r53grNewView(t, ts, grID, "v")
	vid, _ := view["id"].(string)

	// Access tokens: the secret is returned only at creation.
	tok := r53grOK(t, ts, "POST", "/tokens/"+vid, `{"name":"ci","clientToken":"c1"}`)
	value, _ := tok["value"].(string)
	tid, _ := tok["id"].(string)
	if len(value) < 32 {
		t.Fatalf("CreateAccessToken: %v", tok)
	}
	other := r53grOK(t, ts, "POST", "/tokens/"+vid, `{"name":"ci2"}`)
	if other["value"] == value {
		t.Fatal("token values repeat")
	}
	got := r53grOK(t, ts, "GET", "/tokens/"+tid, "")
	list := r53grOK(t, ts, "GET", "/tokens/dns-view/"+vid, "")
	for _, out := range []map[string]any{got, list} {
		if raw := fmt.Sprint(out); strings.Contains(raw, value) {
			t.Fatalf("token secret leaked: %v", out)
		}
	}
	if got["globalResolverId"] != grID || got["value"] != "" {
		t.Fatalf("GetAccessToken: %v", got)
	}
	r53grFail(t, ts, "POST", "/tokens/"+vid, `{"clientToken":"c1"}`, http.StatusConflict)
	r53grFail(t, ts, "POST", "/tokens/"+vid, `{"expiresAt":"2001-01-01T00:00:00Z"}`, http.StatusBadRequest)
	if out := r53grOK(t, ts, "PATCH", "/tokens/"+tid, `{"name":"renamed"}`); out["name"] != "renamed" {
		t.Fatalf("UpdateAccessToken: %v", out)
	}
	if out := r53grOK(t, ts, "DELETE", "/tokens/"+tid, ""); out["status"] != "DELETING" || out["deletedAt"] == nil {
		t.Fatalf("DeleteAccessToken: %v", out)
	}

	// Access sources: CIDR family must match the type.
	src := r53grOK(t, ts, "POST", "/access-sources", `{"dnsViewId":"`+vid+`","protocol":"DOH","cidr":"10.0.0.0/16"}`)
	if src["ipAddressType"] != "IPV4" {
		t.Fatalf("CreateAccessSource: %v", src)
	}
	r53grFail(t, ts, "POST", "/access-sources", `{"dnsViewId":"`+vid+`","protocol":"DOH","cidr":"10.0.0.0/16","ipAddressType":"IPV6"}`, http.StatusBadRequest)
	r53grFail(t, ts, "POST", "/access-sources", `{"dnsViewId":"`+vid+`","protocol":"DOH","cidr":"nope"}`, http.StatusBadRequest)
	r53grFail(t, ts, "POST", "/access-sources", `{"dnsViewId":"`+vid+`","protocol":"DOH"}`, http.StatusBadRequest)
	sid, _ := src["id"].(string)
	if out := r53grOK(t, ts, "PATCH", "/access-sources/"+sid, `{"cidr":"2001:db8::/32"}`); out["ipAddressType"] != "IPV6" {
		t.Fatalf("UpdateAccessSource: %v", out)
	}
	if out := r53grOK(t, ts, "GET", "/access-sources?protocol=DOH", ""); len(out["accessSources"].([]any)) != 1 {
		t.Fatalf("ListAccessSources filter: %v", out)
	}
	if out := r53grOK(t, ts, "GET", "/access-sources?protocol=DOT", ""); len(out["accessSources"].([]any)) != 0 {
		t.Fatalf("ListAccessSources filter DOT: %v", out)
	}

	// Core network endpoints reference Network Manager core networks.
	r53grFail(t, ts, "POST", "/core-network-endpoints", `{"globalResolverId":"`+grID+`","coreNetworkArn":"arn:aws:networkmanager::123456789012:core-network/core-network-none","ipAddresses":[{"ipv4Address":"10.1.1.1","dnsLabel":"a","regionScope":"ALL"}]}`, http.StatusNotFound)
	core := r53grTestCoreNetwork(t, srv)
	ep := r53grOK(t, ts, "POST", "/core-network-endpoints", `{"globalResolverId":"`+grID+`","coreNetworkArn":"`+core+`","ipAddresses":[{"ipv4Address":"10.1.1.1","dnsLabel":"a","regionScope":"REGIONAL","regions":["us-west-2"]}]}`)
	epID, _ := ep["id"].(string)
	ips := ep["ipAddresses"].([]any)
	if len(ips) != 1 || !strings.HasPrefix(fmt.Sprint(ips[0].(map[string]any)["dnsName"]), "a.") {
		t.Fatalf("CreateCoreNetworkEndpoint: %v", ep)
	}
	r53grFail(t, ts, "POST", "/core-network-endpoints", `{"globalResolverId":"`+grID+`","coreNetworkArn":"`+core+`","ipAddresses":[{"ipv4Address":"10.1.1.2","dnsLabel":"a","regionScope":"REGIONAL","regions":["eu-west-1"]}]}`, http.StatusBadRequest)
	upd := r53grOK(t, ts, "PATCH", "/core-network-endpoints/"+epID, `{"updateIpAddresses":[{"operation":"ADD","ipv6Address":"2001:db8::1","dnsLabel":"b","regionScope":"ALL"},{"operation":"UPDATE","ipv4Address":"10.1.1.1","regionScope":"ALL"}]}`)
	if len(upd["ipAddresses"].([]any)) != 2 {
		t.Fatalf("UpdateCoreNetworkEndpoint: %v", upd)
	}
	r53grFail(t, ts, "PATCH", "/core-network-endpoints/"+epID, `{"updateIpAddresses":[{"operation":"REMOVE","ipv4Address":"10.9.9.9"}]}`, http.StatusBadRequest)
	src2 := r53grOK(t, ts, "POST", "/access-sources", `{"dnsViewId":"`+vid+`","protocol":"DO53","coreNetworkEndpointId":"`+epID+`","segment":"prod"}`)
	if src2["ipAddressType"] != "NONE" {
		t.Fatalf("access source on endpoint: %v", src2)
	}
	r53grFail(t, ts, "POST", "/access-sources", `{"dnsViewId":"`+vid+`","protocol":"DO53","coreNetworkEndpointId":"`+epID+`","segment":"nope"}`, http.StatusBadRequest)
	r53grFail(t, ts, "DELETE", "/core-network-endpoints/"+epID, "", http.StatusConflict)

	// Hosted zone associations validate the zone against Route 53.
	viewArn, _ := view["arn"].(string)
	r53grFail(t, ts, "POST", "/hosted-zone-associations/ZNOPE", `{"name":"z","resourceArn":"`+viewArn+`"}`, http.StatusNotFound)
	zone, _ := srv.route53.CreateZoneForDomain("corp.example")
	assoc := r53grOK(t, ts, "POST", "/hosted-zone-associations/"+zone, `{"name":"z","resourceArn":"`+viewArn+`"}`)
	if assoc["hostedZoneName"] != "corp.example." {
		t.Fatalf("AssociateHostedZone: %v", assoc)
	}
	r53grFail(t, ts, "POST", "/hosted-zone-associations/"+zone, `{"name":"z","resourceArn":"`+viewArn+`"}`, http.StatusConflict)
	if out := r53grOK(t, ts, "GET", "/hosted-zone-associations?resourceArn="+url.QueryEscape(viewArn), ""); len(out["hostedZoneAssociations"].([]any)) != 1 {
		t.Fatalf("ListHostedZoneAssociations: %v", out)
	}
	out := r53grOK(t, ts, "DELETE", "/hosted-zone-associations/hosted-zone/"+zone+"/resource-arn/"+url.PathEscape(viewArn), "")
	if out["status"] != "DELETING" {
		t.Fatalf("DisassociateHostedZone: %v", out)
	}
	r53grFail(t, ts, "DELETE", "/hosted-zone-associations/hosted-zone/"+zone+"/resource-arn/"+viewArn, "", http.StatusNotFound)
}

// r53grTestCoreNetwork creates a core network with a LIVE policy that has a
// "prod" segment, directly in the Network Manager store.
func r53grTestCoreNetwork(t *testing.T, srv *Server) string {
	t.Helper()
	nm := srv.networkManager
	nm.mu.Lock()
	defer nm.mu.Unlock()
	gn, err := nmCreateGlobalNetwork(nm, map[string]any{})
	if err != nil {
		t.Fatalf("global network: %v", err)
	}
	gnID, _ := gn["GlobalNetwork"].(map[string]any)["GlobalNetworkId"].(string)
	policy := `{"version":"2021.12","core-network-configuration":{"asn-ranges":["64512-65534"],"edge-locations":[{"location":"us-west-2"}]},"segments":[{"name":"prod"}]}`
	core, err := nmCreateCoreNetwork(nm, map[string]any{"GlobalNetworkId": gnID, "PolicyDocument": policy})
	if err != nil {
		t.Fatalf("core network: %v", err)
	}
	rec := core["CoreNetwork"].(map[string]any)
	id, _ := rec["CoreNetworkId"].(string)
	for _, p := range nm.policies[id] {
		p.alias = "LIVE"
	}
	arn, _ := rec["CoreNetworkArn"].(string)
	return arn
}
