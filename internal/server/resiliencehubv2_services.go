package server

import (
	"strings"
	"time"
)

// Resilience Hub V2 services: their system associations, policy, service
// functions with resource ARNs, input sources and assertions.

type rh2Assoc struct {
	systemArn string
	journeys  []string
}

type rh2Function struct {
	id, name, desc, criticality string
	resources                   []string
	created, updated            time.Time
}

type rh2InputSource struct {
	id, typ          string
	config           map[string]any // conformed ResourceConfiguration
	created          time.Time
	failed           bool
	errCode, errMsg  string
	resolvedStackArn string
}

type rh2Assertion struct {
	id, text         string
	created, updated time.Time
}

type rh2Service struct {
	arn, id, name, desc, policyArn, kmsKeyId string
	systems                                  []rh2Assoc
	regions                                  []string
	permission, reportConfig                 map[string]any
	depDiscovery                             string
	depChanged                               time.Time
	agentSpaceArn                            string
	agentAt                                  time.Time
	tags                                     map[string]string
	created, updated, resourcesChanged       time.Time

	functions   map[string]*rh2Function
	inputs      map[string]*rh2InputSource
	assertions  map[string]*rh2Assertion
	tests       map[string]*rh2Test
	runs        map[string]*rh2TestRun
	assessments []*rh2Assessment
	findings    map[string]*rh2Finding
	deps        map[string]*rh2Dependency
	insights    *rh2Insights
	events      []rh2Event
}

// serviceLocked finds a service and brings its async work up to date.
func (st *rh2Store) serviceLocked(arn string) (*rh2Service, *aaccErr) {
	svc := st.services[arn]
	if svc == nil {
		return nil, rh2NotFound("Service", arn)
	}
	st.advanceLocked(svc, time.Now().UTC())
	return svc, nil
}

func (svc *rh2Service) resourceArns() []string {
	seen := map[string]bool{}
	var out []string
	for _, id := range rh2SortedKeys(svc.functions) {
		for _, arn := range svc.functions[id].resources {
			if !seen[arn] {
				seen[arn] = true
				out = append(out, arn)
			}
		}
	}
	return out
}

func (svc *rh2Service) depStatus(now time.Time) string {
	if svc.depDiscovery == "ENABLED" && now.Sub(svc.depChanged) < rh2DiscoveryInitFor {
		return "INITIALIZING"
	}
	return svc.depDiscovery
}

func (svc *rh2Service) latestAssessment() *rh2Assessment {
	if n := len(svc.assessments); n > 0 {
		return svc.assessments[n-1]
	}
	return nil
}

func (svc *rh2Service) lastSuccess() *rh2Assessment {
	for i := len(svc.assessments) - 1; i >= 0; i-- {
		if svc.assessments[i].status == "SUCCESS" {
			return svc.assessments[i]
		}
	}
	return nil
}

func (svc *rh2Service) findingCounts() (open, resolved int) {
	for _, f := range svc.findings {
		switch f.status {
		case "OPEN":
			open++
		case "RESOLVED":
			resolved++
		}
	}
	return open, resolved
}

// effectivePolicyLocked is the service's own policy, else the first policy
// set on one of its user journeys.
func (st *rh2Store) effectivePolicyLocked(svc *rh2Service) *rh2Policy {
	if p := st.policies[svc.policyArn]; p != nil {
		return p
	}
	for _, a := range svc.systems {
		sys := st.systems[a.systemArn]
		if sys == nil {
			continue
		}
		for _, id := range a.journeys {
			if j := sys.journeys[id]; j != nil {
				if p := st.policies[j.policyArn]; p != nil {
					return p
				}
			}
		}
	}
	return nil
}

func rh2EffectiveValues(p *rh2Policy) map[string]any {
	out := map[string]any{}
	if p == nil {
		return out
	}
	src := func(v any) map[string]any {
		return map[string]any{"value": v, "policyName": p.name, "source": "SELF"}
	}
	if v, ok := rh2Num(p.slo, "target"); ok {
		out["availabilitySlo"] = src(v)
	}
	for prefix, targets := range map[string]map[string]any{"multiAz": p.multiAz, "multiRegion": p.multiRegion} {
		if v, ok := rh2Num(targets, "rtoInMinutes"); ok {
			out[prefix+"Rto"] = src(v)
		}
		if v, ok := rh2Num(targets, "rpoInMinutes"); ok {
			out[prefix+"Rpo"] = src(v)
		}
		if v := aaccStr(targets, "disasterRecoveryApproach"); v != "" {
			out[prefix+"DrApproach"] = src(v)
		}
	}
	if v, ok := rh2Num(p.dataRecovery, "timeBetweenBackupsInMinutes"); ok {
		out["dataRecoveryTimeBetweenBackups"] = src(v)
	}
	return out
}

func (st *rh2Store) assocOutLocked(svc *rh2Service) []any {
	out := []any{}
	for _, a := range svc.systems {
		item := map[string]any{"systemArn": a.systemArn, "userJourneyIds": rh2Clone(a.journeys)}
		if sys := st.systems[a.systemArn]; sys != nil {
			item["systemName"] = sys.name
		}
		out = append(out, item)
	}
	return out
}

