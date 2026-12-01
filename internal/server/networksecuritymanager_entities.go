package server

import (
	"strings"
)

// Per-kind validation for Network Security Manager writes. Each builder
// takes the caller's input and the fields of the current version (empty on
// create) and returns the fields of the next version: members the input
// sets replace the old ones, identifiers become ARNs, and references are
// checked against the store (and, for scopes, against Stackyard EC2).

const (
	nsmMaxExprDepth = 6
	nsmMaxExprNodes = 200
)

var nsmProtects = map[string][]string{
	"WAF":             {"AWS::ApiGateway::Stage", "AWS::CloudFront::Distribution", "AWS::ElasticLoadBalancingV2::LoadBalancer::application"},
	"SHIELD_ADVANCED": {"AWS::CloudFront::Distribution", "AWS::EC2::EIP", "AWS::ElasticLoadBalancingV2::LoadBalancer::application", "AWS::ElasticLoadBalancing::LoadBalancer"},
	"IGW_FIREWALL":    {"AWS::EC2::VPC", "AWS::EC2::Subnet"},
}

// nsmMerge copies base and overlays the members of in named by keys.
func nsmMerge(in, base map[string]any, keys ...string) map[string]any {
	out := make(map[string]any, len(base)+len(keys))
	for k, v := range base {
		out[k] = v
	}
	for _, k := range keys {
		if v, ok := in[k]; ok && v != nil {
			out[k] = ctmClone(v)
		}
	}
	return out
}

func nsmBuildRule(_ *nsmStore, in, base map[string]any, _ *nsmInventory) (map[string]any, *ctmErr) {
	out := nsmMerge(in, base, "firewallType", "ruleType", "ruleDescription", "configuration")
	cfg, ok := out["configuration"].(map[string]any)
	if !ok || len(cfg) == 0 {
		return nil, nsmValidation("configuration must be a non-empty JSON object")
	}
	switch ctmStr(out, "firewallType") + "/" + ctmStr(out, "ruleType") {
	case "WAF/INSPECTION":
		if _, ok := cfg["Rules"].([]any); !ok {
			return nil, nsmValidation("a WAF INSPECTION rule's configuration is a rule group with a Rules list")
		}
	case "IGW_FIREWALL/INSPECTION":
		if ctmStr(cfg, "RulesString") == "" && cfg["RulesSourceList"] == nil && cfg["StatefulRules"] == nil {
			return nil, nsmValidation("an IGW_FIREWALL INSPECTION rule needs RulesString, RulesSourceList or StatefulRules")
		}
	}
	return out, nil
}

// resolveRef turns an identifier into the ARN of an existing entity of kind k.
func (st *nsmStore) resolveRef(k *nsmKind, ident string) (*nsmEntity, string, *ctmErr) {
	e, _ := st.lookup(k, ident)
	if e == nil {
		return nil, "", nsmValidation("%s %s does not exist", k.key, ident)
	}
	return e, k.arn(e.id), nil
}

func nsmBuildTemplate(st *nsmStore, in, base map[string]any, _ *nsmInventory) (map[string]any, *ctmErr) {
	out := nsmMerge(in, base, "firewallType", "templateDescription")
	fw := ctmStr(out, "firewallType")
	if refs, ok := in["associatedRuleList"].([]any); ok {
		var list []any
		seen := map[string]bool{}
		for _, raw := range refs {
			item, _ := raw.(map[string]any)
			rule, arn, err := st.resolveRef(nsmRule, ctmStr(item, "ruleIdentifier"))
			if err != nil {
				return nil, err
			}
			if got := ctmStr(rule.current.fields, "firewallType"); got != fw {
				return nil, nsmValidation("rule %s is a %s rule; this template is %s", arn, got, fw)
			}
			if !seen[arn] {
				seen[arn] = true
				list = append(list, map[string]any{"ruleArn": arn})
			}
		}
		out["associatedRuleList"] = list
	}
	return out, nil
}

