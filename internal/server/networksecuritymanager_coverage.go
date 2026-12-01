package server

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// Network Security Manager coverage. A published deployment's scope selects
// Stackyard EC2 VPCs, subnets and Elastic IPs (all of a type, explicit ARNs,
// or tag expressions) plus any explicit ARNs of other types. Publishing a
// deployment applies its IGW_FIREWALL policies to Network Firewall: one
// firewall policy per policy and one stateful rule group per INSPECTION rule
// (named nsm-<deployment>-<id>), created with the NSM lock released and
// removed when the deployment is deleted or re-applied. Covered VPCs report
// OUT_OF_SYNC until the store delay has passed, then IN_SYNC while the
// firewall policy exists; types Stackyard doesn't enforce report
// NOT_APPLICABLE.

var nsmSyncTypes = map[string]bool{
	"AWS::ApiGateway::Stage": true, "AWS::CloudFront::Distribution": true, "AWS::EC2::EIP": true,
	"AWS::ElasticLoadBalancingV2::LoadBalancer::application": true, "AWS::ElasticLoadBalancing::LoadBalancer": true, "AWS::EC2::VPC": true,
}

var nsmSyncRank = map[string]int{"NOT_APPLICABLE": 0, "IN_SYNC": 1, "OUT_OF_SYNC": 2}

// nsmInventory is a copy of the EC2 resources scopes can select, by type
// and ARN, with their tags.
type nsmInventory struct {
	byType map[string]map[string]map[string]string
}

func nsmEC2Arn(kind, id string) string {
	return "arn:aws:ec2:" + ctmRegion + ":" + ctmAccount + ":" + kind + "/" + id
}

// nsmInventory reads EC2; callers hold no NSM lock.
func (s *Server) nsmInventory() *nsmInventory {
	inv := &nsmInventory{byType: map[string]map[string]map[string]string{
		"AWS::EC2::VPC": {}, "AWS::EC2::Subnet": {}, "AWS::EC2::EIP": {},
	}}
	for _, v := range s.ec2.DescribeVpcs(nil) {
		inv.byType["AWS::EC2::VPC"][nsmEC2Arn("vpc", v.ID)] = v.Tags
	}
	for _, sn := range s.ec2.DescribeSubnets(nil, nil) {
		inv.byType["AWS::EC2::Subnet"][nsmEC2Arn("subnet", sn.ID)] = sn.Tags
	}
	for _, a := range s.ec2.DescribeAddresses(nil, nil, nil, nil) {
		inv.byType["AWS::EC2::EIP"][nsmEC2Arn("elastic-ip", a.AllocationID)] = a.Tags
	}
	return inv
}

func nsmMatch(expr map[string]any, tags map[string]string) bool {
	switch member, _ := ctmUnionMember(expr); member {
	case "criteria":
		want := ctmObj(ctmObj(expr, "criteria"), "tags")
		if want == nil {
			return false // albConfig: no load balancers in the inventory
		}
		for k, v := range want {
			if s, _ := v.(string); tags[k] != s {
				return false
			}
		}
		return true
	case "not":
		return !nsmMatch(ctmObj(expr, "not"), tags)
	case "and", "or":
		all := member == "and"
		for _, raw := range ctmList(expr, member) {
			sub, _ := raw.(map[string]any)
			if nsmMatch(sub, tags) != all {
				return !all
			}
		}
		return all
	}
	return false
}

// resolveScope returns the resources (ARN -> type) a scope version selects.
func (inv *nsmInventory) resolveScope(fields map[string]any) map[string]string {
	out := map[string]string{}
	for typ, raw := range ctmObj(ctmObj(fields, "scopeConfiguration"), "resourceScopes") {
		rs, _ := raw.(map[string]any)
		known := inv.byType[typ]
		selected := func(set map[string]any, arn string, tags map[string]string) bool {
			if containsString(c9Strings(set, "explicitArns"), arn) {
				return true
			}
			expr := ctmObj(set, "expression")
			return expr != nil && nsmMatch(expr, tags)
		}
		switch {
		case ctmBool(rs, "includeAll", false):
			for arn := range known {
				out[arn] = typ
			}
		case rs["include"] != nil:
			inc := ctmObj(rs, "include")
			for _, arn := range c9Strings(inc, "explicitArns") {
				if _, ok := known[arn]; ok || known == nil {
					out[arn] = typ
				}
			}
			for arn, tags := range known {
				if selected(inc, arn, tags) {
					out[arn] = typ
				}
			}
		case rs["exclude"] != nil:
			exc := ctmObj(rs, "exclude")
			for arn, tags := range known {
				if !selected(exc, arn, tags) {
					out[arn] = typ
				}
			}
		}
	}
	return out
}

