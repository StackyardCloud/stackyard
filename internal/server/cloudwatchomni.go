package server

import (
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/stackyard/stackyard/internal/awsmodels"
)

// Amazon CloudWatch Omni: rpc-v2-cbor (and awsJson1_0) through cbor_rpc.go,
// service CloudWatchOmniFrontend, signed cloudwatch. CloudWatch itself shares
// the signing name, so only this service's exact /service/... paths and its
// X-Amz-Target prefix are claimed; everything else stays with CloudWatch.
//
// Domains (account or organization) hold spaces; spaces hold access grants,
// access profiles, alerts and dashboards. Telemetry queries, fields, alert
// rules and the context graph read CloudWatch Logs log groups and CloudWatch
// alarms from their stores, always with this store's lock released.

const (
	cwoAccount = "123456789012"
	cwoRegion  = "us-east-1"
	cwoOrgID   = "o-stackyard01"
	cwoCaller  = "arn:aws:iam::123456789012:root"
	// ponytail: flat per-account caps on every collection; real quotas are
	// per domain or space, which only matters past these sizes.
	cwoMaxDomains      = 20
	cwoMaxSpaces       = 100
	cwoMaxGrants       = 500
	cwoMaxProfiles     = 200
	cwoMaxAlerts       = 200
	cwoMaxDashboards   = 200
	cwoMaxViews        = 200
	cwoMaxIntegrations = 50
	cwoMaxSessions     = 50
	cwoMaxQueries      = 200
	cwoMaxTags         = 50
	// Lists a record keeps (scoped actions, notification rules, attributes).
	cwoMaxItems = 25
)

var cwoAPI = &cborAPI{
	service: "CloudWatchOmniFrontend", namespace: "com.amazonaws.cloudwatchomni", signing: "cloudwatch", host: "cloudwatch-omni.",
	messageKey: "message", invalid: cwoInvalid, model: awsmodels.CloudWatchOmniModel,
}

