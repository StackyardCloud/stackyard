package server

import (
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Q Apps state, per Q Business application (instance): apps with numbered
// versions of their card definitions, permissions and installs, library
// items, categories, sessions and uploaded files. One mutex guards it all.

const (
	qappMaxInstances   = 100
	qappMaxApps        = 200
	qappMaxVersions    = 25
	qappMaxGrants      = 100
	qappMaxItems       = 200
	qappMaxCategories  = 10
	qappMaxSessions    = 200
	qappMaxFiles       = 200
	qappMaxSubmissions = 100
	qappMaxSessionData = 1 << 20  // submitted bytes per session
	qappMaxBytes       = 64 << 20 // file and session bytes across the store
	qappDefaultDelay   = 300 * time.Millisecond
)

type qappStore struct {
	mu        sync.Mutex
	delay     time.Duration
	instances map[string]*qappInstance
	uploads   map[string]*qappUpload
	exports   map[string]*qappExport
	bytes     int
}

type qappInstance struct {
	id         string
	apps       map[string]*qappApp
	items      map[string]*qappItem
	categories map[string]*qappCategory
	sessions   map[string]*qappSession
	files      map[string]*qappFile
	installed  map[string]bool
}

type qappApp struct {
	id, title, description, initialPrompt string
	versions                              []*qappVersion // newest last, bounded
	created, updated                      time.Time
	tags                                  map[string]string
	grants                                map[string]string // principal -> read|write
}

type qappVersion struct {
	number int
	cards  []qappCard
}

// qappCard is one card of a definition: its union member and its fields
// (model-conformed input), plus the dependencies derived from its prompt.
type qappCard struct {
	kind   string // textInput, qQuery, qPlugin, fileUpload, formInput
	id     string
	title  string
	fields map[string]any
	deps   []string
}

func newQAppsStore() *qappStore {
	return &qappStore{delay: qappDefaultDelay, instances: map[string]*qappInstance{}, uploads: map[string]*qappUpload{}, exports: map[string]*qappExport{}}
}

// instance resolves the instance-id header against Q Business (whose lock is
// taken and released first), then returns this store's record for it with
// st.mu held. The caller must unlock st.mu when e is nil.
func (s *Server) qappInstance(in map[string]any) (*qappStore, *qappInstance, *wsdmErr) {
	id := lcoreStr(in, "instanceId")
	s.qbusiness.mu.Lock()
	known := s.qbusiness.applications[id] != nil
	s.qbusiness.mu.Unlock()
	if !known {
		return nil, nil, qappNotFound("Q Business application", id)
	}
	st := s.qapps
	st.mu.Lock()
	inst := st.instances[id]
	if inst == nil {
		if len(st.instances) >= qappMaxInstances {
			st.mu.Unlock()
			return nil, nil, qappQuota("Instance", "at most %d Q Business applications use Q Apps", qappMaxInstances)
		}
		inst = &qappInstance{
			id: id, apps: map[string]*qappApp{}, items: map[string]*qappItem{}, categories: map[string]*qappCategory{},
			sessions: map[string]*qappSession{}, files: map[string]*qappFile{}, installed: map[string]bool{},
		}
		st.instances[id] = inst
	}
	return st, inst, nil
}

// qappDo runs fn on the instance with the store lock held.
func (s *Server) qappDo(req wsdmReq, fn func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr)) (map[string]any, *wsdmErr) {
	st, inst, e := s.qappInstance(req.in)
	if e != nil {
		return nil, e
	}
	defer st.mu.Unlock()
	return fn(st, inst)
}

func (inst *qappInstance) app(id string) (*qappApp, *wsdmErr) {
	if a := inst.apps[id]; a != nil {
		return a, nil
	}
	return nil, qappNotFound("Q App", id)
}

func (a *qappApp) latest() *qappVersion { return a.versions[len(a.versions)-1] }

func (a *qappApp) version(n int) *qappVersion {
	for _, v := range a.versions {
		if v.number == n {
			return v
		}
	}
	return nil
}