// effective returns the version references resolve to: published if any.
func (e *nsmEntity) effective() *nsmVersion {
	if e.published != nil {
		return e.published
	}
	return e.current
}

func (st *nsmStore) entityByArn(k *nsmKind, arn string) *nsmEntity {
	e, _ := st.lookup(k, arn)
	return e
}

// addCoverage adds deploymentCoverage and warnings to a deployment view.
func (st *nsmStore) addCoverage(out, fields map[string]any) {
	scopeTypes := map[string]bool{}
	for _, raw := range ctmList(fields, "associatedScopeList") {
		item, _ := raw.(map[string]any)
		if sc := st.entityByArn(nsmScope, ctmStr(item, "scopeArn")); sc != nil {
			for typ := range ctmObj(ctmObj(sc.effective().fields, "scopeConfiguration"), "resourceScopes") {
				scopeTypes[typ] = true
			}
		}
	}
	coverage, warnings := []any{}, []any{}
	for _, raw := range ctmList(fields, "associatedPolicyList") {
		item, _ := raw.(map[string]any)
		arn := ctmStr(item, "policyArn")
		p := st.entityByArn(nsmPolicy, arn)
		if p == nil {
			continue
		}
		fw := ctmStr(p.effective().fields, "firewallType")
		types := []any{}
		for _, t := range nsmProtects[fw] {
			if scopeTypes[t] {
				types = append(types, t)
			}
		}
		coverage = append(coverage, map[string]any{"firewallType": fw, "policyArns": []any{arn}, "inScopeResourceTypes": types})
		if len(types) == 0 {
			warnings = append(warnings, map[string]any{"code": "NO_APPLICABLE_RESOURCES", "policyArn": arn,
				"message": fmt.Sprintf("The deployment's scope selects no resource types that %s policies protect.", fw)})
		}
	}
	out["deploymentCoverage"], out["warnings"] = coverage, warnings
}

// inspectionRules lists the ids of the INSPECTION rules a policy version
// applies, directly or through templates.
func (st *nsmStore) inspectionRules(fields map[string]any) []string {
	var ids []string
	add := func(arn string) {
		if r := st.entityByArn(nsmRule, arn); r != nil && ctmStr(r.effective().fields, "ruleType") == "INSPECTION" && !containsString(ids, r.id) {
			ids = append(ids, r.id)
		}
	}
	for _, raw := range ctmList(fields, "associatedTemplateAndRuleList") {
		item, _ := raw.(map[string]any)
		if arn := ctmStr(item, "ruleArn"); arn != "" {
			add(arn)
		}
		if t := st.entityByArn(nsmTemplate, ctmStr(item, "templateArn")); t != nil {
			for _, r := range ctmList(t.effective().fields, "associatedRuleList") {
				ref, _ := r.(map[string]any)
				add(ctmStr(ref, "ruleArn"))
			}
		}
	}
	return ids
}

// nsmApply (re)applies a published deployment to Network Firewall. The NSM
// lock is released while Network Firewall is called.
func (s *Server) nsmApply(id string) {
	st := s.networkSecurityManager
	st.mu.Lock()
	e := st.entities[nsmDeployment.key][id]
	if e == nil || e.published == nil {
		st.mu.Unlock()
		return
	}
	var policies, groups []string
	for _, raw := range ctmList(e.published.fields, "associatedPolicyList") {
		item, _ := raw.(map[string]any)
		p := st.entityByArn(nsmPolicy, ctmStr(item, "policyArn"))
		if p == nil || ctmStr(p.effective().fields, "firewallType") != "IGW_FIREWALL" {
			continue
		}
		policies = append(policies, "nsm-"+id+"-"+p.id)
		for _, rid := range st.inspectionRules(p.effective().fields) {
			groups = append(groups, "nsm-"+id+"-"+rid)
		}
	}
	old := e.applied
	st.mu.Unlock()

	s.nsmRemoveApplied(old)
	var applied []string
	for _, name := range policies {
		s.networkfirewall.Handle("CreateFirewallPolicy", map[string]any{"FirewallPolicyName": name})
		applied = append(applied, networkFirewallPolicyARN(name))
	}
	for _, name := range groups {
		s.networkfirewall.Handle("CreateRuleGroup", map[string]any{"RuleGroupName": name, "Type": "STATEFUL"})
		applied = append(applied, networkFirewallRuleGroupARN(name))
	}

	st.mu.Lock()
	if cur := st.entities[nsmDeployment.key][id]; cur == e {
		e.applied, e.appliedAt = applied, time.Now().UTC()
		applied = nil
	}
	st.mu.Unlock()
	s.nsmRemoveApplied(applied) // the deployment was deleted meanwhile
}

