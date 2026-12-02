package server

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// Resilience Hub V2 test templates, tests and their alarm sources, test runs
// (targets resolved from the service's resources, alarms from CloudWatch)
// and generated reports (written to S3 as resiliencehub.amazonaws.com).

type rh2Param struct {
	name, desc, typ, def string
	required             bool
	maxValues            int
}

type rh2Action struct{ id, desc, resourceType string }

type rh2Template struct {
	id, name, desc string
	params         []rh2Param
	actions        []rh2Action
}

var rh2DurationParam = rh2Param{name: "durationMinutes", desc: "How long the fault is injected", typ: "INTEGER", def: "5", maxValues: 1}
var rh2AZParam = rh2Param{name: "availabilityZone", desc: "Only target resources in this Availability Zone", typ: "STRING", maxValues: 1}

var rh2Templates = []rh2Template{
	{id: "az-power-interruption", name: "AZ power interruption", desc: "Stops EC2 instances and fails over RDS databases in one Availability Zone",
		params:  []rh2Param{{name: "availabilityZone", desc: "The Availability Zone to interrupt", typ: "STRING", required: true, maxValues: 1}, rh2DurationParam},
		actions: []rh2Action{{"aws:ec2:stop-instances", "Stop the zone's EC2 instances", "aws:ec2:instance"}, {"aws:rds:reboot-db-instances", "Fail over the zone's databases", "aws:rds:db"}}},
	{id: "dynamodb-pitr-restore", name: "DynamoDB point-in-time restore", desc: "Restores DynamoDB tables to a recent point in time",
		params:  []rh2Param{rh2DurationParam},
		actions: []rh2Action{{"aws:dynamodb:restore-table", "Restore the service's tables", "aws:dynamodb:table"}}},
	{id: "ec2-stop-instances", name: "EC2 stop instances", desc: "Stops the service's EC2 instances and starts them again",
		params:  []rh2Param{rh2DurationParam, rh2AZParam},
		actions: []rh2Action{{"aws:ec2:stop-instances", "Stop the instances", "aws:ec2:instance"}}},
	{id: "lambda-invocation-error", name: "Lambda invocation errors", desc: "Makes a share of the service's Lambda invocations fail",
		params:  []rh2Param{rh2DurationParam, {name: "invocationPercentage", desc: "Share of invocations that fail", typ: "INTEGER", def: "100", maxValues: 1}},
		actions: []rh2Action{{"aws:lambda:invocation-error", "Fail invocations", "aws:lambda:function"}}},
	{id: "rds-reboot-db-instances", name: "RDS reboot with failover", desc: "Reboots the service's RDS databases, failing over where possible",
		params:  []rh2Param{{name: "forceFailover", desc: "Fail over to a standby", typ: "STRING", def: "true", maxValues: 1}, rh2AZParam},
		actions: []rh2Action{{"aws:rds:reboot-db-instances", "Reboot the databases", "aws:rds:db"}}},
}

func rh2TemplateByArn(arn string) *rh2Template {
	for i := range rh2Templates {
		if rh2TemplatePrefix+rh2Templates[i].id == arn {
			return &rh2Templates[i]
		}
	}
	return nil
}

func (t *rh2Template) actionsOut() []any {
	out := []any{}
	for _, a := range t.actions {
		out = append(out, map[string]any{"actionId": a.id, "description": a.desc, "resourceType": a.resourceType})
	}
	return out
}

func (s *Server) rh2ListTestTemplates(c *aaccCall) (map[string]any, *aaccErr) {
	items := []any{}
	for _, t := range rh2Templates {
		items = append(items, map[string]any{"testTemplateArn": rh2TemplatePrefix + t.id, "name": t.name, "description": t.desc})
	}
	start, end, next, err := rh2Page(c.in, len(items))
	if err != nil {
		return nil, err
	}
	return map[string]any{"testTemplates": rh2Slice(items, start, end), "nextToken": next}, nil
}

func (s *Server) rh2GetTestTemplate(c *aaccCall) (map[string]any, *aaccErr) {
	arn := aaccStr(c.in, "testTemplateArn")
	t := rh2TemplateByArn(arn)
	if t == nil {
		return nil, rh2NotFound("TestTemplate", arn)
	}
	params := []any{}
	for _, p := range t.params {
		item := map[string]any{"name": p.name, "description": p.desc, "type": p.typ, "required": p.required, "maxValues": p.maxValues}
		rh2Put(item, "defaultValue", p.def)
		params = append(params, item)
	}
	return map[string]any{"testTemplate": map[string]any{"testTemplateArn": arn, "name": t.name, "description": t.desc,
		"parameters": params, "actions": t.actionsOut()}}, nil
}

// ---- tests ----

type rh2Source struct {
	kind, alarmArn string // kind: successCriteriaAlarm or observabilityAlarm
	created        time.Time
}

type rh2Test struct {
	id, templateArn, roleName string
	logging, params           map[string]any
	stops                     []any
	sources                   []rh2Source
	created                   time.Time
}

