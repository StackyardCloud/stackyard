package server

import (
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

// CloudWatch Omni access: space and organization access grants, access
// profiles, Identity Center principal search, deep-link codes and the
// temporary credentials a space hands out.

type cwoGrant struct {
	id, name, domainID, spaceID string
	org                         bool
	principal                   map[string]any // conformed input; never edited in place
	permission                  string
	scoped                      []any
	created, updated            time.Time
	tags                        map[string]string
}

func (g *cwoGrant) payload() map[string]any {
	out := g.summary()
	out["createdBy"], out["createdAt"], out["updatedAt"] = cwoCaller, cborEpoch(g.created), cborEpoch(g.updated)
	out["accountId"] = cwoAccount
	if len(g.scoped) > 0 {
		out["scopedActions"] = g.scoped
	}
	return out
}

func (g *cwoGrant) summary() map[string]any {
	out := map[string]any{
		"grantId": g.id, "grantArn": cwoARN("access-grant", g.id), "name": g.name, "domainId": g.domainID,
		"principal": g.principal, "permission": g.permission, "grantType": "CUSTOMER_MANAGED",
		"createdAt": cborEpoch(g.created), "updatedAt": cborEpoch(g.updated),
	}
	if !g.org {
		out["spaceId"] = g.spaceID
	}
	return out
}

func (st *cwoStore) grantLocked(id string, org bool) (*cwoGrant, *cborErr) {
	g := st.grants[id]
	if g == nil || g.org != org {
		return nil, cwoNotFound("AccessGrant", id)
	}
	return g, nil
}

// checkPrincipalLocked checks a grant principal against the domain's identity
// providers and, for profiles and alerts, against the space's contents.
func (st *cwoStore) checkPrincipalLocked(d *cwoDomain, spaceID string, p map[string]any) *cborErr {
	kind, id := cborStr(p, "principalType"), cborStr(p, "principalId")
	if id == "" && kind != "IAM_ROOT" {
		return cwoInvalid("principal.principalId is required for principal type " + kind)
	}
	switch kind {
	case "IDC_USER", "IDC_GROUP":
		if !d.hasProvider("IDC") {
			return cwoInvalid("domain " + d.id + " doesn't use IAM Identity Center")
		}
	case "IAM_USER", "IAM_ROLE", "IAM_ROOT":
		if !d.hasProvider("IAM") {
			return cwoInvalid("domain " + d.id + " doesn't use IAM")
		}
	case "ACCESS_PROFILE":
		if p := st.profiles[id]; p == nil || p.spaceID != spaceID {
			return cwoNotFound("AccessProfile", id)
		}
	case "ALERT":
		if a := st.alerts[id]; a == nil || a.spaceID != spaceID {
			return cwoNotFound("Alert", id)
		}
	}
	if len(cborList(p, "principalAttributes")) > cwoMaxItems {
		return cwoInvalid("principal.principalAttributes can have at most 25 entries")
	}
	return nil
}

// cwoScoped checks scoped actions: CUSTOM grants need them, others take none,
// and row filters need the signal types they apply to.
func cwoScoped(permission string, scoped []any) *cborErr {
	if (permission == "CUSTOM") != (len(scoped) > 0) {
		return cwoInvalid("scopedActions are required for CUSTOM permission and not allowed otherwise")
	}
	if len(scoped) > cwoMaxItems {
		return cwoInvalid("an access grant can have at most 25 scopedActions")
	}
	for _, item := range scoped {
		sa, _ := item.(map[string]any)
		if len(cborList(sa, "actions")) > cwoMaxItems*4 || len(cborList(sa, "resources")) > cwoMaxItems {
			return cwoInvalid("a scoped action can list at most 100 actions and 25 resources")
		}
		for _, r := range cborList(sa, "resources") {
			res, _ := r.(map[string]any)
			if len(cborList(res, "rowScopeGroups")) > 0 && len(cborList(res, "signalTypes")) == 0 {
				return cwoInvalid("resources with rowScopeGroups must set signalTypes")
			}
		}
	}
	return nil
}

func (st *cwoStore) createGrantLocked(op string, in map[string]any, org bool) (*cwoGrant, *cborErr) {
	if id, err := st.replayLocked(op, in); err != nil {
		return nil, err
	} else if g := st.grants[id]; id != "" && g != nil {
		return g, nil
	}
	d, err := st.domainLocked(cborStr(in, "domainId"), org)
	if err != nil {
		return nil, err
	}
	spaceID, name, permission := cborStr(in, "spaceId"), cborStr(in, "name"), cborStr(in, "permission")
	if !org {
		sp, err := st.spaceLocked(spaceID)
		if err != nil {
			return nil, err
		}
		if sp.domainID != d.id {
			return nil, cwoInvalid("space " + spaceID + " is not in domain " + d.id)
		}
	}
	principal := cborObj(in, "principal")
	if err := st.checkPrincipalLocked(d, spaceID, principal); err != nil {
		return nil, err
	}
	scoped := cborList(in, "scopedActions")
	if err := cwoScoped(permission, scoped); err != nil {
		return nil, err
	}
	tags, err := cwoTags(in)
	if err != nil {
		return nil, err
	}
	for _, g := range st.grants {
		if g.domainID == d.id && g.spaceID == spaceID && g.name == name {
			return nil, cwoConflict("AccessGrant", g.id, "an access grant named %s already exists", name)
		}
	}
	if len(st.grants) >= cwoMaxGrants {
		return nil, cwoQuota("an account can have at most %d access grants", cwoMaxGrants)
	}
	now := st.now()
	g := &cwoGrant{
		id: uuid.NewString(), name: name, domainID: d.id, spaceID: spaceID, org: org, principal: principal,
		permission: permission, scoped: scoped, created: now, updated: now, tags: tags,
	}
	if org {
		g.spaceID = ""
	}
	st.grants[g.id] = g
	st.tokens.remember(op, cborStr(in, "clientToken"), in, g.id)
	return g, nil
}

func (st *cwoStore) listGrantsLocked(in map[string]any, org bool) (map[string]any, *cborErr) {
	domainID, spaceID := cborStr(in, "domainId"), cborStr(in, "spaceId")
	principalID, principalType, permission := cborStr(in, "principalId"), cborStr(in, "principalType"), cborStr(in, "permission")
	matched := []*cwoGrant{}
	for _, g := range st.grants {
		switch {
		case g.org != org,
			domainID != "" && g.domainID != domainID,
			spaceID != "" && g.spaceID != spaceID,
			principalID != "" && cborStr(g.principal, "principalId") != principalID,
			principalType != "" && cborStr(g.principal, "principalType") != principalType,
			permission != "" && g.permission != permission:
			continue
		}
		matched = append(matched, g)
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].id < matched[j].id })
	page, next, err := cwoPageOf(in, matched, 100)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, len(page))
	for _, g := range page {
		items = append(items, g.summary())
	}
	return map[string]any{"items": items, "nextToken": next}, nil
}