func init() {
	cwoAPI.handlers = map[string]cborHandler{
		"CreateAccessGrant":                      (*Server).cwoCreateAccessGrant,
		"CreateAccessProfile":                    (*Server).cwoCreateAccessProfile,
		"CreateAlert":                            (*Server).cwoCreateAlert,
		"CreateDomain":                           (*Server).cwoCreateDomain,
		"CreateDomainAccessGrantForOrganization": (*Server).cwoCreateOrgGrant,
		"CreateDomainForOrganization":            (*Server).cwoCreateOrgDomain,
		"CreateIntegration":                      (*Server).cwoCreateIntegration,
		"CreateOmniDashboard":                    (*Server).cwoCreateDashboard,
		"CreateOneTimeDeepLinkCode":              (*Server).cwoCreateDeepLink,
		"CreateSpace":                            (*Server).cwoCreateSpace,
		"CreateView":                             (*Server).cwoCreateView,
		"DeleteAccessGrant":                      (*Server).cwoDeleteAccessGrant,
		"DeleteAccessProfile":                    (*Server).cwoDeleteAccessProfile,
		"DeleteAlert":                            (*Server).cwoDeleteAlert,
		"DeleteDomain":                           (*Server).cwoDeleteDomain,
		"DeleteDomainAccessGrantForOrganization": (*Server).cwoDeleteOrgGrant,
		"DeleteDomainForOrganization":            (*Server).cwoDeleteOrgDomain,
		"DeleteIntegration":                      (*Server).cwoDeleteIntegration,
		"DeleteOmniDashboard":                    (*Server).cwoDeleteDashboard,
		"DeleteSpace":                            (*Server).cwoDeleteSpace,
		"DeleteView":                             (*Server).cwoDeleteView,
		"GetAccessGrant":                         (*Server).cwoGetAccessGrant,
		"GetAccessProfile":                       (*Server).cwoGetAccessProfile,
		"GetAlert":                               (*Server).cwoGetAlert,
		"GetContextGraph":                        (*Server).cwoGetContextGraph,
		"GetDomain":                              (*Server).cwoGetDomain,
		"GetDomainAccessGrantForOrganization":    (*Server).cwoGetOrgGrant,
		"GetDomainForOrganization":               (*Server).cwoGetOrgDomain,
		"GetIntegration":                         (*Server).cwoGetIntegration,
		"GetIntelligenceConfiguration":           (*Server).cwoGetIntelligence,
		"GetOmniDashboard":                       (*Server).cwoGetDashboard,
		"GetSpace":                               (*Server).cwoGetSpace,
		"GetSpaceCredentialsForOrganization":     (*Server).cwoGetOrgSpaceCredentials,
		"GetSpaceDataAccess":                     (*Server).cwoGetSpaceDataAccess,
		"GetTelemetryQueryResults":               (*Server).cwoGetQueryResults,
		"GetView":                                (*Server).cwoGetView,
		"ListAccessGrants":                       (*Server).cwoListAccessGrants,
		"ListAccessProfiles":                     (*Server).cwoListAccessProfiles,
		"ListAlerts":                             (*Server).cwoListAlerts,
		"ListDomainAccessGrantsForOrganization":  (*Server).cwoListOrgGrants,
		"ListDomains":                            (*Server).cwoListDomains,
		"ListIntegrations":                       (*Server).cwoListIntegrations,
		"ListOmniDashboards":                     (*Server).cwoListDashboards,
		"ListSpaces":                             (*Server).cwoListSpaces,
		"ListSpacesForOrganization":              (*Server).cwoListOrgSpaces,
		"ListTelemetryFields":                    (*Server).cwoListTelemetryFields,
		"ListTelemetryQuerySessions":             (*Server).cwoListSessions,
		"ListViews":                              (*Server).cwoListViews,
		"PutIntelligenceConfiguration":           (*Server).cwoPutIntelligence,
		"SearchPrincipals":                       (*Server).cwoSearchPrincipals,
		"StartTelemetryQuery":                    (*Server).cwoStartQuery,
		"StartTelemetryQuerySession":             (*Server).cwoStartSession,
		"StopTelemetryQuery":                     (*Server).cwoStopQuery,
		"StopTelemetryQuerySession":              (*Server).cwoStopSession,
		"UpdateAccessProfile":                    (*Server).cwoUpdateAccessProfile,
		"UpdateAlert":                            (*Server).cwoUpdateAlert,
		"UpdateDomain":                           (*Server).cwoUpdateDomain,
		"UpdateDomainForOrganization":            (*Server).cwoUpdateOrgDomain,
		"UpdateIntegration":                      (*Server).cwoUpdateIntegration,
		"UpdateOmniDashboard":                    (*Server).cwoUpdateDashboard,
		"UpdateSpace":                            (*Server).cwoUpdateSpace,
		"UpdateView":                             (*Server).cwoUpdateView,
	}
}

func (s *Server) handleCloudWatchOmniRouter(w http.ResponseWriter, r *http.Request) bool {
	return s.cborServe(w, r, cwoAPI)
}

// ---- errors ----

func cwoInvalid(msg string) *cborErr {
	return cborErrorf(http.StatusBadRequest, "ValidationException", "%s", msg)
}

func cwoNotFound(kind, id string) *cborErr {
	return cborErrorf(http.StatusNotFound, "ResourceNotFoundException", "%s %s was not found", kind, id).
		with("resourceType", kind).with("resourceId", id)
}

func cwoConflict(kind, id, format string, args ...any) *cborErr {
	return cborErrorf(http.StatusConflict, "ConflictException", format, args...).
		with("resourceType", kind).with("resourceId", id)
}

func cwoQuota(format string, args ...any) *cborErr {
	return cborErrorf(http.StatusPaymentRequired, "ServiceQuotaExceededException", format, args...)
}

func cwoDenied(format string, args ...any) *cborErr {
	return cborErrorf(http.StatusForbidden, "AccessDeniedException", format, args...)
}

// ---- store ----

type cwoStore struct {
	mu           sync.Mutex
	now          func() time.Time
	step         time.Duration // how long a query or integration setup runs
	domains      map[string]*cwoDomain
	spaces       map[string]*cwoSpace
	grants       map[string]*cwoGrant
	profiles     map[string]*cwoProfile
	alerts       map[string]*cwoAlert
	dashboards   map[string]*cwoDashboard
	views        map[string]*cwoView
	integrations map[string]*cwoIntegration
	intel        *cwoIntel
	sessions     map[string]*cwoSession
	queries      map[string]*cwoQuery
	queryOrder   []string
	tokens       cborTokens
}

