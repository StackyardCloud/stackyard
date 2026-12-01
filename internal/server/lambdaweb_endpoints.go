package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"
)

// Lambda Web endpoints, resource policies, tags and account settings.

func lwebDomain(function, endpoint, region string) string {
	sum := sha256.Sum256([]byte(lcoreAccount + "/" + function + "/" + endpoint))
	return hex.EncodeToString(sum[:8]) + ".lambda-web." + region + ".on.aws"
}

func (ep *lwebEndpoint) state(now time.Time) (string, string) {
	switch {
	case !ep.deleting.IsZero():
		return "Deleting", "The endpoint is being deleted."
	case now.Before(ep.ready) && !ep.updating:
		return "Pending", "The endpoint is being created."
	}
	return "Active", "The endpoint is serving traffic."
}

func (fn *lwebFunction) endpointOut(ep *lwebEndpoint, now time.Time, regional bool) map[string]any {
	state, reason := ep.state(now)
	update := "Successful"
	if ep.updating {
		update = "InProgress"
	}
	out := map[string]any{
		"endpointArn": lwebFunctionArn(fn.name) + "/endpoint/" + ep.name, "endpointName": ep.name,
		"endpointType": ep.typ, "domainName": ep.domain, "authType": ep.auth, "autoDeploymentMode": ep.mode,
		"revisionWeights": ep.weights, "regions": c9AnyStrings(ep.regions), "state": state, "stateReason": reason,
		"updateStatus": update, "createdAt": lcoreISO(ep.created), "updatedAt": lcoreISO(ep.updated),
	}
	if ep.desc != "" {
		out["description"] = ep.desc
	}
	if ep.scaling != nil {
		out["scalingConfig"] = ep.scaling
	}
	if ep.throttle != nil {
		out["throttleConfig"] = ep.throttle
	}
	if regional {
		out["functionArn"] = lwebFunctionArn(fn.name)
		regions := map[string]any{}
		for _, region := range ep.regions {
			r := map[string]any{
				"authType": ep.auth, "revisionWeights": ep.weights, "state": state, "stateReason": reason, "updateStatus": update,
			}
			if ep.typ == "PerRegion" || region == lcoreRegion {
				r["domainName"] = lwebDomain(fn.name, ep.name, region)
			}
			if ep.scaling != nil {
				r["scalingConfig"] = ep.scaling
			}
			if ep.throttle != nil {
				r["throttleConfig"] = ep.throttle
			}
			regions[region] = r
		}
		out["regionalEndpoints"] = regions
	}
	return out
}

// lwebCheckWeights checks traffic weights against fn's revisions: distinct,
// existing revisions whose weights add up to 100.
func lwebCheckWeights(fn *lwebFunction, weights []any) *lcoreErr {
	total, seen := 0, map[string]bool{}
	for _, w := range weights {
		m, _ := w.(map[string]any)
		id := lcoreStr(m, "revisionId")
		weight, _ := lcoreInt(m, "weight")
		if fn.revisions[id] == nil {
			return lwebNotFound("WebFunctionRevision", id)
		}
		if seen[id] {
			return lwebValidation("revision %s appears twice in revisionWeights", id)
		}
		seen[id] = true
		total += weight
	}
	if len(weights) > 0 && total != 100 {
		return lwebValidation("revisionWeights must add up to 100, not %d", total)
	}
	return nil
}

// lwebRateLimit is an endpoint's throttle rate limit (0 when unset).
func lwebRateLimit(throttle any) int {
	m, _ := throttle.(map[string]any)
	n, _ := lcoreInt(m, "rateLimit")
	return n
}

