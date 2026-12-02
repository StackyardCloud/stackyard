package server

import (
	"encoding/json"
	"regexp"
	"strings"
	"time"
)

// Billing views: the organization's PRIMARY view always exists; CUSTOM views
// are built from up to 10 source views and an optional data filter. A new or
// redefined view reports CREATING/UPDATING for a moment, then HEALTHY; a view
// whose source was force-deleted (or is itself unhealthy) is UNHEALTHY and
// can't be used as a source.

const billPendingFor = time.Second

var (
	billPrimaryCreated = time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	billAccountRe      = regexp.MustCompile(`^[0-9]{12}$`)
)

type billView struct {
	arn, name, description, typ string
	sources                     []string       // never mutated in place
	filter                      map[string]any // conformed dataFilterExpression; never mutated
	created, updated            time.Time
	defUpdated                  time.Time // view definition (sources, filter) last changed
	pending                     string    // CREATING or UPDATING until pendingUntil
	pendingUntil                time.Time
	tags                        map[string]string
}

func billViewARN(id string) string { return "arn:aws:billing::" + billAccount + ":billingview/" + id }

type billHealthResult struct {
	code    string
	reasons []string
}

// health reports v's status code and reasons; callers hold st.mu.
func (st *billStore) health(v *billView, now time.Time) (string, []string) {
	r := st.healthOf(v, now, 0, map[string]billHealthResult{})
	return r.code, r.reasons
}

// healthOf walks v's sources once each (memo), so shared sources in a deep
// graph cost one visit.
func (st *billStore) healthOf(v *billView, now time.Time, depth int, memo map[string]billHealthResult) billHealthResult {
	if r, ok := memo[v.arn]; ok {
		return r
	}
	r := billHealthResult{code: "HEALTHY", reasons: []string{}}
	if v.pending != "" && now.Before(v.pendingUntil) {
		r.code = v.pending
	}
	for _, arn := range v.sources {
		src := st.views[arn]
		switch {
		case src == nil:
			r = billHealthResult{"UNHEALTHY", []string{"SOURCE_VIEW_NOT_FOUND"}}
		case depth >= 10:
			r = billHealthResult{"UNHEALTHY", []string{"SOURCE_VIEW_DEPTH_EXCEEDED"}}
		default:
			switch st.healthOf(src, now, depth+1, memo).code {
			case "UNHEALTHY":
				r = billHealthResult{"UNHEALTHY", []string{"SOURCE_VIEW_UNHEALTHY"}}
			case "CREATING", "UPDATING":
				if r.code == "HEALTHY" {
					r = billHealthResult{"UPDATING", []string{"SOURCE_VIEW_UPDATING"}}
				}
			}
		}
		if r.code == "UNHEALTHY" {
			break
		}
	}
	memo[v.arn] = r
	return r
}

func (st *billStore) healthView(v *billView, now time.Time) map[string]any {
	code, reasons := st.health(v, now)
	return map[string]any{"statusCode": code, "statusReasons": c9AnyStrings(reasons)}
}

// derivedCount counts views that use v as a source; callers hold st.mu.
func (st *billStore) derivedCount(arn string) int {
	n := 0
	for _, o := range st.views {
		for _, s := range o.sources {
			if s == arn {
				n++
				break
			}
		}
	}
	return n
}

func (st *billStore) element(v *billView, now time.Time) map[string]any {
	out := map[string]any{
		"arn": v.arn, "name": v.name, "description": v.description, "billingViewType": v.typ,
		"ownerAccountId": billAccount, "sourceAccountId": billAccount,
		"createdAt": c9Epoch(v.created), "updatedAt": c9Epoch(v.updated), "viewDefinitionLastUpdatedAt": c9Epoch(v.defUpdated),
		"derivedViewCount": st.derivedCount(v.arn), "sourceViewCount": len(v.sources), "healthStatus": st.healthView(v, now),
	}
	if v.filter != nil {
		out["dataFilterExpression"] = deepCopyAny(v.filter)
	}
	return out
}

// deepCopyAny copies a decoded JSON value so output never shares stored maps.
func deepCopyAny(v any) any {
	raw, _ := json.Marshal(v)
	var out any
	_ = json.Unmarshal(raw, &out)
	return out
}