func nsmBuildPolicy(st *nsmStore, in, base map[string]any, _ *nsmInventory) (map[string]any, *ctmErr) {
	out := nsmMerge(in, base, "firewallType", "policyDescription", "priority", "policyConfiguration")
	fw := ctmStr(out, "firewallType")
	if refs, ok := in["associatedTemplateAndRuleList"].([]any); ok {
		list := []any{}
		seen := map[string]bool{}
		for _, raw := range refs {
			item, _ := raw.(map[string]any)
			member, n := ctmUnionMember(item)
			if n != 1 {
				return nil, nsmValidation("each associatedTemplateAndRuleList entry sets exactly one of templateIdentifier or ruleIdentifier")
			}
			k, outKey := nsmRule, "ruleArn"
			if member == "templateIdentifier" {
				k, outKey = nsmTemplate, "templateArn"
			}
			e, arn, err := st.resolveRef(k, ctmStr(item, member))
			if err != nil {
				return nil, err
			}
			if got := ctmStr(e.current.fields, "firewallType"); got != fw {
				return nil, nsmValidation("%s is a %s %s; this policy is %s", arn, got, k.key, fw)
			}
			if !seen[arn] {
				seen[arn] = true
				list = append(list, map[string]any{outKey: arn})
			}
		}
		out["associatedTemplateAndRuleList"] = list
	}
	if out["associatedTemplateAndRuleList"] == nil {
		out["associatedTemplateAndRuleList"] = []any{}
	}
	list := ctmList(out, "associatedTemplateAndRuleList")
	templates := 0
	for _, raw := range list {
		if item, _ := raw.(map[string]any); ctmStr(item, "templateArn") != "" {
			templates++
		}
	}
	switch fw {
	case "SHIELD_ADVANCED":
		if len(list) > 0 {
			return nil, nsmValidation("a SHIELD_ADVANCED policy has no templates or rules")
		}
	case "WAF":
		if len(list) == 0 || templates > 2 {
			return nil, nsmValidation("a WAF policy has 1 to 100 templates or rules, at most 2 of them templates")
		}
	}
	pc, err := st.checkPolicyConfig(fw, ctmObj(out, "policyConfiguration"))
	if err != nil {
		return nil, err
	}
	out["policyConfiguration"] = pc
	return out, nil
}

// checkPolicyConfig validates a policy configuration for firewall type fw and
// returns it with scope identifiers normalized to ARNs.
func (st *nsmStore) checkPolicyConfig(fw string, pc map[string]any) (map[string]any, *ctmErr) {
	if pc == nil {
		return nil, nsmValidation("policyConfiguration is required")
	}
	pc = ctmCloneMap(pc)
	if !ctmBool(pc, "resourcesCleanUp", false) {
		return nil, nsmValidation("policyConfiguration.resourcesCleanUp must be true")
	}
	if (pc["wafConfig"] != nil) != (fw == "WAF") {
		return nil, nsmValidation("policyConfiguration.wafConfig is required for WAF policies and only allowed there")
	}
	igw := ctmObj(pc, "igwFirewallConfig")
	if (igw != nil) != (fw == "IGW_FIREWALL") {
		return nil, nsmValidation("policyConfiguration.igwFirewallConfig is required for IGW_FIREWALL policies and only allowed there")
	}
	if igw == nil {
		return pc, nil
	}
	if ctmStr(igw, "defaultSubnetConnectivity") == "" {
		return nil, nsmValidation("igwFirewallConfig.defaultSubnetConnectivity is required")
	}
	seen := map[string]bool{}
	for _, raw := range ctmList(igw, "subnetConnectivityOverrides") {
		item, _ := raw.(map[string]any)
		ct := ctmStr(item, "connectivityType")
		if seen[ct] {
			return nil, nsmValidation("at most one subnet connectivity override per connectivity type (%s)", ct)
		}
		seen[ct] = true
		scopes := c9Strings(item, "scopes")
		if len(scopes) != 1 {
			return nil, nsmValidation("each subnet connectivity override names exactly one scope")
		}
		scope, arn, err := st.resolveRef(nsmScope, scopes[0])
		if err != nil {
			return nil, err
		}
		if ctmStr(scope.current.fields, "specializedScopeType") != "IGW_FIREWALL_SUBNET_CONNECTIVITY_OVERRIDE" {
			return nil, nsmValidation("scope %s is not an IGW_FIREWALL_SUBNET_CONNECTIVITY_OVERRIDE scope", arn)
		}
		item["scopes"] = []any{arn}
	}
	return pc, nil
}

func nsmBuildScope(_ *nsmStore, in, base map[string]any, inv *nsmInventory) (map[string]any, *ctmErr) {
	out := nsmMerge(in, base, "scopeDescription", "specializedScopeType", "scopeConfiguration")
	sc := ctmObj(out, "scopeConfiguration")
	if af := ctmObj(sc, "accountFilter"); af != nil {
		if _, n := ctmUnionMember(af); n != 1 {
			return nil, nsmValidation("accountFilter sets exactly one of includeAll, include or exclude")
		}
	}
	special := ctmStr(out, "specializedScopeType") != ""
	for typ, raw := range ctmObj(sc, "resourceScopes") {
		rs, _ := raw.(map[string]any)
		set := 0
		if ctmBool(rs, "includeAll", false) {
			set++
		}
		for _, m := range []string{"include", "exclude"} {
			if rs[m] != nil {
				set++
				if err := inv.checkSet(typ, ctmObj(rs, m)); err != nil {
					return nil, err
				}
			}
		}
		if set != 1 {
			return nil, nsmValidation("resourceScopes[%s] sets exactly one of includeAll, include or exclude", typ)
		}
		if special && typ != "AWS::EC2::Subnet" {
			return nil, nsmValidation("an IGW_FIREWALL_SUBNET_CONNECTIVITY_OVERRIDE scope selects only AWS::EC2::Subnet resources")
		}
	}
	return out, nil
}

