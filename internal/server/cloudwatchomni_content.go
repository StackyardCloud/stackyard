package server

import (
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

// CloudWatch Omni space content (alerts, dashboards) and account content
// (SQL views, integrations, the intelligence configuration).

// ---- alerts ----

type cwoAlert struct {
	id, spaceID, profileID, name, description string
	rule                                      map[string]any // conformed RuleU; replaced, never edited
	notify                                    bool
	notifyRules                               []any
	state                                     string
	transitioned, evaluated                   time.Time
	breached                                  *float64
	warnCount, critCount                      int
	created, updated                          time.Time
	tags                                      map[string]string
}

func (a *cwoAlert) arn() string { return cwoARN("space/"+a.spaceID+"/alert", a.id) }

func (a *cwoAlert) stateInfo() map[string]any {
	out := map[string]any{
		"value": a.state, "transitionedAt": cborEpoch(a.transitioned),
		"contributorSummary": map[string]any{"warningCount": float64(a.warnCount), "criticalCount": float64(a.critCount)},
	}
	if a.breached != nil {
		out["data"] = map[string]any{"thresholdBreached": *a.breached}
	}
	return out
}

func (a *cwoAlert) summary() map[string]any {
	status := "DISABLED"
	if a.notify {
		status = "ENABLED"
	}
	return map[string]any{
		"name": a.name, "alertId": a.id, "spaceId": a.spaceID, "profileId": a.profileID, "notificationStatus": status,
		"state": a.stateInfo(), "createdAt": cborEpoch(a.created), "updatedAt": cborEpoch(a.updated), "alertArn": a.arn(),
	}
}

func (a *cwoAlert) payload() map[string]any {
	out := a.summary()
	out["description"], out["accountId"], out["rule"], out["notificationRules"] = a.description, cwoAccount, a.rule, a.notifyRules
	return out
}

// cwoCheckRule validates an alert rule: a parseable SQL or PromQL query, a
// sane evaluation interval and at least one threshold.
func (st *cwoStore) checkRuleLocked(rule map[string]any) *cborErr {
	tr := cborObj(rule, "telemetryRule")
	if tr == nil {
		return cwoInvalid("rule.telemetryRule is required")
	}
	q := cborObj(tr, "query")
	if q == nil {
		return cwoInvalid("rule.telemetryRule.query is required")
	}
	if cborStr(q, "language") == "SQL" {
		spec, err := cwoParseSQL(cborStr(q, "expression"))
		if err != nil {
			return cwoInvalid("rule.telemetryRule.query.expression: " + err.Error())
		}
		if _, cerr := st.resolveViewLocked(spec); cerr != nil {
			return cerr
		}
	}
	interval := cborNum(cborObj(tr, "evaluation"), "intervalSeconds", 0)
	if interval < 10 || interval > 86400 {
		return cwoInvalid("rule.telemetryRule.evaluation.intervalSeconds must be between 10 and 86400")
	}
	cond := cborObj(tr, "condition")
	_, warn := cond["warningThreshold"].(float64)
	_, crit := cond["criticalThreshold"].(float64)
	if !warn && !crit {
		return cwoInvalid("rule.telemetryRule.condition needs a warningThreshold or a criticalThreshold")
	}
	if cborStr(cond, "thresholdMode") == "FIELD_VALUE" && cborStr(cond, "thresholdField") == "" {
		return cwoInvalid("rule.telemetryRule.condition.thresholdField is required for FIELD_VALUE")
	}
	return nil
}

// checkNotifyLocked: SNS targets must be SNS topics, Slack targets one of the
// account's Slack integrations.
func (st *cwoStore) checkNotifyLocked(rules []any) *cborErr {
	if len(rules) > 10 {
		return cwoInvalid("an alert can have at most 10 notificationRules")
	}
	for _, r := range rules {
		rule, _ := r.(map[string]any)
		target := cborObj(rule, "target")
		arn := cborStr(target, "arn")
		switch cborStr(target, "type") {
		case "sns":
			if !strings.HasPrefix(arn, "arn:aws:sns:") {
				return cwoInvalid("an sns notification target must be an SNS topic ARN")
			}
		case "slack":
			found := false
			for _, in := range st.integrations {
				found = found || (in.arn == arn && in.kind == "SLACK")
			}
			if !found {
				return cwoNotFound("Integration", arn)
			}
		}
		if len(cborObj(target, "metadata")) > cwoMaxItems {
			return cwoInvalid("notification target metadata can have at most 25 entries")
		}
	}
	return nil
}

func (st *cwoStore) alertLocked(spaceID, id string) (*cwoAlert, *cborErr) {
	if _, err := st.spaceLocked(spaceID); err != nil {
		return nil, err
	}
	a := st.alerts[id]
	if a == nil || a.spaceID != spaceID {
		return nil, cwoNotFound("Alert", id)
	}
	return a, nil
}

func (st *cwoStore) alertNameTakenLocked(spaceID, name string) *cborErr {
	for _, a := range st.alerts {
		if a.spaceID == spaceID && a.name == name {
			return cwoConflict("Alert", a.id, "space %s already has an alert named %s", spaceID, name)
		}
	}
	return nil
}

func (s *Server) cwoCreateAlert(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	a, err := st.createAlertLocked(req.in)
	st.mu.Unlock()
	if err != nil {
		return nil, err
	}
	s.cwoEvaluateAlerts([]string{a.id})
	st.mu.Lock()
	defer st.mu.Unlock()
	if a = st.alerts[a.id]; a == nil {
		return nil, cwoNotFound("Alert", cborStr(req.in, "name"))
	}
	return map[string]any{"alertArn": a.arn(), "alert": a.payload()}, nil
}

func (st *cwoStore) createAlertLocked(in map[string]any) (*cwoAlert, *cborErr) {
	if id, err := st.replayLocked("CreateAlert", in); err != nil {
		return nil, err
	} else if a := st.alerts[id]; id != "" && a != nil {
		return a, nil
	}
	spaceID, profileID, name := cborStr(in, "spaceId"), cborStr(in, "profileId"), cborStr(in, "name")
	if _, err := st.profileLocked(spaceID, profileID); err != nil {
		return nil, err
	}
	if err := st.alertNameTakenLocked(spaceID, name); err != nil {
		return nil, err
	}
	rule := cborObj(in, "rule")
	if err := st.checkRuleLocked(rule); err != nil {
		return nil, err
	}
	notifyRules := cborList(in, "notificationRules")
	if err := st.checkNotifyLocked(notifyRules); err != nil {
		return nil, err
	}
	tags, err := cwoTags(in)
	if err != nil {
		return nil, err
	}
	if len(st.alerts) >= cwoMaxAlerts {
		return nil, cwoQuota("an account can have at most %d alerts", cwoMaxAlerts)
	}
	notify, set := cborBool(in, "notificationsEnabled")
	now := st.now()
	a := &cwoAlert{
		id: strings.ReplaceAll(uuid.NewString(), "-", ""), spaceID: spaceID, profileID: profileID, name: name,
		description: cborStr(in, "description"), rule: rule, notify: notify || !set, notifyRules: notifyRules,
		state: "NODATA", transitioned: now, created: now, updated: now, tags: tags,
	}
	st.alerts[a.id] = a
	st.tokens.remember("CreateAlert", cborStr(in, "clientToken"), in, a.id)
	return a, nil
}

func (s *Server) cwoGetAlert(req cborRequest) (map[string]any, *cborErr) {
	s.cwoEvaluateAlerts([]string{cborStr(req.in, "alertId")})
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	a, err := st.alertLocked(cborStr(req.in, "spaceId"), cborStr(req.in, "alertId"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"alert": a.payload()}, nil
}

func (s *Server) cwoUpdateAlert(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	a, err := st.alertLocked(cborStr(req.in, "spaceId"), cborStr(req.in, "alertId"))
	if err != nil {
		return nil, err
	}
	updated := *a
	if p := cborStr(req.in, "profileId"); p != "" {
		if _, err := st.profileLocked(a.spaceID, p); err != nil {
			return nil, err
		}
		updated.profileID = p
	}
	if n := cborStr(req.in, "name"); n != "" && n != a.name {
		if err := st.alertNameTakenLocked(a.spaceID, n); err != nil {
			return nil, err
		}
		updated.name = n
	}
	if d, ok := req.in["description"].(string); ok {
		updated.description = d
	}
	if rule := cborObj(req.in, "rule"); rule != nil {
		if err := st.checkRuleLocked(rule); err != nil {
			return nil, err
		}
		// A new rule is evaluated afresh on the next read.
		updated.rule, updated.evaluated = rule, time.Time{}
	}
	if v, ok := cborBool(req.in, "notificationsEnabled"); ok {
		updated.notify = v
	}
	if _, ok := req.in["notificationRules"]; ok {
		rules := cborList(req.in, "notificationRules")
		if err := st.checkNotifyLocked(rules); err != nil {
			return nil, err
		}
		updated.notifyRules = rules
	}
	updated.updated = st.now()
	st.alerts[a.id] = &updated
	return map[string]any{}, nil
}

func (s *Server) cwoDeleteAlert(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	a, err := st.alertLocked(cborStr(req.in, "spaceId"), cborStr(req.in, "alertId"))
	if err != nil {
		return nil, err
	}
	for gid, g := range st.grants {
		if cborStr(g.principal, "principalType") == "ALERT" && cborStr(g.principal, "principalId") == a.id {
			delete(st.grants, gid)
		}
	}
	delete(st.alerts, a.id)
	return map[string]any{}, nil
}

var cwoStateRank = map[string]int{"CRITICAL": 0, "WARNING": 1, "NODATA": 2, "OK": 3}

func (s *Server) cwoListAlerts(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	spaceID := cborStr(req.in, "spaceId")
	st.mu.Lock()
	_, err := st.spaceLocked(spaceID)
	ids := []string{}
	for id, a := range st.alerts {
		if a.spaceID == spaceID {
			ids = append(ids, id)
		}
	}
	st.mu.Unlock()
	if err != nil {
		return nil, err
	}
	s.cwoEvaluateAlerts(ids)

	f := cborObj(req.in, "filterCriteria")
	names, ids2, states := cborStrings(f, "names"), cborStrings(f, "ids"), cborStrings(f, "stateValue")
	prefix := cborStr(f, "namePrefix")
	notify, notifySet := cborBool(f, "notificationsEnabled")
	st.mu.Lock()
	defer st.mu.Unlock()
	matched := []*cwoAlert{}
	for _, a := range st.alerts {
		switch {
		case a.spaceID != spaceID,
			len(names) > 0 && !cwoHas(names, a.name),
			len(ids2) > 0 && !cwoHas(ids2, a.id),
			len(states) > 0 && !cwoHas(states, a.state),
			prefix != "" && !strings.HasPrefix(a.name, prefix),
			notifySet && a.notify != notify:
			continue
		}
		matched = append(matched, a)
	}
	byState := cborStr(req.in, "sortBy") == "STATE"
	desc := cborStr(req.in, "sortOrder") == "DESC"
	sort.Slice(matched, func(i, j int) bool {
		x, y := matched[i], matched[j]
		if desc {
			x, y = y, x
		}
		if byState && x.state != y.state {
			return cwoStateRank[x.state] < cwoStateRank[y.state]
		}
		if x.name != y.name {
			return x.name < y.name
		}
		return x.id < y.id
	})
	page, next, err := cwoPageOf(req.in, matched, 100)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, len(page))
	for _, a := range page {
		items = append(items, a.summary())
	}
	return map[string]any{"items": items, "nextToken": next}, nil
}

func cwoHas(list []string, v string) bool {
	for _, item := range list {
		if item == v {
			return true
		}
	}
	return false
}

// ---- dashboards ----

type cwoDashboard struct {
	id, spaceID, name, body, description string
	created, updated                     time.Time
	tags                                 map[string]string
}

func (d *cwoDashboard) summary() map[string]any {
	return map[string]any{
		"dashboardId": d.id, "arn": cwoARN("space/"+d.spaceID+"/dashboard", d.id), "name": d.name, "createdBy": cwoCaller,
		"description": d.description, "tags": cwoTagsOut(d.tags), "createdAt": cborEpoch(d.created), "updatedAt": cborEpoch(d.updated),
	}
}

func (d *cwoDashboard) payload() map[string]any {
	out := d.summary()
	out["body"] = d.body
	return out
}

func cwoCheckBody(body string) *cborErr {
	var obj map[string]any
	if json.Unmarshal([]byte(body), &obj) != nil {
		return cwoInvalid("body must be a JSON object")
	}
	return nil
}

func (st *cwoStore) dashboardLocked(spaceID, id string) (*cwoDashboard, *cborErr) {
	if _, err := st.spaceLocked(spaceID); err != nil {
		return nil, err
	}
	d := st.dashboards[id]
	if d == nil || d.spaceID != spaceID {
		return nil, cwoNotFound("OmniDashboard", id)
	}
	return d, nil
}

func (st *cwoStore) dashboardNameTakenLocked(spaceID, name string) *cborErr {
	for _, d := range st.dashboards {
		if d.spaceID == spaceID && d.name == name {
			return cwoConflict("OmniDashboard", d.id, "space %s already has a dashboard named %s", spaceID, name)
		}
	}
	return nil
}

func (s *Server) cwoCreateDashboard(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	if id, err := st.replayLocked("CreateOmniDashboard", req.in); err != nil {
		return nil, err
	} else if d := st.dashboards[id]; id != "" && d != nil {
		return map[string]any{"omniDashboard": d.payload()}, nil
	}
	spaceID, name, body := cborStr(req.in, "spaceId"), cborStr(req.in, "name"), cborStr(req.in, "body")
	if _, err := st.spaceLocked(spaceID); err != nil {
		return nil, err
	}
	if err := cwoCheckBody(body); err != nil {
		return nil, err
	}
	if err := st.dashboardNameTakenLocked(spaceID, name); err != nil {
		return nil, err
	}
	tags, err := cwoTags(req.in)
	if err != nil {
		return nil, err
	}
	if len(st.dashboards) >= cwoMaxDashboards {
		return nil, cwoQuota("an account can have at most %d dashboards", cwoMaxDashboards)
	}
	now := st.now()
	d := &cwoDashboard{id: uuid.NewString(), spaceID: spaceID, name: name, body: body, description: cborStr(req.in, "description"), created: now, updated: now, tags: tags}
	st.dashboards[d.id] = d
	st.tokens.remember("CreateOmniDashboard", cborStr(req.in, "clientToken"), req.in, d.id)
	return map[string]any{"omniDashboard": d.payload()}, nil
}

func (s *Server) cwoGetDashboard(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	d, err := st.dashboardLocked(cborStr(req.in, "spaceId"), cborStr(req.in, "dashboardId"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"omniDashboard": d.payload()}, nil
}

func (s *Server) cwoUpdateDashboard(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	d, err := st.dashboardLocked(cborStr(req.in, "spaceId"), cborStr(req.in, "dashboardId"))
	if err != nil {
		return nil, err
	}
	updated := *d
	if b, ok := req.in["body"].(string); ok {
		if err := cwoCheckBody(b); err != nil {
			return nil, err
		}
		updated.body = b
	}
	if n := cborStr(req.in, "name"); n != "" && n != d.name {
		if err := st.dashboardNameTakenLocked(d.spaceID, n); err != nil {
			return nil, err
		}
		updated.name = n
	}
	if desc, ok := req.in["description"].(string); ok {
		updated.description = desc
	}
	updated.updated = st.now()
	st.dashboards[d.id] = &updated
	return map[string]any{"omniDashboard": updated.payload()}, nil
}

func (s *Server) cwoDeleteDashboard(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	d, err := st.dashboardLocked(cborStr(req.in, "spaceId"), cborStr(req.in, "dashboardId"))
	if err != nil {
		return nil, err
	}
	delete(st.dashboards, d.id)
	return map[string]any{}, nil
}

func (s *Server) cwoListDashboards(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	spaceID, prefix := cborStr(req.in, "spaceId"), cborStr(req.in, "namePrefix")
	if _, err := st.spaceLocked(spaceID); err != nil {
		return nil, err
	}
	matched := []*cwoDashboard{}
	for _, d := range st.dashboards {
		if d.spaceID == spaceID && strings.HasPrefix(d.name, prefix) {
			matched = append(matched, d)
		}
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].name < matched[j].name })
	page, next, err := cwoPageOf(req.in, matched, 100)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, len(page))
	for _, d := range page {
		items = append(items, d.summary())
	}
	return map[string]any{"items": items, "nextToken": next}, nil
}