// billFilter checks a dataFilterExpression and returns a private copy.
func billFilter(in map[string]any) (map[string]any, *c9Err) {
	expr := c9Map(in, "dataFilterExpression")
	if expr == nil {
		return nil, nil
	}
	if dims := c9Map(expr, "dimensions"); dims != nil {
		for _, a := range c9Strings(dims, "values") {
			if !billAccountRe.MatchString(a) {
				return nil, billInvalid("LINKED_ACCOUNT values must be 12-digit account IDs; %q isn't.", a)
			}
		}
	}
	if tr := c9Map(expr, "timeRange"); tr != nil {
		begin, okB, err := c9Time(tr, "beginDateInclusive")
		if err != nil {
			return nil, err
		}
		end, okE, err := c9Time(tr, "endDateInclusive")
		if err != nil {
			return nil, err
		}
		if okB && okE && end.Before(begin) {
			return nil, billInvalid("timeRange endDateInclusive must not be before beginDateInclusive.")
		}
	}
	out, _ := deepCopyAny(expr).(map[string]any)
	return out, nil
}

// checkSources resolves source views for self (empty for a new view);
// callers hold st.mu.
func (st *billStore) checkSources(self string, sources []string, now time.Time) *c9Err {
	for _, arn := range sources {
		src := st.views[arn]
		if src == nil {
			return billNotFound("Source view %s doesn't exist.", arn)
		}
		if arn == self || (self != "" && st.reaches(arn, self)) {
			return billInvalid("Source view %s would create a cyclic dependency.", arn)
		}
		if code, _ := st.health(src, now); code == "UNHEALTHY" {
			return billHealth("Source view %s is unhealthy.", arn)
		}
	}
	return nil
}

// reaches reports whether target is from's source, directly or not; callers hold st.mu.
func (st *billStore) reaches(from, target string) bool {
	seen := map[string]bool{}
	todo := []string{from}
	for len(todo) > 0 {
		cur := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		if cur == target {
			return true
		}
		if seen[cur] || st.views[cur] == nil {
			continue
		}
		seen[cur] = true
		todo = append(todo, st.views[cur].sources...)
	}
	return false
}

func (s *Server) billCreateView(req c9Request) (map[string]any, *c9Err) {
	in := req.in
	filter, err := billFilter(in)
	if err != nil {
		return nil, err
	}
	tags, err := billRetag(nil, c9List(in, "resourceTags"), nil)
	if err != nil {
		return nil, err
	}
	sources := invcDedupe(c9Strings(in, "sourceViews"))
	token := c9Str(in, "clientToken")
	st := s.billing
	st.mu.Lock()
	defer st.mu.Unlock()
	if prev, ok := st.tokens["CreateBillingView#"+token]; ok && token != "" {
		return prev, nil
	}
	now := time.Now().UTC()
	if len(st.views)-1 >= billMaxViews {
		return nil, billQuota("The account already has %d custom billing views.", billMaxViews)
	}
	if err := st.checkSources("", sources, now); err != nil {
		return nil, err
	}
	v := &billView{
		arn: billViewARN("custom-" + billNewID(8)), name: c9Str(in, "name"), description: c9Str(in, "description"), typ: "CUSTOM",
		sources: sources, filter: filter, created: now, updated: now, defUpdated: now,
		pending: "CREATING", pendingUntil: now.Add(billPendingFor), tags: tags,
	}
	st.views[v.arn] = v
	out := map[string]any{"arn": v.arn, "createdAt": c9Epoch(now)}
	if token != "" {
		st.remember("CreateBillingView#"+token, out)
	}
	return out, nil
}

// custom returns the custom view at arn; callers hold st.mu.
func (st *billStore) custom(arn string) (*billView, *c9Err) {
	v := st.views[arn]
	if v == nil {
		return nil, billNotFound("Billing view %s doesn't exist.", arn)
	}
	if v.typ != "CUSTOM" {
		return nil, billInvalid("Billing view %s is a %s view and can't be changed.", arn, v.typ)
	}
	return v, nil
}