// rh2TestSettings validates the settable members of CreateTest / UpdateTest.
func rh2TestSettings(t *rh2Template, in map[string]any, creating bool) *aaccErr {
	params := aaccMap(in, "parameters")
	for key, v := range params {
		var p *rh2Param
		for i := range t.params {
			if t.params[i].name == key {
				p = &t.params[i]
			}
		}
		if p == nil {
			return rh2Invalid("parameters", "template %s has no parameter %s", t.name, key)
		}
		values, _ := v.([]any)
		if p.maxValues > 0 && len(values) > p.maxValues {
			return rh2Invalid("parameters", "parameter %s takes at most %d values", key, p.maxValues)
		}
		for _, item := range values {
			str, _ := item.(string)
			if p.typ == "INTEGER" {
				if n, err := strconv.ParseInt(str, 10, 32); err != nil || n < 0 {
					return rh2Invalid("parameters", "parameter %s must be a non-negative integer", key)
				}
			}
		}
	}
	if creating {
		for _, p := range t.params {
			if _, ok := params[p.name]; p.required && !ok {
				return rh2Invalid("parameters", "template %s requires parameter %s", t.name, p.name)
			}
		}
	}
	stops, _ := in["stopConditions"].([]any)
	if len(stops) > rh2MaxStopConditions {
		return rh2Invalid("stopConditions", "a test can have at most %d stop conditions", rh2MaxStopConditions)
	}
	for _, item := range stops {
		m, _ := item.(map[string]any)
		v := aaccStr(m, "value")
		if err := rh2Clip("stopConditions.value", v); err != nil {
			return err
		}
		if aaccStr(m, "source") == "aws:cloudwatch:alarm" && !rh2IsAlarmArn(v) {
			return rh2Invalid("stopConditions", "an aws:cloudwatch:alarm stop condition needs a CloudWatch alarm ARN")
		}
	}
	logging := aaccMap(in, "loggingConfiguration")
	for _, k := range []string{"s3BucketName", "logSchemaVersion"} {
		if err := rh2Clip("loggingConfiguration."+k, aaccStr(logging, k)); err != nil {
			return err
		}
	}
	return nil
}

func rh2IsAlarmArn(v string) bool {
	parts := strings.SplitN(v, ":", 7)
	return len(parts) == 7 && strings.HasPrefix(v, "arn:aws") && parts[2] == "cloudwatch" && parts[5] == "alarm" && parts[6] != ""
}

func (st *rh2Store) testLocked(in map[string]any) (*rh2Service, *rh2Test, *aaccErr) {
	svc, err := st.serviceLocked(aaccStr(in, "serviceArn"))
	if err != nil {
		return nil, nil, err
	}
	id := aaccStr(in, "testId")
	if t := svc.tests[id]; t != nil {
		return svc, t, nil
	}
	return nil, nil, rh2NotFound("Test", id)
}

func (svc *rh2Service) testRuns(testID string) (total, passed int) {
	for _, run := range svc.runs {
		if run.testID == testID {
			total++
			if run.status == "PASSED" {
				passed++
			}
		}
	}
	return total, passed
}

func (svc *rh2Service) testOut(t *rh2Test, summary bool) map[string]any {
	total, passed := svc.testRuns(t.id)
	out := map[string]any{"testId": t.id, "testTemplateArn": t.templateArn, "serviceArn": svc.arn,
		"totalTestRuns": total, "successfulTestRuns": passed, "creationTime": c9Epoch(t.created)}
	if summary {
		return out
	}
	tmpl := rh2TemplateByArn(t.templateArn)
	out["name"], out["actions"] = tmpl.name, tmpl.actionsOut()
	rh2Put(out, "loggingConfiguration", t.logging)
	rh2Put(out, "stopConditions", t.stops)
	rh2Put(out, "roleName", t.roleName)
	rh2Put(out, "parameters", t.params)
	return out
}

func (s *Server) rh2CreateTest(c *aaccCall) (map[string]any, *aaccErr) {
	arn := aaccStr(c.in, "testTemplateArn")
	tmpl := rh2TemplateByArn(arn)
	if tmpl == nil {
		return nil, rh2NotFound("TestTemplate", arn)
	}
	if err := rh2TestSettings(tmpl, c.in, true); err != nil {
		return nil, err
	}
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, err := st.serviceLocked(aaccStr(c.in, "serviceArn"))
	if err != nil {
		return nil, err
	}
	if len(svc.tests) >= rh2MaxTests {
		return nil, aaccConflict("a service can have at most %d tests", rh2MaxTests)
	}
	stops, _ := rh2Clone(c.in["stopConditions"]).([]any)
	t := &rh2Test{id: rh2NewID(), templateArn: arn, roleName: aaccStr(c.in, "roleName"), logging: rh2CloneMap(c.in, "loggingConfiguration"),
		params: rh2CloneMap(c.in, "parameters"), stops: stops, created: time.Now().UTC()}
	svc.tests[t.id] = t
	return map[string]any{"test": svc.testOut(t, false)}, nil
}

func (s *Server) rh2GetTest(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, t, err := st.testLocked(c.in)
	if err != nil {
		return nil, err
	}
	return map[string]any{"test": svc.testOut(t, false)}, nil
}