// ---- SQL views ----

type cwoView struct {
	name, definition, description string
	created, updated              time.Time
}

func (v *cwoView) payload() map[string]any {
	return map[string]any{
		"name": v.name, "type": "USER", "description": v.description, "definition": v.definition,
		"createdAt": cborEpoch(v.created), "updatedAt": cborEpoch(v.updated), "arn": cwoARN("view", v.name),
	}
}

// cwoCheckView requires a definition the query engine runs over a dataset,
// not over another view.
func cwoCheckView(definition string) *cborErr {
	spec, err := cwoParseSQL(definition)
	if err != nil {
		return cwoInvalid("definition: " + err.Error())
	}
	if strings.HasPrefix(spec.dataset, "view.") {
		return cwoInvalid("definition can't select from another view")
	}
	return nil
}

func (s *Server) cwoCreateView(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	name := cborStr(req.in, "name")
	if _, err := st.replayLocked("CreateView", req.in); err != nil {
		return nil, err
	} else if v := st.views[name]; v != nil {
		if _, hit, _ := st.tokens.lookup("CreateView", cborStr(req.in, "clientToken"), req.in); hit {
			return v.payload(), nil
		}
		return nil, cwoConflict("View", name, "view %s already exists", name)
	}
	if err := cwoCheckView(cborStr(req.in, "definition")); err != nil {
		return nil, err
	}
	if len(st.views) >= cwoMaxViews {
		return nil, cwoQuota("an account can have at most %d views", cwoMaxViews)
	}
	now := st.now()
	v := &cwoView{name: name, definition: cborStr(req.in, "definition"), description: cborStr(req.in, "description"), created: now, updated: now}
	st.views[name] = v
	st.tokens.remember("CreateView", cborStr(req.in, "clientToken"), req.in, name)
	return v.payload(), nil
}