func (s *Server) nsmRemoveApplied(arns []string) {
	for _, arn := range arns {
		if strings.Contains(arn, ":firewall-policy/") {
			s.networkfirewall.Handle("DeleteFirewallPolicy", map[string]any{"FirewallPolicyArn": arn})
		} else {
			s.networkfirewall.Handle("DeleteRuleGroup", map[string]any{"RuleGroupArn": arn})
		}
	}
}

// nsmExisting reports which of arns exist in Network Firewall.
func (n *networkFirewallStore) nsmExisting(arns []string) map[string]bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := map[string]bool{}
	for _, arn := range arns {
		_, p := n.firewallPolicies[arn]
		_, g := n.ruleGroups[arn]
		out[arn] = p || g
	}
	return out
}

// nsmWorld is what coverage and sync reads need from other stores, gathered
// with the NSM lock released.
type nsmWorld struct {
	inv    *nsmInventory
	exists map[string]bool
}

func (s *Server) nsmWorld() *nsmWorld {
	st := s.networkSecurityManager
	st.mu.Lock()
	var arns []string
	for _, e := range st.entities[nsmDeployment.key] {
		arns = append(arns, e.applied...)
	}
	st.mu.Unlock()
	return &nsmWorld{inv: s.nsmInventory(), exists: s.networkfirewall.nsmExisting(arns)}
}

type nsmCov struct {
	resource, typ, policyArn, fw, scopeArn string
	priority                               int
	deployments                            []string
	status                                 string
}

// coverage lists (resource, policy) pairs covered by published deployments.
func (st *nsmStore) coverage(w *nsmWorld) []*nsmCov {
	byKey := map[string]*nsmCov{}
	for _, d := range ctmSorted(st.entities[nsmDeployment.key], func(e *nsmEntity) time.Time { return e.created }) {
		if d.published == nil {
			continue
		}
		var scopeArn string
		resources := map[string]string{}
		for _, raw := range ctmList(d.published.fields, "associatedScopeList") {
			item, _ := raw.(map[string]any)
			scopeArn = ctmStr(item, "scopeArn")
			if sc := st.entityByArn(nsmScope, scopeArn); sc != nil {
				resources = w.inv.resolveScope(sc.effective().fields)
			}
		}
		for _, raw := range ctmList(d.published.fields, "associatedPolicyList") {
			item, _ := raw.(map[string]any)
			parn := ctmStr(item, "policyArn")
			p := st.entityByArn(nsmPolicy, parn)
			if p == nil {
				continue
			}
			fw := ctmStr(p.effective().fields, "firewallType")
			prio, _ := ctmInt(p.effective().fields, "priority")
			for arn, typ := range resources {
				if !containsString(nsmProtects[fw], typ) {
					continue
				}
				key := arn + "|" + parn
				c := byKey[key]
				if c == nil {
					c = &nsmCov{resource: arn, typ: typ, policyArn: parn, fw: fw, scopeArn: scopeArn, priority: prio, status: "IN_EFFECT"}
					byKey[key] = c
				}
				c.deployments = append(c.deployments, nsmDeployment.arn(d.id))
			}
		}
	}
	out := make([]*nsmCov, 0, len(byKey))
	for _, c := range byKey {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].resource != out[j].resource {
			return out[i].resource < out[j].resource
		}
		return out[i].priority < out[j].priority || (out[i].priority == out[j].priority && out[i].policyArn < out[j].policyArn)
	})
	// IGW_FIREWALL applies one policy per resource: the highest priority.
	winner := map[string]bool{}
	for _, c := range out {
		if c.fw != "IGW_FIREWALL" {
			continue
		}
		if winner[c.resource] {
			c.status = "SUPERSEDED"
		}
		winner[c.resource] = true
	}
	return out
}

