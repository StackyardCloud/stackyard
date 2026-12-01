package server

import (
	"encoding/json"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Network Security Manager administrator accounts, tags and
// GenerateRuleConfiguration, which builds a configuration deterministically
// from keywords in the prompt (SQL injection, XSS, rate limits, ports,
// domains, block/allow), merged into currentConfiguration when one is given.

func (a *nsmAdmin) details() map[string]any {
	out := map[string]any{"adminAccount": a.accountID, "priority": a.priority, "status": "ONBOARDED"}
	if a.scope != nil {
		out["adminScope"] = a.scope
	}
	return out
}

// nsmAdminScope turns an AdminScopeInput into the AdminScope output shape.
func nsmAdminScope(in map[string]any) (map[string]any, *ctmErr) {
	if in == nil {
		return nil, nil
	}
	out := map[string]any{}
	if fts := ctmObj(in, "firewallTypeScope"); fts != nil {
		out["firewallTypeScope"] = ctmCloneMap(fts)
	}
	if sf := ctmObj(in, "scopeFilter"); sf != nil {
		member, n := ctmUnionMember(sf)
		if n != 1 {
			return nil, nsmValidation("adminScope.scopeFilter sets exactly one of includeAll, includeOnly or excludeOnly")
		}
		if member == "includeAll" {
			out["scopeFilter"] = map[string]any{"includeAll": map[string]any{}}
		} else {
			sel := ctmObj(sf, member)
			accounts, ous := []any{}, []any{}
			for _, id := range c9Strings(sel, "accounts") {
				accounts = append(accounts, map[string]any{"accountId": id})
			}
			for _, id := range c9Strings(sel, "organizationalUnits") {
				ous = append(ous, map[string]any{"ouId": id})
			}
			out["scopeFilter"] = map[string]any{member: map[string]any{"accounts": accounts, "organizationalUnits": ous}}
		}
	}
	return out, nil
}

func (s *Server) nsmPutAdminAccount(in map[string]any) (map[string]any, *ctmErr) {
	scope, err := nsmAdminScope(ctmObj(in, "adminScope"))
	if err != nil {
		return nil, err
	}
	st := s.networkSecurityManager
	st.mu.Lock()
	defer st.mu.Unlock()
	id := ctmStr(in, "accountId")
	if st.admins[id] == nil && len(st.admins) >= nsmMaxAdmins {
		return nil, nsmQuota("AdminAccount", "at most %d administrator accounts", nsmMaxAdmins)
	}
	prio, _ := ctmInt(in, "priority")
	a := &nsmAdmin{accountID: id, priority: prio, scope: scope}
	st.admins[id] = a
	return map[string]any{"adminAccountDetails": a.details()}, nil
}

func (s *Server) nsmGetAdminAccount(in map[string]any) (map[string]any, *ctmErr) {
	st := s.networkSecurityManager
	st.mu.Lock()
	defer st.mu.Unlock()
	id := ctmStr(in, "accountId")
	a := st.admins[id]
	if a == nil {
		return nil, nsmNotFound("AdminAccount", id)
	}
	return map[string]any{"adminAccountDetails": a.details()}, nil
}

func (s *Server) nsmListAdminAccounts(in map[string]any) (map[string]any, *ctmErr) {
	st := s.networkSecurityManager
	st.mu.Lock()
	defer st.mu.Unlock()
	ids := make([]string, 0, len(st.admins))
	for id := range st.admins {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		a, b := st.admins[ids[i]], st.admins[ids[j]]
		return a.priority < b.priority || (a.priority == b.priority && a.accountID < b.accountID)
	})
	start, end, next, err := ctmPage(in, len(ids), nsmValidation)
	if err != nil {
		return nil, err
	}
	items := []any{}
	for _, id := range ids[start:end] {
		items = append(items, map[string]any{"accountId": id, "priority": st.admins[id].priority})
	}
	return map[string]any{"adminAccounts": items, "nextToken": next}, nil
}

func (s *Server) nsmDeleteAdminAccount(in map[string]any) (map[string]any, *ctmErr) {
	st := s.networkSecurityManager
	st.mu.Lock()
	defer st.mu.Unlock()
	id := ctmStr(in, "accountId")
	if st.admins[id] == nil {
		return nil, nsmValidation("account %s is not an administrator account", id)
	}
	delete(st.admins, id)
	return map[string]any{}, nil
}

// ---- tags ----

// taggable resolves an entity ARN (or snapshot ARN) that can carry tags.
func (st *nsmStore) taggable(arn string) (string, *ctmErr) {
	k, e, q := st.kindOfArn(arn)
	if e == nil || q == "DRAFT" {
		return "", nsmNotFound("Resource", arn)
	}
	if q == "" {
		return k.arn(e.id), nil
	}
	for _, v := range e.snapshots {
		if strconv.Itoa(v.version) == q {
			return arn, nil
		}
	}
	return "", nsmNotFound("Resource", arn)
}

