package server

import (
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Firewall domain lists (custom and AWS managed) and firewall rules.

const (
	r53grMaxDomainsPerList = 10000
	r53grMaxDomainsTotal   = 100000
	r53grMaxDomainsPerCall = 1000
	r53grMaxImportBytes    = 1 << 20
	r53grMaxBatch          = 100
)

// r53grManagedLists is the AWS Managed DNS Lists catalog.
var r53grManagedLists = []map[string]any{
	{"id": "mdl-threat-aggregate", "name": "AWSManagedDomainsAggregateThreatList", "managedListType": "THREAT", "description": "Domains associated with multiple DNS threat categories."},
	{"id": "mdl-threat-malware", "name": "AWSManagedDomainsMalwareDomainList", "managedListType": "THREAT", "description": "Domains associated with sending malware or hosting malicious content."},
	{"id": "mdl-threat-botnet", "name": "AWSManagedDomainsBotnetCommandandControl", "managedListType": "THREAT", "description": "Domains associated with controlling networks of computers infected with malware."},
	{"id": "mdl-threat-guardduty", "name": "AWSManagedDomainsAmazonGuardDutyThreatList", "managedListType": "THREAT", "description": "Domains associated with DNS security threats identified by Amazon GuardDuty."},
	{"id": "mdl-content-gambling", "name": "AWSManagedDomainsContentGambling", "managedListType": "CONTENT", "description": "Domains that host gambling content."},
	{"id": "mdl-content-adult", "name": "AWSManagedDomainsContentAdult", "managedListType": "CONTENT", "description": "Domains that host adult content."},
	{"id": "mdl-content-social", "name": "AWSManagedDomainsContentSocialMedia", "managedListType": "CONTENT", "description": "Domains of social media services."},
}

func r53grManagedList(id string) map[string]any {
	for _, m := range r53grManagedLists {
		if m["id"] == id {
			return m
		}
	}
	return nil
}

func (s *Server) r53grGetManagedList(in map[string]any) (map[string]any, *lcoreErr) {
	id := lcoreStr(in, "managedFirewallDomainListId")
	if m := r53grManagedList(id); m != nil {
		return m, nil
	}
	return nil, r53grNotFound("managed-firewall-domain-list", id)
}

func (s *Server) r53grListManagedLists(in map[string]any) (map[string]any, *lcoreErr) {
	typ := lcoreStr(in, "managedFirewallDomainListType")
	if typ != "THREAT" && typ != "CONTENT" {
		return nil, r53grValidation("managedFirewallDomainListType must be THREAT or CONTENT")
	}
	items := []any{}
	for _, m := range r53grManagedLists {
		if m["managedListType"] == typ {
			items = append(items, m)
		}
	}
	return r53grPage(in, items, "managedFirewallDomainLists")
}

// ---- domain lists ----

func (s *Server) r53grCreateDomainList(in map[string]any) (map[string]any, *lcoreErr) {
	tags, e := r53grTags(nil, lcoreObj(in, "tags"))
	if e != nil {
		return nil, e
	}
	st := s.r53gr
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	if rec := st.byTokenLocked(r53grKindDomainList, lcoreStr(in, "clientToken")); rec != nil {
		return rec.render(), nil
	}
	gr, e := st.liveLocked(r53grKindResolver, lcoreStr(in, "globalResolverId"))
	if e != nil {
		return nil, e
	}
	name := lcoreStr(in, "name")
	if st.nameTakenLocked(r53grKindDomainList, gr.id, name, "") {
		return nil, r53grConflict(r53grKindDomainList, name, "global resolver %s already has a domain list named %s", gr.id, name)
	}
	out := r53grPick(in, "name", "description")
	out["globalResolverId"], out["domainCount"] = gr.id, 0
	rec, e := st.newRecLocked(r53grKindDomainList, gr.id, lcoreStr(in, "clientToken"), out, tags, now)
	if e != nil {
		return nil, e
	}
	return rec.render(), nil
}

func (s *Server) r53grGetDomainList(in map[string]any) (map[string]any, *lcoreErr) {
	return s.r53grGet(r53grKindDomainList, lcoreStr(in, "firewallDomainListId"))
}

func (s *Server) r53grDeleteDomainList(in map[string]any) (map[string]any, *lcoreErr) {
	return s.r53grDelete(r53grKindDomainList, lcoreStr(in, "firewallDomainListId"), func(st *r53grStore, rec *r53grRec) *lcoreErr {
		for _, rule := range st.childrenLocked(r53grKindRule, "") {
			if rule.out["firewallDomainListId"] == rec.id && rule.status != "DELETING" {
				return r53grConflict(r53grKindDomainList, rec.id, "firewall rule %s uses domain list %s", rule.id, rec.id)
			}
		}
		return nil
	})
}

func (s *Server) r53grListDomainLists(in map[string]any) (map[string]any, *lcoreErr) {
	gr := lcoreStr(in, "globalResolverId")
	if gr != "" {
		if _, e := s.r53grGet(r53grKindResolver, gr); e != nil {
			return nil, e
		}
	}
	return s.r53grList(in, r53grKindDomainList, gr, "firewallDomainLists", "")
}

func (s *Server) r53grListDomains(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.r53gr
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(time.Now())
	rec, e := st.getLocked(r53grKindDomainList, lcoreStr(in, "firewallDomainListId"))
	if e != nil {
		return nil, e
	}
	return r53grPage(in, r53grAnyStrings(rec.domains), "domains")
}

// r53grCheckDomains validates and lower-cases domains, dropping duplicates.
func r53grCheckDomains(raw []string) ([]string, *lcoreErr) {
	out := make([]string, 0, len(raw))
	seen := map[string]bool{}
	for _, d := range raw {
		norm, ok := r53rFirewallDomain(d)
		if !ok {
			return nil, r53grValidation("%q is not a valid domain name", d)
		}
		if !seen[norm] {
			seen[norm] = true
			out = append(out, norm)
		}
	}
	return out, nil
}

// setDomainsLocked replaces a list's domains, re-checking both caps.
func (st *r53grStore) setDomainsLocked(rec *r53grRec, domains []string, message string, now time.Time) *lcoreErr {
	if len(domains) > r53grMaxDomainsPerList {
		return &lcoreErr{status: http.StatusPaymentRequired, code: "ServiceQuotaExceededException", msg: fmt.Sprintf("a domain list may hold at most %d domains", r53grMaxDomainsPerList), resType: r53grKindDomainList, resID: rec.id}
	}
	if st.total-len(rec.domains)+len(domains) > r53grMaxDomainsTotal {
		return &lcoreErr{status: http.StatusPaymentRequired, code: "ServiceQuotaExceededException", msg: fmt.Sprintf("domain lists may hold at most %d domains in all", r53grMaxDomainsTotal), resType: r53grKindDomainList, resID: rec.id}
	}
	st.total += len(domains) - len(rec.domains)
	rec.domains = domains
	rec.out = rec.update(map[string]any{"domainCount": len(domains), "statusMessage": message})
	rec.updated = now
	rec.transit("UPDATING", "OPERATIONAL", now.Add(st.delay))
	return nil
}

func (s *Server) r53grUpdateDomains(in map[string]any) (map[string]any, *lcoreErr) {
	raw := lcoreStrings(lcoreList(in, "domains"))
	if len(raw) > r53grMaxDomainsPerCall {
		return nil, r53grValidation("at most %d domains may be sent per request", r53grMaxDomainsPerCall)
	}
	domains, e := r53grCheckDomains(raw)
	if e != nil {
		return nil, e
	}
	op := lcoreStr(in, "operation")
	if op != "ADD" && op != "REMOVE" && op != "REPLACE" {
		return nil, r53grValidation("operation must be ADD, REMOVE or REPLACE")
	}
	st := s.r53gr
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	rec, e := st.liveLocked(r53grKindDomainList, lcoreStr(in, "firewallDomainListId"))
	if e != nil {
		return nil, e
	}
	var next []string
	switch op {
	case "REPLACE":
		next = domains
	case "ADD":
		next, _ = r53grCheckDomains(append(append([]string(nil), rec.domains...), domains...))
	case "REMOVE":
		for _, d := range rec.domains {
			if !containsString(domains, d) {
				next = append(next, d)
			}
		}
	}
	if e := st.setDomainsLocked(rec, next, fmt.Sprintf("%s of %d domains applied", op, len(domains)), now); e != nil {
		return nil, e
	}
	return rec.render(), nil
}

// r53grImportDomains replaces a list's domains with those in a Stackyard S3
// object, read with the caller's and the service principal's S3 access.
func (s *Server) r53grImportDomains(in map[string]any) (map[string]any, *lcoreErr) {
	if lcoreStr(in, "operation") != "REPLACE" {
		return nil, r53grValidation("operation must be REPLACE")
	}
	fileURL := lcoreStr(in, "domainFileUrl")
	bucket, key, ok := r53grS3Location(fileURL)
	if !ok {
		return nil, r53grValidation("domainFileUrl must be an s3://bucket/key or https S3 URL")
	}
	if _, e := s.r53grGet(r53grKindDomainList, lcoreStr(in, "firewallDomainListId")); e != nil {
		return nil, e
	}
	// S3 is read with this store's lock released.
	if !s.authorizeServiceS3As(s3CallerIn(in), r53grPrincipal, bucket, key, "s3:GetObject") {
		return nil, r53grDenied("access denied reading s3://%s/%s", bucket, key)
	}
	obj, err := s.s3.GetObject(bucket, key)
	if err != nil {
		return nil, r53grValidation("domainFileUrl s3://%s/%s is not readable: %v", bucket, key, err)
	}
	if len(obj.Body) > r53grMaxImportBytes {
		return nil, r53grValidation("the domain file may be at most %d bytes", r53grMaxImportBytes)
	}
	var lines []string
	for _, line := range strings.Split(string(obj.Body), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			if len(lines) >= r53grMaxDomainsPerList {
				return nil, r53grValidation("the domain file may list at most %d domains", r53grMaxDomainsPerList)
			}
			lines = append(lines, line)
		}
	}
	domains, e := r53grCheckDomains(lines)
	if e != nil {
		return nil, e
	}
	st := s.r53gr
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	rec, e := st.liveLocked(r53grKindDomainList, lcoreStr(in, "firewallDomainListId"))
	if e != nil {
		return nil, e
	}
	if e := st.setDomainsLocked(rec, domains, fmt.Sprintf("Imported %d domains from s3://%s/%s", len(domains), bucket, key), now); e != nil {
		return nil, e
	}
	return rec.render(), nil
}

