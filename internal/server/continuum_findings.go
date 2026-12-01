package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"
)

// Continuum findings and issues. Scan findings (CONTINUUM_CODE_VULN) and
// customer OCSF findings (CUSTOMER_CODE_VULN) are triaged one store delay
// at a time: SUBMITTED -> VALIDATING -> CONFIRMED or DISCARDED.
// Informational findings are discarded as out of scope; a finding whose
// sourceFindingId already has a confirmed finding is discarded as a
// duplicate of that finding's issue. Confirmed findings are grouped into
// issues (per rule and scan run, at most 50 findings each), which carry
// evidence, validation and remediation artifacts and walk CREATED ->
// IN_PROGRESS (PRIORITIZATION, REMEDIATION) -> COMPLETED.

const (
	ctmMaxFindings       = 2000 // per environment
	ctmMaxIssues         = 500  // per environment
	ctmMaxIssueFindings  = 50
	ctmMaxCustomerDetail = 50 // vulnerabilities and resources kept per OCSF finding
	ctmAgent             = "continuum-triage"
	ctmMaxFindingBytes   = 64 << 20 // finding text held across the store
)

var ctmCgsSeverity = map[string]string{"Critical": "CRITICAL", "High": "HIGH", "Medium": "MEDIUM", "Low": "LOW", "Info": "INFORMATIONAL"}

var ctmOcsfSeverity = map[int]string{0: "UNKNOWN", 1: "INFORMATIONAL", 2: "LOW", 3: "MEDIUM", 4: "HIGH", 5: "CRITICAL", 6: "FATAL", 99: "OTHER"}

var ctmSeverityRank = map[string]int{"CRITICAL": 4, "FATAL": 4, "HIGH": 3, "MEDIUM": 2, "LOW": 1}

type ctmFinding struct {
	id, typ, source, sourceID, scanID string
	rule                              int // index into cgsRules; -1 for customer findings
	title, severity, category, desc   string
	mitigation, filePath, snippet     string
	line                              int
	cwe, refs                         []string
	detail                            map[string]any // OCSF-derived output members of customer findings
	status, discard, reasoning        string
	dupOf, issueID                    string
	created, statusUpdated            time.Time
	size                              int // bytes counted against ctmMaxFindingBytes
}

// measure sets f.size from the text the finding holds.
func (f *ctmFinding) measure() {
	raw, _ := json.Marshal(f.detail)
	f.size = len(raw) + len(f.title) + len(f.desc) + len(f.mitigation) + len(f.filePath) + len(f.snippet) + len(f.sourceID)
}

// admit counts f against the store's finding budget.
func (st *ctmStore) admit(e *ctmEnv, f *ctmFinding) bool {
	f.measure()
	if len(e.findings) >= ctmMaxFindings || st.findingBytes+f.size > ctmMaxFindingBytes {
		return false
	}
	st.findingBytes += f.size
	e.findings = append(e.findings, f)
	return true
}

type ctmArtifact struct {
	id, typ, media string
	body           map[string]any // IssueArtifactBody
	size           int
	created        time.Time
}

type ctmIssue struct {
	id, name, synopsis, severity, summary string
	confidence                            int
	findingIDs                            []string
	created                               time.Time
	artifacts                             []*ctmArtifact
	delivery                              map[string]any // patchDelivery, nil when no patch applies
	delay                                 time.Duration
}

func ctmFindingArn(env, id string) string { return ctmEnvArn(env) + "/code-findings/" + id }
func ctmIssueArn(env, id string) string   { return ctmEnvArn(env) + "/code-issues/" + id }

func (e *ctmEnv) finding(id string) *ctmFinding {
	for _, f := range e.findings {
		if f.id == id {
			return f
		}
	}
	return nil
}

func (e *ctmEnv) issue(id string) *ctmIssue {
	for _, is := range e.issues {
		if is.id == id {
			return is
		}
	}
	return nil
}

func (e *ctmEnv) nextID(seq *int, kind string) string {
	*seq++
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%d", e.id, kind, *seq)))
	return hex.EncodeToString(sum[:8])
}