func (s *Server) cwoCreateAccessGrant(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	g, err := st.createGrantLocked("CreateAccessGrant", req.in, false)
	if err != nil {
		return nil, err
	}
	return map[string]any{"accessGrant": g.payload()}, nil
}

func (s *Server) cwoCreateOrgGrant(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	g, err := st.createGrantLocked("CreateDomainAccessGrantForOrganization", req.in, true)
	if err != nil {
		return nil, err
	}
	return map[string]any{"accessGrant": g.payload()}, nil
}

func (s *Server) cwoGetAccessGrant(req cborRequest) (map[string]any, *cborErr) {
	return s.cwoGetGrant(req, false)
}

func (s *Server) cwoGetOrgGrant(req cborRequest) (map[string]any, *cborErr) {
	return s.cwoGetGrant(req, true)
}

func (s *Server) cwoGetGrant(req cborRequest, org bool) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	g, err := st.grantLocked(cborStr(req.in, "grantId"), org)
	if err != nil {
		return nil, err
	}
	return map[string]any{"accessGrant": g.payload()}, nil
}

func (s *Server) cwoDeleteAccessGrant(req cborRequest) (map[string]any, *cborErr) {
	return s.cwoDeleteGrant(req, false)
}

func (s *Server) cwoDeleteOrgGrant(req cborRequest) (map[string]any, *cborErr) {
	return s.cwoDeleteGrant(req, true)
}