func (s *Server) billUpdateView(req c9Request) (map[string]any, *c9Err) {
	in := req.in
	filter, err := billFilter(in)
	if err != nil {
		return nil, err
	}
	st := s.billing
	st.mu.Lock()
	defer st.mu.Unlock()
	v, err := st.custom(c9Str(in, "arn"))
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	if n, ok := in["name"].(string); ok {
		v.name = n
	}
	if d, ok := in["description"].(string); ok {
		v.description = d
	}
	if filter != nil {
		v.filter, v.defUpdated = filter, now
		v.pending, v.pendingUntil = "UPDATING", now.Add(billPendingFor)
	}
	v.updated = now
	return map[string]any{"arn": v.arn, "updatedAt": c9Epoch(now)}, nil
}

func (s *Server) billDeleteView(req c9Request) (map[string]any, *c9Err) {
	arn := c9Str(req.in, "arn")
	force, _ := c9Bool(req.in, "force")
	st := s.billing
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, err := st.custom(arn); err != nil {
		return nil, err
	}
	if n := st.derivedCount(arn); n > 0 && !force {
		return nil, billConflict("Billing view %s is a source of %d other views; set force to delete it anyway.", arn, n)
	}
	delete(st.views, arn)
	return map[string]any{"arn": arn}, nil
}

func (s *Server) billGetView(req c9Request) (map[string]any, *c9Err) {
	arn := c9Str(req.in, "arn")
	st := s.billing
	st.mu.Lock()
	defer st.mu.Unlock()
	v := st.views[arn]
	if v == nil {
		return nil, billNotFound("Billing view %s doesn't exist.", arn)
	}
	return map[string]any{"billingView": st.element(v, time.Now().UTC())}, nil
}

func (s *Server) billAssociateSourceViews(req c9Request) (map[string]any, *c9Err) {
	return s.billResource(req, true)
}

func (s *Server) billDisassociateSourceViews(req c9Request) (map[string]any, *c9Err) {
	return s.billResource(req, false)
}

// billResource adds or removes source views; the result keeps 1 to 10.
func (s *Server) billResource(req c9Request, add bool) (map[string]any, *c9Err) {
	in := req.in
	change := invcDedupe(c9Strings(in, "sourceViews"))
	st := s.billing
	st.mu.Lock()
	defer st.mu.Unlock()
	v, err := st.custom(c9Str(in, "arn"))
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	cur := invcSet(v.sources)
	var next []string
	if add {
		if err := st.checkSources(v.arn, change, now); err != nil {
			return nil, err
		}
		next = invcDedupe(append(append([]string(nil), v.sources...), change...))
	} else {
		drop := invcSet(change)
		for _, a := range change {
			if !cur[a] {
				return nil, billNotFound("Billing view %s isn't a source of %s.", a, v.arn)
			}
		}
		for _, a := range v.sources {
			if !drop[a] {
				next = append(next, a)
			}
		}
	}
	switch {
	case len(next) > 10:
		return nil, billQuota("A billing view can have at most 10 source views.")
	case len(next) == 0:
		return nil, billInvalid("A billing view must keep at least one source view.")
	}
	v.sources, v.updated, v.defUpdated = next, now, now
	v.pending, v.pendingUntil = "UPDATING", now.Add(billPendingFor)
	return map[string]any{"arn": v.arn}, nil
}

func (s *Server) billListSourceViews(req c9Request) (map[string]any, *c9Err) {
	arn := c9Str(req.in, "arn")
	st := s.billing
	st.mu.Lock()
	defer st.mu.Unlock()
	v := st.views[arn]
	if v == nil {
		return nil, billNotFound("Billing view %s doesn't exist.", arn)
	}
	start, end, next, err := billPage(req.in, len(v.sources), 100)
	if err != nil {
		return nil, err
	}
	return map[string]any{"sourceViews": c9AnyStrings(v.sources[start:end]), "nextToken": next}, nil
}