func newCloudWatchOmniStore() *cwoStore {
	return &cwoStore{
		// ponytail: queries and integration setups run three seconds, long
		// enough to watch Running and stop a query.
		now: time.Now, step: 3 * time.Second,
		domains: map[string]*cwoDomain{}, spaces: map[string]*cwoSpace{}, grants: map[string]*cwoGrant{},
		profiles: map[string]*cwoProfile{}, alerts: map[string]*cwoAlert{}, dashboards: map[string]*cwoDashboard{},
		views: map[string]*cwoView{}, integrations: map[string]*cwoIntegration{},
		sessions: map[string]*cwoSession{}, queries: map[string]*cwoQuery{},
	}
}

func cwoARN(kind, id string) string {
	return "arn:aws:cloudwatch-omni:" + cwoRegion + ":" + cwoAccount + ":" + kind + "/" + id
}

// replayLocked returns the resource ID an earlier call with the same
// clientToken made, or a conflict when the token came with other input.
func (st *cwoStore) replayLocked(op string, in map[string]any) (string, *cborErr) {
	id, hit, mismatch := st.tokens.lookup(op, cborStr(in, "clientToken"), in)
	if mismatch {
		return "", cborErrorf(http.StatusConflict, "ConflictException", "clientToken was already used with different parameters")
	}
	if !hit {
		return "", nil
	}
	return id, nil
}

func cwoTags(in map[string]any) (map[string]string, *cborErr) {
	raw := cborObj(in, "tags")
	if len(raw) > cwoMaxTags {
		return nil, cwoInvalid("a resource can have at most 50 tags")
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		s, _ := v.(string)
		out[k] = s
	}
	return out, nil
}

func cwoTagsOut(tags map[string]string) map[string]any {
	out := make(map[string]any, len(tags))
	for k, v := range tags {
		out[k] = v
	}
	return out
}

// cwoPageOf slices sorted items by the request's nextToken and maxResults.
func cwoPageOf[T any](in map[string]any, items []T, def int) ([]T, string, *cborErr) {
	start, end, next, err := cborPage(cborStr(in, "nextToken"), len(items), cborNum(in, "maxResults", def), cwoInvalid)
	if err != nil {
		return nil, "", err
	}
	return items[start:end], next, nil
}

// ---- domains ----

type cwoDomain struct {
	id, arn, name       string
	providers           []string
	idcInstance, idcApp string
	org                 bool
	roleArn             string
	created, updated    time.Time
	tags                map[string]string
}

func (d *cwoDomain) payload() map[string]any {
	out := map[string]any{
		"domainId": d.id, "domainArn": d.arn, "name": d.name, "identityProviders": cborAnyStrings(d.providers),
		"domainEndpointUrl": "https://" + d.id + ".omni.cloudwatch." + cwoRegion + ".on.aws", "customEndpointUrls": []any{},
		"region": cwoRegion, "status": "ACTIVE", "createdAt": cborEpoch(d.created), "updatedAt": cborEpoch(d.updated),
	}
	if d.idcInstance != "" {
		out["identityProviderConfiguration"] = map[string]any{"identityCenterConfiguration": map[string]any{"identityCenterInstanceArn": d.idcInstance}}
		out["identityCenterApplicationArn"] = d.idcApp
	}
	if d.org {
		out["organizationId"], out["ownerAccountId"], out["domainAccessRoleArn"] = cwoOrgID, cwoAccount, d.roleArn
	}
	return out
}

func (d *cwoDomain) summary() map[string]any {
	out := d.payload()
	out["identityCenterInstanceArn"] = d.idcInstance
	if d.idcInstance == "" {
		delete(out, "identityCenterInstanceArn")
	}
	return out
}

func (d *cwoDomain) hasProvider(p string) bool { return slices.Contains(d.providers, p) }

// cwoIdentity checks that IDC is listed exactly when an Identity Center
// instance is configured, and returns the de-duplicated provider list.
func cwoIdentity(providers []string, instance string) ([]string, *cborErr) {
	out := []string{}
	for _, p := range providers {
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil, cwoInvalid("identityProviders must list at least one identity provider")
	}
	if slices.Contains(out, "IDC") != (instance != "") {
		return nil, cwoInvalid("identityProviders includes IDC exactly when identityProviderConfiguration names an Identity Center instance")
	}
	return out, nil
}