// addScanFindings turns a successful run's matches into SUBMITTED findings.
func (st *ctmStore) addScanFindings(e *ctmEnv, sc *ctmScan, at time.Time) {
	for _, h := range sc.hits {
		r := &cgsRules[h.rule]
		f := &ctmFinding{
			id: e.nextID(&e.findingSeq, "finding"), typ: "CONTINUUM_CODE_VULN", source: "continuum",
			sourceID: fmt.Sprintf("%s:%s:%d", r.id, h.path, h.line), scanID: sc.id, rule: h.rule,
			title: r.title, severity: ctmCgsSeverity[r.severity], category: r.category, desc: r.description,
			mitigation: r.recommendation, filePath: h.path, line: h.line, snippet: h.snippet,
			cwe: r.cwe, refs: []string{r.url}, status: "SUBMITTED", created: at, statusUpdated: at,
		}
		if !st.admit(e, f) {
			return
		}
	}
}

// triage moves findings one stage per delay and opens issues for the ones
// confirmed.
func (st *ctmStore) triage(e *ctmEnv, now time.Time) {
	groups := map[string][]*ctmFinding{}
	var order []string
	for _, f := range e.findings {
		if f.status != "SUBMITTED" && f.status != "VALIDATING" {
			continue
		}
		if st.delay > 0 && now.Sub(f.created) < 2*st.delay {
			if now.Sub(f.created) >= st.delay && f.status == "SUBMITTED" {
				f.status, f.statusUpdated = "VALIDATING", f.created.Add(st.delay)
			}
			continue
		}
		f.statusUpdated = f.created.Add(2 * st.delay)
		if f.severity == "INFORMATIONAL" || f.severity == "UNKNOWN" {
			f.status, f.discard, f.reasoning = "DISCARDED", "OUT_OF_SCOPE", "Informational findings are not triaged into issues."
			continue
		}
		if dup := e.confirmedBySource(f.sourceID, f.id); dup != nil {
			f.status, f.dupOf = "DISCARDED", dup.issueID
			f.discard, f.reasoning = "DUPLICATE_OF_OPEN_ISSUE", "Finding "+dup.id+" already reports this location."
			if is := e.issue(dup.issueID); is != nil && is.statusAt(now) == "COMPLETED" {
				f.discard = "DUPLICATE_OF_CLOSED_ISSUE"
			}
			continue
		}
		f.status = "CONFIRMED"
		key := f.scanID + "/" + fmt.Sprint(f.rule)
		if f.rule < 0 {
			key = "customer/" + f.id
		}
		if len(groups[key]) == 0 {
			order = append(order, key)
		}
		groups[key] = append(groups[key], f)
	}
	for _, key := range order {
		fs := groups[key]
		for i := 0; i < len(fs); i += ctmMaxIssueFindings {
			if len(e.issues) >= ctmMaxIssues {
				return
			}
			e.openIssue(fs[i:min(i+ctmMaxIssueFindings, len(fs))], fs[0].statusUpdated, st.delay)
		}
	}
}

func (e *ctmEnv) confirmedBySource(sourceID, except string) *ctmFinding {
	for _, f := range e.findings {
		if f.id != except && f.status == "CONFIRMED" && f.sourceID == sourceID && f.issueID != "" {
			return f
		}
	}
	return nil
}

// patchPolicy reports whether the environment allows patch creation.
func (e *ctmEnv) patchPolicy() bool {
	return ctmStr(e.config, "patchCreationPolicy") == "ENABLED"
}