func (st *cwoStore) viewLocked(name string) (*cwoView, *cborErr) {
	v := st.views[name]
	if v == nil {
		return nil, cwoNotFound("View", name)
	}
	return v, nil
}

func (s *Server) cwoGetView(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	v, err := st.viewLocked(cborStr(req.in, "name"))
	if err != nil {
		return nil, err
	}
	return v.payload(), nil
}

func (s *Server) cwoUpdateView(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	v, err := st.viewLocked(cborStr(req.in, "name"))
	if err != nil {
		return nil, err
	}
	updated := *v
	if d, ok := req.in["definition"].(string); ok {
		if err := cwoCheckView(d); err != nil {
			return nil, err
		}
		updated.definition = d
	}
	if d, ok := req.in["description"].(string); ok {
		updated.description = d
	}
	updated.updated = st.now()
	st.views[v.name] = &updated
	return updated.payload(), nil
}

func (s *Server) cwoDeleteView(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	v, err := st.viewLocked(cborStr(req.in, "name"))
	if err != nil {
		return nil, err
	}
	delete(st.views, v.name)
	return map[string]any{}, nil
}

func (s *Server) cwoListViews(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	matched := []*cwoView{}
	// Every view here is a USER view; MANAGED ones are AWS-provisioned.
	if cborStr(req.in, "type") != "MANAGED" {
		for _, v := range st.views {
			matched = append(matched, v)
		}
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].name < matched[j].name })
	page, next, err := cwoPageOf(req.in, matched, 100)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, len(page))
	for _, v := range page {
		items = append(items, v.payload())
	}
	return map[string]any{"items": items, "nextToken": next}, nil
}

