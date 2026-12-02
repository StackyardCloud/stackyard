package server

import (
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// AWS Account Access (account access manager): REST JSON, signed
// account-access. One application per account, created against the
// Stackyard IAM Identity Center instance (an unknown instance fails the
// create asynchronously with RESOURCE_NOT_FOUND_ERROR). Entitlements grant an
// Identity Center user or group (checked in the Identity Store) an IAM role:
// roles in the Stackyard account must exist in IAM, roles elsewhere must be
// in an Organizations member account. The runtime API that hands out role
// credentials lives in accountaccessruntime.go and shares this store.

const (
	aaccProvisionDelay  = 300 * time.Millisecond
	aaccMaxEntitlements = 500
	aaccMaxTombstones   = 1000
	aaccMaxTags         = 50
)

var aaccAPIDef = (&aaccAPI{
	signing: "account-access", hostPrefix: "account-access.", ownsSigning: true,
	model: awsmodels.AccountAccessModel, routes: aaccRoutes, writeError: aaccWriteError,
	handlers: map[string]aaccHandler{
		"CreateApplication":   (*Server).aaccCreateApplication,
		"CreateEntitlement":   (*Server).aaccCreateEntitlement,
		"DeleteApplication":   (*Server).aaccDeleteApplication,
		"DeleteEntitlement":   (*Server).aaccDeleteEntitlement,
		"GetApplication":      (*Server).aaccGetApplication,
		"GetEntitlement":      (*Server).aaccGetEntitlement,
		"ListApplications":    (*Server).aaccListApplications,
		"ListEntitlements":    (*Server).aaccListEntitlements,
		"ListTagsForResource": (*Server).aaccListTags,
		"TagResource":         (*Server).aaccTagResource,
		"UntagResource":       (*Server).aaccUntagResource,
	},
}).init()

func (s *Server) handleAccountAccessRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	return s.aaccServe(w, r, aaccAPIDef)
}

type aaccStore struct {
	mu          sync.Mutex
	app         *aaccApp
	deletedApps map[string]bool
	tokens      map[string]*aartToken // sha256(token) -> runtime bearer token
}

type aaccApp struct {
	arn, instanceArn, ssoAppArn, tenantID string
	created, updated                      time.Time
	failure                               string // set when the identity source was not found
	tags                                  map[string]string
	ents                                  map[string]*aaccEnt
	deletedEnts                           map[string]bool
}

type aaccEnt struct {
	id, userID, groupID, roleArn, account, accountName string
	created                                            time.Time
}

func newAccountAccessStore() *aaccStore {
	return &aaccStore{deletedApps: map[string]bool{}, tokens: map[string]*aartToken{}}
}

func (a *aaccApp) status(now time.Time) string {
	switch {
	case now.Before(a.created.Add(aaccProvisionDelay)):
		return "CREATE_IN_PROGRESS"
	case a.failure != "":
		return "CREATE_FAILED"
	}
	return "ACTIVE"
}

func aaccISO(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// ---- lookups in other stores (each takes only its own lock) ----

func (s *singleSignOnStore) aaccInstanceArn() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, _ := s.instance["InstanceArn"].(string)
	return v
}

func (s *identityStoreStore) aaccHasPrincipal(userID, groupID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if userID != "" {
		_, ok := s.users[userID]
		return ok
	}
	_, ok := s.groups[groupID]
	return ok
}

// aaccRole looks a role up by ARN in the Stackyard IAM account and returns
// its maximum session duration in seconds.
func (s *iamStore) aaccRole(arn string) (int, bool) {
	name := arn[strings.LastIndexByte(arn, '/')+1:]
	s.mu.Lock()
	defer s.mu.Unlock()
	role := s.roles[name]
	if role == nil {
		return 0, false
	}
	if n, ok := role["MaxSessionDuration"].(int); ok && n > 0 {
		return n, true
	}
	return 3600, true
}

