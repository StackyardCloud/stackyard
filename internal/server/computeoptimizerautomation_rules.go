package server

import (
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Compute Optimizer Automation rules and their criteria. Stored maps
// (criteria, schedule, organization configuration) are replaced, never
// changed in place, so responses built from them stay safe after unlock.

var (
	coaOURe       = regexp.MustCompile(`^(r-[0-9a-z]{4,32}|ou-[0-9a-z]{4,32}-[a-z0-9]{8,32})$`)
	coaScheduleRe = regexp.MustCompile(`^(cron|rate)\([^()]{1,240}\)$`)
)

const (
	coaMaxConditions = 20 // conditions per criterion, and values per condition
	coaMaxRuleTags   = 200
)

type coaRule struct {
	id, arn, name, description, ruleType, priority, status string
	revision                                               int64
	actionTypes                                            []string
	orgConfig, criteria, schedule                          map[string]any
	tags                                                   map[string]string
	created, updated                                       time.Time
}

func (r *coaRule) payload(full bool) map[string]any {
	out := map[string]any{
		"ruleArn": r.arn, "ruleId": r.id, "name": r.name, "description": r.description, "ruleType": r.ruleType,
		"ruleRevision": float64(r.revision), "accountId": coaAccount, "priority": r.priority,
		"recommendedActionTypes": cborAnyStrings(r.actionTypes), "schedule": r.schedule, "status": r.status,
		"createdTimestamp": cborEpoch(r.created), "lastUpdatedTimestamp": cborEpoch(r.updated),
	}
	if r.orgConfig != nil {
		out["organizationConfiguration"] = r.orgConfig
	}
	if full {
		out["criteria"] = r.criteria
		out["tags"] = coaTagList(r.tags)
	}
	return out
}

func coaTagList(tags map[string]string) []any {
	keys := make([]string, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, map[string]any{"key": k, "value": tags[k]})
	}
	return out
}

func coaTags(items []any) map[string]string {
	out := make(map[string]string, len(items))
	for _, item := range items {
		if t, ok := item.(map[string]any); ok {
			out[cborStr(t, "key")] = cborStr(t, "value")
		}
	}
	return out
}

// criterion kinds: which comparison family each criteria member takes.
var coaCriteriaKinds = map[string]string{
	"region": "string", "resourceArn": "string", "ebsVolumeType": "string", "restartNeeded": "string",
	"resourceTag": "tag", "ebsVolumeSizeInGib": "number", "lookBackPeriodInDays": "number", "estimatedMonthlySavings": "number",
}

func coaCheckCriteria(criteria map[string]any) *cborErr {
	for name, raw := range criteria {
		kind := coaCriteriaKinds[name]
		conds, _ := raw.([]any)
		if len(conds) > coaMaxConditions {
			return coaInvalid("criteria." + name + " can have at most 20 conditions")
		}
		for _, c := range conds {
			cond, _ := c.(map[string]any)
			op := cborStr(cond, "comparison")
			values := cborList(cond, "values")
			numeric := strings.HasPrefix(op, "Numeric")
			switch {
			case op == "":
				return coaInvalid("criteria." + name + ": comparison is required")
			case len(values) == 0 || len(values) > coaMaxConditions:
				return coaInvalid("criteria." + name + ": values must list 1-20 values")
			case kind == "number" && !numeric, kind != "number" && numeric:
				return coaInvalid("criteria." + name + ": comparison " + op + " doesn't apply to this criterion")
			case kind == "tag" && cborStr(cond, "key") == "":
				return coaInvalid("criteria.resourceTag: key is required")
			}
		}
	}
	return nil
}