func (inst *qappInstance) itemFor(appID string) *qappItem {
	for _, it := range inst.items {
		if it.appID == appID {
			return it
		}
	}
	return nil
}

func (inst *qappInstance) status(a *qappApp) string {
	if it := inst.itemFor(a.id); it != nil && it.status == "PUBLISHED" {
		return "PUBLISHED"
	}
	return "DRAFT"
}

// ---- card definitions ----

var qappCardKinds = map[string]string{
	"textInput": "text-input", "qQuery": "q-query", "qPlugin": "q-plugin", "fileUpload": "file-upload", "formInput": "form-input",
}

// qappParseCards checks a definition's cards and derives dependencies: a
// query or plugin card depends on each other card its prompt names as
// @Title or by ID.
func qappParseCards(inst *qappInstance, def map[string]any) ([]qappCard, *wsdmErr) {
	var cards []qappCard
	seen := map[string]bool{}
	for i, raw := range lcoreList(def, "cards") {
		union, _ := raw.(map[string]any)
		if len(union) != 1 {
			return nil, wsdmInvalid("cards[%d] must set exactly one card type", i)
		}
		for kind, v := range union {
			fields, _ := v.(map[string]any)
			c := qappCard{kind: kind, id: lcoreStr(fields, "id"), title: lcoreStr(fields, "title"), fields: fields}
			if qappCardKinds[kind] != lcoreStr(fields, "type") {
				return nil, wsdmInvalid("cards[%d]: a %s card must have type %s", i, kind, qappCardKinds[kind])
			}
			if seen[c.id] {
				return nil, wsdmInvalid("card id %s is used twice", c.id)
			}
			if f := lcoreStr(fields, "fileId"); kind == "fileUpload" && f != "" && inst.files[f] == nil {
				return nil, wsdmInvalid("cards[%d]: file %s does not exist", i, f)
			}
			seen[c.id] = true
			cards = append(cards, c)
		}
	}
	if len(cards) == 0 {
		return nil, wsdmInvalid("an app needs at least one card")
	}
	for i := range cards {
		prompt := strings.ToLower(lcoreStr(cards[i].fields, "prompt"))
		if prompt == "" {
			continue
		}
		for _, other := range cards {
			if other.id != cards[i].id && (strings.Contains(prompt, "@"+strings.ToLower(other.title)) || strings.Contains(prompt, other.id)) {
				cards[i].deps = append(cards[i].deps, other.id)
			}
		}
	}
	return cards, nil
}

func (c qappCard) output() map[string]any {
	out := map[string]any{}
	for k, v := range c.fields {
		out[k] = v
	}
	out["dependencies"] = c9AnyStrings(append([]string{}, c.deps...))
	switch c.kind {
	case "qQuery":
		if out["outputSource"] == nil {
			out["outputSource"] = "approved-sources"
		}
	case "qPlugin":
		out["pluginType"] = "CUSTOM"
	}
	return map[string]any{c.kind: out}
}

func qappCapabilities(cards []qappCard) []any {
	set := map[string]bool{}
	for _, c := range cards {
		switch c.kind {
		case "fileUpload":
			set["FileUpload"] = true
		case "qPlugin":
			set["PluginMode"] = true
		case "qQuery":
			if lcoreStr(c.fields, "outputSource") == "llm" {
				set["CreatorMode"] = true
			} else {
				set["RetrievalMode"] = true
			}
		}
	}
	return c9AnyStrings(wsdmSortedStrings(set))
}

// ---- apps ----

func (inst *qappInstance) appOutput(a *qappApp) map[string]any {
	v := a.latest()
	out := map[string]any{
		"appId": a.id, "appArn": qappAppArn(inst.id, a.id), "title": a.title, "appVersion": float64(v.number),
		"status": inst.status(a), "createdAt": qappISO(a.created), "createdBy": qappUser,
		"updatedAt": qappISO(a.updated), "updatedBy": qappUser, "requiredCapabilities": qappCapabilities(v.cards),
	}
	if a.description != "" {
		out["description"] = a.description
	}
	if a.initialPrompt != "" {
		out["initialPrompt"] = a.initialPrompt
	}
	return out
}