func cwoIDCInstance(in map[string]any) (string, bool) {
	cfg, ok := in["identityProviderConfiguration"].(map[string]any)
	if !ok {
		return "", false
	}
	return cborStr(cborObj(cfg, "identityCenterConfiguration"), "identityCenterInstanceArn"), true
}

func (st *cwoStore) domainLocked(id string, org bool) (*cwoDomain, *cborErr) {
	d := st.domains[id]
	if d == nil || d.org != org {
		return nil, cwoNotFound("Domain", id)
	}
	return d, nil
}

func (st *cwoStore) createDomainLocked(op string, in map[string]any, org bool) (*cwoDomain, *cborErr) {
	if id, err := st.replayLocked(op, in); err != nil {
		return nil, err
	} else if d := st.domains[id]; id != "" && d != nil {
		return d, nil
	}
	name := cborStr(in, "name")
	instance, _ := cwoIDCInstance(in)
	providers, err := cwoIdentity(cborStrings(in, "identityProviders"), instance)
	if err != nil {
		return nil, err
	}
	tags, err := cwoTags(in)
	if err != nil {
		return nil, err
	}
	for _, d := range st.domains {
		if d.name == name {
			return nil, cwoConflict("Domain", d.id, "a domain named %s already exists", name)
		}
	}
	if len(st.domains) >= cwoMaxDomains {
		return nil, cwoQuota("an account can have at most %d domains", cwoMaxDomains)
	}
	now := st.now()
	id := "d-" + cborRandomID(10)
	d := &cwoDomain{
		id: id, arn: cwoARN("domain", id), name: name, providers: providers, idcInstance: instance,
		org: org, roleArn: cborStr(in, "domainAccessRoleArn"), created: now, updated: now, tags: tags,
	}
	if instance != "" {
		d.idcApp = "arn:aws:sso::" + cwoAccount + ":application/" + cwoIDCInstanceID(instance) + "/apl-" + cborRandomID(16)
	}
	st.domains[id] = d
	st.tokens.remember(op, cborStr(in, "clientToken"), in, id)
	return d, nil
}

// cwoIDCInstanceID is the ssoins-... part of an Identity Center instance ARN.
func cwoIDCInstanceID(instance string) string {
	if i := strings.LastIndex(instance, "/"); i >= 0 {
		return instance[i+1:]
	}
	return instance
}

func (st *cwoStore) updateDomainLocked(in map[string]any, org bool) (*cwoDomain, *cborErr) {
	d, err := st.domainLocked(cborStr(in, "domainId"), org)
	if err != nil {
		return nil, err
	}
	instance, set := cwoIDCInstance(in)
	if !set {
		instance = d.idcInstance
	}
	providers := d.providers
	if _, ok := in["identityProviders"]; ok {
		providers = cborStrings(in, "identityProviders")
	}
	providers, err = cwoIdentity(providers, instance)
	if err != nil {
		return nil, err
	}
	name := d.name
	if n := cborStr(in, "name"); n != "" && n != d.name {
		for _, other := range st.domains {
			if other.name == n {
				return nil, cwoConflict("Domain", other.id, "a domain named %s already exists", n)
			}
		}
		name = n
	}
	// Records are replaced, never edited in place: replies read them unlocked.
	updated := *d
	updated.name, updated.providers, updated.idcInstance, updated.updated = name, providers, instance, st.now()
	if instance != d.idcInstance {
		updated.idcApp = ""
		if instance != "" {
			updated.idcApp = "arn:aws:sso::" + cwoAccount + ":application/" + cwoIDCInstanceID(instance) + "/apl-" + cborRandomID(16)
		}
	}
	st.domains[d.id] = &updated
	return &updated, nil
}

func (st *cwoStore) deleteDomainLocked(id string, org bool) *cborErr {
	if _, err := st.domainLocked(id, org); err != nil {
		return err
	}
	for _, sp := range st.spaces {
		if sp.domainID == id {
			return cwoConflict("Domain", id, "domain %s still has space %s", id, sp.id)
		}
	}
	for _, g := range st.grants {
		if g.domainID == id {
			return cwoConflict("Domain", id, "domain %s still has access grant %s", id, g.id)
		}
	}
	delete(st.domains, id)
	return nil
}