func (svc *rh2Service) discoveryOut(now time.Time) map[string]any {
	out := map[string]any{"status": svc.depStatus(now), "updatedAt": c9Epoch(svc.depChanged), "eligibleResourceCount": len(svc.resourceArns())}
	if svc.depDiscovery == "DISABLED" {
		out["message"] = "Dependency discovery is disabled for this service"
	}
	return out
}

func (svc *rh2Service) agentOut(now time.Time) map[string]any {
	if svc.agentSpaceArn == "" {
		return nil
	}
	parts := strings.Split(svc.agentSpaceArn, ":")
	out := map[string]any{"agentSpaceArn": svc.agentSpaceArn, "agentSpaceId": rh2Tail(svc.agentSpaceArn, "/"), "status": "CONNECTING"}
	if len(parts) > 3 {
		out["region"] = parts[3]
	}
	if now.Sub(svc.agentAt) >= rh2AgentConnectFor {
		out["status"] = "CONNECTED"
		out["connectedAt"] = c9Epoch(svc.agentAt.Add(rh2AgentConnectFor))
		out["operatorAppUrl"] = "https://aidevops.console.aws.amazon.com/agentspaces/" + rh2Tail(svc.agentSpaceArn, "/")
	}
	return out
}

func (svc *rh2Service) discoveryStatusOut() map[string]any {
	if len(svc.inputs) == 0 {
		return map[string]any{"status": "NOT_STARTED"}
	}
	out := map[string]any{"status": "SUCCEEDED"}
	var last time.Time
	failed, ok := 0, 0
	for _, id := range rh2SortedKeys(svc.inputs) {
		src := svc.inputs[id]
		if src.created.After(last) {
			last = src.created
		}
		if src.failed {
			failed++
			out["errorCode"], out["errorMessage"] = src.errCode, src.errMsg
		} else {
			ok++
		}
	}
	switch {
	case failed > 0 && ok > 0:
		out["status"] = "COMPLETED_WITH_FAILURES"
	case failed > 0:
		out["status"] = "FAILED"
	}
	out["lastRunAt"] = c9Epoch(last)
	return out
}

func (st *rh2Store) serviceOutLocked(svc *rh2Service, summary bool) map[string]any {
	now := time.Now().UTC()
	open, resolved := svc.findingCounts()
	status := "NOT_STARTED"
	if a := svc.latestAssessment(); a != nil {
		status = a.status
	}
	out := map[string]any{
		"serviceArn": svc.arn, "name": svc.name, "associatedSystems": st.assocOutLocked(svc), "regions": rh2Clone(svc.regions),
		"assessmentStatus": status, "openFindingsCount": open, "resolvedFindingsCount": resolved,
		"dependencyDiscovery": svc.discoveryOut(now), "accountId": aaccAccount,
		"createdAt": c9Epoch(svc.created), "updatedAt": c9Epoch(svc.updated),
	}
	rh2Put(out, "policyArn", svc.policyArn)
	if a := svc.lastSuccess(); a != nil {
		out["achievability"] = rh2Clone(a.achievability)
	}
	agent := svc.agentOut(now)
	if summary {
		if agent != nil {
			out["devOpsAgentStatus"], out["devOpsAgentSpaceArn"] = agent["status"], svc.agentSpaceArn
		}
		return out
	}
	rh2Put(out, "description", svc.desc)
	rh2Put(out, "permissionModel", svc.permission)
	rh2Put(out, "reportConfiguration", svc.reportConfig)
	rh2Put(out, "kmsKeyId", svc.kmsKeyId)
	rh2Put(out, "devOpsAgentConfiguration", agent)
	out["effectivePolicyValues"] = rh2EffectiveValues(st.effectivePolicyLocked(svc))
	out["tags"] = aaccTagsOut(svc.tags)
	n := len(svc.resourceArns())
	out["estimatedAssessmentCost"] = map[string]any{"amount": float64(n) * 0.25, "currency": "USD"}
	out["resourceDiscovery"] = svc.discoveryStatusOut()
	if a := svc.lastSuccess(); a != nil {
		out["rerunAssessment"] = svc.resourcesChanged.After(a.started)
	} else {
		out["rerunAssessment"] = n > 0
	}
	return out
}

// parseAssocLocked checks associatedSystems against stored systems and
// journeys.
func (st *rh2Store) parseAssocLocked(in map[string]any) ([]rh2Assoc, *aaccErr) {
	list, _ := in["associatedSystems"].([]any)
	out := make([]rh2Assoc, 0, len(list))
	seen := map[string]bool{}
	for _, item := range list {
		m, _ := item.(map[string]any)
		arn := aaccStr(m, "systemArn")
		sys, err := st.systemLocked(arn)
		if err != nil {
			return nil, err
		}
		if seen[arn] {
			return nil, rh2Invalid("associatedSystems", "system %s is listed more than once", arn)
		}
		seen[arn] = true
		journeys := aaccStrings(m, "userJourneyIds")
		for _, id := range journeys {
			if sys.journeys[id] == nil {
				return nil, rh2NotFound("UserJourney", id)
			}
		}
		out = append(out, rh2Assoc{systemArn: arn, journeys: journeys})
	}
	return out, nil
}