func (e *ctmEnv) openIssue(fs []*ctmFinding, at time.Time, delay time.Duration) {
	lead := fs[0]
	is := &ctmIssue{id: e.nextID(&e.issueSeq, "issue"), created: at, delay: delay, confidence: 70, severity: "LOW"}
	e.issues = append(e.issues, is)
	var evidence []string
	for _, f := range fs {
		f.issueID = is.id
		is.findingIDs = append(is.findingIDs, f.id)
		if ctmSeverityRank[f.severity] > ctmSeverityRank[is.severity] {
			is.severity = f.severity
		}
		evidence = append(evidence, fmt.Sprintf("%s:%d\n%s", f.filePath, f.line, f.snippet))
	}
	if ctmSeverityRank[is.severity] >= 3 {
		is.confidence = 90
	}
	is.name = lead.title
	if len(fs) > 1 {
		is.name = fmt.Sprintf("%s (%d locations)", lead.title, len(fs))
	}
	is.synopsis = ctmClip(lead.desc, 4096)
	if is.synopsis == "" {
		is.synopsis = lead.title
	}
	is.summary = ctmClip(lead.mitigation, 2048)
	raw := ctmClip(strings.Join(evidence, "\n\n"), 5<<20)
	is.addArtifact(e, "EVIDENCE", "text/plain", map[string]any{"raw": raw}, len(raw), at)
	is.addArtifact(e, "VALIDATION_EVIDENCE", "application/json", map[string]any{"validationEvidence": map[string]any{
		"exploitable": "UNCERTAIN", "terminalStatus": "COMPLETED",
		"sourceAnalysis": map[string]any{"summary": ctmClip(fmt.Sprintf("%s at %d location(s); confirmed by static rule match.", lead.title, len(fs)), 16384)},
	}}, 0, at)
	if lead.rule < 0 || lead.mitigation == "" {
		return
	}
	patch := ctmPatch(fs, lead.mitigation)
	sum := sha256.Sum256([]byte(patch))
	digest := hex.EncodeToString(sum[:])
	is.addArtifact(e, "REMEDIATION_PROPOSAL", "text/x-diff", map[string]any{"remediationProposal": map[string]any{
		"patch": patch, "format": "GIT_DIFF", "filename": ctmClip(lead.filePath, 1024), "patchSha256": digest,
	}}, len(patch), at)
	if !e.patchPolicy() {
		is.delivery = map[string]any{"status": "SKIPPED", "patchCount": 0, "succeededCount": 0, "failedCount": 0,
			"failureReasons": []any{"patch_creation_policy_disabled"}}
		return
	}
	is.addArtifact(e, "PATCH", "text/x-diff", map[string]any{"patch": map[string]any{
		"patch": patch, "format": "GIT_DIFF", "patchSha256": digest, "sizeBytes": len(patch),
		"delivery": map[string]any{"status": "SKIPPED", "updatedAt": ctmEpoch(at)},
	}}, len(patch), at)
	is.delivery = map[string]any{"status": "SKIPPED", "patchCount": 1, "succeededCount": 0, "failedCount": 0,
		"failureReasons": []any{"DELIVERY_NOT_CONFIGURED"}}
}

func (is *ctmIssue) addArtifact(e *ctmEnv, typ, media string, body map[string]any, size int, at time.Time) {
	if size == 0 {
		raw, _ := json.Marshal(body)
		size = len(raw)
	}
	is.artifacts = append(is.artifacts, &ctmArtifact{id: e.nextID(&e.artifactSq, "artifact"), typ: typ, media: media, body: body, size: size, created: at})
}

// ctmPatch proposes a reviewable diff that annotates each flagged line with
// the rule's recommendation.
func ctmPatch(fs []*ctmFinding, advice string) string {
	var b strings.Builder
	for _, f := range fs {
		file := strings.TrimPrefix(f.filePath, "s3://")
		comment := "//"
		switch strings.ToLower(path.Ext(file)) {
		case ".py", ".rb", ".sh", ".yaml", ".yml", ".tf", ".cfg", ".ini", ".properties", ".env":
			comment = "#"
		}
		lines := strings.Split(f.snippet, "\n")
		target := lines[min(1, len(lines)-1)]
		if f.line == 1 {
			target = lines[0]
		}
		fmt.Fprintf(&b, "--- a/%s\n+++ b/%s\n@@ -%d,1 +%d,2 @@\n+%s continuum: %s\n %s\n", file, file, f.line, f.line, comment, advice, target)
	}
	return ctmClip(b.String(), 5<<20)
}

func ctmClip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// stageAt derives the issue's status and phase from its age.
func (is *ctmIssue) stageAt(now time.Time) (string, string, time.Time) {
	k := 3
	if is.delay > 0 {
		k = min(int(now.Sub(is.created)/is.delay), 3)
	}
	at := is.created.Add(time.Duration(k) * is.delay)
	switch k {
	case 0:
		return "CREATED", "VALIDATION", at
	case 1:
		return "IN_PROGRESS", "PRIORITIZATION", at
	case 2:
		return "IN_PROGRESS", "REMEDIATION", at
	}
	return "COMPLETED", "REMEDIATION", at
}

func (is *ctmIssue) statusAt(now time.Time) string {
	status, _, _ := is.stageAt(now)
	return status
}