func (s *Server) cwoDeleteGrant(req cborRequest, org bool) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	g, err := st.grantLocked(cborStr(req.in, "grantId"), org)
	if err != nil {
		return nil, err
	}
	delete(st.grants, g.id)
	return map[string]any{}, nil
}

func (s *Server) cwoListAccessGrants(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.listGrantsLocked(req.in, false)
}

func (s *Server) cwoListOrgGrants(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.listGrantsLocked(req.in, true)
}

// ---- access profiles ----

type cwoProfile struct {
	id, spaceID, name, description string
	created, updated               time.Time
	tags                           map[string]string
}

func (p *cwoProfile) payload() map[string]any {
	return map[string]any{
		"profileId": p.id, "spaceId": p.spaceID, "arn": cwoARN("space/"+p.spaceID+"/access-profile", p.id), "name": p.name,
		"description": p.description, "createdAt": cborEpoch(p.created), "updatedAt": cborEpoch(p.updated),
		"assumeStatus": "ALLOWED", "profileType": "CUSTOMER_MANAGED",
	}
}

func (st *cwoStore) profileLocked(spaceID, id string) (*cwoProfile, *cborErr) {
	if _, err := st.spaceLocked(spaceID); err != nil {
		return nil, err
	}
	p := st.profiles[id]
	if p == nil || p.spaceID != spaceID {
		return nil, cwoNotFound("AccessProfile", id)
	}
	return p, nil
}

func (st *cwoStore) profileNameTakenLocked(spaceID, name string) *cborErr {
	for _, p := range st.profiles {
		if p.spaceID == spaceID && p.name == name {
			return cwoConflict("AccessProfile", p.id, "space %s already has an access profile named %s", spaceID, name)
		}
	}
	return nil
}

func (s *Server) cwoCreateAccessProfile(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	if id, err := st.replayLocked("CreateAccessProfile", req.in); err != nil {
		return nil, err
	} else if p := st.profiles[id]; id != "" && p != nil {
		return map[string]any{"accessProfile": p.payload()}, nil
	}
	spaceID, name := cborStr(req.in, "spaceId"), cborStr(req.in, "name")
	if _, err := st.spaceLocked(spaceID); err != nil {
		return nil, err
	}
	if err := st.profileNameTakenLocked(spaceID, name); err != nil {
		return nil, err
	}
	tags, err := cwoTags(req.in)
	if err != nil {
		return nil, err
	}
	if len(st.profiles) >= cwoMaxProfiles {
		return nil, cwoQuota("an account can have at most %d access profiles", cwoMaxProfiles)
	}
	now := st.now()
	p := &cwoProfile{id: "ap-" + cborRandomID(16), spaceID: spaceID, name: name, description: cborStr(req.in, "description"), created: now, updated: now, tags: tags}
	st.profiles[p.id] = p
	st.tokens.remember("CreateAccessProfile", cborStr(req.in, "clientToken"), req.in, p.id)
	return map[string]any{"accessProfile": p.payload()}, nil
}

