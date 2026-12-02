package server

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/stackyard/stackyard/internal/services/rds"
)

// Resilience Hub V2 resource resolution and everything derived from it:
// failure-mode assessments and findings, dependencies and their insights,
// topology edges and the resource listing.

// rh2Res is one resource ARN resolved against the Stackyard stores.
type rh2Res struct {
	arn, service, region, account string
	typ, cfnType, name            string // e.g. aws:ec2:instance, AWS::EC2::Instance, i-0abc
	supported, found              bool   // a store Stackyard can check; the resource is there
	az, parent                    string
	attrs                         map[string]string
}

var rh2CfnTypes = map[string]string{
	"aws:ec2:instance": "AWS::EC2::Instance", "aws:rds:db": "AWS::RDS::DBInstance", "aws:rds:cluster": "AWS::RDS::DBCluster",
	"aws:lambda:function": "AWS::Lambda::Function", "aws:dynamodb:table": "AWS::DynamoDB::Table",
}

// rh2ParseArn classifies an ARN without touching any store.
func rh2ParseArn(arn string) rh2Res {
	parts := strings.SplitN(arn, ":", 6)
	res := rh2Res{arn: arn, attrs: map[string]string{}}
	if len(parts) < 6 {
		return res
	}
	res.service, res.region, res.account = parts[2], parts[3], parts[4]
	rest := parts[5]
	kind, name := rest, rest
	if i := strings.IndexAny(rest, "/:"); i >= 0 {
		kind, name = rest[:i], rest[i+1:]
	}
	if res.service == "lambda" {
		name, _, _ = strings.Cut(name, ":")
	}
	res.typ, res.name = "aws:"+res.service+":"+kind, name
	res.cfnType = rh2CfnTypes[res.typ]
	if res.cfnType == "" {
		res.cfnType = "AWS::" + strings.ToUpper(res.service) + "::" + rh2Title(kind)
	}
	return res
}

func rh2Title(v string) string {
	var b strings.Builder
	upper := true
	for _, r := range v {
		if r == '-' || r == '_' {
			upper = true
			continue
		}
		if upper && r >= 'a' && r <= 'z' {
			r -= 'a' - 'A'
		}
		upper = false
		b.WriteRune(r)
	}
	return b.String()
}

// rh2Resolve looks each ARN up in its service's store. It must be called
// without the Resilience Hub V2 lock held; at most rh2MaxResolve ARNs are
// resolved (the rest stay unresolved).
func (s *Server) rh2Resolve(arns []string) map[string]rh2Res {
	out := make(map[string]rh2Res, len(arns))
	for i, arn := range arns {
		res := rh2ParseArn(arn)
		if i < rh2MaxResolve && res.account == aaccAccount {
			s.rh2ResolveOne(&res)
		}
		out[arn] = res
	}
	return out
}

func (s *Server) rh2ResolveOne(res *rh2Res) {
	switch res.typ {
	case "aws:ec2:instance":
		if s.ec2 == nil {
			return
		}
		res.supported = true
		for _, rsv := range s.ec2.DescribeInstances([]string{res.name}) {
			for _, inst := range rsv.Instances {
				if inst.ID == res.name && inst.StateName != "terminated" {
					res.found, res.az, res.parent = true, inst.AvailabilityZone, inst.VpcID
					res.attrs["state"], res.attrs["instanceType"], res.attrs["subnetId"] = inst.StateName, inst.InstanceType, inst.SubnetID
				}
			}
		}
	case "aws:rds:db":
		if s.rds == nil {
			return
		}
		res.supported = true
		list, _, err := s.rds.DescribeDBInstances(rds.DescribeDBInstancesInput{Identifier: res.name})
		if err != nil || len(list) == 0 {
			return
		}
		db := list[0]
		res.found, res.az = true, db.AvailabilityZone
		res.attrs["backupRetentionPeriod"] = strconv.Itoa(db.BackupRetentionPeriod)
		res.attrs["endpoint"], res.attrs["cluster"], res.attrs["engine"] = db.EndpointAddress, db.DBClusterIdentifier, db.Engine
	case "aws:rds:cluster":
		if s.rds == nil {
			return
		}
		res.supported = true
		cl, err := s.rds.DescribeDBClusterByRef(res.name)
		if err != nil {
			return
		}
		res.found = true
		res.attrs["backupRetentionPeriod"] = strconv.Itoa(cl.BackupRetentionPeriod)
		res.attrs["endpoint"], res.attrs["cluster"] = cl.Endpoint, cl.Identifier
	case "aws:lambda:function":
		if s.lambda == nil {
			return
		}
		res.supported = true
		fn, err := s.lambda.GetFunctionConfiguration(res.name, "")
		if err != nil {
			return
		}
		res.found = true
		res.attrs["timeout"], res.attrs["runtime"] = strconv.Itoa(int(fn.Timeout)), fn.Runtime
		if n, err := s.lambda.GetFunctionConcurrency(res.name); err == nil {
			res.attrs["reservedConcurrency"] = strconv.Itoa(int(n))
		}
	case "aws:dynamodb:table":
		if s.dynamodb == nil {
			return
		}
		res.supported = true
		if _, err := s.dynamodb.DescribeTable(res.name); err != nil {
			return
		}
		res.found = true
		res.attrs["pitr"] = "DISABLED"
		if cb, err := s.dynamodb.DescribeContinuousBackups(res.name); err == nil {
			if pitr, _ := cb["PointInTimeRecoveryDescription"].(map[string]any); pitr != nil {
				res.attrs["pitr"], _ = pitr["PointInTimeRecoveryStatus"].(string)
			}
		}
		if gt, err := s.dynamodb.DescribeGlobalTable(res.name); err == nil {
			res.attrs["replicaRegions"] = strconv.Itoa(len(gt.ReplicationGroup))
		}
	}
}