func (s *Server) qappCreateApp(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappDo(req, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		if len(inst.apps) >= qappMaxApps {
			return nil, qappQuota("Q App", "at most %d Q Apps per instance", qappMaxApps)
		}
		title := lcoreStr(req.in, "title")
		for _, a := range inst.apps {
			if a.title == title {
				return nil, qappConflict("Q App", a.id, "a Q App titled %s already exists", title)
			}
		}
		def := lcoreObj(req.in, "appDefinition")
		cards, e := qappParseCards(inst, def)
		if e != nil {
			return nil, e
		}
		tags, ok := lcoreMergeTags(nil, lcoreObj(req.in, "tags"))
		if !ok {
			return nil, wsdmInvalid("at most %d tags, none starting with aws:", lcoreMaxTags)
		}
		now := time.Now().UTC()
		a := &qappApp{
			id: uuid.NewString(), title: title, description: lcoreStr(req.in, "description"),
			initialPrompt: lcoreStr(def, "initialPrompt"), versions: []*qappVersion{{number: 1, cards: cards}},
			created: now, updated: now, tags: tags, grants: map[string]string{},
		}
		inst.apps[a.id] = a
		return inst.appOutput(a), nil
	})
}

func (s *Server) qappGetApp(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappDo(req, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		a, e := inst.app(lcoreStr(req.in, "appId"))
		if e != nil {
			return nil, e
		}
		v := a.latest()
		if n, ok := lcoreInt(req.in, "appVersion"); ok {
			if v = a.version(n); v == nil {
				return nil, qappNotFound("Q App version", a.id)
			}
		}
		out := inst.appOutput(a)
		out["appVersion"] = float64(v.number)
		out["requiredCapabilities"] = qappCapabilities(v.cards)
		cards := []any{}
		for _, c := range v.cards {
			cards = append(cards, c.output())
		}
		out["appDefinition"] = map[string]any{"appDefinitionVersion": "1", "cards": cards, "canEdit": a.grants[qappUser] != "read"}
		return out, nil
	})
}

func (s *Server) qappUpdateApp(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappDo(req, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		a, e := inst.app(lcoreStr(req.in, "appId"))
		if e != nil {
			return nil, e
		}
		next := *a
		if v, ok := req.in["title"].(string); ok {
			for _, other := range inst.apps {
				if other.title == v && other.id != a.id {
					return nil, qappConflict("Q App", other.id, "a Q App titled %s already exists", v)
				}
			}
			next.title = v
		}
		if v, ok := req.in["description"].(string); ok {
			next.description = v
		}
		if def := lcoreObj(req.in, "appDefinition"); def != nil {
			cards, e := qappParseCards(inst, def)
			if e != nil {
				return nil, e
			}
			next.initialPrompt = lcoreStr(def, "initialPrompt")
			versions := append(append([]*qappVersion{}, a.versions...), &qappVersion{number: a.latest().number + 1, cards: cards})
			if len(versions) > qappMaxVersions {
				versions = versions[len(versions)-qappMaxVersions:]
			}
			next.versions = versions
		}
		next.updated = time.Now().UTC()
		inst.apps[a.id] = &next
		return inst.appOutput(&next), nil
	})
}

func (s *Server) qappDeleteApp(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappDo(req, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		a, e := inst.app(lcoreStr(req.in, "appId"))
		if e != nil {
			return nil, e
		}
		for id, it := range inst.items {
			if it.appID == a.id {
				delete(inst.items, id)
			}
		}
		for id, se := range inst.sessions {
			if se.appID == a.id {
				st.bytes -= se.size
				delete(inst.sessions, id)
			}
		}
		delete(inst.installed, a.id)
		delete(inst.apps, a.id)
		return map[string]any{}, nil
	})
}