func (st *rh2Store) servicePolicyEvent(associated bool, policyArn, reason string) rh2Event {
	name := ""
	if p := st.policies[policyArn]; p != nil {
		name = p.name
	}
	meta := map[string]any{"policyName": name, "policyArn": policyArn, "policyOwnerAccountId": aaccAccount, "policySource": "SELF"}
	if associated {
		return rh2Event{typ: "SERVICE_POLICY_ASSOCIATED", title: "Policy associated", desc: "Policy " + name + " was associated",
			meta: map[string]any{"servicePolicyAssociated": meta}}
	}
	meta["reason"] = reason
	return rh2Event{typ: "SERVICE_POLICY_DISASSOCIATED", title: "Policy disassociated", desc: "Policy " + name + " was disassociated",
		meta: map[string]any{"servicePolicyDisassociated": meta}}
}

// setPolicyLocked moves the service to policyArn, recording events on the
// service and on both policies.
func (st *rh2Store) setPolicyLocked(svc *rh2Service, policyArn string) {
	if policyArn == svc.policyArn {
		return
	}
	if old := st.policies[svc.policyArn]; old != nil {
		svc.events = rh2AddEvent(svc.events, st.servicePolicyEvent(false, old.arn, "REPLACED_BY_UPDATE"))
		old.events = rh2AddEvent(old.events, rh2Event{typ: "POLICY_DETACHED_FROM_SERVICE", title: "Policy detached",
			desc: "Policy was detached from service " + svc.name,
			meta: map[string]any{"policyDetachedFromService": map[string]any{"serviceArn": svc.arn, "accountId": aaccAccount}}})
	}
	svc.policyArn = policyArn
	if p := st.policies[policyArn]; p != nil {
		svc.events = rh2AddEvent(svc.events, st.servicePolicyEvent(true, p.arn, ""))
		p.events = rh2AddEvent(p.events, rh2Event{typ: "POLICY_ATTACHED_TO_SERVICE", title: "Policy attached",
			desc: "Policy was attached to service " + svc.name,
			meta: map[string]any{"policyAttachedToService": map[string]any{"serviceArn": svc.arn, "accountId": aaccAccount}}})
	}
}

// setSystemsLocked replaces the service's system associations, recording
// events on the service and on each system gained or lost.
func (st *rh2Store) setSystemsLocked(svc *rh2Service, assoc []rh2Assoc) {
	had := map[string]bool{}
	for _, a := range svc.systems {
		had[a.systemArn] = true
	}
	has := map[string]bool{}
	for _, a := range assoc {
		has[a.systemArn] = true
		if had[a.systemArn] {
			continue
		}
		sys := st.systems[a.systemArn]
		names := []any{}
		for _, id := range a.journeys {
			names = append(names, sys.journeys[id].name)
		}
		svc.events = rh2AddEvent(svc.events, rh2Event{typ: "SERVICE_SYSTEM_ASSOCIATED", title: "System associated",
			desc: "Service was associated with system " + sys.name,
			meta: map[string]any{"serviceSystemAssociated": map[string]any{"systemName": sys.name, "systemArn": sys.arn}}})
		sys.events = rh2AddEvent(sys.events, rh2Event{typ: "SYSTEM_SERVICE_ASSOCIATED", title: "Service associated",
			desc: "Service " + svc.name + " was associated",
			meta: map[string]any{"systemServiceAssociated": map[string]any{"serviceName": svc.name, "serviceArn": svc.arn, "userJourneys": names}}})
	}
	for _, a := range svc.systems {
		if has[a.systemArn] {
			continue
		}
		sys := st.systems[a.systemArn]
		if sys == nil {
			continue
		}
		names := []any{}
		for _, id := range a.journeys {
			if j := sys.journeys[id]; j != nil {
				names = append(names, j.name)
			}
		}
		svc.events = rh2AddEvent(svc.events, rh2Event{typ: "SERVICE_SYSTEM_DISASSOCIATED", title: "System disassociated",
			desc: "Service was disassociated from system " + sys.name,
			meta: map[string]any{"serviceSystemDisassociated": map[string]any{"systemId": sys.id, "systemName": sys.name, "systemArn": sys.arn}}})
		sys.events = rh2AddEvent(sys.events, rh2Event{typ: "SYSTEM_SERVICE_DISASSOCIATED", title: "Service disassociated",
			desc: "Service " + svc.name + " was disassociated",
			meta: map[string]any{"systemServiceDisassociated": map[string]any{"serviceName": svc.name, "serviceArn": svc.arn, "userJourneysAffected": names}}})
	}
	svc.systems = assoc
}

// rh2ServiceSettings checks the settable members shared by CreateService,
// UpdateService and ImportApp.
func rh2ServiceSettings(in map[string]any) *aaccErr {
	for _, out := range rh2ReportOutputs(rh2CloneMap(in, "reportConfiguration")) {
		if aaccStr(out, "bucketOwner") == "" {
			return rh2Invalid("reportConfiguration", "each report output needs an S3 bucket path and owner")
		}
	}
	return nil
}

func rh2ReportOutputs(cfg map[string]any) []map[string]any {
	list, _ := cfg["reportOutputs"].([]any)
	var out []map[string]any
	for _, item := range list {
		m, _ := item.(map[string]any)
		if s3 := aaccMap(m, "s3"); s3 != nil {
			out = append(out, s3)
		}
	}
	return out
}