func (s *Server) cwoCreateDomain(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	d, err := st.createDomainLocked("CreateDomain", req.in, false)
	if err != nil {
		return nil, err
	}
	return map[string]any{"domain": d.payload()}, nil
}

func (s *Server) cwoCreateOrgDomain(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	d, err := st.createDomainLocked("CreateDomainForOrganization", req.in, true)
	if err != nil {
		return nil, err
	}
	return map[string]any{"organizationDomain": d.payload()}, nil
}

func (s *Server) cwoGetDomain(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	d, err := st.domainLocked(cborStr(req.in, "domainId"), false)
	if err != nil {
		return nil, err
	}
	return map[string]any{"domain": d.payload()}, nil
}

func (s *Server) cwoGetOrgDomain(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	d, err := st.domainLocked(cborStr(req.in, "domainId"), true)
	if err != nil {
		return nil, err
	}
	return map[string]any{"organizationDomain": d.payload()}, nil
}

func (s *Server) cwoUpdateDomain(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	d, err := st.updateDomainLocked(req.in, false)
	if err != nil {
		return nil, err
	}
	return map[string]any{"domain": d.payload()}, nil
}

func (s *Server) cwoUpdateOrgDomain(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	d, err := st.updateDomainLocked(req.in, true)
	if err != nil {
		return nil, err
	}
	return map[string]any{"organizationDomain": d.payload()}, nil
}

func (s *Server) cwoDeleteDomain(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	return map[string]any{}, st.deleteDomainLocked(cborStr(req.in, "domainId"), false)
}

func (s *Server) cwoDeleteOrgDomain(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	return map[string]any{}, st.deleteDomainLocked(cborStr(req.in, "domainId"), true)
}

func (s *Server) cwoListDomains(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	matched := []*cwoDomain{}
	for _, d := range st.domains {
		if !d.org {
			matched = append(matched, d)
		}
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].id < matched[j].id })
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

// ---- spaces ----

type cwoSpace struct {
	id, name, domainID, roleArn, evalRole string
	strategy, kmsKey                      string
	created, updated                      time.Time
	tags                                  map[string]string
}

func (sp *cwoSpace) payload(st *cwoStore) map[string]any {
	out := map[string]any{
		"spaceId": sp.id, "name": sp.name, "spaceArn": cwoARN("space", sp.id), "region": cwoRegion, "ownerAccountId": cwoAccount,
		"dataAccessRoleArn": sp.roleArn, "status": "ACTIVE", "createdAt": cborEpoch(sp.created), "updatedAt": cborEpoch(sp.updated),
		"encryptionConfiguration": map[string]any{"encryptionStrategy": sp.strategy},
	}
	if d := st.domains[sp.domainID]; d != nil {
		out["domainArn"] = d.arn
	}
	if sp.evalRole != "" {
		out["agentCoreEvaluationRoleArn"] = sp.evalRole
	}
	if sp.kmsKey != "" {
		out["encryptionConfiguration"] = map[string]any{"encryptionStrategy": sp.strategy, "kmsKeyArn": sp.kmsKey}
	}
	return out
}

// cwoEncryption reads an encryptionConfiguration: a KMS key goes with
// CUSTOMER_MANAGED and only with it.
func cwoEncryption(in map[string]any) (string, string, *cborErr) {
	cfg, ok := in["encryptionConfiguration"].(map[string]any)
	if !ok {
		return "AWS_OWNED", "", nil
	}
	strategy, key := cborStr(cfg, "encryptionStrategy"), cborStr(cfg, "kmsKeyArn")
	if (strategy == "CUSTOMER_MANAGED") != (key != "") {
		return "", "", cwoInvalid("encryptionConfiguration.kmsKeyArn is required for CUSTOMER_MANAGED encryption and not allowed for AWS_OWNED")
	}
	return strategy, key, nil
}

func (st *cwoStore) spaceLocked(id string) (*cwoSpace, *cborErr) {
	sp := st.spaces[id]
	if sp == nil {
		return nil, cwoNotFound("Space", id)
	}
	return sp, nil
}