func (s *Server) qappListApps(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappDo(req, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		ids := wsdmSortedIDs(inst.apps, func(a *qappApp) string { return a.title })
		limit, _ := lcoreInt(req.in, "limit")
		start, end, next, ok := lcorePage(lcoreStr(req.in, "nextToken"), len(ids), limit, 100)
		if !ok {
			return nil, wsdmInvalid("invalid nextToken")
		}
		items := []any{}
		for _, id := range ids[start:end] {
			a := inst.apps[id]
			verified := false
			if it := inst.itemFor(a.id); it != nil {
				verified = it.verified
			}
			item := map[string]any{
				"appId": a.id, "appArn": qappAppArn(inst.id, a.id), "title": a.title, "createdAt": qappISO(a.created),
				"canEdit": a.grants[qappUser] != "read", "status": inst.status(a), "isVerified": verified,
			}
			if a.description != "" {
				item["description"] = a.description
			}
			items = append(items, item)
		}
		return map[string]any{"apps": items, "nextToken": next}, nil
	})
}

// ---- installs and permissions ----

func (s *Server) qappInstall(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappDo(req, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		a, e := inst.app(lcoreStr(req.in, "appId"))
		if e != nil {
			return nil, e
		}
		inst.installed[a.id] = true
		return map[string]any{}, nil
	})
}

func (s *Server) qappUninstall(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappDo(req, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		a, e := inst.app(lcoreStr(req.in, "appId"))
		if e != nil {
			return nil, e
		}
		if !inst.installed[a.id] {
			return nil, qappNotFound("Q App installation", a.id)
		}
		delete(inst.installed, a.id)
		return map[string]any{}, nil
	})
}

func (inst *qappInstance) permissions(a *qappApp) map[string]any {
	perms := []any{map[string]any{"action": "write", "principal": map[string]any{"userId": qappUser, "userType": "owner"}}}
	principals := make([]string, 0, len(a.grants))
	for p := range a.grants {
		principals = append(principals, p)
	}
	sort.Strings(principals)
	for _, p := range principals {
		perms = append(perms, map[string]any{"action": a.grants[p], "principal": map[string]any{"userId": p, "userType": "user"}})
	}
	return map[string]any{"resourceArn": qappAppArn(inst.id, a.id), "appId": a.id, "permissions": perms}
}

func (s *Server) qappDescribePermissions(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappDo(req, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		a, e := inst.app(lcoreStr(req.in, "appId"))
		if e != nil {
			return nil, e
		}
		return inst.permissions(a), nil
	})
}

// qappUpdatePermissions revokes, then grants; write implies read.
func (s *Server) qappUpdatePermissions(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappDo(req, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		a, e := inst.app(lcoreStr(req.in, "appId"))
		if e != nil {
			return nil, e
		}
		grants := make(map[string]string, len(a.grants))
		for k, v := range a.grants {
			grants[k] = v
		}
		for _, raw := range lcoreList(req.in, "revokePermissions") {
			p, _ := raw.(map[string]any)
			who, action := lcoreStr(p, "principal"), lcoreStr(p, "action")
			switch {
			case who == qappUser:
				return nil, wsdmInvalid("the owner's permissions can't be revoked")
			case action == "read":
				delete(grants, who)
			case grants[who] == "write":
				grants[who] = "read"
			}
		}
		for _, raw := range lcoreList(req.in, "grantPermissions") {
			p, _ := raw.(map[string]any)
			who, action := lcoreStr(p, "principal"), lcoreStr(p, "action")
			if who == qappUser {
				continue
			}
			if action == "write" || grants[who] == "" {
				grants[who] = action
			}
		}
		if len(grants) > qappMaxGrants {
			return nil, wsdmInvalid("an app can be shared with at most %d principals", qappMaxGrants)
		}
		next := *a
		next.grants = grants
		inst.apps[a.id] = &next
		return inst.permissions(&next), nil
	})
}

// ---- prediction ----