func (s *Server) rh2UpdateTest(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, t, err := st.testLocked(c.in)
	if err != nil {
		return nil, err
	}
	if err := rh2TestSettings(rh2TemplateByArn(t.templateArn), c.in, false); err != nil {
		return nil, err
	}
	if v := rh2CloneMap(c.in, "loggingConfiguration"); v != nil {
		t.logging = v
	}
	if v, ok := rh2Clone(c.in["stopConditions"]).([]any); ok {
		t.stops = v
	}
	if v := aaccStr(c.in, "roleName"); v != "" {
		t.roleName = v
	}
	if v := rh2CloneMap(c.in, "parameters"); v != nil {
		merged := map[string]any{}
		for k, val := range t.params {
			merged[k] = val
		}
		for k, val := range v {
			merged[k] = val
		}
		t.params = merged
	}
	return map[string]any{"test": svc.testOut(t, false)}, nil
}

func (s *Server) rh2DeleteTest(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, t, err := st.testLocked(c.in)
	if err != nil {
		return nil, err
	}
	for _, run := range svc.runs {
		if run.testID == t.id && !run.finished() {
			return nil, aaccConflict("test run %s is still %s; stop it first", run.id, run.status)
		}
	}
	for id, run := range svc.runs {
		if run.testID == t.id {
			delete(svc.runs, id)
		}
	}
	delete(svc.tests, t.id)
	return map[string]any{"testId": t.id}, nil
}

func (s *Server) rh2ListTests(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, err := st.serviceLocked(aaccStr(c.in, "serviceArn"))
	if err != nil {
		return nil, err
	}
	items := []any{}
	for _, id := range rh2SortedKeys(svc.tests) {
		items = append(items, svc.testOut(svc.tests[id], true))
	}
	start, end, next, perr := rh2Page(c.in, len(items))
	if perr != nil {
		return nil, perr
	}
	return map[string]any{"tests": rh2Slice(items, start, end), "nextToken": next}, nil
}

// ---- test sources ----

func rh2SourcesIn(in map[string]any) []rh2Source {
	list, _ := in["testSources"].([]any)
	var out []rh2Source
	for _, item := range list {
		m, _ := item.(map[string]any)
		for _, kind := range []string{"successCriteriaAlarm", "observabilityAlarm"} {
			if arn := aaccStr(aaccMap(m, kind), "alarmArn"); arn != "" {
				out = append(out, rh2Source{kind: kind, alarmArn: arn})
			}
		}
	}
	return out
}

func rh2SourceType(kind string) string {
	if kind == "successCriteriaAlarm" {
		return "SUCCESS_CRITERIA"
	}
	return "OBSERVABILITY"
}

func rh2AlarmSummary(arn string) map[string]any {
	parts := strings.SplitN(arn, ":", 7)
	out := map[string]any{"alarmArn": arn, "alarmName": rh2Tail(arn, ":alarm:")}
	if len(parts) == 7 {
		out["region"], out["accountId"] = parts[3], parts[4]
	}
	return out
}

func (s *Server) rh2PutTestSources(c *aaccCall) (map[string]any, *aaccErr) {
	add := rh2SourcesIn(c.in)
	if len(add) == 0 {
		return nil, rh2Invalid("testSources", "each test source needs a successCriteriaAlarm or observabilityAlarm")
	}
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	_, t, err := st.testLocked(c.in)
	if err != nil {
		return nil, err
	}
	merged := append([]rh2Source{}, t.sources...)
	now := time.Now().UTC()
	for _, src := range add {
		dup := false
		for _, have := range merged {
			dup = dup || (have.kind == src.kind && have.alarmArn == src.alarmArn)
		}
		if !dup {
			src.created = now
			merged = append(merged, src)
		}
	}
	if len(merged) > rh2MaxTestSources {
		return nil, aaccQuota("a test can have at most %d sources", rh2MaxTestSources)
	}
	t.sources = merged
	return map[string]any{}, nil
}

func (s *Server) rh2DeleteTestSources(c *aaccCall) (map[string]any, *aaccErr) {
	drop := rh2SourcesIn(c.in)
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	_, t, err := st.testLocked(c.in)
	if err != nil {
		return nil, err
	}
	kept := make([]rh2Source, 0, len(t.sources))
	for _, have := range t.sources {
		gone := false
		for _, d := range drop {
			gone = gone || (have.kind == d.kind && have.alarmArn == d.alarmArn)
		}
		if !gone {
			kept = append(kept, have)
		}
	}
	if len(kept)+len(drop) != len(t.sources) {
		return nil, rh2NotFound("TestSource", drop[0].alarmArn)
	}
	t.sources = kept
	return map[string]any{}, nil
}

func (s *Server) rh2ListTestSources(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	_, t, err := st.testLocked(c.in)
	if err != nil {
		return nil, err
	}
	typ := aaccStr(c.in, "type")
	items := []any{}
	for _, src := range t.sources {
		if typ != "" && rh2SourceType(src.kind) != typ {
			continue
		}
		sum := rh2AlarmSummary(src.alarmArn)
		sum["createdAt"] = c9Epoch(src.created)
		items = append(items, map[string]any{src.kind: sum})
	}
	start, end, next, perr := rh2Page(c.in, len(items))
	if perr != nil {
		return nil, perr
	}
	return map[string]any{"testSources": rh2Slice(items, start, end), "nextToken": next}, nil
}