// ---- firewall rules ----

var r53grRuleFields = []string{
	"action", "blockOverrideDnsType", "blockOverrideDomain", "blockOverrideTtl", "blockResponse",
	"confidenceThreshold", "description", "dnsAdvancedProtection", "name", "priority",
}

// r53grCheckRule checks a complete rule's action and match settings.
func r53grCheckRule(r map[string]any) *lcoreErr {
	action, response := lcoreStr(r, "action"), lcoreStr(r, "blockResponse")
	override := r["blockOverrideDnsType"] != nil || r["blockOverrideDomain"] != nil || r["blockOverrideTtl"] != nil
	switch {
	case action == "BLOCK" && response == "":
		return r53grValidation("action BLOCK needs a blockResponse")
	case action != "BLOCK" && (response != "" || override):
		return r53grValidation("blockResponse and blockOverride settings apply only to action BLOCK")
	case response == "OVERRIDE" && (r["blockOverrideDnsType"] == nil || r["blockOverrideDomain"] == nil || r["blockOverrideTtl"] == nil):
		return r53grValidation("blockResponse OVERRIDE needs blockOverrideDnsType, blockOverrideDomain and blockOverrideTtl")
	case response != "OVERRIDE" && override:
		return r53grValidation("blockOverride settings apply only to blockResponse OVERRIDE")
	}
	list, protection := lcoreStr(r, "firewallDomainListId"), lcoreStr(r, "dnsAdvancedProtection")
	if (list == "") == (protection == "") {
		return r53grValidation("a rule matches either a firewallDomainListId or a dnsAdvancedProtection, not both or neither")
	}
	if (protection != "") != (r["confidenceThreshold"] != nil) {
		return r53grValidation("confidenceThreshold goes with dnsAdvancedProtection, and only with it")
	}
	return nil
}