// aaccRoleAccount checks roleArn's role exists (IAM for the Stackyard
// account, Organizations membership otherwise) and returns the account and
// its name.
func (s *Server) aaccRoleAccount(roleArn string) (string, string, *aaccErr) {
	parts := strings.SplitN(roleArn, ":", 6)
	if len(parts) != 6 {
		return "", "", aaccInvalid("roleArn is not a valid IAM role ARN")
	}
	account := parts[4]
	if account == aaccAccount {
		if _, ok := s.iam.aaccRole(roleArn); !ok {
			return "", "", aaccNotFound("role %s does not exist", roleArn)
		}
	}
	org, ok := s.organizations.account(account)
	if !ok {
		if account != aaccAccount {
			return "", "", aaccNotFound("account %s is not in the organization", account)
		}
		return account, "", nil
	}
	return account, org.Name, nil
}

// ---- applications ----

func (s *Server) aaccCreateApplication(c *aaccCall) (map[string]any, *aaccErr) {
	instanceArn := aaccStr(aaccMap(aaccMap(c.in, "identitySource"), "identityCenter"), "instanceArn")
	if instanceArn == "" {
		return nil, aaccInvalid("identitySource.identityCenter is required")
	}
	known := s.singlesignon.aaccInstanceArn()
	tags := aaccTags(c.in, "tags")
	if _, err := aaccMergeTags(nil, tags, aaccMaxTags); err != nil {
		return nil, err
	}
	st := s.accountAccess
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now().UTC()
	if a := st.app; a != nil && a.status(now) != "CREATE_FAILED" {
		if a.instanceArn == instanceArn {
			return map[string]any{"applicationArn": a.arn}, nil
		}
		return nil, aaccErrorf(http.StatusBadRequest, "AlreadyCreatedException", "an account access application already exists in this account for %s", a.instanceArn)
	}
	instanceID := instanceArn[strings.LastIndexByte(instanceArn, '/')+1:]
	a := &aaccApp{
		arn:         "arn:aws:account-access:" + aaccRegion + ":" + aaccAccount + ":application/app-" + strings.ToLower(aaccRandomFrom(aaccAlnum, 16)),
		instanceArn: instanceArn,
		ssoAppArn:   "arn:aws:sso::" + aaccAccount + ":application/" + instanceID + "/apl-" + strings.ToLower(aaccRandomFrom(aaccAlnum, 16)),
		tenantID:    "aa-" + strings.ToLower(aaccRandomFrom(aaccAlnum, 12)),
		created:     now, updated: now, tags: tags,
		ents: map[string]*aaccEnt{}, deletedEnts: map[string]bool{},
	}
	if instanceArn != known {
		a.failure = "IAM Identity Center instance " + instanceArn + " was not found"
	}
	st.app = a
	return map[string]any{"applicationArn": a.arn}, nil
}

// aaccAppLocked returns the application arn names, if it exists.
func (st *aaccStore) aaccAppLocked(arn string) (*aaccApp, *aaccErr) {
	if st.app == nil || st.app.arn != arn {
		return nil, aaccNotFound("application %s does not exist", arn)
	}
	return st.app, nil
}

func (s *Server) aaccGetApplication(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.accountAccess
	st.mu.Lock()
	defer st.mu.Unlock()
	a, err := st.aaccAppLocked(aaccStr(c.in, "applicationArn"))
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	status := a.status(now)
	details := map[string]any{"instanceArn": a.instanceArn}
	out := map[string]any{
		"identitySource": map[string]any{"identityCenter": details},
		"status":         status, "createdAt": aaccISO(a.created), "updatedAt": aaccISO(a.updated),
		"tags": aaccTagsOut(a.tags),
	}
	switch status {
	case "ACTIVE":
		details["applicationArn"] = a.ssoAppArn
		out["tenantId"] = a.tenantID
	case "CREATE_FAILED":
		out["error"] = map[string]any{"code": "RESOURCE_NOT_FOUND_ERROR", "message": a.failure}
	}
	return out, nil
}

func (s *Server) aaccDeleteApplication(c *aaccCall) (map[string]any, *aaccErr) {
	arn := aaccStr(c.in, "applicationArn")
	st := s.accountAccess
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.deletedApps[arn] {
		return map[string]any{}, nil
	}
	if _, err := st.aaccAppLocked(arn); err != nil {
		return nil, err
	}
	if len(st.deletedApps) >= aaccMaxTombstones {
		clear(st.deletedApps)
	}
	st.deletedApps[arn] = true
	st.app = nil
	// Runtime tokens for the deleted tenant stop working with it.
	clear(st.tokens)
	return map[string]any{}, nil
}