// ---- test runs ----

type rh2RunSource struct {
	kind, alarmArn, outcome, reason string
	found                           bool
}

type rh2TestRun struct {
	id, testID, templateArn, status, outcome, errMsg, roleName string
	started, ended, stopAt                                     time.Time
	experiments                                                []string
	params, logging, policy, effective, reportCfg, permission  map[string]any
	stops, targets, deps                                       []any
	regions                                                    []string
	sources                                                    []rh2RunSource
}

func (run *rh2TestRun) finished() bool {
	switch run.status {
	case "PASSED", "FAILED", "STOPPED", "ERROR":
		return true
	}
	return false
}

// advance derives the run's status from the time since it started:
// INITIALIZING, then RUNNING, then its outcome (ERROR straight after
// initializing when nothing could be targeted); STOPPING then STOPPED once a
// stop was asked for.
func (run *rh2TestRun) advance(now time.Time) {
	if run.finished() {
		return
	}
	elapsed := now.Sub(run.started)
	switch {
	case !run.stopAt.IsZero():
		run.status = "STOPPING"
		if now.Sub(run.stopAt) >= rh2StopFor {
			run.status, run.ended = "STOPPED", run.stopAt.Add(rh2StopFor)
		}
	case elapsed < rh2RunInitFor:
		run.status = "INITIALIZING"
	case run.outcome == "ERROR":
		run.status, run.ended = "ERROR", run.started.Add(rh2RunInitFor)
	case elapsed < rh2RunInitFor+rh2RunFor:
		run.status = "RUNNING"
	default:
		run.status, run.ended = run.outcome, run.started.Add(rh2RunInitFor+rh2RunFor)
	}
}

type rh2RunEvent struct {
	typ, msg string
	at       time.Time
	attrs    map[string]any
}

// events lists what has happened in the run so far.
func (run *rh2TestRun) events(now time.Time) []rh2RunEvent {
	out := []rh2RunEvent{{typ: "TEST_RUN_INITIALIZING", msg: "Test run started; resolving target resources", at: run.started,
		attrs: map[string]any{"targetCount": strconv.Itoa(len(run.targets))}}}
	running := run.started.Add(rh2RunInitFor)
	if run.outcome != "ERROR" && (run.stopAt.IsZero() || run.stopAt.After(running)) && !now.Before(running) {
		for _, exp := range run.experiments {
			out = append(out, rh2RunEvent{typ: "EXPERIMENT_STARTED", msg: "Fault injection experiment started", at: running,
				attrs: map[string]any{"experimentArn": exp}})
		}
		out = append(out, rh2RunEvent{typ: "TEST_RUN_RUNNING", msg: "Faults are being injected", at: running})
	}
	if !run.stopAt.IsZero() && !now.Before(run.stopAt) {
		out = append(out, rh2RunEvent{typ: "TEST_RUN_STOPPING", msg: "Stop requested", at: run.stopAt})
	}
	if run.finished() {
		msg := "Test run finished: " + run.status
		if run.errMsg != "" {
			msg += " (" + run.errMsg + ")"
		}
		out = append(out, rh2RunEvent{typ: "TEST_RUN_" + run.status, msg: rh2ClipTo(msg, 2048), at: run.ended})
	}
	return out
}

func (st *rh2Store) runOutLocked(svc *rh2Service, run *rh2TestRun, now time.Time) map[string]any {
	exps := []any{}
	for _, e := range run.experiments {
		exps = append(exps, map[string]any{"experimentArn": e, "details": "AWS FIS experiment for test run " + run.id})
	}
	out := map[string]any{
		"testRunId": run.id, "testId": run.testID, "status": run.status, "serviceArn": svc.arn, "startedAt": c9Epoch(run.started),
		"experiments": exps, "eventCount": len(run.events(now)), "testTemplateArn": run.templateArn, "regions": rh2Clone(run.regions),
		"accountTargeting": "SINGLE_ACCOUNT", "effectivePolicyValues": rh2Clone(run.effective),
	}
	if !run.ended.IsZero() {
		out["endedAt"] = c9Epoch(run.ended)
	}
	rh2Put(out, "errorMessage", run.errMsg)
	rh2Put(out, "parameters", run.params)
	rh2Put(out, "loggingConfiguration", run.logging)
	rh2Put(out, "stopConditions", run.stops)
	rh2Put(out, "roleName", run.roleName)
	rh2Put(out, "policy", run.policy)
	rh2Put(out, "permissionModel", run.permission)
	if outputs, _ := run.reportCfg["reportOutputs"].([]any); len(outputs) > 0 {
		out["reportConfiguration"] = map[string]any{"reportOutput": rh2Clone(outputs)}
	}
	for i := len(st.reports) - 1; i >= 0; i-- {
		if rep := st.reports[i]; rep.testRunID == run.id {
			out["reportOutput"] = rep.out(now)
			break
		}
	}
	return out
}