func (s *Server) billListViews(req c9Request) (map[string]any, *c9Err) {
	in := req.in
	var activeBefore, activeAfter time.Time
	if tr := c9Map(in, "activeTimeRange"); tr != nil {
		var err *c9Err
		if activeAfter, _, err = c9Time(tr, "activeAfterInclusive"); err != nil {
			return nil, err
		}
		if activeBefore, _, err = c9Time(tr, "activeBeforeInclusive"); err != nil {
			return nil, err
		}
		if activeBefore.Before(activeAfter) {
			return nil, billInvalid("activeBeforeInclusive must not be before activeAfterInclusive.")
		}
	}
	arns, types := invcSet(c9Strings(in, "arns")), invcSet(c9Strings(in, "billingViewTypes"))
	prefix := ""
	for _, n := range c9List(in, "names") {
		nm, _ := n.(map[string]any)
		prefix = c9Str(nm, "searchValue")
	}
	owner, source := c9Str(in, "ownerAccountId"), c9Str(in, "sourceAccountId")
	st := s.billing
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now().UTC()
	var items []any
	for _, arn := range billSortedKeys(st.views) {
		v := st.views[arn]
		switch {
		case len(arns) > 0 && !arns[arn],
			len(types) > 0 && !types[v.typ],
			!strings.HasPrefix(v.name, prefix),
			owner != "" && owner != billAccount,
			source != "" && source != billAccount,
			!activeBefore.IsZero() && v.created.After(activeBefore):
			continue
		}
		items = append(items, map[string]any{
			"arn": v.arn, "name": v.name, "description": v.description, "ownerAccountId": billAccount,
			"sourceAccountId": billAccount, "billingViewType": v.typ, "healthStatus": st.healthView(v, now),
		})
	}
	start, end, next, err := billPage(in, len(items), 100)
	if err != nil {
		return nil, err
	}
	return map[string]any{"billingViews": append([]any{}, items[start:end]...), "nextToken": next}, nil
}

// billListSegments reports the view's billable segment over the requested
// range, clipped to the months the view has existed.
func (s *Server) billListSegments(req c9Request) (map[string]any, *c9Err) {
	in := req.in
	arn := c9Str(in, "arn")
	if arn == "" {
		arn = billViewARN("primary")
	}
	tr := c9Map(in, "timeRange")
	begin, _, err := c9Time(tr, "beginDateInclusive")
	if err != nil {
		return nil, err
	}
	end, hasEnd, err := c9Time(tr, "endDateExclusive")
	if err != nil {
		return nil, err
	}
	st := s.billing
	st.mu.Lock()
	defer st.mu.Unlock()
	v := st.views[arn]
	if v == nil {
		return nil, billNotFound("Billing view %s doesn't exist.", arn)
	}
	now := time.Now().UTC()
	if code, _ := st.health(v, now); code == "UNHEALTHY" {
		return nil, billHealth("Billing view %s is unhealthy.", arn)
	}
	if from := billMonthStart(v.created); begin.Before(from) {
		begin = from
	}
	if !hasEnd {
		end = billMonthStart(now).AddDate(0, 1, 0)
	}
	items := []any{}
	if end.After(begin) {
		items = append(items, map[string]any{
			"domain": "BILLABLE", "managementAccountId": billAccount,
			"timeRange": map[string]any{"beginDateInclusive": c9Epoch(begin), "endDateExclusive": c9Epoch(end)},
		})
	}
	start, stop, next, perr := billPage(in, len(items), 100)
	if perr != nil {
		return nil, perr
	}
	return map[string]any{"items": items[start:stop], "nextToken": next}, nil
}

// billGetResourcePolicy returns the policy a view is shared under: the
// owning account only, since views aren't shared across accounts here.
func (s *Server) billGetResourcePolicy(req c9Request) (map[string]any, *c9Err) {
	arn := c9Str(req.in, "resourceArn")
	st := s.billing
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.views[arn] == nil {
		return nil, billNotFound("Resource %s doesn't exist.", arn)
	}
	policy, _ := json.Marshal(map[string]any{
		"Version": "2012-10-17",
		"Statement": []any{map[string]any{
			"Sid": "OwnerAccess", "Effect": "Allow",
			"Principal": map[string]any{"AWS": "arn:aws:iam::" + billAccount + ":root"},
			"Action":    []any{"billing:GetBillingView", "billing:ListSourceViewsForBillingView", "billing:GetBillingViewData"},
			"Resource":  arn,
		}},
	})
	return map[string]any{"resourceArn": arn, "policy": string(policy)}, nil
}

// viewExists reports whether a billing view exists. It takes the Billing
// lock; Cost and Usage Reports calls it before taking its own.
func (st *billStore) viewExists(arn string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.views[arn] != nil
}