func (s *Server) aaccListApplications(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.accountAccess
	st.mu.Lock()
	defer st.mu.Unlock()
	var items []any
	if a := st.app; a != nil {
		item := map[string]any{"applicationArn": a.arn, "createdAt": aaccISO(a.created), "updatedAt": aaccISO(a.updated)}
		if a.status(time.Now().UTC()) == "ACTIVE" {
			item["tenantId"] = a.tenantID
		}
		items = append(items, item)
	}
	start, end, next, err := aaccPage(aaccStr(c.in, "nextToken"), len(items), aaccInt(c.in, "maxResults", 100))
	if err != nil {
		return nil, err
	}
	return map[string]any{"applications": append([]any{}, items[start:end]...), "nextToken": next}, nil
}

// ---- entitlements ----

// aaccPrincipal reads the identityCenter user or group of a principal union.
func aaccPrincipal(p map[string]any) (string, string, *aaccErr) {
	ic := aaccMap(p, "identityCenter")
	user, group := aaccStr(ic, "userId"), aaccStr(ic, "groupId")
	if (user == "") == (group == "") {
		return "", "", aaccInvalid("principal.identityCenter must set exactly one of userId or groupId")
	}
	return user, group, nil
}

func (s *Server) aaccCreateEntitlement(c *aaccCall) (map[string]any, *aaccErr) {
	pr := aaccMap(aaccMap(c.in, "entitlement"), "principalRole")
	if pr == nil {
		return nil, aaccInvalid("entitlement.principalRole is required")
	}
	user, group, err := aaccPrincipal(aaccMap(pr, "principal"))
	if err != nil {
		return nil, err
	}
	roleArn := aaccStr(pr, "roleArn")
	// Other stores are consulted before this store's lock is taken.
	if !s.identitystore.aaccHasPrincipal(user, group) {
		return nil, aaccNotFound("IAM Identity Center principal %s%s does not exist", user, group)
	}
	account, accountName, err := s.aaccRoleAccount(roleArn)
	if err != nil {
		return nil, err
	}
	st := s.accountAccess
	st.mu.Lock()
	defer st.mu.Unlock()
	a, err := st.aaccAppLocked(aaccStr(c.in, "applicationArn"))
	if err != nil {
		return nil, err
	}
	if status := a.status(time.Now().UTC()); status != "ACTIVE" {
		return nil, aaccConflict("application is %s", status)
	}
	for _, e := range a.ents {
		if e.userID == user && e.groupID == group && e.roleArn == roleArn {
			return map[string]any{"entitlementId": e.id}, nil
		}
	}
	if len(a.ents) >= aaccMaxEntitlements {
		return nil, aaccQuota("an application can have at most %d entitlements", aaccMaxEntitlements)
	}
	e := &aaccEnt{
		id: "ent-" + strings.ToLower(aaccRandomFrom(aaccAlnum, 16)), userID: user, groupID: group,
		roleArn: roleArn, account: account, accountName: accountName, created: time.Now().UTC(),
	}
	a.ents[e.id] = e
	a.updated = e.created
	return map[string]any{"entitlementId": e.id}, nil
}

func (e *aaccEnt) principalOut() map[string]any {
	ic := map[string]any{}
	if e.userID != "" {
		ic["userId"] = e.userID
	} else {
		ic["groupId"] = e.groupID
	}
	return map[string]any{"identityCenter": ic}
}

func (e *aaccEnt) principalRoleOut() map[string]any {
	out := map[string]any{"principal": e.principalOut(), "roleArn": e.roleArn, "account": e.account}
	if e.accountName != "" {
		out["accountName"] = e.accountName
	}
	return out
}