// ---- integrations ----

type cwoIntegration struct {
	id, arn, kind, name, status, auth, credArn, roleArn, authURL string
	attrs                                                        map[string]any
	ready                                                        time.Time // PENDING becomes ACTIVE at ready
	created, updated                                             time.Time
}

func (in *cwoIntegration) payload(now time.Time) map[string]any {
	status := in.status
	if status == "PENDING" && !now.Before(in.ready) {
		status = "ACTIVE"
	}
	out := map[string]any{
		"integrationId": in.id, "integrationArn": in.arn, "integrationType": in.kind, "name": in.name, "status": status,
		"authType": in.auth, "integrationAttributes": in.attrs, "createdAt": cborEpoch(in.created), "updatedAt": cborEpoch(in.updated), "scope": "ACCOUNT",
	}
	for k, v := range map[string]string{"credentialArn": in.credArn, "roleArn": in.roleArn, "authorizationUrl": in.authURL} {
		if v != "" {
			out[k] = v
		}
	}
	return out
}

// applyCredential sets authentication from a credential union. Only the
// fact a credential exists is kept: its values are never stored or returned.
func (in *cwoIntegration) applyCredential(cred map[string]any) *cborErr {
	if len(cred) > 1 {
		return cwoInvalid("credential must set exactly one member")
	}
	switch {
	case cred["apiKeyCredential"] != nil:
		in.auth, in.status = "API_KEY", "ACTIVE"
	case cred["oauthCodeCredential"] != nil, cred["oauthClientCredential"] != nil:
		in.auth, in.status, in.authURL = "OAUTH2", "ACTIVE", ""
	default:
		return nil
	}
	in.credArn = "arn:aws:secretsmanager:" + cwoRegion + ":" + cwoAccount + ":secret:cloudwatch-omni/" + in.id + "-" + cborRandomID(6)
	return nil
}

