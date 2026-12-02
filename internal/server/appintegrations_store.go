package server

import (
	"sync"
	"time"

	"github.com/google/uuid"
)

// AppIntegrations state: applications (unique namespace), data integrations
// (unique name) with their associations, whose executions run IN_PROGRESS ->
// COMPLETED, and event integrations bound to an EventBridge bus that the
// router checks in the EventBridge store. Application and event integration
// associations are made by Amazon Connect, which has no such flow here, so
// their lists are empty for existing resources.

const (
	apintMaxResources    = 200 // per resource kind
	apintMaxAssociations = 50  // per data integration
	apintMaxTokens       = 1000
	apintRunTime         = 500 * time.Millisecond
)

type apintResource struct {
	id, arn, name string
	doc           map[string]any // the model-conformed settings
	tags          map[string]string
	created       time.Time
	modified      time.Time
	size          int // encoded bytes of doc, counted in apintStore.bytes
}

type apintAssociation struct {
	id, arn  string
	doc      map[string]any
	runStart time.Time
	size     int
}

type apintStore struct {
	mu           sync.Mutex
	apps         map[string]*apintResource // by id
	data         map[string]*apintResource // by id
	events       map[string]*apintResource // by name
	associations map[string]map[string]*apintAssociation
	tokens       map[string]string // kind|ClientToken -> id
	bytes        int
}

// resizeLocked accounts for a document of old bytes becoming one of size
// bytes, or refuses it.
func (st *apintStore) resizeLocked(old int, doc map[string]any) (int, *ccmpErr) {
	size := ccmpJSONSize(doc)
	if err := ccmpBudget(apintAPI, st.bytes, old, size); err != nil {
		return 0, err
	}
	st.bytes += size - old
	return size, nil
}

// setDocLocked replaces a resource's settings within the size budget.
func (st *apintStore) setDocLocked(r *apintResource, doc map[string]any) *ccmpErr {
	size, err := st.resizeLocked(r.size, doc)
	if err != nil {
		return err
	}
	r.doc, r.size, r.modified = doc, size, time.Now().UTC()
	return nil
}

func newAppIntegrationsStore() *apintStore {
	return &apintStore{apps: map[string]*apintResource{}, data: map[string]*apintResource{},
		events: map[string]*apintResource{}, associations: map[string]map[string]*apintAssociation{}, tokens: map[string]string{}}
}

func apintArn(kind, id string) string {
	return "arn:aws:app-integrations:" + ccmpRegion + ":" + ccmpAccount + ":" + kind + "/" + id
}

// findLocked resolves an id, name or ARN in one resource map.
func apintFindLocked(m map[string]*apintResource, ident string) *apintResource {
	if r := m[ident]; r != nil {
		return r
	}
	for _, r := range m {
		if r.arn == ident || r.name == ident {
			return r
		}
	}
	return nil
}

// tokenLocked returns the id an idempotency token already created.
func (st *apintStore) tokenLocked(kind string, in map[string]any) string {
	if tok := ccmpStr(in, "ClientToken"); tok != "" {
		return st.tokens[kind+"|"+tok]
	}
	return ""
}

func (st *apintStore) rememberLocked(kind string, in map[string]any, id string) {
	if tok := ccmpStr(in, "ClientToken"); tok != "" && len(st.tokens) < apintMaxTokens {
		st.tokens[kind+"|"+tok] = id
	}
}

// settings copies conformed input without the members that are not settings.
func apintSettings(in map[string]any, drop ...string) map[string]any {
	doc := ccmpCopyMap(in)
	for _, k := range append(drop, "ClientToken", "Tags") {
		delete(doc, k)
	}
	return doc
}

func apintNewResource(kind, name string, in map[string]any, doc map[string]any) (*apintResource, *ccmpErr) {
	tags, err := ccmpTagsFrom(apintAPI, ccmpMap(in, "Tags"))
	if err != nil {
		return nil, err
	}
	id := uuid.NewString()
	now := time.Now().UTC()
	arnID := id
	if kind == "event-integration" {
		arnID = name
	}
	return &apintResource{id: id, arn: apintArn(kind, arnID), name: name, doc: doc, tags: tags, created: now, modified: now}, nil
}

// ---- applications ----