func (c *nsmCov) row(entityType, entityArn string, now time.Time) map[string]any {
	out := map[string]any{
		"resourceArn": c.resource, "entityType": entityType, "entityArn": entityArn, "resourceOwnerAccountId": ctmAccount,
		"resourceType": c.typ, "coverageStatus": c.status, "deploymentArns": c9AnyStrings(c.deployments), "updatedAt": ctmEpoch(now),
	}
	if entityType == "Policy" {
		out["firewallType"] = c.fw
	}
	return out
}

func (s *Server) nsmListEntityCoverages(in map[string]any) (map[string]any, *ctmErr) {
	w := s.nsmWorld()
	st := s.networkSecurityManager
	st.mu.Lock()
	defer st.mu.Unlock()
	arn := ctmStr(in, "entityArn")
	k, e, q := st.kindOfArn(arn)
	if e == nil || q != "" {
		return nil, nsmValidation("entityArn %s does not name a Network Security Manager entity (without a qualifier)", arn)
	}
	if owner := ctmStr(in, "resourceOwnerAccountId"); owner != "" && owner != ctmAccount {
		return map[string]any{"resourceCoverages": []any{}}, nil
	}
	now := time.Now().UTC()
	var rows []any
	seen := map[string]bool{}
	for _, c := range st.coverage(w) {
		match := false
		switch k {
		case nsmPolicy:
			match = c.policyArn == arn
		case nsmDeployment:
			match = containsString(c.deployments, arn)
		case nsmScope:
			match = c.scopeArn == arn
		default:
			if p := st.entityByArn(nsmPolicy, c.policyArn); p != nil {
				fields := p.effective().fields
				match = containsString(nsmRefs(fields), arn) || containsString(st.inspectionRules(fields), e.id)
			}
		}
		key := c.resource + "|" + c.fw
		if k == nsmPolicy {
			key = c.resource
		}
		if match && !seen[key] {
			seen[key] = true
			rows = append(rows, c.row(k.resType, arn, now))
		}
	}
	return nsmPageRows(in, rows, "resourceCoverages")
}

func nsmPageRows(in map[string]any, rows []any, key string) (map[string]any, *ctmErr) {
	start, end, next, err := ctmPage(in, len(rows), nsmValidation)
	if err != nil {
		return nil, err
	}
	page := []any{}
	page = append(page, rows[start:end]...)
	return map[string]any{key: page, "nextToken": next}, nil
}

func (s *Server) nsmListProtectedResourceCoverages(in map[string]any) (map[string]any, *ctmErr) {
	w := s.nsmWorld()
	st := s.networkSecurityManager
	st.mu.Lock()
	defer st.mu.Unlock()
	arn := ctmStr(in, "resourceArn")
	var rows []any
	if t := ctmStr(in, "entityType"); t == "" || t == "Policy" {
		now := time.Now().UTC()
		for _, c := range st.coverage(w) {
			if c.resource == arn {
				rows = append(rows, c.row("Policy", c.policyArn, now))
			}
		}
	}
	return nsmPageRows(in, rows, "resourceCoverages")
}

func (s *Server) nsmListResourceAssociations(in map[string]any) (map[string]any, *ctmErr) {
	w := s.nsmWorld()
	st := s.networkSecurityManager
	st.mu.Lock()
	defer st.mu.Unlock()
	arn := ctmStr(in, "resourceIdentifier")
	var rows []any
	seen := map[string]bool{}
	add := func(a, typ string) {
		if !seen[a] {
			seen[a] = true
			rows = append(rows, map[string]any{"arn": a, "resourceType": typ})
		}
	}
	if k, e, _ := st.kindOfArn(arn); k != nil {
		if e == nil {
			return nil, nsmValidation("%s does not exist", arn)
		}
		for _, r := range st.referrers(k.arn(e.id)) {
			add(ctmStr(r, "arn"), ctmStr(r, "resourceType"))
		}
		for _, ref := range nsmRefs(e.current.fields) {
			if rk, _, _ := st.kindOfArn(ref); rk != nil {
				add(ref, rk.resType)
			}
		}
	} else {
		for _, c := range st.coverage(w) {
			if c.resource == arn {
				add(c.policyArn, "Policy")
				for _, d := range c.deployments {
					add(d, "Deployment")
				}
			}
		}
	}
	return nsmPageRows(in, rows, "resourceAssociations")
}