// createRuleLocked creates one rule (or returns the one its token made).
func (st *r53grStore) createRuleLocked(in map[string]any, now time.Time) (*r53grRec, *lcoreErr) {
	token := lcoreStr(in, "clientToken")
	if rec := st.byTokenLocked(r53grKindRule, token); rec != nil {
		return rec, nil
	}
	view, e := st.liveLocked(r53grKindView, lcoreStr(in, "dnsViewId"))
	if e != nil {
		return nil, e
	}
	out := r53grPick(in, r53grRuleFields...)
	out["dnsViewId"] = view.id
	if q := lcoreStr(in, "qType"); q != "" {
		out["queryType"] = q
	}
	if list := lcoreStr(in, "firewallDomainListId"); list != "" {
		out["firewallDomainListId"] = list
		if m := r53grManagedList(list); m != nil {
			out["managedDomainListName"] = m["name"]
		} else if dl, e := st.liveLocked(r53grKindDomainList, list); e != nil {
			return nil, e
		} else if dl.parent != view.parent {
			return nil, r53grValidation("domain list %s belongs to another global resolver", list)
		}
	}
	if e := r53grCheckRule(out); e != nil {
		return nil, e
	}
	rules := st.childrenLocked(r53grKindRule, view.id)
	if _, ok := out["priority"]; !ok {
		top := 0.0
		for _, r := range rules {
			if p, _ := r.out["priority"].(float64); p > top {
				top = p
			}
		}
		if top >= 10000 {
			return nil, r53grValidation("no free priority is left in DNS view %s; give one", view.id)
		}
		out["priority"] = top + 1
	}
	name := lcoreStr(in, "name")
	for _, r := range rules {
		if r.status == "DELETING" {
			continue
		}
		if r.out["priority"] == out["priority"] {
			return nil, r53grConflict(r53grKindRule, r.id, "rule %s already has priority %v in DNS view %s", r.id, out["priority"], view.id)
		}
		if r.out["name"] == name {
			return nil, r53grConflict(r53grKindRule, r.id, "DNS view %s already has a rule named %s", view.id, name)
		}
	}
	if token == "" {
		token = lwebUUID()
	}
	return st.newRecLocked(r53grKindRule, view.id, token, out, nil, now)
}