func (st *apintStore) createApplication(in map[string]any) (map[string]any, *ccmpErr) {
	if ccmpMap(ccmpMap(in, "ApplicationSourceConfig"), "ExternalUrlConfig") == nil {
		return nil, apintInvalid("ApplicationSourceConfig.ExternalUrlConfig is required")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if id := st.tokenLocked("app", in); id != "" && st.apps[id] != nil {
		return map[string]any{"Arn": st.apps[id].arn, "Id": id}, nil
	}
	for _, a := range st.apps {
		if ccmpStr(a.doc, "Namespace") == ccmpStr(in, "Namespace") {
			return nil, apintDuplicate("an application with namespace %s already exists", ccmpStr(in, "Namespace"))
		}
	}
	if len(st.apps) >= apintMaxResources {
		return nil, apintQuota("at most %d applications", apintMaxResources)
	}
	app, err := apintNewResource("application", ccmpStr(in, "Name"), in, apintSettings(in))
	if err == nil {
		app.size, err = st.resizeLocked(0, app.doc)
	}
	if err != nil {
		return nil, err
	}
	st.apps[app.id] = app
	st.rememberLocked("app", in, app.id)
	return map[string]any{"Arn": app.arn, "Id": app.id}, nil
}

func (st *apintStore) appLocked(in map[string]any) (*apintResource, *ccmpErr) {
	ident := ccmpStr(in, "Arn")
	if ident == "" {
		ident = ccmpStr(in, "ApplicationId")
	}
	a := st.apps[ident]
	if a == nil {
		for _, cand := range st.apps {
			if cand.arn == ident {
				a = cand
			}
		}
	}
	if a == nil {
		return nil, apintNotFound("application %s not found", ident)
	}
	return a, nil
}

func (st *apintStore) getApplication(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	a, err := st.appLocked(in)
	if err != nil {
		return nil, err
	}
	out := ccmpCopyMap(a.doc)
	out["Arn"], out["Id"], out["Tags"] = a.arn, a.id, ccmpTagsOut(a.tags)
	out["CreatedTime"], out["LastModifiedTime"], out["LastModifiedRegion"] = ccmpTime(a.created), ccmpTime(a.modified), ccmpRegion
	return out, nil
}

func (st *apintStore) updateApplication(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	a, err := st.appLocked(in)
	if err != nil {
		return nil, err
	}
	doc := ccmpCopyMap(a.doc)
	for k, v := range apintSettings(in, "Arn") {
		doc[k] = v
	}
	if err := st.setDocLocked(a, doc); err != nil {
		return nil, err
	}
	if n := ccmpStr(in, "Name"); n != "" {
		a.name = n
	}
	return map[string]any{}, nil
}

func (st *apintStore) deleteApplication(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	a, err := st.appLocked(in)
	if err != nil {
		return nil, err
	}
	st.bytes -= a.size
	delete(st.apps, a.id)
	return map[string]any{}, nil
}

func (st *apintStore) listApplications(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	want := ccmpStr(in, "ApplicationType")
	var match []*apintResource
	for _, id := range ccmpSortedKeys(st.apps) {
		a := st.apps[id]
		typ := ccmpStr(a.doc, "ApplicationType")
		if typ == "" {
			typ = "STANDARD"
		}
		if want == "" || typ == want {
			match = append(match, a)
		}
	}
	start, end, next, err := ccmpPage(apintAPI, ccmpStr(in, "NextToken"), ccmpInt(in, "MaxResults", 50), len(match))
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, end-start)
	for _, a := range match[start:end] {
		items = append(items, map[string]any{
			"Arn": a.arn, "Id": a.id, "Name": a.name, "Namespace": a.doc["Namespace"],
			"CreatedTime": ccmpTime(a.created), "LastModifiedTime": ccmpTime(a.modified), "LastModifiedRegion": ccmpRegion,
			"IsService": a.doc["IsService"] == true, "ApplicationType": a.doc["ApplicationType"],
		})
	}
	return apintPageOut("Applications", items, next), nil
}

func apintPageOut(key string, items []any, next string) map[string]any {
	out := map[string]any{key: items}
	if next != "" {
		out["NextToken"] = next
	}
	return out
}