func (is *ctmIssue) summaryView(env string, now time.Time) map[string]any {
	status, phase, at := is.stageAt(now)
	return map[string]any{
		"issueId": is.id, "issueArn": ctmIssueArn(env, is.id), "name": is.name, "severity": is.severity,
		"confidence": is.confidence, "status": status, "phase": phase, "statusUpdatedAt": ctmEpoch(at),
		"createdAt": ctmEpoch(is.created), "updatedAt": ctmEpoch(at),
	}
}

func (f *ctmFinding) summary(env string) map[string]any {
	out := map[string]any{
		"findingId": f.id, "findingArn": ctmFindingArn(env, f.id), "environmentId": env, "source": f.source,
		"sourceFindingId": f.sourceID, "reportedAt": ctmEpoch(f.created), "status": f.status,
		"statusUpdatedAt": ctmEpoch(f.statusUpdated), "createdAt": ctmEpoch(f.created), "type": f.typ,
		"title": f.title, "severity": f.severity,
	}
	for k, v := range map[string]string{"scanRunId": f.scanID, "discardReason": f.discard, "discardReasoning": f.reasoning,
		"duplicateOfIssueId": f.dupOf, "createdIssueId": f.issueID, "category": f.category, "filePath": f.filePath} {
		if v != "" {
			out[k] = v
		}
	}
	if f.status == "CONFIRMED" || f.status == "DISCARDED" {
		out["completedAt"] = ctmEpoch(f.statusUpdated)
	}
	return out
}

func (f *ctmFinding) full(env string) map[string]any {
	out := f.summary(env)
	for k, v := range f.detail {
		out[k] = v
	}
	if f.desc != "" {
		out["summary"], out["detailedDescription"] = f.desc, f.desc
	}
	if f.mitigation != "" {
		out["mitigation"] = f.mitigation
	}
	if f.line > 0 {
		out["lineNumber"] = f.line
	}
	if f.snippet != "" {
		out["vulnerableCode"] = f.snippet
	}
	if len(f.cwe) > 0 {
		out["cweIds"] = c9AnyStrings(f.cwe)
	}
	if len(f.refs) > 0 {
		out["remediationReferences"] = c9AnyStrings(f.refs)
	}
	switch f.status {
	case "CONFIRMED":
		out["validation"] = map[string]any{"verdict": "TRUE_POSITIVE", "blockingReason": "NONE", "confidence": 0.9,
			"rationale": "The flagged code matches the rule and is reachable from the scanned source."}
	case "DISCARDED":
		verdict, reason := "BENIGN_TRUE_POSITIVE", "EXCLUDED"
		if f.dupOf != "" {
			verdict, reason = "TRUE_POSITIVE", "NONE"
		}
		out["validation"] = map[string]any{"verdict": verdict, "blockingReason": reason, "rationale": f.reasoning}
	}
	return out
}