func (st *rh2Store) runLocked(in map[string]any) (*rh2Service, *rh2TestRun, *aaccErr) {
	svc, err := st.serviceLocked(aaccStr(in, "serviceArn"))
	if err != nil {
		return nil, nil, err
	}
	id := aaccStr(in, "testRunId")
	if run := svc.runs[id]; run != nil {
		return svc, run, nil
	}
	return nil, nil, rh2NotFound("TestRun", id)
}

// rh2Alarms reports which alarm ARNs name an alarm CloudWatch holds (under
// CloudWatch's lock only).
func (s *Server) rh2Alarms(arns []string) map[string]bool {
	out := map[string]bool{}
	cw := s.cloudwatch
	if cw == nil {
		return out
	}
	cw.mu.Lock()
	defer cw.mu.Unlock()
	for _, arn := range arns {
		parts := strings.SplitN(arn, ":", 7)
		if len(parts) == 7 && parts[4] == aaccAccount {
			_, out[arn] = cw.alarms[parts[6]]
		}
	}
	return out
}

func (s *Server) rh2StartTestRun(c *aaccCall) (map[string]any, *aaccErr) {
	arn := aaccStr(c.in, "serviceArn")
	// Copy what the run needs, then resolve resources and alarms unlocked.
	st := s.resilienceHubV2
	st.mu.Lock()
	_, t, err := st.testLocked(c.in)
	var alarmArns []string
	if err == nil {
		for _, src := range t.sources {
			alarmArns = append(alarmArns, src.alarmArn)
		}
	}
	st.mu.Unlock()
	if err != nil {
		return nil, err
	}
	_, arns, err := s.rh2Snapshot(arn, "")
	if err != nil {
		return nil, err
	}
	resolved := s.rh2Resolve(arns)
	alarms := s.rh2Alarms(alarmArns)

	st.mu.Lock()
	defer st.mu.Unlock()
	svc, t, err := st.testLocked(c.in)
	if err != nil {
		return nil, err
	}
	for _, run := range svc.runs {
		if run.testID == t.id && !run.finished() {
			return nil, aaccConflict("test run %s of this test is still %s", run.id, run.status)
		}
	}
	now := time.Now().UTC()
	tmpl := rh2TemplateByArn(t.templateArn)
	run := &rh2TestRun{
		id: rh2NewID(), testID: t.id, templateArn: t.templateArn, status: "INITIALIZING", outcome: "PASSED", started: now,
		roleName: t.roleName, params: rh2CloneMap(map[string]any{"p": t.params}, "p"), logging: rh2CloneMap(map[string]any{"l": t.logging}, "l"),
		reportCfg: rh2CloneMap(map[string]any{"r": svc.reportConfig}, "r"), permission: rh2CloneMap(map[string]any{"p": svc.permission}, "p"),
		regions: append([]string{}, svc.regions...),
	}
	run.stops, _ = rh2Clone(t.stops).([]any)
	if p := st.effectivePolicyLocked(svc); p != nil {
		run.effective = rh2EffectiveValues(p)
		run.policy = map[string]any{"policyArn": p.arn, "name": p.name}
		rh2Put(run.policy, "availabilitySlo", p.slo)
		rh2Put(run.policy, "multiAz", p.multiAz)
		rh2Put(run.policy, "multiRegion", p.multiRegion)
		rh2Put(run.policy, "dataRecovery", p.dataRecovery)
	}
	run.targets, run.experiments = rh2Targets(tmpl, t.params, arns, resolved)
	if len(run.targets) == 0 {
		var types []string
		for _, a := range tmpl.actions {
			types = append(types, a.resourceType)
		}
		run.outcome, run.errMsg = "ERROR", "No resources of type "+strings.Join(types, ", ")+" in the service match the test"
	}
	for _, src := range t.sources {
		rs := rh2RunSource{kind: src.kind, alarmArn: src.alarmArn, found: alarms[src.alarmArn], outcome: "PASSED"}
		if !rs.found {
			rs.outcome, rs.reason = "ERROR", "CloudWatch alarm "+rh2AlarmSummary(src.alarmArn)["alarmName"].(string)+" was not found"
			if src.kind == "successCriteriaAlarm" && run.outcome == "PASSED" {
				run.outcome, run.errMsg = "FAILED", rs.reason
			}
		}
		run.sources = append(run.sources, rs)
	}
	for _, id := range rh2SortedKeys(svc.deps) {
		d := svc.deps[id]
		run.deps = append(run.deps, map[string]any{"dependencyId": d.id, "dependencyName": d.name, "dnsName": d.dns, "criticality": d.criticality,
			"source": "DISCOVERED", "location": d.location, "sourceRegions": rh2Clone(d.sourceRegions), "provider": d.provider})
	}
	st.dropOldRunsLocked(svc)
	svc.runs[run.id] = run
	exps := []any{}
	for _, e := range run.experiments {
		exps = append(exps, e)
	}
	return map[string]any{"testRunId": run.id, "status": run.status, "experimentArns": exps}, nil
}