// rh2Snapshot copies a service's resource ARNs (per function) under the lock.
func (s *Server) rh2Snapshot(serviceArn, functionID string) (map[string][]string, []string, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, err := st.serviceLocked(serviceArn)
	if err != nil {
		return nil, nil, err
	}
	byFunction := map[string][]string{}
	if functionID != "" {
		f := svc.functions[functionID]
		if f == nil {
			return nil, nil, rh2NotFound("ServiceFunction", functionID)
		}
		byFunction[f.id] = append([]string{}, f.resources...)
		return byFunction, append([]string{}, f.resources...), nil
	}
	for id, f := range svc.functions {
		byFunction[id] = append([]string{}, f.resources...)
	}
	return byFunction, svc.resourceArns(), nil
}

// ---- findings ----

type rh2Finding struct {
	id, name, desc, category, severity, component, reasoning string
	status, comment                                          string
	functions                                                []string
	infra, obs, testing                                      []string
	updated                                                  time.Time
}

func (f *rh2Finding) summary(serviceArn string) map[string]any {
	return map[string]any{
		"serviceArn": serviceArn, "findingId": f.id, "name": f.name, "description": f.desc, "failureCategory": f.category,
		"severity": f.severity, "status": f.status, "policyComponent": f.component, "updatedAt": c9Epoch(f.updated),
	}
}

func (f *rh2Finding) out() map[string]any {
	recs := func(list []string) []any {
		if len(list) == 0 {
			return []any{}
		}
		return []any{map[string]any{"suggestedChanges": rh2Clone(list)}}
	}
	out := map[string]any{
		"findingId": f.id, "name": f.name, "description": f.desc, "failureCategory": f.category, "status": f.status,
		"reasoning": f.reasoning, "severity": f.severity, "serviceFunctions": rh2Clone(f.functions), "policyComponent": f.component,
		"infrastructureAndCodeRecommendations": recs(f.infra), "observabilityRecommendations": recs(f.obs),
		"testingRecommendations": recs(f.testing), "updatedAt": c9Epoch(f.updated),
	}
	rh2Put(out, "comment", f.comment)
	return out
}