func (s *Server) cwoGetAccessProfile(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	p, err := st.profileLocked(cborStr(req.in, "spaceId"), cborStr(req.in, "profileId"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"accessProfile": p.payload()}, nil
}

func (s *Server) cwoUpdateAccessProfile(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	p, err := st.profileLocked(cborStr(req.in, "spaceId"), cborStr(req.in, "profileId"))
	if err != nil {
		return nil, err
	}
	updated := *p
	if n := cborStr(req.in, "name"); n != "" && n != p.name {
		if err := st.profileNameTakenLocked(p.spaceID, n); err != nil {
			return nil, err
		}
		updated.name = n
	}
	if d, ok := req.in["description"].(string); ok {
		updated.description = d
	}
	updated.updated = st.now()
	st.profiles[p.id] = &updated
	return map[string]any{"accessProfile": updated.payload()}, nil
}

// cwoDeleteAccessProfile refuses while alerts run as the profile, and drops
// the grants made to it.
func (s *Server) cwoDeleteAccessProfile(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	p, err := st.profileLocked(cborStr(req.in, "spaceId"), cborStr(req.in, "profileId"))
	if err != nil {
		return nil, err
	}
	for _, a := range st.alerts {
		if a.profileID == p.id {
			return nil, cwoConflict("AccessProfile", p.id, "alert %s runs as access profile %s", a.id, p.id)
		}
	}
	for gid, g := range st.grants {
		if cborStr(g.principal, "principalType") == "ACCESS_PROFILE" && cborStr(g.principal, "principalId") == p.id {
			delete(st.grants, gid)
		}
	}
	delete(st.profiles, p.id)
	return map[string]any{}, nil
}

func (s *Server) cwoListAccessProfiles(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	spaceID := cborStr(req.in, "spaceId")
	if _, err := st.spaceLocked(spaceID); err != nil {
		return nil, err
	}
	matched := []*cwoProfile{}
	for _, p := range st.profiles {
		if p.spaceID == spaceID {
			matched = append(matched, p)
		}
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].id < matched[j].id })
	page, next, err := cwoPageOf(req.in, matched, 100)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, len(page))
	for _, p := range page {
		items = append(items, p.payload())
	}
	return map[string]any{"items": items, "nextToken": next}, nil
}

// ---- Identity Center directory, deep links, credentials ----

// cwoDirectory is the Identity Center directory domains with IDC search.
var cwoDirectory = []map[string]any{
	{"principalId": "906716a1f2-alice", "principalType": "USER", "displayName": "Alice Rivera", "userName": "alice"},
	{"principalId": "906716a1f2-bruno", "principalType": "USER", "displayName": "Bruno Okafor", "userName": "bruno"},
	{"principalId": "906716a1f2-chen", "principalType": "USER", "displayName": "Chen Wei", "userName": "chen"},
	{"principalId": "906716a1f2-oncall", "principalType": "GROUP", "displayName": "On-call engineers", "description": "Pager rotation"},
	{"principalId": "906716a1f2-sre", "principalType": "GROUP", "displayName": "SRE", "description": "Site reliability engineering"},
}

func (s *Server) cwoSearchPrincipals(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	d, err := st.domainLocked(cborStr(req.in, "domainId"), false)
	if err != nil {
		d, err = st.domainLocked(cborStr(req.in, "domainId"), true)
	}
	idc := err == nil && d.hasProvider("IDC")
	st.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if !idc {
		return nil, cwoInvalid("domain " + d.id + " isn't configured with IAM Identity Center")
	}
	q := strings.ToLower(cborStr(req.in, "searchQuery"))
	matched := []map[string]any{}
	for _, p := range cwoDirectory {
		if strings.Contains(strings.ToLower(cborStr(p, "displayName")), q) || strings.Contains(strings.ToLower(cborStr(p, "userName")), q) {
			matched = append(matched, p)
		}
	}
	page, next, err := cwoPageOf(req.in, matched, 100)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, len(page))
	for _, p := range page {
		items = append(items, p)
	}
	return map[string]any{"results": items, "nextToken": next}, nil
}