// rh2Targets picks the service's resources each template action applies to
// (in the availabilityZone parameter's zone, when set) and names one FIS
// experiment per action with targets.
func rh2Targets(tmpl *rh2Template, params map[string]any, arns []string, resolved map[string]rh2Res) ([]any, []string) {
	zone := ""
	if v, _ := params["availabilityZone"].([]any); len(v) > 0 {
		zone, _ = v[0].(string)
	}
	var targets []any
	var experiments []string
	for _, act := range tmpl.actions {
		hit := false
		for _, arn := range arns {
			r := resolved[arn]
			if !r.found || r.typ != act.resourceType || (zone != "" && r.az != zone) || len(targets) >= 100 {
				continue
			}
			hit = true
			info := map[string]any{"arn": r.arn, "region": r.region, "accountId": r.account, "actionId": act.id}
			rh2Put(info, "availabilityZone", r.az)
			for k, v := range r.attrs {
				if len(info) < 50 && len(v) <= 2048 {
					rh2Put(info, k, v)
				}
			}
			targets = append(targets, map[string]any{"resourceType": r.typ, "targetName": rh2ClipTo(r.name, 256), "targetInformation": info})
		}
		if hit {
			experiments = append(experiments, "arn:aws:fis:"+aaccRegion+":"+aaccAccount+":experiment/EXP"+aaccRandomFrom(aaccAlnum, 17))
		}
	}
	return targets, experiments
}

// dropOldRunsLocked keeps a service under rh2MaxTestRuns by dropping the
// oldest finished runs.
func (st *rh2Store) dropOldRunsLocked(svc *rh2Service) {
	for len(svc.runs) >= rh2MaxTestRuns {
		var oldest *rh2TestRun
		for _, run := range svc.runs {
			if run.finished() && (oldest == nil || run.started.Before(oldest.started)) {
				oldest = run
			}
		}
		if oldest == nil {
			return
		}
		delete(svc.runs, oldest.id)
	}
}

func (s *Server) rh2StopTestRun(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	_, run, err := st.runLocked(c.in)
	if err != nil {
		return nil, err
	}
	if run.finished() {
		return nil, aaccConflict("test run %s already finished (%s)", run.id, run.status)
	}
	if run.stopAt.IsZero() {
		run.stopAt = time.Now().UTC()
		run.advance(run.stopAt)
	}
	return map[string]any{"testRunId": run.id, "status": run.status}, nil
}

func (s *Server) rh2GetTestRun(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, run, err := st.runLocked(c.in)
	if err != nil {
		return nil, err
	}
	return map[string]any{"testRun": st.runOutLocked(svc, run, time.Now().UTC())}, nil
}

func (s *Server) rh2ListTestRuns(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	svc, err := st.serviceLocked(aaccStr(c.in, "serviceArn"))
	if err != nil {
		return nil, err
	}
	testID := aaccStr(c.in, "testId")
	runs := make([]*rh2TestRun, 0, len(svc.runs))
	for _, id := range rh2SortedKeys(svc.runs) {
		if run := svc.runs[id]; testID == "" || run.testID == testID {
			runs = append(runs, run)
		}
	}
	rh2SortRuns(runs)
	items := []any{}
	for _, run := range runs {
		item := map[string]any{"testRunId": run.id, "status": run.status, "startedAt": c9Epoch(run.started), "testTemplateArn": run.templateArn,
			"serviceArn": svc.arn, "accountTargeting": "SINGLE_ACCOUNT"}
		if !run.ended.IsZero() {
			item["endedAt"] = c9Epoch(run.ended)
		}
		rh2Put(item, "errorMessage", run.errMsg)
		items = append(items, item)
	}
	start, end, next, perr := rh2Page(c.in, len(items))
	if perr != nil {
		return nil, perr
	}
	return map[string]any{"testRuns": rh2Slice(items, start, end), "nextToken": next}, nil
}

// rh2SortRuns orders runs newest first.
func rh2SortRuns(runs []*rh2TestRun) {
	for i := 1; i < len(runs); i++ {
		for j := i; j > 0 && runs[j].started.After(runs[j-1].started); j-- {
			runs[j], runs[j-1] = runs[j-1], runs[j]
		}
	}
}

func (s *Server) rh2ListTestRunEvents(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	_, run, err := st.runLocked(c.in)
	if err != nil {
		return nil, err
	}
	from, hasFrom := aaccTime(c.in, "startedAt")
	to, hasTo := aaccTime(c.in, "endedAt")
	items := []any{}
	for i, ev := range run.events(time.Now().UTC()) {
		if (hasFrom && ev.at.Before(from)) || (hasTo && ev.at.After(to)) {
			continue
		}
		item := map[string]any{"eventId": strconv.Itoa(i + 1), "eventType": ev.typ, "message": ev.msg, "timestamp": c9Epoch(ev.at)}
		rh2Put(item, "attributes", ev.attrs)
		items = append(items, item)
	}
	start, end, next, perr := rh2Page(c.in, len(items))
	if perr != nil {
		return nil, perr
	}
	return map[string]any{"events": rh2Slice(items, start, end), "nextToken": next}, nil
}