func (s *Server) cwoCreateSpace(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	if id, err := st.replayLocked("CreateSpace", req.in); err != nil {
		return nil, err
	} else if sp := st.spaces[id]; id != "" && sp != nil {
		return map[string]any{"space": sp.payload(st)}, nil
	}
	domainID, name := cborStr(req.in, "domainId"), cborStr(req.in, "name")
	if st.domains[domainID] == nil {
		return nil, cwoNotFound("Domain", domainID)
	}
	strategy, key, err := cwoEncryption(req.in)
	if err != nil {
		return nil, err
	}
	tags, err := cwoTags(req.in)
	if err != nil {
		return nil, err
	}
	for _, other := range st.spaces {
		if other.domainID == domainID && other.name == name {
			return nil, cwoConflict("Space", other.id, "domain %s already has a space named %s", domainID, name)
		}
	}
	if len(st.spaces) >= cwoMaxSpaces {
		return nil, cwoQuota("an account can have at most %d spaces", cwoMaxSpaces)
	}
	now := st.now()
	sp := &cwoSpace{
		id: uuid.NewString(), name: name, domainID: domainID, roleArn: cborStr(req.in, "dataAccessRoleArn"),
		evalRole: cborStr(req.in, "agentCoreEvaluationRoleArn"), strategy: strategy, kmsKey: key, created: now, updated: now, tags: tags,
	}
	st.spaces[sp.id] = sp
	st.tokens.remember("CreateSpace", cborStr(req.in, "clientToken"), req.in, sp.id)
	return map[string]any{"space": sp.payload(st)}, nil
}

func (s *Server) cwoGetSpace(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, err := st.spaceLocked(cborStr(req.in, "spaceId"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"space": sp.payload(st)}, nil
}

func (s *Server) cwoUpdateSpace(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, err := st.spaceLocked(cborStr(req.in, "spaceId"))
	if err != nil {
		return nil, err
	}
	updated := *sp
	if n := cborStr(req.in, "name"); n != "" && n != sp.name {
		for _, other := range st.spaces {
			if other.domainID == sp.domainID && other.name == n {
				return nil, cwoConflict("Space", other.id, "domain %s already has a space named %s", sp.domainID, n)
			}
		}
		updated.name = n
	}
	if r, ok := req.in["agentCoreEvaluationRoleArn"].(string); ok {
		updated.evalRole = r
	}
	if _, ok := req.in["encryptionConfiguration"]; ok {
		if updated.strategy, updated.kmsKey, err = cwoEncryption(req.in); err != nil {
			return nil, err
		}
	}
	updated.updated = st.now()
	st.spaces[sp.id] = &updated
	return map[string]any{"space": updated.payload(st)}, nil
}

// cwoDeleteSpace removes a space and everything it holds.
func (s *Server) cwoDeleteSpace(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	id := cborStr(req.in, "spaceId")
	if _, err := st.spaceLocked(id); err != nil {
		return nil, err
	}
	for gid, g := range st.grants {
		if g.spaceID == id {
			delete(st.grants, gid)
		}
	}
	for pid, p := range st.profiles {
		if p.spaceID == id {
			delete(st.profiles, pid)
		}
	}
	for aid, a := range st.alerts {
		if a.spaceID == id {
			delete(st.alerts, aid)
		}
	}
	for did, d := range st.dashboards {
		if d.spaceID == id {
			delete(st.dashboards, did)
		}
	}
	delete(st.spaces, id)
	return map[string]any{}, nil
}

func (st *cwoStore) listSpacesLocked(in map[string]any, keep func(*cwoSpace) bool) (map[string]any, *cborErr) {
	matched := []*cwoSpace{}
	for _, sp := range st.spaces {
		if keep(sp) {
			matched = append(matched, sp)
		}
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].id < matched[j].id })
	page, next, err := cwoPageOf(in, matched, 100)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, len(page))
	for _, sp := range page {
		items = append(items, sp.payload(st))
	}
	return map[string]any{"items": items, "nextToken": next}, nil
}

func (s *Server) cwoListSpaces(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	domainID := cborStr(req.in, "domainId")
	return st.listSpacesLocked(req.in, func(sp *cwoSpace) bool {
		d := st.domains[sp.domainID]
		return d != nil && !d.org && (domainID == "" || sp.domainID == domainID)
	})
}

func (s *Server) cwoListOrgSpaces(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.listSpacesLocked(req.in, func(sp *cwoSpace) bool {
		d := st.domains[sp.domainID]
		return d != nil && d.org
	})
}