// coaLike matches s against a pattern with * and ? wildcards.
func coaLike(pattern, s string) bool {
	p, t := []rune(pattern), []rune(s)
	pi, ti, star, mark := 0, 0, -1, 0
	for ti < len(t) {
		switch {
		case pi < len(p) && (p[pi] == '?' || p[pi] == t[ti]):
			pi, ti = pi+1, ti+1
		case pi < len(p) && p[pi] == '*':
			star, mark = pi, ti
			pi++
		case star >= 0:
			pi, mark = star+1, mark+1
			ti = mark
		default:
			return false
		}
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

// coaCompare evaluates one condition against an attribute (present=false when
// the resource has no such attribute).
func coaCompare(op string, values []any, attr string, present bool) bool {
	base, ifExists := strings.CutSuffix(op, "IfExists")
	if !present {
		return ifExists || strings.Contains(base, "Not")
	}
	negate := strings.Contains(base, "Not")
	base = strings.Replace(base, "Not", "", 1)
	matched := false
	for _, v := range values {
		var ok bool
		switch base {
		case "StringEquals":
			ok = attr == coaValueString(v)
		case "StringEqualsIgnoreCase":
			ok = strings.EqualFold(attr, coaValueString(v))
		case "StringLike":
			ok = coaLike(coaValueString(v), attr)
		default:
			ok = coaNumeric(base, attr, v)
		}
		if ok {
			matched = true
			break
		}
	}
	return matched != negate
}

func coaValueString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	}
	return ""
}

func coaNumeric(op, attr string, v any) bool {
	a, err := strconv.ParseFloat(attr, 64)
	b, ok := v.(float64)
	if err != nil || !ok {
		return false
	}
	switch op {
	case "NumericEquals":
		return a == b
	case "NumericLessThan":
		return a < b
	case "NumericLessThanEquals":
		return a <= b
	case "NumericGreaterThan":
		return a > b
	case "NumericGreaterThanEquals":
		return a >= b
	}
	return false
}

// coaMatches reports whether a recommended action meets every condition.
func coaMatches(criteria map[string]any, a *coaAction) bool {
	for name, raw := range criteria {
		conds, _ := raw.([]any)
		for _, c := range conds {
			cond, _ := c.(map[string]any)
			attr, present := a.attribute(name, cborStr(cond, "key"))
			if !coaCompare(cborStr(cond, "comparison"), cborList(cond, "values"), attr, present) {
				return false
			}
		}
	}
	return true
}

// ---- rule CRUD ----

func coaCheckRule(ruleType string, orgConfig, schedule map[string]any) *cborErr {
	if ruleType == "AccountRule" && orgConfig != nil {
		return coaInvalid("organizationConfiguration applies only to OrganizationRule rules")
	}
	if expr := cborStr(schedule, "scheduleExpression"); expr != "" && !coaScheduleRe.MatchString(expr) {
		return coaInvalid("schedule.scheduleExpression must be a cron() or rate() expression")
	}
	if tz := cborStr(schedule, "scheduleExpressionTimezone"); tz != "" {
		if _, err := time.LoadLocation(tz); err != nil || len(tz) > 64 {
			return coaInvalid("schedule.scheduleExpressionTimezone is not a known time zone")
		}
	}
	return nil
}

func (st *coaStore) ruleLocked(arn string) (*coaRule, *cborErr) {
	for _, r := range st.rules {
		if r.arn == arn {
			return r, nil
		}
	}
	return nil, coaNotFound("automation rule %s was not found", arn)
}

// revisedLocked finds a rule and checks the caller's revision is current.
func (st *coaStore) revisedLocked(in map[string]any, arnKey string) (*coaRule, *cborErr) {
	r, err := st.ruleLocked(cborStr(in, arnKey))
	if err != nil {
		return nil, err
	}
	if rev, _ := in["ruleRevision"].(float64); int64(rev) != r.revision {
		return nil, coaInvalid("ruleRevision " + strconv.FormatInt(int64(rev), 10) + " is not the rule's current revision " + strconv.FormatInt(r.revision, 10))
	}
	return r, nil
}