func (s *Server) cwoCreateDeepLink(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	d, err := st.domainLocked(cborStr(req.in, "domainId"), false)
	if err != nil {
		d, err = st.domainLocked(cborStr(req.in, "domainId"), true)
	}
	var endpoint string
	if err == nil {
		endpoint = cborStr(d.payload(), "domainEndpointUrl")
	}
	now := st.now()
	st.mu.Unlock()
	if err != nil {
		return nil, err
	}
	redirect := cborStr(req.in, "redirectUrl")
	if redirect != "" && !strings.HasPrefix(redirect, "/") && !strings.HasPrefix(redirect, endpoint+"/") {
		return nil, cwoInvalid("redirectUrl must be a path or a URL on the domain endpoint")
	}
	code := cborRandomID(32)
	link := endpoint + "/deeplink?code=" + code
	if redirect != "" {
		link += "&redirect=" + strings.TrimPrefix(redirect, endpoint)
	}
	ttl := time.Duration(cborNum(req.in, "ttlSeconds", 300)) * time.Second
	return map[string]any{"code": code, "deepLinkUrl": link, "expiresAt": cborEpoch(now.Add(ttl))}, nil
}

// cwoCredentials mints temporary credentials for a space session.
func cwoCredentials(expires time.Time) map[string]any {
	secret := make([]byte, 30)
	session := make([]byte, 96)
	_, _ = rand.Read(secret)
	_, _ = rand.Read(session)
	return map[string]any{
		"accessKeyId": "ASIA" + strings.ToUpper(cborRandomID(16)), "secretAccessKey": base64.StdEncoding.EncodeToString(secret),
		"sessionToken": base64.StdEncoding.EncodeToString(session), "expiration": cborEpoch(expires),
	}
}

// cwoGrantable lists the action prefixes a space can confer.
var cwoGrantable = []string{"cloudwatch:", "logs:", "xray:", "aps:", "cloudwatch-omni:"}

func (s *Server) cwoGetSpaceDataAccess(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	_, err := st.spaceLocked(cborStr(req.in, "spaceId"))
	now := st.now()
	st.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if len(cborList(req.in, "targetScopes")) > cwoMaxItems {
		return nil, cwoInvalid("targetScopes can list at most 25 scopes")
	}
	// Actions that can't be conferred are ignored; none at all is a denial.
	conferred := 0
	for _, t := range cborList(req.in, "targetScopes") {
		scope, _ := t.(map[string]any)
		for _, a := range cborStrings(scope, "actions") {
			for _, p := range cwoGrantable {
				if strings.HasPrefix(a, p) {
					conferred++
				}
			}
		}
	}
	if conferred == 0 {
		return nil, cwoDenied("none of the requested actions can be granted in this space")
	}
	duration := time.Duration(cborNum(req.in, "durationSeconds", 3600)) * time.Second
	return map[string]any{"credentials": cwoCredentials(now.Add(duration))}, nil
}

func (s *Server) cwoGetOrgSpaceCredentials(req cborRequest) (map[string]any, *cborErr) {
	ctx := cborObj(req.in, "context")
	spaceID, domainID := cborStr(ctx, "spaceId"), cborStr(ctx, "domainId")
	if (spaceID == "") == (domainID == "") {
		return nil, cwoInvalid("context must name exactly one of spaceId and domainId")
	}
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	if spaceID != "" {
		sp, err := st.spaceLocked(spaceID)
		if err != nil {
			return nil, err
		}
		domainID = sp.domainID
	}
	if _, err := st.domainLocked(domainID, true); err != nil {
		return nil, cborErrorf(http.StatusNotFound, "ResourceNotFoundException", "no organization domain holds the requested space or domain").
			with("resourceType", "Domain").with("resourceId", domainID)
	}
	return map[string]any{"credentials": cwoCredentials(st.now().Add(time.Hour))}, nil
}