// checkRateLocked refuses a rate limit that would push the account total
// over lwebMaxTotalRate; skip names the endpoint being replaced.
func (st *lwebStore) checkRateLocked(rate int, skip *lwebEndpoint) *lcoreErr {
	total := rate
	for _, fn := range st.functions {
		for _, ep := range fn.endpoints {
			if ep != skip && ep.deleting.IsZero() {
				total += lwebRateLimit(ep.throttle)
			}
		}
	}
	if total > lwebMaxTotalRate {
		return lwebQuota("WebFunctionEndpoint", "the account's endpoints may throttle at most %d requests per second in total", lwebMaxTotalRate)
	}
	return nil
}

func (st *lwebStore) newEndpointLocked(fn *lwebFunction, cfg map[string]any, now time.Time) (*lwebEndpoint, *lcoreErr) {
	name := lcoreStr(cfg, "endpointName")
	if old := fn.endpoints[name]; old != nil {
		return nil, lwebConflict("WebFunctionEndpoint", name, "endpoint %s already exists", name)
	}
	live := 0
	for _, ep := range fn.endpoints {
		if ep.deleting.IsZero() {
			live++
		}
	}
	if live >= lwebMaxEndpoints {
		return nil, lwebQuota("WebFunctionEndpoint", "a web function may have at most %d endpoints", lwebMaxEndpoints)
	}
	ep := &lwebEndpoint{
		name: name, desc: lcoreStr(cfg, "description"), typ: lcoreStr(cfg, "endpointType"), auth: lcoreStr(cfg, "authType"),
		mode: lcoreStr(cfg, "autoDeploymentMode"), scaling: cfg["scalingConfig"], throttle: cfg["throttleConfig"],
		created: now, updated: now, ready: now.Add(st.delay), weights: []any{},
	}
	weights := lcoreList(cfg, "revisionWeights")
	if ep.mode == "" {
		ep.mode = "LatestRevision"
		if len(weights) > 0 {
			ep.mode = "Disabled"
		}
	}
	if ep.mode == "LatestRevision" && len(weights) > 0 {
		return nil, lwebValidation("revisionWeights can't be set when autoDeploymentMode is LatestRevision")
	}
	if e := lwebCheckWeights(fn, weights); e != nil {
		return nil, e
	}
	if len(weights) > 0 {
		ep.weights = weights
	} else if ep.mode == "LatestRevision" && len(fn.order) > 0 {
		ep.weights = []any{map[string]any{"revisionId": fn.order[len(fn.order)-1], "weight": float64(100)}}
	}
	regions := lcoreStrings(lcoreList(cfg, "regions"))
	switch {
	case ep.typ == "HomeRegion" && len(regions) == 0:
		regions = []string{lcoreRegion}
	case ep.typ == "HomeRegion" && (len(regions) != 1 || regions[0] != lcoreRegion):
		return nil, lwebValidation("a HomeRegion endpoint serves only %s", lcoreRegion)
	case len(regions) == 0:
		return nil, lwebValidation("a %s endpoint needs at least one region", ep.typ)
	}
	seen := map[string]bool{}
	for _, region := range regions {
		if seen[region] {
			return nil, lwebValidation("region %s is listed twice", region)
		}
		seen[region] = true
	}
	ep.regions = regions
	ep.domain = lwebDomain(fn.name, name, lcoreRegion)
	if e := st.checkRateLocked(lwebRateLimit(ep.throttle), nil); e != nil {
		return nil, e
	}
	fn.endpoints[name] = ep
	fn.updated = now
	return ep, nil
}

func (s *Server) lwebCreateEndpoint(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lweb
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	fn, e := st.liveFunctionLocked(lcoreStr(in, "functionName"))
	if e != nil {
		return nil, e
	}
	ep, e := st.newEndpointLocked(fn, in, now)
	if e != nil {
		return nil, e
	}
	return fn.endpointOut(ep, now, true), nil
}

func (st *lwebStore) endpointLocked(in map[string]any) (*lwebFunction, *lwebEndpoint, *lcoreErr) {
	fn, e := st.functionLocked(lcoreStr(in, "functionName"))
	if e != nil {
		return nil, nil, e
	}
	name := lcoreStr(in, "endpointName")
	ep := fn.endpoints[name]
	if ep == nil {
		return nil, nil, lwebNotFound("WebFunctionEndpoint", name)
	}
	return fn, ep, nil
}