func (s *Server) aaccGetEntitlement(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.accountAccess
	st.mu.Lock()
	defer st.mu.Unlock()
	a, err := st.aaccAppLocked(aaccStr(c.in, "applicationArn"))
	if err != nil {
		return nil, err
	}
	e := a.ents[aaccStr(c.in, "entitlementId")]
	if e == nil {
		return nil, aaccNotFound("entitlement %s does not exist", aaccStr(c.in, "entitlementId"))
	}
	return map[string]any{
		"applicationArn": a.arn, "entitlementId": e.id, "createdAt": aaccISO(e.created),
		"entitlement": map[string]any{"principalRole": e.principalRoleOut()},
	}, nil
}

func (s *Server) aaccDeleteEntitlement(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.accountAccess
	st.mu.Lock()
	defer st.mu.Unlock()
	a, err := st.aaccAppLocked(aaccStr(c.in, "applicationArn"))
	if err != nil {
		return nil, err
	}
	id := aaccStr(c.in, "entitlementId")
	if a.deletedEnts[id] {
		return map[string]any{}, nil
	}
	if a.ents[id] == nil {
		return nil, aaccNotFound("entitlement %s does not exist", id)
	}
	if len(a.deletedEnts) >= aaccMaxTombstones {
		clear(a.deletedEnts)
	}
	delete(a.ents, id)
	a.deletedEnts[id] = true
	a.updated = time.Now().UTC()
	return map[string]any{}, nil
}

func (s *Server) aaccListEntitlements(c *aaccCall) (map[string]any, *aaccErr) {
	f := aaccMap(aaccMap(c.in, "filter"), "principalRole")
	if f == nil {
		return nil, aaccInvalid("filter.principalRole is required")
	}
	ic := aaccMap(aaccMap(f, "principal"), "identityCenter")
	user, group := aaccStr(ic, "userId"), aaccStr(ic, "groupId")
	roleArn, account := aaccStr(f, "roleArn"), aaccStr(f, "account")
	st := s.accountAccess
	st.mu.Lock()
	defer st.mu.Unlock()
	a, err := st.aaccAppLocked(aaccStr(c.in, "applicationArn"))
	if err != nil {
		return nil, err
	}
	matches := make([]*aaccEnt, 0, len(a.ents))
	for _, e := range a.ents {
		if (user != "" && e.userID != user) || (group != "" && e.groupID != group) ||
			(roleArn != "" && e.roleArn != roleArn) || (account != "" && e.account != account) {
			continue
		}
		matches = append(matches, e)
	}
	sort.Slice(matches, func(i, j int) bool {
		if !matches[i].created.Equal(matches[j].created) {
			return matches[i].created.Before(matches[j].created)
		}
		return matches[i].id < matches[j].id
	})
	start, end, next, err := aaccPage(aaccStr(c.in, "nextToken"), len(matches), aaccInt(c.in, "maxResults", 100))
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, end-start)
	for _, e := range matches[start:end] {
		items = append(items, map[string]any{
			"entitlementId": e.id, "createdAt": aaccISO(e.created),
			"entitlement": map[string]any{"principalRole": e.principalRoleOut()},
		})
	}
	return map[string]any{"entitlements": items, "nextToken": next}, nil
}

// ---- tags ----

func (s *Server) aaccListTags(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.accountAccess
	st.mu.Lock()
	defer st.mu.Unlock()
	a, err := st.aaccAppLocked(aaccStr(c.in, "resourceArn"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"tags": aaccTagsOut(a.tags)}, nil
}

func (s *Server) aaccTagResource(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.accountAccess
	st.mu.Lock()
	defer st.mu.Unlock()
	a, err := st.aaccAppLocked(aaccStr(c.in, "resourceArn"))
	if err != nil {
		return nil, err
	}
	tags, err := aaccMergeTags(a.tags, aaccTags(c.in, "tags"), aaccMaxTags)
	if err != nil {
		return nil, err
	}
	a.tags = tags
	return map[string]any{}, nil
}

func (s *Server) aaccUntagResource(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.accountAccess
	st.mu.Lock()
	defer st.mu.Unlock()
	a, err := st.aaccAppLocked(aaccStr(c.in, "resourceArn"))
	if err != nil {
		return nil, err
	}
	a.tags = aaccWithoutTags(a.tags, aaccStrings(c.in, "tagKeys"))
	return map[string]any{}, nil
}