func (st *cwoStore) integrationLocked(ident map[string]any) (*cwoIntegration, *cborErr) {
	kind, value, err := cborUnion(map[string]any{"identifier": ident}, "identifier", cwoInvalid)
	if err != nil {
		return nil, err
	}
	for _, in := range st.integrations {
		if (kind == "integrationId" && in.id == value) || (kind == "integrationArn" && in.arn == value) || (kind == "integrationName" && in.name == value) {
			return in, nil
		}
	}
	return nil, cwoNotFound("Integration", value)
}

func cwoAttrs(in map[string]any) (map[string]any, *cborErr) {
	attrs := cborObj(in, "integrationAttributes")
	if len(attrs) > cwoMaxItems {
		return nil, cwoInvalid("integrationAttributes can have at most 25 entries")
	}
	if attrs == nil {
		attrs = map[string]any{}
	}
	return attrs, nil
}

func (s *Server) cwoCreateIntegration(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	now := st.now()
	if id, err := st.replayLocked("CreateIntegration", req.in); err != nil {
		return nil, err
	} else if in := st.integrations[id]; id != "" && in != nil {
		return map[string]any{"integration": in.payload(now)}, nil
	}
	kind, name, role := cborStr(req.in, "integrationType"), cborStr(req.in, "name"), cborStr(req.in, "roleArn")
	for _, other := range st.integrations {
		if other.name == name {
			return nil, cwoConflict("Integration", other.id, "an integration named %s already exists", name)
		}
	}
	attrs, err := cwoAttrs(req.in)
	if err != nil {
		return nil, err
	}
	if len(st.integrations) >= cwoMaxIntegrations {
		return nil, cwoQuota("an account can have at most %d integrations", cwoMaxIntegrations)
	}
	id := "int-" + cborRandomID(16)
	in := &cwoIntegration{id: id, arn: cwoARN("integration", id), kind: kind, name: name, roleArn: role, auth: "NONE", attrs: attrs, created: now, updated: now}
	switch kind {
	case "AWS_CONFIG_SLREC", "AWS_INTEGRATION":
		// AWS integrations assume a role and finish setting up asynchronously.
		if role == "" {
			return nil, cwoInvalid("roleArn is required for " + kind + " integrations")
		}
		in.status, in.ready = "PENDING", now.Add(st.step)
	case "SLACK":
		// Slack waits for the user's OAuth consent unless a code comes along.
		in.auth, in.status, in.authURL = "OAUTH2", "PENDING_OAUTH", "https://slack.com/oauth/v2/authorize?client_id=stackyard&state="+id
	case "EXTERNAL_AGENT":
		if req.in["credential"] == nil {
			return nil, cwoInvalid("credential is required for EXTERNAL_AGENT integrations")
		}
	}
	if err := in.applyCredential(cborObj(req.in, "credential")); err != nil {
		return nil, err
	}
	st.integrations[id] = in
	st.tokens.remember("CreateIntegration", cborStr(req.in, "clientToken"), req.in, id)
	return map[string]any{"integration": in.payload(now)}, nil
}