// rh2Findings derives findings from a service's resolved resources: one rule
// set per resource type, plus a Region check against the policy. The result
// is sorted by ID and capped at rh2MaxFindings.
func rh2Findings(svcArn string, regions []string, critical map[string]bool, byFunction map[string][]string, resolved map[string]rh2Res, p *rh2Policy) []*rh2Finding {
	found := map[string]*rh2Finding{}
	add := func(key string, f rh2Finding, functions []string) {
		f.id = rh2StableID(svcArn, key)
		if old := found[f.id]; old != nil {
			old.functions = rh2Union(old.functions, functions)
			return
		}
		f.status, f.functions = "OPEN", functions
		found[f.id] = &f
	}
	sev := func(functions []string, high string) string {
		for _, fn := range functions {
			if critical[fn] {
				return high
			}
		}
		return "MEDIUM"
	}
	owners := map[string][]string{}
	for _, fn := range rh2SortedKeys(byFunction) {
		for _, arn := range byFunction[fn] {
			owners[arn] = append(owners[arn], fn)
		}
		// A function whose EC2 instances all sit in one Availability Zone
		// shares that zone's fate.
		zones, instances := map[string]bool{}, 0
		for _, arn := range byFunction[fn] {
			if r := resolved[arn]; r.found && r.typ == "aws:ec2:instance" {
				instances++
				zones[r.az] = true
			}
		}
		if instances > 0 && len(zones) == 1 {
			add("ec2-single-az|"+fn, rh2Finding{
				name: "EC2 capacity in a single Availability Zone", category: "SINGLE_POINT_OF_FAILURE", component: "MULTI_AZ_DISASTER_RECOVERY",
				desc:      fmt.Sprintf("All %d EC2 instances of this service function run in one Availability Zone.", instances),
				reasoning: "An Availability Zone impairment would take every instance of the function down at once.",
				infra:     []string{"Run instances in at least two Availability Zones behind an Auto Scaling group"},
				testing:   []string{"Run an Availability Zone power interruption test"}, severity: sev([]string{fn}, "HIGH"),
			}, []string{fn})
		}
	}
	for _, arn := range rh2SortedKeys(owners) {
		r, fns := resolved[arn], owners[arn]
		if !r.supported {
			continue
		}
		if !r.found {
			add("missing|"+arn, rh2Finding{
				name: "Resource not found", category: "MISCONFIGURATION_AND_BUGS", component: "AVAILABILITY_SLO", severity: "HIGH",
				desc: rh2ClipTo("Resource "+arn+" is part of the service but does not exist.", 500), reasoning: "Requests routed to a missing resource fail.",
				infra: []string{"Remove the resource from the service function or recreate it"},
			}, fns)
			continue
		}
		switch r.typ {
		case "aws:rds:db":
			if r.attrs["cluster"] == "" {
				add("rds-single|"+arn, rh2Finding{
					name: "Single-instance database", category: "SINGLE_POINT_OF_FAILURE", component: "MULTI_AZ_DISASTER_RECOVERY", severity: sev(fns, "HIGH"),
					desc: rh2ClipTo("DB instance "+r.name+" has no standby or cluster replica.", 500), reasoning: "A failure of the instance or its zone stops all writes until it is restored.",
					infra: []string{"Enable Multi-AZ or move the database to an Aurora cluster"}, testing: []string{"Run an RDS reboot with failover test"},
				}, fns)
			}
		case "aws:lambda:function":
			if _, ok := r.attrs["reservedConcurrency"]; !ok {
				add("lambda-concurrency|"+arn, rh2Finding{
					name: "Unreserved Lambda concurrency", category: "EXCESSIVE_LOAD", component: "AVAILABILITY_SLO", severity: sev(fns, "MEDIUM"),
					desc: rh2ClipTo("Function "+r.name+" has no reserved concurrency.", 500), reasoning: "Other functions in the account can exhaust the shared concurrency pool.",
					infra: []string{"Set reserved concurrency for the function"}, obs: []string{"Alarm on the Throttles metric"},
				}, fns)
			}
			if t, _ := strconv.Atoi(r.attrs["timeout"]); t > rh2LambdaSlowTimeout {
				add("lambda-timeout|"+arn, rh2Finding{
					name: "Long Lambda timeout", category: "EXCESSIVE_LATENCY", component: "AVAILABILITY_SLO", severity: "LOW",
					desc: rh2ClipTo(fmt.Sprintf("Function %s may run for %d seconds.", r.name, t), 500), reasoning: "Slow downstream calls hold callers for the full timeout.",
					infra: []string{"Lower the timeout and fail fast on slow dependencies"}, obs: []string{"Alarm on the Duration metric p99"},
				}, fns)
			}
		case "aws:dynamodb:table":
			if r.attrs["pitr"] != "ENABLED" {
				add("ddb-pitr|"+arn, rh2Finding{
					name: "Point-in-time recovery disabled", category: "MISCONFIGURATION_AND_BUGS", component: "DATA_RECOVERY", severity: sev(fns, "HIGH"),
					desc: rh2ClipTo("Table "+r.name+" has point-in-time recovery turned off.", 500), reasoning: "Corrupted or deleted items cannot be restored to a recent point.",
					infra: []string{"Enable point-in-time recovery"},
				}, fns)
			}
		}
		if r.typ == "aws:rds:db" || r.typ == "aws:rds:cluster" {
			if r.attrs["backupRetentionPeriod"] == "0" {
				add("rds-backup|"+arn, rh2Finding{
					name: "Automated backups disabled", category: "MISCONFIGURATION_AND_BUGS", component: "DATA_RECOVERY", severity: "HIGH",
					desc: rh2ClipTo("Database "+r.name+" keeps no automated backups.", 500), reasoning: "Without backups the data recovery target cannot be met.",
					infra: []string{"Set a backup retention period of at least 7 days"},
				}, fns)
			}
		}
	}
	if p != nil && p.multiRegion != nil && len(regions) < 2 && len(owners) > 0 {
		add("single-region", rh2Finding{
			name: "Service runs in one Region", category: "SHARED_FATE", component: "MULTI_REGION_DISASTER_RECOVERY", severity: "HIGH",
			desc: "The policy sets multi-Region targets but the service runs in a single Region.", reasoning: "A Regional impairment takes the whole service down.",
			infra: []string{"Deploy the service to a second Region"}, testing: []string{"Run a Region switch test"},
		}, rh2SortedKeys(byFunction))
	}
	out := make([]*rh2Finding, 0, len(found))
	for _, id := range rh2SortedKeys(found) {
		out = append(out, found[id])
	}
	if len(out) > rh2MaxFindings {
		out = out[:rh2MaxFindings]
	}
	return out
}