// listApplicationAssociations: associations come from Amazon Connect.
func (st *apintStore) listApplicationAssociations(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, err := st.appLocked(in); err != nil {
		return nil, err
	}
	return map[string]any{"ApplicationAssociations": []any{}}, nil
}

// ---- data integrations ----

func (st *apintStore) createDataIntegration(in map[string]any) (map[string]any, *ccmpErr) {
	if f := ccmpMap(in, "FileConfiguration"); f != nil && len(ccmpList(f, "Folders")) == 0 {
		return nil, apintInvalid("FileConfiguration.Folders must name at least one folder")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if id := st.tokenLocked("data", in); id != "" && st.data[id] != nil {
		return st.dataOutLocked(st.data[id]), nil
	}
	if apintFindLocked(st.data, ccmpStr(in, "Name")) != nil {
		return nil, apintDuplicate("a data integration named %s already exists", ccmpStr(in, "Name"))
	}
	if len(st.data) >= apintMaxResources {
		return nil, apintQuota("at most %d data integrations", apintMaxResources)
	}
	doc := apintSettings(in, "ScheduleConfig")
	if sc := ccmpMap(in, "ScheduleConfig"); sc != nil {
		doc["ScheduleConfiguration"] = ccmpCopyMap(sc)
	}
	di, err := apintNewResource("data-integration", ccmpStr(in, "Name"), in, doc)
	if err == nil {
		di.size, err = st.resizeLocked(0, di.doc)
	}
	if err != nil {
		return nil, err
	}
	st.data[di.id] = di
	st.rememberLocked("data", in, di.id)
	out := st.dataOutLocked(di)
	out["ClientToken"] = in["ClientToken"]
	return out, nil
}

func (st *apintStore) dataOutLocked(di *apintResource) map[string]any {
	out := ccmpCopyMap(di.doc)
	out["Arn"], out["Id"], out["Name"], out["Tags"] = di.arn, di.id, di.name, ccmpTagsOut(di.tags)
	return out
}

func (st *apintStore) dataLocked(in map[string]any) (*apintResource, *ccmpErr) {
	ident := ccmpStr(in, "Identifier")
	if ident == "" {
		ident = ccmpStr(in, "DataIntegrationIdentifier")
	}
	di := apintFindLocked(st.data, ident)
	if di == nil {
		return nil, apintNotFound("data integration %s not found", ident)
	}
	return di, nil
}

func (st *apintStore) getDataIntegration(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	di, err := st.dataLocked(in)
	if err != nil {
		return nil, err
	}
	return st.dataOutLocked(di), nil
}

func (st *apintStore) updateDataIntegration(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	di, err := st.dataLocked(in)
	if err != nil {
		return nil, err
	}
	if n := ccmpStr(in, "Name"); n != "" && n != di.name {
		if apintFindLocked(st.data, n) != nil {
			return nil, apintDuplicate("a data integration named %s already exists", n)
		}
		di.name = n
	}
	if d, ok := in["Description"]; ok {
		doc := ccmpCopyMap(di.doc)
		doc["Description"] = d
		if err := st.setDocLocked(di, doc); err != nil {
			return nil, err
		}
	}
	di.modified = time.Now().UTC()
	return map[string]any{}, nil
}

func (st *apintStore) deleteDataIntegration(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	di, err := st.dataLocked(in)
	if err != nil {
		return nil, err
	}
	if len(st.associations[di.id]) > 0 {
		return nil, apintInvalid("data integration %s still has associations", di.name)
	}
	st.bytes -= di.size
	delete(st.data, di.id)
	delete(st.associations, di.id)
	return map[string]any{}, nil
}

func (st *apintStore) listDataIntegrations(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	ids := ccmpSortedKeys(st.data)
	start, end, next, err := ccmpPage(apintAPI, ccmpStr(in, "NextToken"), ccmpInt(in, "MaxResults", 50), len(ids))
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, end-start)
	for _, id := range ids[start:end] {
		di := st.data[id]
		items = append(items, map[string]any{"Arn": di.arn, "Name": di.name, "SourceURI": di.doc["SourceURI"]})
	}
	return apintPageOut("DataIntegrations", items, next), nil
}

// ---- data integration associations ----