// checkSet validates a resource set: explicit ARNs must name resources of
// the scope's type (EC2 ones must exist in Stackyard EC2) and expressions
// must be well-formed unions.
func (inv *nsmInventory) checkSet(typ string, set map[string]any) *ctmErr {
	for _, arn := range c9Strings(set, "explicitArns") {
		if err := inv.checkArn(typ, arn); err != nil {
			return err
		}
	}
	if expr := ctmObj(set, "expression"); expr != nil {
		nodes := 0
		return nsmCheckExpr(expr, 1, &nodes)
	}
	return nil
}

func nsmCheckExpr(expr map[string]any, depth int, nodes *int) *ctmErr {
	*nodes++
	if depth > nsmMaxExprDepth || *nodes > nsmMaxExprNodes {
		return nsmValidation("resource expressions nest at most %d deep and hold at most %d terms", nsmMaxExprDepth, nsmMaxExprNodes)
	}
	member, n := ctmUnionMember(expr)
	if n != 1 {
		return nsmValidation("a resource expression sets exactly one of criteria, and, or, not")
	}
	switch member {
	case "criteria":
		if _, n := ctmUnionMember(ctmObj(expr, "criteria")); n != 1 {
			return nsmValidation("resource criteria set exactly one of tags or albConfig")
		}
	case "not":
		return nsmCheckExpr(ctmObj(expr, "not"), depth+1, nodes)
	default:
		for _, raw := range ctmList(expr, member) {
			sub, _ := raw.(map[string]any)
			if err := nsmCheckExpr(sub, depth+1, nodes); err != nil {
				return err
			}
		}
	}
	return nil
}

var nsmArnServices = map[string]string{
	"AWS::ApiGateway::Stage":                                 ":apigateway:",
	"AWS::CloudFront::Distribution":                          ":cloudfront::",
	"AWS::ElasticLoadBalancingV2::LoadBalancer::application": ":elasticloadbalancing:",
	"AWS::ElasticLoadBalancing::LoadBalancer":                ":elasticloadbalancing:",
}

func (inv *nsmInventory) checkArn(typ, arn string) *ctmErr {
	if set := inv.byType[typ]; set != nil {
		if _, ok := set[arn]; !ok {
			return nsmValidation("%s is not an existing %s", arn, typ)
		}
		return nil
	}
	if svc := nsmArnServices[typ]; svc == "" || !strings.Contains(arn, svc) {
		return nsmValidation("%s is not a %s ARN", arn, typ)
	}
	return nil
}

func nsmBuildDeployment(st *nsmStore, in, base map[string]any, _ *nsmInventory) (map[string]any, *ctmErr) {
	out := nsmMerge(in, base, "deploymentDescription", "deploymentConfiguration")
	if refs, ok := in["associatedPolicyList"].([]any); ok {
		var list []any
		types := map[string]bool{}
		for _, raw := range refs {
			item, _ := raw.(map[string]any)
			p, arn, err := st.resolveRef(nsmPolicy, ctmStr(item, "policyIdentifier"))
			if err != nil {
				return nil, err
			}
			fw := ctmStr(p.current.fields, "firewallType")
			if types[fw] {
				return nil, nsmValidation("a deployment has at most one policy per firewall type (%s)", fw)
			}
			types[fw] = true
			list = append(list, map[string]any{"policyArn": arn})
		}
		out["associatedPolicyList"] = list
	}
	if refs, ok := in["associatedScopeList"].([]any); ok {
		var list []any
		for _, raw := range refs {
			item, _ := raw.(map[string]any)
			sc, arn, err := st.resolveRef(nsmScope, ctmStr(item, "scopeIdentifier"))
			if err != nil {
				return nil, err
			}
			if ctmStr(sc.current.fields, "specializedScopeType") != "" {
				return nil, nsmValidation("specialized scope %s can't be associated with a deployment", arn)
			}
			list = append(list, map[string]any{"scopeArn": arn})
		}
		out["associatedScopeList"] = list
	}
	return out, nil
}