func (s *Server) coaCreateRule(req cborRequest) (map[string]any, *cborErr) {
	in := req.in
	ruleType := cborStr(in, "ruleType")
	if err := coaCheckRule(ruleType, cborObj(in, "organizationConfiguration"), cborObj(in, "schedule")); err != nil {
		return nil, err
	}
	if err := coaCheckCriteria(cborObj(in, "criteria")); err != nil {
		return nil, err
	}
	tags := coaTags(cborList(in, "tags"))
	st := s.computeOptimizerAutomation
	st.mu.Lock()
	defer st.mu.Unlock()
	if id, hit, mismatch := st.tokens.lookup("CreateAutomationRule", cborStr(in, "clientToken"), in); mismatch {
		return nil, coaMismatch()
	} else if r := st.rules[id]; hit && r != nil {
		return r.payload(true), nil
	}
	for _, r := range st.rules {
		if r.name == cborStr(in, "name") {
			return nil, coaInvalid("an automation rule named " + r.name + " already exists")
		}
	}
	if len(st.rules) >= coaMaxRules {
		return nil, cborErrorf(http.StatusPaymentRequired, "ServiceQuotaExceededException", "an account can have at most %d automation rules", coaMaxRules)
	}
	now := st.now()
	id := cborRandomID(16)
	r := &coaRule{
		id: id, arn: "arn:aws:compute-optimizer::" + coaAccount + ":automation-rule/" + id, name: cborStr(in, "name"),
		description: cborStr(in, "description"), ruleType: ruleType, priority: cborStr(in, "priority"), status: cborStr(in, "status"),
		revision: 1, actionTypes: cborStrings(in, "recommendedActionTypes"), orgConfig: cborObj(in, "organizationConfiguration"),
		criteria: cborObj(in, "criteria"), schedule: cborObj(in, "schedule"), tags: tags, created: now, updated: now,
	}
	if r.criteria == nil {
		r.criteria = map[string]any{}
	}
	st.rules[id] = r
	st.tokens.remember("CreateAutomationRule", cborStr(in, "clientToken"), in, id)
	return r.payload(true), nil
}

func (s *Server) coaGetRule(req cborRequest) (map[string]any, *cborErr) {
	st := s.computeOptimizerAutomation
	st.mu.Lock()
	defer st.mu.Unlock()
	r, err := st.ruleLocked(cborStr(req.in, "ruleArn"))
	if err != nil {
		return nil, err
	}
	return r.payload(true), nil
}

func (s *Server) coaUpdateRule(req cborRequest) (map[string]any, *cborErr) {
	in := req.in
	if err := coaCheckCriteria(cborObj(in, "criteria")); err != nil {
		return nil, err
	}
	st := s.computeOptimizerAutomation
	st.mu.Lock()
	defer st.mu.Unlock()
	if id, hit, mismatch := st.tokens.lookup("UpdateAutomationRule", cborStr(in, "clientToken"), in); mismatch {
		return nil, coaMismatch()
	} else if r := st.rules[id]; hit && r != nil {
		return r.payload(false), nil
	}
	r, err := st.revisedLocked(in, "ruleArn")
	if err != nil {
		return nil, err
	}
	next := *r
	for key, field := range map[string]*string{"name": &next.name, "description": &next.description, "ruleType": &next.ruleType, "priority": &next.priority, "status": &next.status} {
		if v, ok := in[key].(string); ok {
			*field = v
		}
	}
	if v := cborObj(in, "organizationConfiguration"); v != nil {
		next.orgConfig = v
	}
	if v := cborObj(in, "criteria"); v != nil {
		next.criteria = v
	}
	if v := cborObj(in, "schedule"); v != nil {
		next.schedule = v
	}
	if _, ok := in["recommendedActionTypes"]; ok {
		next.actionTypes = cborStrings(in, "recommendedActionTypes")
	}
	if err := coaCheckRule(next.ruleType, next.orgConfig, next.schedule); err != nil {
		return nil, err
	}
	for _, other := range st.rules {
		if other.id != r.id && other.name == next.name {
			return nil, coaInvalid("an automation rule named " + next.name + " already exists")
		}
	}
	next.revision++
	next.updated = st.now()
	*r = next
	st.tokens.remember("UpdateAutomationRule", cborStr(in, "clientToken"), in, r.id)
	return r.payload(false), nil
}

func (s *Server) coaDeleteRule(req cborRequest) (map[string]any, *cborErr) {
	st := s.computeOptimizerAutomation
	st.mu.Lock()
	defer st.mu.Unlock()
	r, err := st.revisedLocked(req.in, "ruleArn")
	if err != nil {
		return nil, err
	}
	delete(st.rules, r.id)
	return map[string]any{}, nil
}