// apintExecution validates an execution configuration's mode settings.
func apintExecution(cfg map[string]any) *ccmpErr {
	if cfg == nil {
		return nil
	}
	switch ccmpStr(cfg, "ExecutionMode") {
	case "ON_DEMAND":
		if ccmpMap(cfg, "OnDemandConfiguration") == nil {
			return apintInvalid("ON_DEMAND execution needs OnDemandConfiguration")
		}
	case "SCHEDULED":
		if ccmpMap(cfg, "ScheduleConfiguration") == nil {
			return apintInvalid("SCHEDULED execution needs ScheduleConfiguration")
		}
	}
	return nil
}

func (st *apintStore) createAssociation(in map[string]any) (map[string]any, *ccmpErr) {
	if err := apintExecution(ccmpMap(in, "ExecutionConfiguration")); err != nil {
		return nil, err
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	di, err := st.dataLocked(in)
	if err != nil {
		return nil, err
	}
	if id := st.tokenLocked("assoc", in); id != "" && st.associations[di.id][id] != nil {
		return map[string]any{"DataIntegrationAssociationId": id, "DataIntegrationArn": di.arn}, nil
	}
	cur := st.associations[di.id]
	if len(cur) >= apintMaxAssociations {
		return nil, apintQuota("at most %d associations per data integration", apintMaxAssociations)
	}
	id := uuid.NewString()
	a := &apintAssociation{id: id, arn: apintArn("data-integration-association", di.id+"/"+id),
		doc: apintSettings(in, "DataIntegrationIdentifier"), runStart: time.Now()}
	if a.size, err = st.resizeLocked(0, a.doc); err != nil {
		return nil, err
	}
	next := make(map[string]*apintAssociation, len(cur)+1)
	for k, v := range cur {
		next[k] = v
	}
	next[id] = a
	st.associations[di.id] = next
	st.rememberLocked("assoc", in, id)
	return map[string]any{"DataIntegrationAssociationId": id, "DataIntegrationArn": di.arn}, nil
}

func (st *apintStore) updateAssociation(in map[string]any) (map[string]any, *ccmpErr) {
	cfg := ccmpMap(in, "ExecutionConfiguration")
	if err := apintExecution(cfg); err != nil {
		return nil, err
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	di, err := st.dataLocked(in)
	if err != nil {
		return nil, err
	}
	ident := ccmpStr(in, "DataIntegrationAssociationIdentifier")
	var a *apintAssociation
	for _, cand := range st.associations[di.id] {
		if cand.id == ident || cand.arn == ident {
			a = cand
		}
	}
	if a == nil {
		return nil, apintNotFound("association %s not found", ident)
	}
	doc := ccmpCopyMap(a.doc)
	doc["ExecutionConfiguration"] = ccmpCopyMap(cfg)
	size, rerr := st.resizeLocked(a.size, doc)
	if rerr != nil {
		return nil, rerr
	}
	a.doc, a.size, a.runStart = doc, size, time.Now()
	return map[string]any{}, nil
}

func (st *apintStore) listAssociations(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	di, err := st.dataLocked(in)
	if err != nil {
		return nil, err
	}
	cur := st.associations[di.id]
	ids := ccmpSortedKeys(cur)
	start, end, next, perr := ccmpPage(apintAPI, ccmpStr(in, "NextToken"), ccmpInt(in, "MaxResults", 50), len(ids))
	if perr != nil {
		return nil, perr
	}
	now := time.Now()
	items := make([]any, 0, end-start)
	for _, id := range ids[start:end] {
		a := cur[id]
		status := "IN_PROGRESS"
		if now.Sub(a.runStart) >= apintRunTime {
			status = "COMPLETED"
		}
		item := map[string]any{
			"DataIntegrationAssociationArn": a.arn, "DataIntegrationArn": di.arn,
			"LastExecutionStatus": map[string]any{"ExecutionStatus": status},
		}
		for _, k := range []string{"ClientId", "DestinationURI", "ExecutionConfiguration"} {
			if v, ok := a.doc[k]; ok {
				item[k] = ccmpCopy(v)
			}
		}
		items = append(items, item)
	}
	return apintPageOut("DataIntegrationAssociations", items, next), nil
}

// ---- event integrations ----

func (st *apintStore) createEventIntegration(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	name := ccmpStr(in, "Name")
	if id := st.tokenLocked("event", in); id != "" {
		for _, e := range st.events {
			if e.id == id {
				return map[string]any{"EventIntegrationArn": e.arn}, nil
			}
		}
	}
	if st.events[name] != nil {
		return nil, apintDuplicate("an event integration named %s already exists", name)
	}
	if len(st.events) >= apintMaxResources {
		return nil, apintQuota("at most %d event integrations", apintMaxResources)
	}
	e, err := apintNewResource("event-integration", name, in, apintSettings(in, "Name"))
	if err == nil {
		e.size, err = st.resizeLocked(0, e.doc)
	}
	if err != nil {
		return nil, err
	}
	st.events[name] = e
	st.rememberLocked("event", in, e.id)
	return map[string]any{"EventIntegrationArn": e.arn}, nil
}

func (st *apintStore) eventLocked(name string) (*apintResource, *ccmpErr) {
	e := st.events[name]
	if e == nil {
		return nil, apintNotFound("event integration %s not found", name)
	}
	return e, nil
}

func (st *apintStore) eventOutLocked(e *apintResource) map[string]any {
	out := ccmpCopyMap(e.doc)
	out["Name"], out["EventIntegrationArn"], out["Tags"] = e.name, e.arn, ccmpTagsOut(e.tags)
	return out
}

func (st *apintStore) getEventIntegration(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	e, err := st.eventLocked(ccmpStr(in, "Name"))
	if err != nil {
		return nil, err
	}
	return st.eventOutLocked(e), nil
}

func (st *apintStore) updateEventIntegration(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	e, err := st.eventLocked(ccmpStr(in, "Name"))
	if err != nil {
		return nil, err
	}
	if d, ok := in["Description"]; ok {
		doc := ccmpCopyMap(e.doc)
		doc["Description"] = d
		if err := st.setDocLocked(e, doc); err != nil {
			return nil, err
		}
	}
	return map[string]any{}, nil
}

func (st *apintStore) deleteEventIntegration(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	e, err := st.eventLocked(ccmpStr(in, "Name"))
	if err != nil {
		return nil, err
	}
	st.bytes -= e.size
	delete(st.events, e.name)
	return map[string]any{}, nil
}

func (st *apintStore) listEventIntegrations(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	names := ccmpSortedKeys(st.events)
	start, end, next, err := ccmpPage(apintAPI, ccmpStr(in, "NextToken"), ccmpInt(in, "MaxResults", 50), len(names))
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, end-start)
	for _, n := range names[start:end] {
		items = append(items, st.eventOutLocked(st.events[n]))
	}
	return apintPageOut("EventIntegrations", items, next), nil
}

// listEventIntegrationAssociations: associations come from Amazon Connect.
func (st *apintStore) listEventIntegrationAssociations(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, err := st.eventLocked(ccmpStr(in, "EventIntegrationName")); err != nil {
		return nil, err
	}
	return map[string]any{"EventIntegrationAssociations": []any{}}, nil
}

// ---- tags ----

func (st *apintStore) byArnLocked(arn string) (*apintResource, *ccmpErr) {
	for _, m := range []map[string]*apintResource{st.apps, st.data, st.events} {
		for _, r := range m {
			if r.arn == arn {
				return r, nil
			}
		}
	}
	return nil, apintNotFound("resource %s not found", arn)
}

func (st *apintStore) listTags(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	r, err := st.byArnLocked(ccmpStr(in, "resourceArn"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"tags": ccmpTagsOut(r.tags)}, nil
}

func (st *apintStore) tagResource(in map[string]any) (map[string]any, *ccmpErr) {
	add, terr := ccmpTagsFrom(apintAPI, ccmpMap(in, "tags"))
	if terr != nil {
		return nil, terr
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	r, err := st.byArnLocked(ccmpStr(in, "resourceArn"))
	if err != nil {
		return nil, err
	}
	merged, merr := ccmpMergeTags(apintAPI, r.tags, add)
	if merr != nil {
		return nil, merr
	}
	r.tags = merged
	return map[string]any{}, nil
}

func (st *apintStore) untagResource(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	r, err := st.byArnLocked(ccmpStr(in, "resourceArn"))
	if err != nil {
		return nil, err
	}
	r.tags = ccmpWithoutTags(r.tags, ccmpList(in, "tagKeys"))
	return map[string]any{}, nil
}