func (s *Server) rh2ListTestRunSources(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	_, run, err := st.runLocked(c.in)
	if err != nil {
		return nil, err
	}
	typ := aaccStr(c.in, "type")
	items := []any{}
	for _, src := range run.sources {
		if typ != "" && rh2SourceType(src.kind) != typ {
			continue
		}
		sum := rh2AlarmSummary(src.alarmArn)
		if src.kind == "successCriteriaAlarm" && run.finished() {
			sum["outcome"] = src.outcome
			rh2Put(sum, "outcomeReason", src.reason)
		}
		items = append(items, map[string]any{src.kind: sum})
	}
	start, end, next, perr := rh2Page(c.in, len(items))
	if perr != nil {
		return nil, perr
	}
	return map[string]any{"testRunSources": rh2Slice(items, start, end), "nextToken": next}, nil
}

// ListTestRunSourceEvents: the alarm state each source was in when the run
// started, or the error reading it.
func (s *Server) rh2ListTestRunSourceEvents(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	_, run, err := st.runLocked(c.in)
	if err != nil {
		return nil, err
	}
	arn := aaccStr(c.in, "sourceArn")
	items := []any{}
	matched := false
	for _, src := range run.sources {
		if src.alarmArn != arn {
			continue
		}
		matched = true
		detail := map[string]any{"alarmStateChange": map[string]any{"state": "OK", "previousState": "INSUFFICIENT_DATA", "reason": "Alarm state when the test run started"}}
		if !src.found {
			detail = map[string]any{"error": map[string]any{"errorCode": "INTERNAL_ERROR", "errorMessage": src.reason}}
		}
		items = append(items, map[string]any{"timestamp": c9Epoch(run.started), "sourceArn": arn, "eventType": "ALARM", "detail": detail})
		break
	}
	if !matched {
		return nil, rh2NotFound("TestRunSource", arn)
	}
	start, end, next, perr := rh2Page(c.in, len(items))
	if perr != nil {
		return nil, perr
	}
	return map[string]any{"testRunSourceEvents": rh2Slice(items, start, end), "nextToken": next}, nil
}

func (s *Server) rh2ListTestRunDependencies(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	_, run, err := st.runLocked(c.in)
	if err != nil {
		return nil, err
	}
	start, end, next, perr := rh2Page(c.in, len(run.deps))
	if perr != nil {
		return nil, perr
	}
	return map[string]any{"dependencies": rh2Slice(run.deps, start, end), "nextToken": next}, nil
}

func (s *Server) rh2ListResolvedTargets(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	_, run, err := st.runLocked(c.in)
	if err != nil {
		return nil, err
	}
	start, end, next, perr := rh2Page(c.in, len(run.targets))
	if perr != nil {
		return nil, perr
	}
	return map[string]any{"resolvedTargetResources": rh2Slice(run.targets, start, end), "nextToken": next}, nil
}

// ---- reports ----

type rh2Report struct {
	serviceArn, typ, assessmentID, testRunID, templateArn string
	created                                               time.Time
	failed                                                bool
	errCode, errMsg, key                                  string
}

func (rep *rh2Report) status(now time.Time) string {
	switch {
	case now.Sub(rep.created) < rh2ReportFor:
		return "PENDING"
	case rep.failed:
		return "FAILED"
	}
	return "SUCCEEDED"
}

func (rep *rh2Report) out(now time.Time) map[string]any {
	status := rep.status(now)
	out := map[string]any{"reportType": rep.typ, "status": status, "serviceArn": rep.serviceArn, "createdAt": c9Epoch(rep.created)}
	rh2Put(out, "assessmentId", rep.assessmentID)
	rh2Put(out, "testRunId", rep.testRunID)
	rh2Put(out, "testTemplateArn", rep.templateArn)
	switch status {
	case "SUCCEEDED":
		out["reportOutput"] = map[string]any{"s3ReportOutput": map[string]any{"s3ObjectKey": rep.key}}
	case "FAILED":
		out["reportOutput"] = map[string]any{"failedReportOutput": map[string]any{"errorCode": rep.errCode, "errorMessage": rep.errMsg}}
	}
	return out
}

// rh2ReportSource builds the report body under the lock: the latest
// successful assessment with its findings, or the latest finished test run.
func (st *rh2Store) rh2ReportSource(svc *rh2Service, typ string, rep *rh2Report, now time.Time) ([]byte, *aaccErr) {
	body := map[string]any{"service": st.serviceOutLocked(svc, true), "reportType": typ, "generatedAt": now.Format(time.RFC3339)}
	if typ == "FAILURE_MODE" {
		a := svc.lastSuccess()
		if a == nil {
			return nil, rh2Invalid("reportType", "service %s has no completed failure-mode assessment", svc.name)
		}
		rep.assessmentID = a.id
		findings := []any{}
		for _, id := range rh2SortedKeys(svc.findings) {
			findings = append(findings, svc.findings[id].out())
		}
		body["assessment"], body["findings"] = svc.assessmentOut(a, now), findings
	} else {
		var latest *rh2TestRun
		for _, run := range svc.runs {
			if run.finished() && (latest == nil || run.started.After(latest.started)) {
				latest = run
			}
		}
		if latest == nil {
			return nil, rh2Invalid("reportType", "service %s has no finished test run", svc.name)
		}
		rep.testRunID, rep.templateArn = latest.id, latest.templateArn
		body["testRun"], body["resolvedTargetResources"] = st.runOutLocked(svc, latest, now), rh2Clone(latest.targets)
	}
	raw, _ := json.MarshalIndent(body, "", "  ")
	return raw, nil
}