func (s *Server) lwebGetEndpoint(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lweb
	now := time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	fn, ep, e := st.endpointLocked(in)
	if e != nil {
		return nil, e
	}
	return fn.endpointOut(ep, now, true), nil
}

func (s *Server) lwebUpdateEndpoint(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lweb
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	fn, ep, e := st.endpointLocked(in)
	if e != nil {
		return nil, e
	}
	if !ep.deleting.IsZero() || !fn.deleting.IsZero() {
		return nil, lwebConflict("WebFunctionEndpoint", ep.name, "endpoint %s is being deleted", ep.name)
	}
	if ep.updating {
		return nil, lwebConflict("WebFunctionEndpoint", ep.name, "an update to endpoint %s is in progress", ep.name)
	}
	mode, weights := ep.mode, ep.weights
	if v, ok := in["autoDeploymentMode"].(string); ok {
		mode = v
	}
	if v, ok := in["revisionWeights"].([]any); ok {
		if mode == "LatestRevision" {
			return nil, lwebValidation("revisionWeights can't be set when autoDeploymentMode is LatestRevision")
		}
		if e := lwebCheckWeights(fn, v); e != nil {
			return nil, e
		}
		weights = v
	} else if mode == "LatestRevision" && ep.mode != mode && len(fn.order) > 0 {
		weights = []any{map[string]any{"revisionId": fn.order[len(fn.order)-1], "weight": float64(100)}}
	}
	throttle := ep.throttle
	if v, ok := in["throttleConfig"]; ok {
		throttle = v
		if e := st.checkRateLocked(lwebRateLimit(v), ep); e != nil {
			return nil, e
		}
	}
	ep.mode, ep.weights, ep.throttle = mode, weights, throttle
	if v, ok := in["description"].(string); ok {
		ep.desc = v
	}
	if v, ok := in["authType"].(string); ok {
		ep.auth = v
	}
	if v, ok := in["scalingConfig"]; ok {
		ep.scaling = v
	}
	ep.updated, ep.updating, ep.ready = now, true, now.Add(st.delay)
	return fn.endpointOut(ep, now, true), nil
}

func (s *Server) lwebDeleteEndpoint(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lweb
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	_, ep, e := st.endpointLocked(in)
	if e != nil {
		return nil, e
	}
	if ep.deleting.IsZero() {
		ep.deleting, ep.updated = now, now
	}
	return nil, nil
}

func (s *Server) lwebListEndpoints(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lweb
	filters, e := lwebFilter(in, "state", "endpointType", "authType")
	if e != nil {
		return nil, e
	}
	limit, _ := lcoreInt(in, "maxResults")
	now := time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	fn, e := st.functionLocked(lcoreStr(in, "functionName"))
	if e != nil {
		return nil, e
	}
	items := []any{}
	for _, name := range lcoreSortedKeys(fn.endpoints) {
		ep := fn.endpoints[name]
		state, _ := ep.state(now)
		if lwebMatch(filters, "state", state) && lwebMatch(filters, "endpointType", ep.typ) && lwebMatch(filters, "authType", ep.auth) {
			items = append(items, fn.endpointOut(ep, now, false))
		}
	}
	start, end, next, e := lwebPage(lcoreStr(in, "nextToken"), len(items), limit)
	if e != nil {
		return nil, e
	}
	out := map[string]any{"endpoints": items[start:end]}
	if next != "" {
		out["nextToken"] = next
	}
	return out, nil
}

// functionByArnLocked resolves a web-function ARN (policies and tags).
func (st *lwebStore) functionByArnLocked(arn string) (*lwebFunction, *lcoreErr) {
	name, ok := strings.CutPrefix(arn, "arn:aws:lambda:"+lcoreRegion+":"+lcoreAccount+":web-function/")
	if !ok {
		return nil, lwebValidation("%s is not a web function ARN in this account and Region", arn)
	}
	return st.functionLocked(name)
}