func (s *Server) cwoGetIntegration(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	in, err := st.integrationLocked(cborObj(req.in, "identifier"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"integration": in.payload(st.now())}, nil
}

func (s *Server) cwoUpdateIntegration(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	in, err := st.integrationLocked(cborObj(req.in, "identifier"))
	if err != nil {
		return nil, err
	}
	updated := *in
	if _, ok := req.in["integrationAttributes"]; ok {
		if updated.attrs, err = cwoAttrs(req.in); err != nil {
			return nil, err
		}
	}
	if r, ok := req.in["roleArn"].(string); ok {
		updated.roleArn = r
	}
	if err := updated.applyCredential(cborObj(req.in, "credential")); err != nil {
		return nil, err
	}
	updated.updated = st.now()
	st.integrations[in.id] = &updated
	return map[string]any{"integration": updated.payload(st.now())}, nil
}

func (s *Server) cwoDeleteIntegration(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	in, err := st.integrationLocked(cborObj(req.in, "identifier"))
	if err != nil {
		return nil, err
	}
	for _, a := range st.alerts {
		for _, r := range a.notifyRules {
			if rule, _ := r.(map[string]any); cborStr(cborObj(rule, "target"), "arn") == in.arn {
				return nil, cwoConflict("Integration", in.id, "alert %s notifies through integration %s", a.id, in.id)
			}
		}
	}
	delete(st.integrations, in.id)
	return map[string]any{}, nil
}

func (s *Server) cwoListIntegrations(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	now := st.now()
	kind, status, name := cborStr(req.in, "integrationType"), cborStr(req.in, "status"), cborStr(req.in, "name")
	matched := []map[string]any{}
	for _, in := range st.integrations {
		p := in.payload(now)
		if (kind != "" && in.kind != kind) || (status != "" && p["status"] != status) || (name != "" && in.name != name) {
			continue
		}
		matched = append(matched, p)
	}
	sort.Slice(matched, func(i, j int) bool { return cborStr(matched[i], "name") < cborStr(matched[j], "name") })
	page, next, err := cwoPageOf(req.in, matched, 100)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, len(page))
	for _, p := range page {
		items = append(items, p)
	}
	return map[string]any{"items": items, "nextToken": next}, nil
}