func (st *rh2Store) newServiceLocked(in map[string]any, name string) (*rh2Service, *aaccErr) {
	for _, other := range st.services {
		if other.name == name {
			return nil, aaccConflict("a service named %s already exists", name)
		}
	}
	if len(st.services) >= rh2MaxServices {
		return nil, aaccQuota("an account can have at most %d services", rh2MaxServices)
	}
	if err := st.checkPolicyRefLocked(in); err != nil {
		return nil, err
	}
	assoc, err := st.parseAssocLocked(in)
	if err != nil {
		return nil, err
	}
	if err := rh2ServiceSettings(in); err != nil {
		return nil, err
	}
	tags, err := rh2CreateTags(in)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	id := rh2NewID()
	svc := &rh2Service{
		arn: rh2ArnPrefix + "service/" + id, id: id, name: name, desc: aaccStr(in, "description"), kmsKeyId: aaccStr(in, "kmsKeyId"),
		regions: aaccStrings(in, "regions"), permission: rh2CloneMap(in, "permissionModel"), reportConfig: rh2CloneMap(in, "reportConfiguration"),
		depDiscovery: "DISABLED", depChanged: now, tags: tags, created: now, updated: now,
		functions: map[string]*rh2Function{}, inputs: map[string]*rh2InputSource{}, assertions: map[string]*rh2Assertion{},
		tests: map[string]*rh2Test{}, runs: map[string]*rh2TestRun{}, findings: map[string]*rh2Finding{}, deps: map[string]*rh2Dependency{},
	}
	if aaccStr(in, "dependencyDiscovery") == "ENABLED" {
		svc.depDiscovery = "ENABLED"
	}
	if agent := aaccStr(aaccMap(in, "devOpsAgentConfiguration"), "agentSpaceArn"); agent != "" {
		svc.agentSpaceArn, svc.agentAt = agent, now
	}
	svc.events = rh2AddEvent(nil, rh2Event{typ: "SERVICE_CREATED", title: "Service created", desc: "Service " + name + " was created",
		meta: map[string]any{"serviceCreated": map[string]any{}}})
	st.services[svc.arn] = svc
	st.setSystemsLocked(svc, assoc)
	st.setPolicyLocked(svc, aaccStr(in, "policyArn"))
	return svc, nil
}

func (s *Server) rh2CreateService(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	if arn, ok := st.idempotent("CreateService", c.in); ok && st.services[arn] != nil {
		return map[string]any{"service": st.serviceOutLocked(st.services[arn], false)}, nil
	}
	if len(aaccStrings(c.in, "regions")) == 0 {
		return nil, rh2Invalid("regions", "at least one Region is required")
	}
	svc, err := st.newServiceLocked(c.in, aaccStr(c.in, "name"))
	if err != nil {
		return nil, err
	}
	st.remember("CreateService", c.in, svc.arn)
	return map[string]any{"service": st.serviceOutLocked(svc, false)}, nil
}