// syncRows reports each resource a published deployment covers.
func (st *nsmStore) syncRows(w *nsmWorld, d *nsmEntity, now time.Time) []map[string]any {
	if d.published == nil || d.current.status != "ACTIVE" {
		return nil
	}
	darn := nsmDeployment.arn(d.id)
	type acc struct {
		typ, status string
		reasons     map[string]any
	}
	byRes := map[string]*acc{}
	evaluated := now
	settled := !now.Before(d.appliedAt.Add(st.delay))
	if !settled {
		evaluated = d.appliedAt
	}
	for _, c := range st.coverage(w) {
		if !containsString(c.deployments, darn) || !nsmSyncTypes[c.typ] {
			continue
		}
		a := byRes[c.resource]
		if a == nil {
			a = &acc{typ: c.typ, status: "NOT_APPLICABLE", reasons: map[string]any{}}
			byRes[c.resource] = a
		}
		status := "NOT_APPLICABLE"
		if c.fw == "IGW_FIREWALL" {
			name := "nsm-" + d.id + "-" + strings.TrimPrefix(c.policyArn, nsmPolicy.arn(""))
			fwArn := networkFirewallPolicyARN(name)
			switch {
			case d.appliedAt.IsZero() || !settled:
				status = "OUT_OF_SYNC"
				a.reasons["IGW_FIREWALL"] = map[string]any{"missingFirewall": "firewall policy " + fwArn + " is being applied"}
			case !w.exists[fwArn]:
				status = "OUT_OF_SYNC"
				a.reasons["IGW_FIREWALL"] = map[string]any{"missingFirewall": "firewall policy " + fwArn + " no longer exists"}
			default:
				status = "IN_SYNC"
			}
		}
		if nsmSyncRank[status] > nsmSyncRank[a.status] {
			a.status = status
		}
	}
	arns := make([]string, 0, len(byRes))
	for arn := range byRes {
		arns = append(arns, arn)
	}
	sort.Strings(arns)
	var out []map[string]any
	for _, arn := range arns {
		a := byRes[arn]
		row := map[string]any{"synchronizationStatus": a.status, "accountId": ctmAccount, "resourceArn": arn,
			"deploymentArn": darn, "resourceType": a.typ, "updatedAt": ctmEpoch(d.published.updated), "evaluatedAt": ctmEpoch(evaluated)}
		if a.status == "OUT_OF_SYNC" {
			row["outOfSyncReasons"] = map[string]any{"reasons": a.reasons}
		}
		out = append(out, row)
	}
	return out
}

func nsmFilterSync(in map[string]any, rows []map[string]any) []any {
	out := []any{}
	for _, r := range rows {
		if f := ctmStr(in, "synchronizationStatus"); f == "" || f == ctmStr(r, "synchronizationStatus") {
			out = append(out, r)
		}
	}
	return out
}

func (s *Server) nsmListSync(in map[string]any) (map[string]any, *ctmErr) {
	w := s.nsmWorld()
	st := s.networkSecurityManager
	st.mu.Lock()
	defer st.mu.Unlock()
	d, _, err := st.mustGet(nsmDeployment, ctmStr(in, "deploymentIdentifier"))
	if err != nil {
		return nil, err
	}
	return nsmPageRows(in, nsmFilterSync(in, st.syncRows(w, d, time.Now().UTC())), "resourceSynchronizationStatuses")
}

func (s *Server) nsmListAggregateSync(in map[string]any) (map[string]any, *ctmErr) {
	w := s.nsmWorld()
	st := s.networkSecurityManager
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now().UTC()
	worst := map[string]map[string]any{}
	for _, d := range st.entities[nsmDeployment.key] {
		for _, r := range st.syncRows(w, d, now) {
			arn := ctmStr(r, "resourceArn")
			if prev := worst[arn]; prev == nil || nsmSyncRank[ctmStr(r, "synchronizationStatus")] > nsmSyncRank[ctmStr(prev, "synchronizationStatus")] {
				delete(r, "deploymentArn")
				worst[arn] = r
			}
		}
	}
	arns := make([]string, 0, len(worst))
	for arn := range worst {
		arns = append(arns, arn)
	}
	sort.Strings(arns)
	rows := make([]map[string]any, 0, len(arns))
	for _, arn := range arns {
		rows = append(rows, worst[arn])
	}
	return nsmPageRows(in, nsmFilterSync(in, rows), "resourceSynchronizationStatuses")
}