// updateRuleLocked applies changes to one rule and re-checks it.
func (st *r53grStore) updateRuleLocked(in map[string]any, now time.Time) (*r53grRec, *lcoreErr) {
	rec, e := st.liveLocked(r53grKindRule, lcoreStr(in, "firewallRuleId"))
	if e != nil {
		return nil, e
	}
	next := rec.update(r53grPick(in, r53grRuleFields...))
	// Leaving BLOCK or OVERRIDE drops stored settings that only apply there;
	// settings sent in this request are kept so the check can refuse them.
	drop := func(keys ...string) {
		for _, k := range keys {
			if _, sent := in[k]; !sent {
				delete(next, k)
			}
		}
	}
	if next["action"] != "BLOCK" {
		drop("blockResponse")
	}
	if next["blockResponse"] != "OVERRIDE" {
		drop("blockOverrideDnsType", "blockOverrideDomain", "blockOverrideTtl")
	}
	if e := r53grCheckRule(next); e != nil {
		return nil, e
	}
	for _, r := range st.childrenLocked(r53grKindRule, rec.parent) {
		if r.id == rec.id || r.status == "DELETING" {
			continue
		}
		if r.out["priority"] == next["priority"] {
			return nil, r53grConflict(r53grKindRule, r.id, "rule %s already has priority %v", r.id, next["priority"])
		}
		if r.out["name"] == next["name"] {
			return nil, r53grConflict(r53grKindRule, r.id, "DNS view %s already has a rule named %v", rec.parent, next["name"])
		}
	}
	rec.out = next
	rec.updated = now
	rec.transit("UPDATING", "OPERATIONAL", now.Add(st.delay))
	return rec, nil
}

func (st *r53grStore) deleteRuleLocked(id string, now time.Time) (*r53grRec, *lcoreErr) {
	rec, e := st.getLocked(r53grKindRule, id)
	if e != nil {
		return nil, e
	}
	if rec.status != "DELETING" {
		rec.updated = now
		rec.transit("DELETING", "", now.Add(st.delay))
	}
	return rec, nil
}