// qappPredict builds a two-card app (an input and a query over it) from the
// problem statement, deterministically.
func (s *Server) qappPredict(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappDo(req, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		opts := lcoreObj(req.in, "options")
		problem := lcoreStr(opts, "problemStatement")
		if problem == "" {
			var parts []string
			for _, raw := range lcoreList(opts, "conversation") {
				m, _ := raw.(map[string]any)
				if lcoreStr(m, "type") == "USER" {
					parts = append(parts, lcoreStr(m, "body"))
				}
			}
			problem = strings.Join(parts, " ")
		}
		problem = strings.TrimSpace(problem)
		if problem == "" {
			return nil, wsdmInvalid("options needs a problemStatement or a conversation with a USER message")
		}
		words := strings.Fields(problem)
		title := qappCleanTitle(strings.Join(words[:min(len(words), 6)], " "))
		if title == "" {
			title = "Generated app"
		}
		inputID, queryID := wsdmUUID("qapp-input", problem), wsdmUUID("qapp-query", problem)
		prompt := problem
		if r := []rune(prompt); len(r) > 9000 {
			prompt = string(r[:9000])
		}
		return map[string]any{
			"problemStatement": problem,
			"app": map[string]any{
				"title": title, "description": "Generated from: " + string([]rune(title)),
				"appDefinition": map[string]any{"cards": []any{
					map[string]any{"textInput": map[string]any{"id": inputID, "title": "Details", "type": "text-input", "placeholder": "Describe your case"}},
					map[string]any{"qQuery": map[string]any{"id": queryID, "title": "Result", "type": "q-query", "outputSource": "llm",
						"prompt": prompt + "\n\nUse the details in @Details."}},
				}},
			},
		}, nil
	})
}

// ---- tags ----

func (inst *qappInstance) tagged(arn string) (map[string]string, func(map[string]string), *wsdmErr) {
	rest, ok := strings.CutPrefix(arn, "arn:aws:qapps:"+qappRegion+":"+qappAccount+":application/"+inst.id+"/qapp/")
	if ok {
		parts := strings.Split(rest, "/")
		if a := inst.apps[parts[0]]; a != nil {
			switch {
			case len(parts) == 1:
				return a.tags, func(t map[string]string) { next := *a; next.tags = t; inst.apps[a.id] = &next }, nil
			case len(parts) == 3 && parts[1] == "session" && inst.sessions[parts[2]] != nil && inst.sessions[parts[2]].appID == a.id:
				se := inst.sessions[parts[2]]
				return se.tags, func(t map[string]string) { se.tags = t }, nil
			}
		}
	}
	return nil, nil, qappNotFound("Resource", arn)
}

// qappTagInstance finds the instance named in a resource ARN (tag calls
// carry no instance-id header).
func (s *Server) qappTagDo(req wsdmReq, fn func(tags map[string]string, set func(map[string]string)) (map[string]any, *wsdmErr)) (map[string]any, *wsdmErr) {
	arn := lcoreStr(req.in, "resourceARN")
	prefix := "arn:aws:qapps:" + qappRegion + ":" + qappAccount + ":application/"
	rest, ok := strings.CutPrefix(arn, prefix)
	instance, _, _ := strings.Cut(rest, "/")
	if !ok || instance == "" {
		return nil, qappNotFound("Resource", arn)
	}
	return s.qappDo(wsdmReq{in: map[string]any{"instanceId": instance}}, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		tags, set, e := inst.tagged(arn)
		if e != nil {
			return nil, e
		}
		return fn(tags, set)
	})
}

func (s *Server) qappTagResource(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappTagDo(req, func(tags map[string]string, set func(map[string]string)) (map[string]any, *wsdmErr) {
		merged, ok := lcoreMergeTags(tags, lcoreObj(req.in, "tags"))
		if !ok {
			return nil, wsdmInvalid("a resource takes at most %d tags, none starting with aws:", lcoreMaxTags)
		}
		set(merged)
		return map[string]any{}, nil
	})
}

func (s *Server) qappUntagResource(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappTagDo(req, func(tags map[string]string, set func(map[string]string)) (map[string]any, *wsdmErr) {
		set(lcoreDropTags(tags, lcoreStrings(lcoreList(req.in, "tagKeys"))))
		return map[string]any{}, nil
	})
}

func (s *Server) qappListTags(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappTagDo(req, func(tags map[string]string, _ func(map[string]string)) (map[string]any, *wsdmErr) {
		return map[string]any{"tags": wsdmAnyMap(tags)}, nil
	})
}