func rh2Union(a, b []string) []string {
	out := append([]string{}, a...)
	for _, v := range b {
		if !rh2Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// rh2Achievability: a policy component is NOT_ACHIEVABLE while an open
// finding names it.
func rh2Achievability(findings []*rh2Finding) map[string]any {
	keys := map[string]string{
		"AVAILABILITY_SLO": "availabilitySlo", "MULTI_AZ_DISASTER_RECOVERY": "multiAzRtoRpo",
		"MULTI_REGION_DISASTER_RECOVERY": "multiRegionRtoRpo", "DATA_RECOVERY": "dataRecoveryTimeBetweenBackups",
	}
	out := map[string]any{}
	for _, k := range keys {
		out[k] = "ACHIEVABLE"
	}
	for _, f := range findings {
		if f.status == "OPEN" {
			out[keys[f.component]] = "NOT_ACHIEVABLE"
		}
	}
	return out
}

// ---- assessments ----

type rh2Assessment struct {
	id, status    string
	started, end  time.Time
	pending       []*rh2Finding // applied when the assessment succeeds
	achievability map[string]any
	resources     int
}

var rh2AssessSteps = []string{
	"TOPOLOGY_GENERATION", "INPUT_VALIDATION", "DESIGN_ANALYSIS", "TOPOLOGY_ENHANCEMENT", "SERVICE_FUNCTION_GENERATION",
	"POLICY_VALIDATION", "RESILIENCE_ASSESSMENT", "FAILURE_MODE_FINDINGS_CONSOLIDATION", "FAILURE_MODE_FINDINGS_ENRICHMENT",
}

func (a *rh2Assessment) step(now time.Time) string {
	elapsed := now.Sub(a.started) - rh2AssessPendingFor
	if elapsed < 0 {
		return rh2AssessSteps[0]
	}
	i := int(int64(elapsed) * int64(len(rh2AssessSteps)) / int64(rh2AssessRunFor))
	return rh2AssessSteps[min(max(i, 0), len(rh2AssessSteps)-1)]
}

func (svc *rh2Service) assessmentOut(a *rh2Assessment, now time.Time) map[string]any {
	out := map[string]any{
		"assessmentId": a.id, "serviceArn": svc.arn, "assessmentStatus": a.status, "startedAt": c9Epoch(a.started),
		"billableAssessmentUnitCount": a.resources, "assessmentCost": map[string]any{"amount": float64(a.resources) * 0.25, "currency": "USD"},
	}
	if a.status == "SUCCESS" {
		out["endedAt"], out["totalFindings"] = c9Epoch(a.end), len(a.pending)
		out["achievability"] = rh2Clone(a.achievability)
		out["assessmentStep"] = rh2AssessSteps[len(rh2AssessSteps)-1]
	} else {
		out["assessmentStep"] = a.step(now)
	}
	return out
}

// advanceLocked moves a service's async work along: assessments complete
// (applying their findings) and test runs settle.
func (st *rh2Store) advanceLocked(svc *rh2Service, now time.Time) {
	for _, a := range svc.assessments {
		switch {
		case a.status == "SUCCESS" || a.status == "FAILED":
		case now.Sub(a.started) >= rh2AssessPendingFor+rh2AssessRunFor:
			a.status, a.end = "SUCCESS", a.started.Add(rh2AssessPendingFor+rh2AssessRunFor)
			svc.applyFindings(a)
			svc.events = rh2AddEvent(svc.events, rh2Event{typ: "SERVICE_ACHIEVABILITY_UPDATED", title: "Achievability updated",
				desc: "Failure-mode assessment " + a.id + " completed", at: a.end, system: true,
				meta: map[string]any{"serviceAchievabilityUpdated": map[string]any{"assessmentId": a.id,
					"availabilitySlo": a.achievability["availabilitySlo"], "multiAzRtoRpo": a.achievability["multiAzRtoRpo"],
					"multiRegionRtoRpo": a.achievability["multiRegionRtoRpo"]}}})
		case now.Sub(a.started) >= rh2AssessPendingFor:
			a.status = "IN_PROGRESS"
		}
	}
	for _, run := range svc.runs {
		run.advance(now)
	}
}

// applyFindings replaces the service's findings with the assessment's,
// keeping the status and comment of findings seen before.
func (svc *rh2Service) applyFindings(a *rh2Assessment) {
	next := make(map[string]*rh2Finding, len(a.pending))
	for _, f := range a.pending {
		cp := *f
		cp.updated = a.end
		if old := svc.findings[f.id]; old != nil {
			cp.status, cp.comment, cp.updated = old.status, old.comment, old.updated
		}
		next[f.id] = &cp
	}
	svc.findings = next
	list := make([]*rh2Finding, 0, len(next))
	for _, id := range rh2SortedKeys(next) {
		list = append(list, next[id])
	}
	a.achievability = rh2Achievability(list)
}

func (s *Server) rh2StartAssessment(c *aaccCall) (map[string]any, *aaccErr) {
	arn := aaccStr(c.in, "serviceArn")
	byFunction, arns, err := s.rh2Snapshot(arn, "")
	if err != nil {
		return nil, err
	}
	resolved := s.rh2Resolve(arns) // no Resilience Hub V2 lock held
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, err := st.serviceLocked(arn)
	if err != nil {
		return nil, err
	}
	if id, ok := st.idempotent("StartFailureModeAssessment", c.in); ok {
		for _, a := range svc.assessments {
			if a.id == id {
				return map[string]any{"assessmentId": a.id, "serviceArn": svc.arn, "assessmentStatus": a.status, "startedAt": c9Epoch(a.started)}, nil
			}
		}
	}
	if a := svc.latestAssessment(); a != nil && (a.status == "PENDING" || a.status == "IN_PROGRESS") {
		return nil, aaccConflict("assessment %s is still %s", a.id, a.status)
	}
	critical := map[string]bool{}
	for id, f := range svc.functions {
		critical[id] = f.criticality == "PRIMARY"
	}
	now := time.Now().UTC()
	a := &rh2Assessment{
		id: rh2NewID(), status: "PENDING", started: now, resources: len(arns),
		pending: rh2Findings(svc.arn, svc.regions, critical, byFunction, resolved, st.effectivePolicyLocked(svc)),
	}
	st.refreshDepsLocked(svc, resolved, now)
	// Drop the oldest finished assessments past the cap.
	kept := append([]*rh2Assessment{}, svc.assessments...)
	for len(kept) >= rh2MaxAssessments {
		kept = kept[1:]
	}
	svc.assessments = append(kept, a)
	st.remember("StartFailureModeAssessment", c.in, a.id)
	return map[string]any{"assessmentId": a.id, "serviceArn": svc.arn, "assessmentStatus": a.status, "startedAt": c9Epoch(a.started)}, nil
}

func (s *Server) rh2ListAssessments(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, err := st.serviceLocked(aaccStr(c.in, "serviceArn"))
	if err != nil {
		return nil, err
	}
	statuses := aaccStrings(c.in, "assessmentStatuses")
	after, hasAfter := aaccTime(c.in, "startedAfter")
	before, hasBefore := aaccTime(c.in, "endedBefore")
	now := time.Now().UTC()
	var picked []*rh2Assessment
	for _, a := range svc.assessments {
		if (len(statuses) > 0 && !rh2Contains(statuses, a.status)) || (hasAfter && !a.started.After(after)) ||
			(hasBefore && (a.end.IsZero() || !a.end.Before(before))) {
			continue
		}
		picked = append(picked, a)
	}
	desc := aaccStr(c.in, "sortOrder") != "ASC"
	sort.SliceStable(picked, func(i, j int) bool {
		if desc {
			return picked[i].started.After(picked[j].started)
		}
		return picked[i].started.Before(picked[j].started)
	})
	items := make([]any, 0, len(picked))
	for _, a := range picked {
		items = append(items, svc.assessmentOut(a, now))
	}
	start, end, next, perr := rh2Page(c.in, len(items))
	if perr != nil {
		return nil, perr
	}
	return map[string]any{"assessmentSummaries": rh2Slice(items, start, end), "nextToken": next}, nil
}

func (s *Server) rh2ListFindings(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, err := st.serviceLocked(aaccStr(c.in, "serviceArn"))
	if err != nil {
		return nil, err
	}
	sev, cat, status := aaccStr(c.in, "severity"), aaccStr(c.in, "failureCategory"), aaccStr(c.in, "status")
	items := []any{}
	for _, id := range rh2SortedKeys(svc.findings) {
		f := svc.findings[id]
		if (sev != "" && f.severity != sev) || (cat != "" && f.category != cat) || (status != "" && f.status != status) {
			continue
		}
		items = append(items, f.summary(svc.arn))
	}
	start, end, next, perr := rh2Page(c.in, len(items))
	if perr != nil {
		return nil, perr
	}
	return map[string]any{"findingsSummary": rh2Slice(items, start, end), "nextToken": next}, nil
}

func (st *rh2Store) findingLocked(in map[string]any) (*rh2Service, *rh2Finding, *aaccErr) {
	svc, err := st.serviceLocked(aaccStr(in, "serviceArn"))
	if err != nil {
		return nil, nil, err
	}
	id := aaccStr(in, "findingId")
	if f := svc.findings[id]; f != nil {
		return svc, f, nil
	}
	return nil, nil, rh2NotFound("Finding", id)
}

func (s *Server) rh2GetFinding(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	_, f, err := st.findingLocked(c.in)
	if err != nil {
		return nil, err
	}
	return map[string]any{"finding": f.out()}, nil
}

func (s *Server) rh2UpdateFinding(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, f, err := st.findingLocked(c.in)
	if err != nil {
		return nil, err
	}
	// Copy-on-write: the assessment that produced the finding keeps its own.
	cp := *f
	cp.status, cp.updated = aaccStr(c.in, "status"), time.Now().UTC()
	if _, ok := c.in["comment"]; ok {
		cp.comment = aaccStr(c.in, "comment")
	}
	svc.findings[f.id] = &cp
	return map[string]any{"finding": cp.out()}, nil
}

// ---- dependencies ----

type rh2Dependency struct {
	id, name, dns, location, provider, criticality, comment string
	sourceRegions                                           []string
	lastSeen, updated                                       time.Time
}

// rh2DependencyOf is the endpoint a resolved resource makes the service
// depend on, if any.
func rh2DependencyOf(r rh2Res) (name, dns string, ok bool) {
	if !r.found {
		return "", "", false
	}
	switch r.typ {
	case "aws:lambda:function":
		return "AWS Lambda", "lambda." + r.region + ".amazonaws.com", true
	case "aws:dynamodb:table":
		return "Amazon DynamoDB", "dynamodb." + r.region + ".amazonaws.com", true
	case "aws:rds:db", "aws:rds:cluster":
		dns = r.attrs["endpoint"]
		if dns == "" {
			dns = r.name + ".rds." + r.region + ".amazonaws.com"
		}
		return "Amazon RDS " + r.name, dns, true
	}
	return "", "", false
}

// refreshDepsLocked records the dependencies discovered from resolved
// resources while discovery is on, keeping criticality and comments.
func (st *rh2Store) refreshDepsLocked(svc *rh2Service, resolved map[string]rh2Res, now time.Time) {
	if svc.depDiscovery != "ENABLED" {
		return
	}
	next := map[string]*rh2Dependency{}
	for _, arn := range rh2SortedKeys(resolved) {
		r := resolved[arn]
		name, dns, ok := rh2DependencyOf(r)
		if !ok || len(next) >= 100 {
			continue
		}
		id := rh2StableID(svc.arn, "dependency", dns)
		d := &rh2Dependency{id: id, name: name, dns: dns, location: r.region, provider: "AWS", criticality: "UNKNOWN",
			sourceRegions: append([]string{}, svc.regions...), lastSeen: now, updated: now}
		if old := svc.deps[id]; old != nil {
			d.criticality, d.comment, d.updated = old.criticality, old.comment, old.updated
		}
		next[id] = d
	}
	svc.deps = next
}

func rh2DataPoints(id string, from, to time.Time, granularity string) []any {
	step := time.Hour
	if granularity == "DAILY" {
		step = 24 * time.Hour
	}
	points := []any{}
	for i := 0; i < 24; i++ {
		at := from.Add(time.Duration(i) * step)
		if !at.Before(to) {
			break
		}
		h := rh2StableID(id, strconv.Itoa(int(at.Unix()/int64(step/time.Second))))
		n := binary.BigEndian.Uint16([]byte(h[:2])) % 1000
		points = append(points, map[string]any{"timestamp": c9Epoch(at), "queryCount": int(n) + 1})
	}
	return points
}

func (svc *rh2Service) depOut(d *rh2Dependency, from, to time.Time, gran string) map[string]any {
	out := map[string]any{
		"dependencyId": d.id, "serviceArn": svc.arn, "dependencyName": d.name, "dnsName": d.dns, "location": d.location,
		"lastDetectedTime": c9Epoch(d.lastSeen), "sourceRegions": rh2Clone(d.sourceRegions), "provider": d.provider,
		"criticality": d.criticality,
		"queryRange":  map[string]any{"startTime": c9Epoch(from), "endTime": c9Epoch(to), "granularity": gran, "dataPoints": rh2DataPoints(d.id, from, to, gran)},
	}
	rh2Put(out, "comment", d.comment)
	return out
}

func (s *Server) rh2ListDependencies(c *aaccCall) (map[string]any, *aaccErr) {
	arn := aaccStr(c.in, "serviceArn")
	var resolved map[string]rh2Res
	if arn != "" {
		_, arns, err := s.rh2Snapshot(arn, "")
		if err != nil {
			return nil, err
		}
		resolved = s.rh2Resolve(arns)
	}
	now := time.Now().UTC()
	to, ok := aaccTime(c.in, "queryRangeEndTime")
	if !ok {
		to = now
	}
	from, ok := aaccTime(c.in, "queryRangeStartTime")
	if !ok {
		from = to.Add(-24 * time.Hour)
	}
	if !from.Before(to) {
		return nil, rh2Invalid("queryRangeStartTime", "the query range must start before it ends")
	}
	gran := aaccStr(c.in, "queryRangeGranularity")
	if gran == "" {
		gran = "HOURLY"
	}
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	items := []any{}
	for _, key := range rh2SortedKeys(st.services) {
		if arn != "" && key != arn {
			continue
		}
		svc, _ := st.serviceLocked(key)
		if resolved != nil {
			st.refreshDepsLocked(svc, resolved, now)
		}
		for _, id := range rh2SortedKeys(svc.deps) {
			items = append(items, svc.depOut(svc.deps[id], from, to, gran))
		}
	}
	if arn != "" && st.services[arn] == nil {
		return nil, rh2NotFound("Service", arn)
	}
	start, end, next, err := rh2Page(c.in, len(items))
	if err != nil {
		return nil, err
	}
	return map[string]any{"dependencySummaries": rh2Slice(items, start, end), "nextToken": next}, nil
}

func (s *Server) rh2UpdateDependency(c *aaccCall) (map[string]any, *aaccErr) {
	if err := rh2Clip("comment", aaccStr(c.in, "comment")); err != nil {
		return nil, err
	}
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, err := st.serviceLocked(aaccStr(c.in, "serviceArn"))
	if err != nil {
		return nil, err
	}
	id := aaccStr(c.in, "dependencyId")
	d := svc.deps[id]
	if d == nil {
		return nil, rh2NotFound("Dependency", id)
	}
	cp := *d
	if v := aaccStr(c.in, "criticality"); v != "" {
		cp.criticality = v
	}
	if _, ok := c.in["comment"]; ok {
		cp.comment = aaccStr(c.in, "comment")
	}
	cp.updated = time.Now().UTC()
	svc.deps[id] = &cp
	out := map[string]any{"dependencyId": cp.id, "dependencyName": cp.name, "location": cp.location, "criticality": cp.criticality,
		"provider": cp.provider, "updatedAt": c9Epoch(cp.updated)}
	rh2Put(out, "comment", cp.comment)
	return out, nil
}

// ---- dependency insights ----

type rh2Insights struct {
	started  time.Time
	overview string
	insights []any
	failed   bool
}

func (in *rh2Insights) status(now time.Time) string {
	switch {
	case now.Sub(in.started) < rh2InsightsFor:
		return "IN_PROGRESS"
	case in.failed:
		return "FAILED"
	}
	return "COMPLETED"
}

// rh2DeriveInsights summarizes a service's dependencies: AWS services used,
// cross-Region calls and dependencies new since the previous run.
func rh2DeriveInsights(svc *rh2Service, previous time.Time) (string, []any) {
	if len(svc.deps) == 0 {
		return "", nil
	}
	var aws, cross, fresh []string
	for _, id := range rh2SortedKeys(svc.deps) {
		d := svc.deps[id]
		aws = append(aws, d.name)
		if !rh2Contains(d.sourceRegions, d.location) {
			cross = append(cross, d.name+" ("+d.location+")")
		}
		if previous.IsZero() || d.lastSeen.After(previous) && !d.updated.Before(previous) {
			fresh = append(fresh, d.name)
		}
	}
	insights := []any{map[string]any{"category": "AWS_SERVICE", "description": rh2ClipTo(fmt.Sprintf("The service calls %d AWS endpoints: %s.", len(aws), strings.Join(aws, ", ")), 1024)}}
	if len(cross) > 0 {
		insights = append(insights, map[string]any{"category": "CROSS_REGION", "description": rh2ClipTo("Calls leave the service's Regions: "+strings.Join(cross, ", ")+".", 1024)})
	}
	if len(fresh) > 0 && !previous.IsZero() {
		insights = append(insights, map[string]any{"category": "NEW_DEPENDENCY", "description": rh2ClipTo("New since the last analysis: "+strings.Join(fresh, ", ")+".", 1024)})
	}
	overview := fmt.Sprintf("%s depends on %d endpoints across %d Regions; %d are outside its own Regions.", svc.name, len(aws), rh2RegionCount(svc), len(cross))
	return overview, insights
}

func rh2RegionCount(svc *rh2Service) int {
	seen := map[string]bool{}
	for _, d := range svc.deps {
		seen[d.location] = true
	}
	return len(seen)
}

func (s *Server) rh2StartInsights(c *aaccCall) (map[string]any, *aaccErr) {
	arn := aaccStr(c.in, "serviceArn")
	_, arns, err := s.rh2Snapshot(arn, "")
	if err != nil {
		return nil, err
	}
	resolved := s.rh2Resolve(arns)
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, err := st.serviceLocked(arn)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	if svc.insights != nil && svc.insights.status(now) == "IN_PROGRESS" {
		if _, ok := st.idempotent("StartDependencyInsights", c.in); ok {
			return map[string]any{"status": "IN_PROGRESS"}, nil
		}
		return nil, aaccConflict("dependency insights for %s are already being generated", svc.name)
	}
	if svc.depDiscovery == "DISABLED" {
		return nil, rh2Invalid("serviceArn", "dependency discovery is disabled for service %s", svc.name)
	}
	var previous time.Time
	if svc.insights != nil {
		previous = svc.insights.started
	}
	st.refreshDepsLocked(svc, resolved, now)
	overview, insights := rh2DeriveInsights(svc, previous)
	svc.insights = &rh2Insights{started: now, overview: overview, insights: insights, failed: len(insights) == 0}
	st.remember("StartDependencyInsights", c.in, svc.arn)
	return map[string]any{"status": "IN_PROGRESS"}, nil
}

func (s *Server) rh2GetInsights(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, err := st.serviceLocked(aaccStr(c.in, "serviceArn"))
	if err != nil {
		return nil, err
	}
	in := svc.insights
	if in == nil {
		return nil, rh2NotFound("DependencyInsights", svc.arn)
	}
	status := in.status(time.Now().UTC())
	out := map[string]any{"status": status, "createdAt": c9Epoch(in.started)}
	switch status {
	case "COMPLETED":
		out["overview"], out["insights"] = in.overview, rh2Clone(in.insights)
	case "FAILED":
		out["errorCode"], out["errorMessage"] = "INSUFFICIENT_DATA", "No dependencies have been discovered for this service yet"
	}
	return out, nil
}

// ---- resources and topology ----

func (s *Server) rh2ListResources(c *aaccCall) (map[string]any, *aaccErr) {
	fnID := aaccStr(c.in, "serviceFunctionId")
	byFunction, arns, err := s.rh2Snapshot(aaccStr(c.in, "serviceArn"), fnID)
	if err != nil {
		return nil, err
	}
	resolved := s.rh2Resolve(arns)
	region, types := aaccStr(c.in, "awsRegion"), aaccStrings(c.in, "resourceTypes")
	billable, hasBillable := rh2Bool(c.in, "billable")
	owner := map[string]string{}
	for _, fn := range rh2SortedKeys(byFunction) {
		for _, arn := range byFunction[fn] {
			if owner[arn] == "" {
				owner[arn] = fn
			}
		}
	}
	items := []any{}
	for _, arn := range arns {
		r := resolved[arn]
		if (region != "" && r.region != region) || (len(types) > 0 && !rh2Contains(types, r.cfnType) && !rh2Contains(types, r.typ)) ||
			(hasBillable && r.found != billable) {
			continue
		}
		res := map[string]any{"identifier": arn, "awsAccountId": r.account, "resourceType": r.cfnType, "logicalResourceGroupId": owner[arn]}
		rh2Put(res, "awsRegion", r.region)
		rh2Put(res, "availabilityZoneName", r.az)
		rh2Put(res, "containmentParentId", r.parent)
		items = append(items, map[string]any{"resourceIdentifier": arn, "resource": res})
	}
	start, end, next, perr := rh2Page(c.in, len(items))
	if perr != nil {
		return nil, perr
	}
	out := map[string]any{"serviceResources": rh2Slice(items, start, end), "nextToken": next}
	rh2Put(out, "serviceFunctionId", fnID)
	return out, nil
}

var rh2Compute = map[string]bool{"aws:ec2:instance": true, "aws:lambda:function": true}
var rh2Data = map[string]bool{"aws:rds:db": true, "aws:rds:cluster": true, "aws:dynamodb:table": true}

// ListServiceTopologyEdges: compute resources of a service function send data
// to the function's databases and tables; EC2 instances sit in their VPC.
func (s *Server) rh2ListServiceTopologyEdges(c *aaccCall) (map[string]any, *aaccErr) {
	byFunction, arns, err := s.rh2Snapshot(aaccStr(c.in, "serviceArn"), "")
	if err != nil {
		return nil, err
	}
	resolved := s.rh2Resolve(arns)
	seen := map[string]bool{}
	items := []any{}
	edge := func(src rh2Res, dst, dstRegion, dstAccount, topology string) {
		key := src.arn + "|" + dst + "|" + topology
		if seen[key] || len(items) >= 1000 {
			return
		}
		seen[key] = true
		item := map[string]any{"sourceResourceIdentifier": src.arn, "destinationResourceIdentifier": dst,
			"sourceAccount": src.account, "destinationAccount": dstAccount, "properties": []any{map[string]any{"topologyType": topology}}}
		rh2Put(item, "sourceRegion", src.region)
		rh2Put(item, "destinationRegion", dstRegion)
		items = append(items, item)
	}
	for _, fn := range rh2SortedKeys(byFunction) {
		for _, a := range byFunction[fn] {
			src := resolved[a]
			if !rh2Compute[src.typ] {
				continue
			}
			if src.parent != "" {
				edge(src, src.parent, src.region, src.account, "CONTAINMENT")
			}
			for _, b := range byFunction[fn] {
				if dst := resolved[b]; rh2Data[dst.typ] {
					edge(src, dst.arn, dst.region, dst.account, "DATA_FLOW")
				}
			}
		}
	}
	start, end, next, perr := rh2Page(c.in, len(items))
	if perr != nil {
		return nil, perr
	}
	return map[string]any{"serviceTopologyEdgeSummaries": rh2Slice(items, start, end), "nextToken": next}, nil
}

func rh2JSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