// r53grRuleCall runs one rule change under the store lock.
func (s *Server) r53grRuleCall(fn func(st *r53grStore, now time.Time) (*r53grRec, *lcoreErr)) (map[string]any, *lcoreErr) {
	st := s.r53gr
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	rec, e := fn(st, now)
	if e != nil {
		return nil, e
	}
	return rec.render(), nil
}

func (s *Server) r53grCreateRule(in map[string]any) (map[string]any, *lcoreErr) {
	return s.r53grRuleCall(func(st *r53grStore, now time.Time) (*r53grRec, *lcoreErr) { return st.createRuleLocked(in, now) })
}

func (s *Server) r53grUpdateRule(in map[string]any) (map[string]any, *lcoreErr) {
	return s.r53grRuleCall(func(st *r53grStore, now time.Time) (*r53grRec, *lcoreErr) { return st.updateRuleLocked(in, now) })
}

func (s *Server) r53grDeleteRule(in map[string]any) (map[string]any, *lcoreErr) {
	return s.r53grRuleCall(func(st *r53grStore, now time.Time) (*r53grRec, *lcoreErr) {
		return st.deleteRuleLocked(lcoreStr(in, "firewallRuleId"), now)
	})
}

func (s *Server) r53grGetRule(in map[string]any) (map[string]any, *lcoreErr) {
	return s.r53grGet(r53grKindRule, lcoreStr(in, "firewallRuleId"))
}

func (s *Server) r53grListRules(in map[string]any) (map[string]any, *lcoreErr) {
	view := lcoreStr(in, "dnsViewId")
	if _, e := s.r53grGet(r53grKindView, view); e != nil {
		return nil, e
	}
	return s.r53grList(in, r53grKindRule, view, "firewallRules", "FirewallRulesItem")
}

// r53grBatch runs fn on each item under one lock and reports each outcome.
func (s *Server) r53grBatch(in map[string]any, fn func(st *r53grStore, item map[string]any, now time.Time) (*r53grRec, *lcoreErr), shape func(rec *r53grRec, item map[string]any) map[string]any) (map[string]any, *lcoreErr) {
	items := lcoreList(in, "firewallRules")
	if len(items) == 0 || len(items) > r53grMaxBatch {
		return nil, r53grValidation("firewallRules must list 1 to %d rules", r53grMaxBatch)
	}
	st := s.r53gr
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	successes, failures := []any{}, []any{}
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		rec, e := fn(st, item, now)
		if e != nil {
			failures = append(failures, map[string]any{"firewallRule": shape(nil, item), "code": e.status, "message": e.msg})
			continue
		}
		successes = append(successes, map[string]any{"firewallRule": shape(rec, item), "code": http.StatusOK})
	}
	return map[string]any{"successes": successes, "failures": failures}, nil
}

// r53grBatchShape renders a rule, or echoes the request item for a failure.
func r53grBatchShape(rec *r53grRec, item map[string]any) map[string]any {
	if rec != nil {
		return rec.render()
	}
	out := r53grPick(item, append(r53grRuleFields, "clientToken", "dnsViewId", "firewallDomainListId", "firewallRuleId")...)
	if id, ok := item["firewallRuleId"]; ok {
		out["id"] = id
	}
	if q, ok := item["qType"]; ok {
		out["queryType"] = q
	}
	return out
}

func (s *Server) r53grBatchCreateRules(in map[string]any) (map[string]any, *lcoreErr) {
	return s.r53grBatch(in, func(st *r53grStore, item map[string]any, now time.Time) (*r53grRec, *lcoreErr) {
		return st.createRuleLocked(item, now)
	}, r53grBatchShape)
}

func (s *Server) r53grBatchUpdateRules(in map[string]any) (map[string]any, *lcoreErr) {
	return s.r53grBatch(in, func(st *r53grStore, item map[string]any, now time.Time) (*r53grRec, *lcoreErr) {
		return st.updateRuleLocked(item, now)
	}, r53grBatchShape)
}

func (s *Server) r53grBatchDeleteRules(in map[string]any) (map[string]any, *lcoreErr) {
	return s.r53grBatch(in, func(st *r53grStore, item map[string]any, now time.Time) (*r53grRec, *lcoreErr) {
		return st.deleteRuleLocked(lcoreStr(item, "firewallRuleId"), now)
	}, r53grBatchShape)
}