func (s *Server) coaListRules(req cborRequest) (map[string]any, *cborErr) {
	filters := cborList(req.in, "filters")
	st := s.computeOptimizerAutomation
	st.mu.Lock()
	defer st.mu.Unlock()
	matched := []*coaRule{}
	for _, r := range st.rules {
		if coaFiltersMatch(filters, r.filterValues) {
			matched = append(matched, r)
		}
	}
	sort.Slice(matched, func(i, j int) bool {
		if matched[i].priority != matched[j].priority {
			return matched[i].priority < matched[j].priority
		}
		return matched[i].id < matched[j].id
	})
	start, end, next, err := cborPage(cborStr(req.in, "nextToken"), len(matched), cborNum(req.in, "maxResults", 100), coaInvalid)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, end-start)
	for _, r := range matched[start:end] {
		items = append(items, r.payload(false))
	}
	return map[string]any{"automationRules": items, "nextToken": next}, nil
}

func (r *coaRule) filterValues(name string) []string {
	switch name {
	case "Name":
		return []string{r.name}
	case "RecommendedActionType":
		return r.actionTypes
	case "Status":
		return []string{r.status}
	case "RuleType":
		return []string{r.ruleType}
	case "OrganizationConfigurationRuleApplyOrder":
		return []string{cborStr(r.orgConfig, "ruleApplyOrder")}
	case "AccountId":
		return []string{coaAccount}
	}
	return nil
}

// coaFiltersMatch: every filter must match; a filter matches when any of its
// values (wildcards allowed) matches any of the resource's values for it.
func coaFiltersMatch(filters []any, values func(string) []string) bool {
	for _, f := range filters {
		filter, _ := f.(map[string]any)
		have := values(cborStr(filter, "name"))
		ok := false
		for _, want := range cborStrings(filter, "values") {
			for _, h := range have {
				if coaLike(want, h) {
					ok = true
				}
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

// ---- tags ----

func (s *Server) coaListTags(req cborRequest) (map[string]any, *cborErr) {
	st := s.computeOptimizerAutomation
	st.mu.Lock()
	defer st.mu.Unlock()
	r, err := st.ruleLocked(cborStr(req.in, "resourceArn"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"tags": coaTagList(r.tags)}, nil
}

func (s *Server) coaTagResource(req cborRequest) (map[string]any, *cborErr) {
	return s.coaRetag(req, func(tags map[string]string) {
		for k, v := range coaTags(cborList(req.in, "tags")) {
			tags[k] = v
		}
	})
}

func (s *Server) coaUntagResource(req cborRequest) (map[string]any, *cborErr) {
	return s.coaRetag(req, func(tags map[string]string) {
		for _, k := range cborStrings(req.in, "tagKeys") {
			delete(tags, k)
		}
	})
}

// coaRetag applies a tag change to a copy of the rule's tags and bumps its
// revision; a replayed clientToken changes nothing.
func (s *Server) coaRetag(req cborRequest, change func(map[string]string)) (map[string]any, *cborErr) {
	op := "TagResource"
	if _, ok := req.in["tagKeys"]; ok {
		op = "UntagResource"
	}
	st := s.computeOptimizerAutomation
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, hit, mismatch := st.tokens.lookup(op, cborStr(req.in, "clientToken"), req.in); mismatch {
		return nil, coaMismatch()
	} else if hit {
		return map[string]any{}, nil
	}
	r, err := st.revisedLocked(req.in, "resourceArn")
	if err != nil {
		return nil, err
	}
	tags := make(map[string]string, len(r.tags))
	for k, v := range r.tags {
		tags[k] = v
	}
	change(tags)
	if len(tags) > coaMaxRuleTags {
		return nil, coaInvalid("an automation rule can have at most 200 tags")
	}
	r.tags = tags
	r.revision++
	r.updated = st.now()
	st.tokens.remember(op, cborStr(req.in, "clientToken"), req.in, r.id)
	return map[string]any{}, nil
}