func (s *Server) nsmTagResource(in map[string]any) (map[string]any, *ctmErr) {
	st := s.networkSecurityManager
	st.mu.Lock()
	defer st.mu.Unlock()
	arn, err := st.taggable(ctmStr(in, "resourceArn"))
	if err != nil {
		return nil, err
	}
	next := map[string]string{}
	for k, v := range st.tags[arn] {
		next[k] = v
	}
	for k, v := range ctmObj(in, "tags") {
		if strings.HasPrefix(strings.ToLower(k), "aws:") {
			return nil, nsmValidation("tag keys can't start with aws:")
		}
		next[k], _ = v.(string)
	}
	if len(next) > nsmMaxTags {
		return nil, nsmValidation("a resource has at most %d tags", nsmMaxTags)
	}
	st.tags[arn] = next
	return map[string]any{}, nil
}

func (s *Server) nsmUntagResource(in map[string]any) (map[string]any, *ctmErr) {
	st := s.networkSecurityManager
	st.mu.Lock()
	defer st.mu.Unlock()
	arn, err := st.taggable(ctmStr(in, "resourceArn"))
	if err != nil {
		return nil, err
	}
	next := map[string]string{}
	for k, v := range st.tags[arn] {
		next[k] = v
	}
	for _, k := range c9Strings(in, "tagKeys") {
		delete(next, k)
	}
	st.tags[arn] = next
	return map[string]any{}, nil
}

func (s *Server) nsmListTags(in map[string]any) (map[string]any, *ctmErr) {
	st := s.networkSecurityManager
	st.mu.Lock()
	defer st.mu.Unlock()
	arn, err := st.taggable(ctmStr(in, "resourceArn"))
	if err != nil {
		return nil, err
	}
	tags := map[string]any{}
	for k, v := range st.tags[arn] {
		tags[k] = v
	}
	return map[string]any{"tags": tags}, nil
}

// ---- GenerateRuleConfiguration ----

var (
	nsmRateRe   = regexp.MustCompile(`(?i)(\d{2,9})\s*(requests|req|per)`)
	nsmPortRe   = regexp.MustCompile(`(?i)port\s+(\d{1,5})`)
	nsmDomainRe = regexp.MustCompile(`\b([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,}\b`)
	nsmSlugRe   = regexp.MustCompile(`[^A-Za-z0-9-]+`)
)

func nsmSlug(prompt string) string {
	words := strings.Fields(prompt)
	slug := nsmSlugRe.ReplaceAllString(strings.Join(words[:min(len(words), 4)], "-"), "")
	if slug == "" {
		slug = "generated"
	}
	return ctmClip(slug, 64)
}

func nsmWafStatement(name string, priority int, stmt map[string]any, block bool) map[string]any {
	action := map[string]any{"Count": map[string]any{}}
	if block {
		action = map[string]any{"Block": map[string]any{}}
	}
	return map[string]any{"Name": name, "Priority": priority, "Statement": stmt, "Action": action,
		"VisibilityConfig": map[string]any{"SampledRequestsEnabled": true, "CloudWatchMetricsEnabled": true, "MetricName": name}}
}