// ctmOcsfFinding maps an OCSF document onto a customer finding.
func ctmOcsfFinding(doc map[string]any) (*ctmFinding, *ctmErr) {
	info := ctmObj(doc, "finding_info")
	vulns := ctmList(doc, "vulnerabilities")
	title := ctmStr(info, "title")
	if title == "" && len(vulns) > 0 {
		first, _ := vulns[0].(map[string]any)
		title = ctmStr(first, "title")
	}
	if title == "" {
		return nil, ctmValidation("ocsfDocument must set finding_info.title or vulnerabilities[0].title")
	}
	f := &ctmFinding{typ: "CUSTOMER_CODE_VULN", source: "customer", rule: -1, title: ctmClip(title, 2048), severity: "UNKNOWN",
		desc: ctmStr(info, "desc"), detail: map[string]any{}}
	if id, ok := ctmInt(doc, "severity_id"); ok && ctmOcsfSeverity[id] != "" {
		f.severity = ctmOcsfSeverity[id]
	} else if sev := strings.ToUpper(ctmStr(doc, "severity")); sev != "" {
		for _, v := range ctmOcsfSeverity {
			if v == sev {
				f.severity = sev
			}
		}
	}
	f.sourceID = ctmStr(info, "uid")
	if f.sourceID == "" {
		sum := sha256.Sum256([]byte(title))
		f.sourceID = hex.EncodeToString(sum[:8])
	}
	f.sourceID = ctmClip(f.sourceID, 1024)
	switch class, _ := ctmInt(doc, "class_uid"); class {
	case 2002:
		f.detail["ocsfClass"] = "VULNERABILITY_FINDING"
	case 2007:
		f.detail["ocsfClass"] = "APPLICATION_SECURITY_POSTURE_FINDING"
	}
	meta := ctmObj(doc, "metadata")
	product := ctmObj(meta, "product")
	for out, v := range map[string]string{"ocsfSchemaVersion": ctmStr(meta, "version"), "productName": ctmStr(product, "name"),
		"productVendorName": ctmStr(product, "vendor_name"), "productVersion": ctmStr(product, "version"), "sourceStatus": ctmStr(doc, "status")} {
		if v != "" {
			f.detail[out] = ctmClip(v, 512)
		}
	}
	if types := c9Strings(info, "types"); len(types) > 0 {
		f.detail["findingTypes"] = c9AnyStrings(types[:min(len(types), 256)])
	}
	var outVulns []any
	for i, raw := range vulns {
		if i >= ctmMaxCustomerDetail {
			break
		}
		v, _ := raw.(map[string]any)
		ov := map[string]any{}
		for out, val := range map[string]string{"title": ctmStr(v, "title"), "description": ctmStr(v, "desc"),
			"cweId": ctmStr(ctmObj(v, "cwe"), "uid"), "cweCaption": ctmStr(ctmObj(v, "cwe"), "caption"),
			"cveId": ctmStr(ctmObj(v, "cve"), "uid"), "remediation": ctmStr(ctmObj(v, "remediation"), "desc")} {
			if val != "" {
				ov[out] = val
			}
		}
		if cwe := ctmStr(ov, "cweId"); cwe != "" && len(f.cwe) < 64 {
			f.cwe = append(f.cwe, cwe)
		}
		var locs []any
		for j, rawLoc := range ctmList(v, "affected_code") {
			if j >= 64 {
				break
			}
			loc, _ := rawLoc.(map[string]any)
			file := ctmStr(ctmObj(loc, "file"), "path")
			start, _ := ctmInt(loc, "start_line")
			end, _ := ctmInt(loc, "end_line")
			if file == "" {
				continue
			}
			locs = append(locs, map[string]any{"filePath": file, "startLine": start, "endLine": end})
			if f.filePath == "" {
				f.filePath, f.line = file, start
				if end > 0 {
					f.detail["endLine"] = end
				}
			}
		}
		if len(locs) > 0 {
			ov["locations"] = locs
		}
		if f.mitigation == "" {
			f.mitigation = ctmStr(ov, "remediation")
		}
		outVulns = append(outVulns, ov)
	}
	if len(outVulns) > 0 {
		f.detail["vulnerabilities"] = outVulns
	}
	var resources []any
	for i, raw := range ctmList(doc, "resources") {
		if i >= ctmMaxCustomerDetail {
			break
		}
		r, _ := raw.(map[string]any)
		or := map[string]any{}
		for _, k := range []string{"uid", "name", "type", "region"} {
			if v := ctmStr(r, k); v != "" {
				or[k] = ctmClip(v, 512)
			}
		}
		resources = append(resources, or)
	}
	if len(resources) > 0 {
		f.detail["resources"] = resources
	}
	return f, nil
}

func (s *Server) ctmCreateCodeFinding(in map[string]any) (map[string]any, *ctmErr) {
	f, ferr := ctmOcsfFinding(ctmObj(in, "ocsfDocument"))
	if ferr != nil {
		return nil, ferr
	}
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	e, err := st.env(ctmStr(in, "environmentId"))
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	st.advance(e, now)
	key := ctmTokenKey("CreateCodeFinding|"+e.id, in)
	if prev := e.finding(st.tokens[key]); key == "" || prev == nil {
		f.id, f.status, f.created, f.statusUpdated = e.nextID(&e.findingSeq, "finding"), "SUBMITTED", now, now
		if !st.admit(e, f) {
			return nil, ctmConflict("code-finding", e.id, "no room for more findings (%d per environment, %d bytes in all)", ctmMaxFindings, ctmMaxFindingBytes)
		}
		st.remember(key, f.id)
		st.triage(e, now)
	} else {
		f = prev
	}
	return map[string]any{"findingId": f.id, "findingArn": ctmFindingArn(e.id, f.id), "title": f.title, "status": f.status, "createdAt": ctmEpoch(f.created)}, nil
}