func (s *Server) rh2GetService(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, err := st.serviceLocked(aaccStr(c.in, "serviceArn"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"service": st.serviceOutLocked(svc, false)}, nil
}

func (s *Server) rh2UpdateService(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, err := st.serviceLocked(aaccStr(c.in, "serviceArn"))
	if err != nil {
		return nil, err
	}
	if err := st.checkPolicyRefLocked(c.in); err != nil {
		return nil, err
	}
	if err := rh2ServiceSettings(c.in); err != nil {
		return nil, err
	}
	var assoc []rh2Assoc
	if _, ok := c.in["associatedSystems"]; ok {
		if assoc, err = st.parseAssocLocked(c.in); err != nil {
			return nil, err
		}
	}
	now := time.Now().UTC()
	if _, ok := c.in["description"]; ok {
		svc.desc = aaccStr(c.in, "description")
	}
	if _, ok := c.in["associatedSystems"]; ok {
		st.setSystemsLocked(svc, assoc)
	}
	if p := aaccStr(c.in, "policyArn"); p != "" {
		st.setPolicyLocked(svc, p)
	}
	if regions := aaccStrings(c.in, "regions"); len(regions) > 0 {
		svc.regions = regions
	}
	if v := rh2CloneMap(c.in, "permissionModel"); v != nil {
		svc.permission = v
	}
	if v := rh2CloneMap(c.in, "reportConfiguration"); v != nil {
		svc.reportConfig = v
	}
	if d := aaccStr(c.in, "dependencyDiscovery"); d != "" && d != svc.depDiscovery {
		svc.depDiscovery, svc.depChanged = d, now
	}
	if _, ok := c.in["devOpsAgentConfiguration"]; ok {
		agent := aaccStr(aaccMap(c.in, "devOpsAgentConfiguration"), "agentSpaceArn")
		if agent != svc.agentSpaceArn {
			svc.agentSpaceArn, svc.agentAt = agent, now
		}
	}
	svc.updated = now
	return map[string]any{"service": st.serviceOutLocked(svc, false)}, nil
}

func (s *Server) rh2DeleteService(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, err := st.serviceLocked(aaccStr(c.in, "serviceArn"))
	if err != nil {
		return nil, err
	}
	for _, run := range svc.runs {
		if !run.finished() {
			return nil, aaccConflict("test run %s is still %s; stop it first", run.id, run.status)
		}
	}
	st.setSystemsLocked(svc, nil)
	st.setPolicyLocked(svc, "")
	delete(st.services, svc.arn)
	return map[string]any{"serviceArn": svc.arn}, nil
}

func (s *Server) rh2ListServices(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	sysArn, journey := aaccStr(c.in, "systemArn"), aaccStr(c.in, "userJourneyId")
	status, policy, acct := aaccStr(c.in, "assessmentStatus"), aaccStr(c.in, "policyArn"), aaccStr(c.in, "accountId")
	items := []any{}
	if aaccStr(c.in, "ouId") == "" && (acct == "" || acct == aaccAccount) {
		for _, arn := range rh2SortedKeys(st.services) {
			svc, _ := st.serviceLocked(arn)
			if !rh2ServiceMatches(svc, sysArn, journey) || (policy != "" && svc.policyArn != policy) {
				continue
			}
			out := st.serviceOutLocked(svc, true)
			if status != "" && out["assessmentStatus"] != status {
				continue
			}
			items = append(items, out)
		}
	}
	start, end, next, err := rh2Page(c.in, len(items))
	if err != nil {
		return nil, err
	}
	return map[string]any{"serviceSummaries": rh2Slice(items, start, end), "nextToken": next}, nil
}

func rh2ServiceMatches(svc *rh2Service, sysArn, journey string) bool {
	if sysArn == "" && journey == "" {
		return true
	}
	for _, a := range svc.systems {
		if (sysArn == "" || a.systemArn == sysArn) && (journey == "" || rh2Contains(a.journeys, journey)) {
			return true
		}
	}
	return false
}

func (s *Server) rh2ListServiceEvents(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, err := st.serviceLocked(aaccStr(c.in, "serviceArn"))
	if err != nil {
		return nil, err
	}
	return rh2ListEvents(c.in, svc.events, "serviceArn", svc.arn)
}

// ImportApp creates a service from a Resilience Hub (v1) application: its
// name, description and invoker role; Region us-east-1.
func (s *Server) rh2ImportApp(c *aaccCall) (map[string]any, *aaccErr) {
	v1Arn := aaccStr(c.in, "v1AppArn")
	app, ok := s.rh2ReadV1App(v1Arn)
	if !ok {
		return nil, rh2NotFound("App", v1Arn)
	}
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	if arn, ok := st.idempotent("ImportApp", c.in); ok && st.services[arn] != nil {
		return map[string]any{"service": st.serviceOutLocked(st.services[arn], false)}, nil
	}
	in := map[string]any{
		"description": app.desc, "regions": []any{aaccRegion},
		"permissionModel": map[string]any{"invokerRoleName": app.role},
	}
	for _, k := range []string{"policyArn", "kmsKeyId", "associatedSystems", "tags"} {
		if v, ok := c.in[k]; ok {
			in[k] = v
		}
	}
	svc, err := st.newServiceLocked(in, app.name)
	if err != nil {
		return nil, err
	}
	st.remember("ImportApp", c.in, svc.arn)
	return map[string]any{"service": st.serviceOutLocked(svc, false)}, nil
}

type rh2V1App struct{ name, desc, role string }

// rh2ReadV1App reads the application from the Resilience Hub (v1) store,
// under that store's lock only.
func (s *Server) rh2ReadV1App(arn string) (rh2V1App, bool) {
	v1 := s.resiliencehub
	if v1 == nil {
		return rh2V1App{}, false
	}
	v1.mu.Lock()
	defer v1.mu.Unlock()
	if rhString(v1.app["appArn"], "") != arn {
		return rh2V1App{}, false
	}
	app := rh2V1App{
		name: rh2EntityName(rhString(v1.app["name"], "imported-app")),
		desc: rh2ClipTo(rhString(v1.app["description"], ""), 615), role: rh2DefaultInvokerRole,
	}
	if pm, _ := v1.app["permissionModel"].(map[string]any); pm != nil {
		if role := rhString(pm["invokerRoleName"], ""); role != "" && len(role) <= 576 {
			app.role = role
		}
	}
	return app, true
}

// ---- service functions ----

func (svc *rh2Service) functionOut(f *rh2Function) map[string]any {
	out := map[string]any{
		"serviceArn": svc.arn, "serviceFunctionId": f.id, "name": f.name, "criticality": f.criticality,
		"resourceCount": len(f.resources), "source": "USER", "createdAt": c9Epoch(f.created), "updatedAt": c9Epoch(f.updated),
	}
	rh2Put(out, "description", f.desc)
	return out
}

func (st *rh2Store) functionLocked(in map[string]any) (*rh2Service, *rh2Function, *aaccErr) {
	svc, err := st.serviceLocked(aaccStr(in, "serviceArn"))
	if err != nil {
		return nil, nil, err
	}
	id := aaccStr(in, "serviceFunctionId")
	if f := svc.functions[id]; f != nil {
		return svc, f, nil
	}
	return nil, nil, rh2NotFound("ServiceFunction", id)
}

func rh2FunctionEvent(typ, title string, f *rh2Function, extra map[string]any) rh2Event {
	meta := map[string]any{"serviceFunctionId": f.id, "serviceFunctionName": f.name}
	for k, v := range extra {
		meta[k] = v
	}
	key := map[string]string{
		"SERVICE_FUNCTION_CREATED": "serviceFunctionCreated", "SERVICE_FUNCTION_UPDATED": "serviceFunctionUpdated",
		"SERVICE_FUNCTION_DELETED": "serviceFunctionDeleted", "SERVICE_FUNCTION_RESOURCES_ADDED": "serviceFunctionResourcesAdded",
		"SERVICE_FUNCTION_RESOURCES_REMOVED": "serviceFunctionResourcesRemoved",
	}[typ]
	return rh2Event{typ: typ, title: title, desc: title + ": " + f.name, meta: map[string]any{key: meta}}
}

func (s *Server) rh2CreateServiceFunction(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, err := st.serviceLocked(aaccStr(c.in, "serviceArn"))
	if err != nil {
		return nil, err
	}
	if id, ok := st.idempotent("CreateServiceFunction", c.in); ok && svc.functions[id] != nil {
		return map[string]any{"serviceFunction": svc.functionOut(svc.functions[id])}, nil
	}
	name := aaccStr(c.in, "name")
	for _, f := range svc.functions {
		if f.name == name {
			return nil, aaccConflict("service %s already has a function named %s", svc.name, name)
		}
	}
	if len(svc.functions) >= rh2MaxFunctions {
		return nil, aaccQuota("a service can have at most %d service functions", rh2MaxFunctions)
	}
	now := time.Now().UTC()
	f := &rh2Function{id: rh2NewID(), name: name, desc: aaccStr(c.in, "description"), criticality: aaccStr(c.in, "criticality"), created: now, updated: now}
	svc.functions[f.id] = f
	svc.events = rh2AddEvent(svc.events, rh2FunctionEvent("SERVICE_FUNCTION_CREATED", "Service function created", f, nil))
	st.remember("CreateServiceFunction", c.in, f.id)
	return map[string]any{"serviceFunction": svc.functionOut(f)}, nil
}

func (s *Server) rh2UpdateServiceFunction(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, f, err := st.functionLocked(c.in)
	if err != nil {
		return nil, err
	}
	if name := aaccStr(c.in, "name"); name != "" && name != f.name {
		for _, other := range svc.functions {
			if other.name == name {
				return nil, aaccConflict("service %s already has a function named %s", svc.name, name)
			}
		}
		f.name = name
	}
	if _, ok := c.in["description"]; ok {
		f.desc = aaccStr(c.in, "description")
	}
	if v := aaccStr(c.in, "criticality"); v != "" {
		f.criticality = v
	}
	f.updated = time.Now().UTC()
	svc.events = rh2AddEvent(svc.events, rh2FunctionEvent("SERVICE_FUNCTION_UPDATED", "Service function updated", f, nil))
	return map[string]any{"serviceFunction": svc.functionOut(f)}, nil
}

func (s *Server) rh2DeleteServiceFunction(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, f, err := st.functionLocked(c.in)
	if err != nil {
		return nil, err
	}
	delete(svc.functions, f.id)
	if len(f.resources) > 0 {
		svc.resourcesChanged = time.Now().UTC()
	}
	svc.events = rh2AddEvent(svc.events, rh2FunctionEvent("SERVICE_FUNCTION_DELETED", "Service function deleted", f, nil))
	return map[string]any{"serviceFunctionId": f.id}, nil
}

func (s *Server) rh2ListServiceFunctions(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, err := st.serviceLocked(aaccStr(c.in, "serviceArn"))
	if err != nil {
		return nil, err
	}
	items := []any{}
	for _, id := range rh2SortedKeys(svc.functions) {
		items = append(items, svc.functionOut(svc.functions[id]))
	}
	start, end, next, perr := rh2Page(c.in, len(items))
	if perr != nil {
		return nil, perr
	}
	return map[string]any{"serviceFunctions": rh2Slice(items, start, end), "nextToken": next}, nil
}

// rh2ResourceList reads the resource ARNs of a request.
func rh2ResourceList(in map[string]any) ([]string, *aaccErr) {
	list := aaccStrings(in, "resources")
	for _, arn := range list {
		if !strings.HasPrefix(arn, "arn:") || len(strings.SplitN(arn, ":", 6)) < 6 || len(arn) > 2048 {
			return nil, rh2Invalid("resources", "%q is not a resource ARN", rh2ClipTo(arn, 100))
		}
	}
	return list, nil
}

func (s *Server) rh2CreateServiceFunctionResources(c *aaccCall) (map[string]any, *aaccErr) {
	list, err := rh2ResourceList(c.in)
	if err != nil {
		return nil, err
	}
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, f, err := st.functionLocked(c.in)
	if err != nil {
		return nil, err
	}
	merged := append([]string{}, f.resources...)
	added := []any{}
	for _, arn := range list {
		if !rh2Contains(merged, arn) {
			merged = append(merged, arn)
			added = append(added, arn)
		}
	}
	if len(merged) > rh2MaxFunctionRes {
		return nil, rh2Invalid("resources", "a service function can have at most %d resources", rh2MaxFunctionRes)
	}
	if len(added) > 0 {
		f.resources, f.updated = merged, time.Now().UTC()
		svc.resourcesChanged = f.updated
		svc.events = rh2AddEvent(svc.events, rh2FunctionEvent("SERVICE_FUNCTION_RESOURCES_ADDED", "Service function resources added", f,
			map[string]any{"resourcesAdded": added}))
	}
	return map[string]any{"serviceArn": svc.arn, "serviceFunctionId": f.id, "resources": rh2Clone(f.resources)}, nil
}

func (s *Server) rh2DeleteServiceFunctionResources(c *aaccCall) (map[string]any, *aaccErr) {
	list, err := rh2ResourceList(c.in)
	if err != nil {
		return nil, err
	}
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, f, err := st.functionLocked(c.in)
	if err != nil {
		return nil, err
	}
	for _, arn := range list {
		if !rh2Contains(f.resources, arn) {
			return nil, rh2NotFound("Resource", arn)
		}
	}
	kept := make([]string, 0, len(f.resources))
	for _, arn := range f.resources {
		if !rh2Contains(list, arn) {
			kept = append(kept, arn)
		}
	}
	f.resources, f.updated = kept, time.Now().UTC()
	svc.resourcesChanged = f.updated
	svc.events = rh2AddEvent(svc.events, rh2FunctionEvent("SERVICE_FUNCTION_RESOURCES_REMOVED", "Service function resources removed", f,
		map[string]any{"resourcesRemoved": rh2Clone(list)}))
	return map[string]any{"serviceArn": svc.arn, "serviceFunctionId": f.id, "resources": rh2Clone(f.resources)}, nil
}

// ---- input sources ----

var rh2InputTypes = map[string]string{
	"resourceTags": "TAGS", "cfnStackArn": "CFN_STACK", "tfStateFileUrl": "TERRAFORM", "eks": "EKS", "designFileS3Url": "DESIGN_FILE",
}

func (svc *rh2Service) inputOut(src *rh2InputSource) map[string]any {
	out := map[string]any{"inputSourceId": src.id, "type": src.typ, "createdAt": c9Epoch(src.created)}
	for k, v := range src.config {
		out[k] = rh2Clone(v)
	}
	return out
}

// rh2StackExists reports whether CloudFormation holds the stack (by ARN).
func (s *Server) rh2StackExists(arn string) bool {
	cfn := s.cloudformation
	if cfn == nil {
		return false
	}
	cfn.mu.Lock()
	defer cfn.mu.Unlock()
	for _, stack := range cfn.stacks {
		if stack == arn {
			return true
		}
	}
	return false
}

func (s *Server) rh2CreateInputSource(c *aaccCall) (map[string]any, *aaccErr) {
	cfg := rh2CloneMap(c.in, "resourceConfiguration")
	if len(cfg) != 1 {
		return nil, rh2Invalid("resourceConfiguration", "exactly one of resourceTags, cfnStackArn, tfStateFileUrl, eks or designFileS3Url is required")
	}
	var typ string
	for k := range cfg {
		typ = rh2InputTypes[k]
	}
	stackFound := false
	if stack := aaccStr(cfg, "cfnStackArn"); stack != "" {
		stackFound = s.rh2StackExists(stack) // CloudFormation's lock, before ours
	}
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, err := st.serviceLocked(aaccStr(c.in, "serviceArn"))
	if err != nil {
		return nil, err
	}
	if id, ok := st.idempotent("CreateInputSource", c.in); ok && svc.inputs[id] != nil {
		return map[string]any{"serviceArn": svc.arn, "inputSourceId": id}, nil
	}
	for _, src := range svc.inputs {
		if rh2SameJSON(src.config, cfg) {
			return nil, aaccConflict("service %s already has this input source (%s)", svc.name, src.id)
		}
	}
	if len(svc.inputs) >= rh2MaxInputSources {
		return nil, aaccQuota("a service can have at most %d input sources", rh2MaxInputSources)
	}
	src := &rh2InputSource{id: rh2NewID(), typ: typ, config: cfg, created: time.Now().UTC()}
	if typ == "CFN_STACK" && !stackFound {
		src.failed, src.errCode, src.errMsg = true, "STACK_NOT_FOUND", "CloudFormation stack "+aaccStr(cfg, "cfnStackArn")+" was not found"
	}
	svc.inputs[src.id] = src
	svc.events = rh2AddEvent(svc.events, rh2Event{typ: "SERVICE_INPUT_SOURCES_UPDATED", title: "Input sources updated",
		desc: "Input source " + src.id + " (" + typ + ") was added", meta: map[string]any{"serviceInputSourcesUpdated": map[string]any{}}})
	st.remember("CreateInputSource", c.in, src.id)
	return map[string]any{"serviceArn": svc.arn, "inputSourceId": src.id}, nil
}

func rh2SameJSON(a, b any) bool {
	return aaccClip(rh2JSON(a), 1<<16) == aaccClip(rh2JSON(b), 1<<16)
}

func (s *Server) rh2DeleteInputSource(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, err := st.serviceLocked(aaccStr(c.in, "serviceArn"))
	if err != nil {
		return nil, err
	}
	id := aaccStr(c.in, "inputSourceId")
	if svc.inputs[id] == nil {
		return nil, rh2NotFound("InputSource", id)
	}
	delete(svc.inputs, id)
	svc.events = rh2AddEvent(svc.events, rh2Event{typ: "SERVICE_INPUT_SOURCES_UPDATED", title: "Input sources updated",
		desc: "Input source " + id + " was removed", meta: map[string]any{"serviceInputSourcesUpdated": map[string]any{}}})
	return map[string]any{"serviceArn": svc.arn, "inputSourceId": id}, nil
}

func (s *Server) rh2ListInputSources(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, err := st.serviceLocked(aaccStr(c.in, "serviceArn"))
	if err != nil {
		return nil, err
	}
	typ := aaccStr(c.in, "type")
	items := []any{}
	for _, id := range rh2SortedKeys(svc.inputs) {
		if src := svc.inputs[id]; typ == "" || src.typ == typ {
			items = append(items, svc.inputOut(src))
		}
	}
	start, end, next, perr := rh2Page(c.in, len(items))
	if perr != nil {
		return nil, perr
	}
	return map[string]any{"inputSourceSummaries": rh2Slice(items, start, end), "nextToken": next}, nil
}

// ---- assertions ----

func (svc *rh2Service) assertionOut(a *rh2Assertion) map[string]any {
	return map[string]any{"serviceArn": svc.arn, "assertionId": a.id, "text": a.text, "source": "USER",
		"createdAt": c9Epoch(a.created), "updatedAt": c9Epoch(a.updated)}
}

func rh2AssertionEvent(typ, title string, a *rh2Assertion) rh2Event {
	key := map[string]string{"ASSERTION_CREATED": "assertionCreated", "ASSERTION_UPDATED": "assertionUpdated", "ASSERTION_DELETED": "assertionDeleted"}[typ]
	return rh2Event{typ: typ, title: title, desc: title + ": " + rh2ClipTo(a.text, 100),
		meta: map[string]any{key: map[string]any{"assertionId": a.id, "assertionName": rh2ClipTo(a.text, 100)}}}
}

func (st *rh2Store) assertionLocked(in map[string]any) (*rh2Service, *rh2Assertion, *aaccErr) {
	svc, err := st.serviceLocked(aaccStr(in, "serviceArn"))
	if err != nil {
		return nil, nil, err
	}
	id := aaccStr(in, "assertionId")
	if a := svc.assertions[id]; a != nil {
		return svc, a, nil
	}
	return nil, nil, rh2NotFound("Assertion", id)
}

func (s *Server) rh2CreateAssertion(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, err := st.serviceLocked(aaccStr(c.in, "serviceArn"))
	if err != nil {
		return nil, err
	}
	if id, ok := st.idempotent("CreateAssertion", c.in); ok && svc.assertions[id] != nil {
		return map[string]any{"assertion": svc.assertionOut(svc.assertions[id])}, nil
	}
	text := aaccStr(c.in, "text")
	for _, a := range svc.assertions {
		if a.text == text {
			return nil, aaccConflict("service %s already has this assertion (%s)", svc.name, a.id)
		}
	}
	if len(svc.assertions) >= rh2MaxAssertions {
		return nil, aaccQuota("a service can have at most %d assertions", rh2MaxAssertions)
	}
	now := time.Now().UTC()
	a := &rh2Assertion{id: rh2NewID(), text: text, created: now, updated: now}
	svc.assertions[a.id] = a
	svc.events = rh2AddEvent(svc.events, rh2AssertionEvent("ASSERTION_CREATED", "Assertion created", a))
	st.remember("CreateAssertion", c.in, a.id)
	return map[string]any{"assertion": svc.assertionOut(a)}, nil
}

func (s *Server) rh2UpdateAssertion(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, a, err := st.assertionLocked(c.in)
	if err != nil {
		return nil, err
	}
	if text := aaccStr(c.in, "text"); text != "" {
		a.text = text
	}
	a.updated = time.Now().UTC()
	svc.events = rh2AddEvent(svc.events, rh2AssertionEvent("ASSERTION_UPDATED", "Assertion updated", a))
	return map[string]any{"assertion": svc.assertionOut(a)}, nil
}

func (s *Server) rh2DeleteAssertion(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, a, err := st.assertionLocked(c.in)
	if err != nil {
		return nil, err
	}
	delete(svc.assertions, a.id)
	svc.events = rh2AddEvent(svc.events, rh2AssertionEvent("ASSERTION_DELETED", "Assertion deleted", a))
	return map[string]any{"assertionId": a.id}, nil
}

func (s *Server) rh2ListAssertions(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, err := st.serviceLocked(aaccStr(c.in, "serviceArn"))
	if err != nil {
		return nil, err
	}
	src := aaccStr(c.in, "source")
	items := []any{}
	if src == "" || src == "USER" {
		for _, id := range rh2SortedKeys(svc.assertions) {
			items = append(items, svc.assertionOut(svc.assertions[id]))
		}
	}
	start, end, next, perr := rh2Page(c.in, len(items))
	if perr != nil {
		return nil, perr
	}
	return map[string]any{"assertions": rh2Slice(items, start, end), "nextToken": next}, nil
}