func (s *Server) lwebPutPolicy(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lweb
	policy := lcoreStr(in, "Policy")
	var doc struct {
		Statement json.RawMessage `json:"Statement"`
	}
	if len(policy) > lwebMaxPolicyBytes || json.Unmarshal([]byte(policy), &doc) != nil || len(doc.Statement) == 0 {
		return nil, lwebValidation("Policy must be a JSON policy document with a Statement, at most %d bytes", lwebMaxPolicyBytes)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(time.Now())
	fn, e := st.functionByArnLocked(lcoreStr(in, "resourceArn"))
	if e != nil {
		return nil, e
	}
	if want := lcoreStr(in, "RevisionId"); want != "" && want != fn.policyRevisionID {
		return nil, lwebConflict("ResourcePolicy", fn.name, "policy revision %s is not the current revision", want)
	}
	fn.policy, fn.policyRevisionID = policy, lwebUUID()
	return map[string]any{"Policy": fn.policy, "RevisionId": fn.policyRevisionID}, nil
}

func (s *Server) lwebGetPolicy(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lweb
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(time.Now())
	fn, e := st.functionByArnLocked(lcoreStr(in, "resourceArn"))
	if e != nil {
		return nil, e
	}
	if fn.policy == "" {
		return nil, lwebNotFound("ResourcePolicy", fn.name)
	}
	return map[string]any{"Policy": fn.policy, "RevisionId": fn.policyRevisionID}, nil
}

func (s *Server) lwebDeletePolicy(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lweb
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(time.Now())
	fn, e := st.functionByArnLocked(lcoreStr(in, "resourceArn"))
	if e != nil {
		return nil, e
	}
	if fn.policy == "" {
		return nil, lwebNotFound("ResourcePolicy", fn.name)
	}
	if want := lcoreStr(in, "revisionId"); want != "" && want != fn.policyRevisionID {
		return nil, lwebConflict("ResourcePolicy", fn.name, "policy revision %s is not the current revision", want)
	}
	fn.policy, fn.policyRevisionID = "", ""
	return nil, nil
}

func (s *Server) lwebTagResource(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lweb
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(time.Now())
	fn, e := st.functionByArnLocked(lcoreStr(in, "resource"))
	if e != nil {
		return nil, e
	}
	tags, ok := lcoreMergeTags(fn.tags, lcoreObj(in, "Tags"))
	if !ok {
		return nil, lwebQuota("Tag", "a web function may have at most %d tags and keys may not start with aws:", lcoreMaxTags)
	}
	fn.tags = tags
	return nil, nil
}

func (s *Server) lwebUntagResource(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lweb
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(time.Now())
	fn, e := st.functionByArnLocked(lcoreStr(in, "resource"))
	if e != nil {
		return nil, e
	}
	fn.tags = lcoreDropTags(fn.tags, lcoreStrings(lcoreList(in, "tagKeys")))
	return nil, nil
}

func (s *Server) lwebListTags(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lweb
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(time.Now())
	fn, e := st.functionByArnLocked(lcoreStr(in, "resource"))
	if e != nil {
		return nil, e
	}
	return map[string]any{"Tags": lcoreTagsOut(fn.tags)}, nil
}

func (s *Server) lwebAccountSettings(map[string]any) (map[string]any, *lcoreErr) {
	st := s.lweb
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(time.Now())
	return map[string]any{
		"accountQuotas": map[string]any{
			"maxTotalArmVCpus": float64(lwebMaxTotalArmVCpus), "maxTotalRateLimit": float64(lwebMaxTotalRate),
			"maxRevisionsPerFunction": float64(lwebMaxRevisions), "maxEndpointsPerFunction": float64(lwebMaxEndpoints),
		},
		"accountUsage": map[string]any{"functionCount": float64(len(st.functions))},
	}, nil
}