func (s *Server) ctmGetCodeFinding(in map[string]any) (map[string]any, *ctmErr) {
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	e, err := st.env(ctmStr(in, "environmentId"))
	if err != nil {
		return nil, err
	}
	st.advance(e, time.Now().UTC())
	id := ctmStr(in, "findingId")
	f := e.finding(id)
	if f == nil {
		return nil, ctmNotFound("code-finding", id, "finding %s does not exist in environment %s", id, e.id)
	}
	return f.full(e.id), nil
}

func (s *Server) ctmListCodeFindings(in map[string]any) (map[string]any, *ctmErr) {
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	e, err := st.env(ctmStr(in, "environmentId"))
	if err != nil {
		return nil, err
	}
	st.advance(e, time.Now().UTC())
	start, end, next, perr := ctmPage(in, len(e.findings), ctmValidation)
	if perr != nil {
		return nil, perr
	}
	items := []any{}
	for _, f := range e.findings[start:end] {
		items = append(items, f.summary(e.id))
	}
	return map[string]any{"items": items, "nextToken": next}, nil
}

func (st *ctmStore) issueOf(in map[string]any) (*ctmEnv, *ctmIssue, *ctmErr) {
	e, err := st.env(ctmStr(in, "environmentId"))
	if err != nil {
		return nil, nil, err
	}
	st.advance(e, time.Now().UTC())
	id := ctmStr(in, "issueId")
	is := e.issue(id)
	if is == nil {
		return nil, nil, ctmNotFound("code-issue", id, "issue %s does not exist in environment %s", id, e.id)
	}
	return e, is, nil
}

func (s *Server) ctmGetCodeIssue(in map[string]any) (map[string]any, *ctmErr) {
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	e, is, err := st.issueOf(in)
	if err != nil {
		return nil, err
	}
	out := is.summaryView(e.id, time.Now().UTC())
	out["synopsis"], out["findingIds"] = is.synopsis, c9AnyStrings(is.findingIDs)
	if is.summary != "" {
		out["summary"] = is.summary
	}
	out["severityReasoning"] = fmt.Sprintf("Highest severity among %d finding(s).", len(is.findingIDs))
	out["evidenceAvailability"] = "AVAILABLE"
	if is.delivery != nil {
		out["patchDelivery"] = is.delivery
	}
	return out, nil
}

func (s *Server) ctmListCodeIssues(in map[string]any) (map[string]any, *ctmErr) {
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	e, err := st.env(ctmStr(in, "environmentId"))
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	st.advance(e, now)
	start, end, next, perr := ctmPage(in, len(e.issues), ctmValidation)
	if perr != nil {
		return nil, perr
	}
	items := []any{}
	for _, is := range e.issues[start:end] {
		items = append(items, is.summaryView(e.id, now))
	}
	return map[string]any{"items": items, "nextToken": next}, nil
}

func (a *ctmArtifact) item() map[string]any {
	return map[string]any{"artifactId": a.id, "artifactType": a.typ, "mediaType": a.media,
		"producer": map[string]any{"agent": ctmAgent}, "contentSizeBytes": a.size, "createdAt": ctmEpoch(a.created)}
}

func (s *Server) ctmListCodeIssueArtifacts(in map[string]any) (map[string]any, *ctmErr) {
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	_, is, err := st.issueOf(in)
	if err != nil {
		return nil, err
	}
	var arts []*ctmArtifact
	for _, a := range is.artifacts {
		if t := ctmStr(in, "artifactType"); t == "" || t == a.typ {
			arts = append(arts, a)
		}
	}
	sort.SliceStable(arts, func(i, j int) bool { return arts[i].created.Before(arts[j].created) })
	start, end, next, perr := ctmPage(in, len(arts), ctmValidation)
	if perr != nil {
		return nil, perr
	}
	items := []any{}
	for _, a := range arts[start:end] {
		items = append(items, a.item())
	}
	return map[string]any{"items": items, "nextToken": next}, nil
}

func (s *Server) ctmGetCodeIssueArtifact(in map[string]any) (map[string]any, *ctmErr) {
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	_, is, err := st.issueOf(in)
	if err != nil {
		return nil, err
	}
	id := ctmStr(in, "artifactId")
	for _, a := range is.artifacts {
		if a.id == id {
			out := a.item()
			delete(out, "contentSizeBytes")
			out["body"] = a.body
			return out, nil
		}
	}
	return nil, ctmNotFound("code-issue-artifact", id, "artifact %s does not exist on issue %s", id, is.id)
}