func (s *Server) rh2CreateReport(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	typ := aaccStr(c.in, "reportType")
	st.mu.Lock()
	svc, err := st.serviceLocked(aaccStr(c.in, "serviceArn"))
	if err != nil {
		st.mu.Unlock()
		return nil, err
	}
	now := time.Now().UTC()
	if key, ok := st.idempotent("CreateReport", c.in); ok {
		for _, rep := range st.reports {
			if rep.serviceArn+"|"+rep.key == key {
				out := rep.out(now)
				st.mu.Unlock()
				return map[string]any{"reportGenerationResult": out}, nil
			}
		}
	}
	pending := 0
	for _, rep := range st.reports {
		if rep.serviceArn == svc.arn && rep.status(now) == "PENDING" {
			pending++
		}
	}
	if pending >= rh2MaxPendingReports {
		st.mu.Unlock()
		return nil, rh2Throttled("service %s already has %d reports being generated", svc.name, pending)
	}
	rep := &rh2Report{serviceArn: svc.arn, typ: typ, created: now}
	body, err := st.rh2ReportSource(svc, typ, rep, now)
	outputs := rh2ReportOutputs(svc.reportConfig)
	svcID := svc.id
	st.mu.Unlock()
	if err != nil {
		return nil, err
	}

	// Deliver to S3 as Resilience Hub, with this store's lock released.
	ref := rep.assessmentID + rep.testRunID
	rep.key = "resiliencehub/" + svcID + "/" + strings.ToLower(typ) + "/" + ref + "-" + strconv.FormatInt(now.UnixMilli(), 10) + ".json"
	s.rh2Deliver(rep, outputs, body, s3CallerIn(c.in))

	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.reports) >= rh2MaxReports {
		st.reports = append([]*rh2Report{}, st.reports[len(st.reports)-rh2MaxReports+1:]...)
	}
	st.reports = append(st.reports, rep)
	st.remember("CreateReport", c.in, rep.serviceArn+"|"+rep.key)
	return map[string]any{"reportGenerationResult": rep.out(now)}, nil
}

// rh2Deliver writes the report to the service's configured bucket, or marks
// it failed with the reason.
func (s *Server) rh2Deliver(rep *rh2Report, outputs []map[string]any, body []byte, caller s3Caller) {
	fail := func(code, msg string) { rep.failed, rep.errCode, rep.errMsg = true, code, msg }
	if len(outputs) == 0 {
		fail("CONFIGURATION_ERROR", "The service has no report output configured")
		return
	}
	cfg := outputs[0]
	path := strings.TrimPrefix(aaccStr(cfg, "bucketPath"), "s3://")
	bucket, prefix, _ := strings.Cut(path, "/")
	if prefix = strings.Trim(prefix, "/"); prefix != "" {
		rep.key = prefix + "/" + rep.key
	}
	switch {
	case aaccStr(cfg, "bucketOwner") != aaccAccount:
		fail("INSUFFICIENT_PERMISSIONS", "Bucket "+bucket+" is not owned by account "+aaccStr(cfg, "bucketOwner"))
	case len(body) > rh2MaxReportBytes:
		fail("INTERNAL_ERROR", "The report is too large")
	case s.s3 == nil:
		fail("CONFIGURATION_ERROR", "S3 is not available")
	default:
		if _, err := s.s3.GetBucket(bucket); err != nil {
			fail("CONFIGURATION_ERROR", "Bucket "+bucket+" does not exist")
		} else if !s.authorizeServiceS3As(caller, rh2ServicePrincipal, bucket, rep.key, "s3:PutObject") {
			fail("INSUFFICIENT_PERMISSIONS", "Resilience Hub may not write to bucket "+bucket)
		} else if _, err := s.s3.PutObject(bucket, rep.key, "application/json", body, nil, "", ""); err != nil {
			fail("INTERNAL_ERROR", "Writing the report failed")
		}
	}
}

func (s *Server) rh2ListReports(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	arn, typ, runID := aaccStr(c.in, "serviceArn"), aaccStr(c.in, "reportType"), aaccStr(c.in, "testRunId")
	if arn != "" && st.services[arn] == nil {
		return nil, rh2NotFound("Service", arn)
	}
	now := time.Now().UTC()
	items := []any{}
	for i := len(st.reports) - 1; i >= 0; i-- {
		rep := st.reports[i]
		if (arn != "" && rep.serviceArn != arn) || (typ != "" && rep.typ != typ) || (runID != "" && rep.testRunID != runID) {
			continue
		}
		items = append(items, rep.out(now))
	}
	start, end, next, err := rh2Page(c.in, len(items))
	if err != nil {
		return nil, err
	}
	return map[string]any{"reportGenerationResults": rh2Slice(items, start, end), "nextToken": next}, nil
}