// nsmGenerate returns the configuration the prompt describes and a summary.
func nsmGenerate(prompt, fw, ruleType, dataType string) (map[string]any, string) {
	p := strings.ToLower(prompt)
	block := !strings.Contains(p, "count") && !strings.Contains(p, "monitor")
	slug := nsmSlug(prompt)
	switch fw + "/" + ruleType {
	case "WAF/INSPECTION":
		field := map[string]any{"Body": map[string]any{}}
		xform := []any{map[string]any{"Priority": 0, "Type": "URL_DECODE"}}
		var rules []any
		if strings.Contains(p, "sql") {
			rules = append(rules, nsmWafStatement("SQLInjection", len(rules), map[string]any{"SqliMatchStatement": map[string]any{"FieldToMatch": field, "TextTransformations": xform}}, block))
		}
		if strings.Contains(p, "xss") || strings.Contains(p, "cross-site") || strings.Contains(p, "script") {
			rules = append(rules, nsmWafStatement("CrossSiteScripting", len(rules), map[string]any{"XssMatchStatement": map[string]any{"FieldToMatch": field, "TextTransformations": xform}}, block))
		}
		if strings.Contains(p, "rate") || strings.Contains(p, "requests") {
			limit := 1000
			if m := nsmRateRe.FindStringSubmatch(prompt); m != nil {
				if n, err := strconv.ParseInt(m[1], 10, 32); err == nil && n >= 10 {
					limit = int(n)
				}
			}
			rules = append(rules, nsmWafStatement("RateLimit", len(rules), map[string]any{"RateBasedStatement": map[string]any{"Limit": limit, "AggregateKeyType": "IP"}}, true))
		}
		if len(rules) == 0 {
			rules = append(rules, nsmWafStatement("AdminPath", 0, map[string]any{"ByteMatchStatement": map[string]any{
				"SearchString": "/admin", "FieldToMatch": map[string]any{"UriPath": map[string]any{}}, "PositionalConstraint": "STARTS_WITH", "TextTransformations": xform,
			}}, block))
		}
		return map[string]any{"Name": slug, "Capacity": 50 * len(rules), "Rules": rules,
			"VisibilityConfig": map[string]any{"SampledRequestsEnabled": true, "CloudWatchMetricsEnabled": true, "MetricName": slug},
		}, "AWS WAF rule group with " + strconv.Itoa(len(rules)) + " rule(s) generated from the prompt."
	case "WAF/CONFIGURATION":
		switch dataType {
		case "DefaultAction":
			if block {
				return map[string]any{"DefaultAction": map[string]any{"Block": map[string]any{}}}, "Web ACL default action: block."
			}
			return map[string]any{"DefaultAction": map[string]any{"Allow": map[string]any{}}}, "Web ACL default action: allow."
		case "VisibilityConfig":
			return map[string]any{"VisibilityConfig": map[string]any{"SampledRequestsEnabled": true, "CloudWatchMetricsEnabled": true, "MetricName": slug}}, "Web ACL visibility configuration."
		case "TokenDomains":
			domains := []any{}
			for _, d := range nsmDomainRe.FindAllString(p, 10) {
				domains = append(domains, d)
			}
			return map[string]any{"TokenDomains": domains}, "Web ACL token domains found in the prompt."
		}
		return map[string]any{dataType: map[string]any{}}, "Empty " + dataType + " setting; fill in the details."
	case "IGW_FIREWALL/INSPECTION":
		action := "drop"
		if !block {
			action = "alert"
		}
		var lines []string
		for i, m := range nsmPortRe.FindAllStringSubmatch(prompt, 20) {
			lines = append(lines, action+" tcp any any -> any "+m[1]+" (msg:\""+slug+" port "+m[1]+"\"; sid:"+strconv.Itoa(1000001+i)+"; rev:1;)")
		}
		for i, d := range nsmDomainRe.FindAllString(p, 20) {
			lines = append(lines, action+" tls any any -> any any (tls.sni; content:\""+d+"\"; msg:\""+slug+" "+d+"\"; sid:"+strconv.Itoa(1000101+i)+"; rev:1;)")
		}
		if len(lines) == 0 {
			lines = append(lines, action+" tcp any any -> any 23 (msg:\""+slug+" telnet\"; sid:1000001; rev:1;)")
		}
		return map[string]any{"RulesString": strings.Join(lines, "\n")}, strconv.Itoa(len(lines)) + " Suricata rule(s) generated from the prompt."
	}
	defaults := []any{"aws:drop_established"}
	if !block {
		defaults = []any{"aws:alert_established"}
	}
	return map[string]any{"StatefulDefaultActions": defaults}, "Internet firewall stateful default actions."
}

func (s *Server) nsmGenerateRuleConfiguration(in map[string]any) (map[string]any, *ctmErr) {
	fw, rt, dt := ctmStr(in, "ruleFirewallType"), ctmStr(in, "ruleType"), ctmStr(in, "wafConfigDataType")
	if fw == "WAF" && rt == "CONFIGURATION" && dt == "" {
		return nil, nsmValidation("wafConfigDataType is required for WAF CONFIGURATION rules")
	}
	cfg, desc := nsmGenerate(ctmStr(in, "prompt"), fw, rt, dt)
	if cur := ctmStr(in, "currentConfiguration"); strings.TrimSpace(cur) != "" {
		base := map[string]any{}
		if err := json.Unmarshal([]byte(cur), &base); err != nil {
			return nil, nsmValidation("currentConfiguration is not a JSON object")
		}
		for k, v := range cfg {
			old, isList := base[k].([]any)
			add, addList := v.([]any)
			switch {
			case k == "Rules" && isList && addList:
				for i, r := range add {
					if rule, ok := r.(map[string]any); ok {
						rule["Priority"] = len(old) + i
					}
				}
				base[k] = append(old, add...)
			case k == "RulesString" && ctmStr(base, k) != "":
				base[k] = ctmStr(base, k) + "\n" + ctmStr(cfg, k)
			case k == "Capacity":
				prev, _ := ctmInt(base, k)
				added, _ := v.(int)
				base[k] = prev + added
			case (k == "Name" || k == "VisibilityConfig") && base[k] != nil:
				// keep the rule group's own identity
			default:
				base[k] = v
			}
		}
		cfg, desc = base, desc+" Merged into the current configuration."
	}
	raw, _ := json.Marshal(cfg)
	if len(raw) > 32768 {
		return nil, nsmValidation("the generated configuration exceeds 32768 bytes")
	}
	return map[string]any{"configuration": string(raw), "description": desc}, nil
}