// ---- intelligence configuration ----

type cwoIntel struct {
	kmsKey           string
	created, updated time.Time
}

func (st *cwoStore) intelLocked() *cwoIntel {
	if st.intel == nil {
		now := st.now()
		st.intel = &cwoIntel{created: now, updated: now}
	}
	return st.intel
}

func (c *cwoIntel) payload() map[string]any {
	out := map[string]any{"accountId": cwoAccount, "createdAt": cborEpoch(c.created), "updatedAt": cborEpoch(c.updated)}
	if c.kmsKey != "" {
		out["kmsKeyArn"] = c.kmsKey
	}
	return out
}

func (s *Server) cwoGetIntelligence(cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.intelLocked().payload(), nil
}

func (s *Server) cwoPutIntelligence(req cborRequest) (map[string]any, *cborErr) {
	key := cborStr(req.in, "kmsKeyArn")
	remove, _ := cborBool(req.in, "removeKmsKey")
	if remove && key != "" {
		return nil, cwoInvalid("kmsKeyArn and removeKmsKey can't be used together")
	}
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, err := st.replayLocked("PutIntelligenceConfiguration", req.in); err != nil {
		return nil, err
	}
	cur := *st.intelLocked()
	switch {
	case remove:
		cur.kmsKey = ""
	case key != "":
		cur.kmsKey = key
	}
	cur.updated = st.now()
	st.intel = &cur
	st.tokens.remember("PutIntelligenceConfiguration", cborStr(req.in, "clientToken"), req.in, cwoAccount)
	return cur.payload(), nil
}
