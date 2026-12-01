package server

import (
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"sort"
	"strings"
	"time"
)

// Registered services, agent space associations and their webhooks, the
// operator app and private connections. Registration secrets (client
// secrets, API keys, tokens, custom header values) are checked and dropped:
// nothing here stores or returns them. Webhook secrets are generated per
// webhook and returned once, by the call that creates the webhook.

type dvoaService struct {
	id, typ, name, kms, conn string
	connRefs                 []string // every private connection the registration uses
	details                  map[string]any
	authURL                  string
	tags                     map[string]string
	created, updated         time.Time
}

type dvoaAssoc struct {
	id, serviceID, kind, status string
	config, caps                map[string]any
	webhook                     *dvoaWebhook
	created, updated            time.Time
}

type dvoaWebhook struct{ id, url, typ string }

type dvoaAuth struct {
	flow, role, idcInstance, issuer, clientID, provider string
	created, updated                                    time.Time
}

type dvoaConn struct {
	name, typ, status, host, vpc, rgw, rcfg, dns string
	certExpiry                                   time.Time
	tags                                         map[string]string
	changed                                      time.Time
}

// dvoaClone deep-copies a stored JSON value so replies never share maps.
func dvoaClone(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, item := range t {
			out[k] = dvoaClone(item)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, item := range t {
			out[i] = dvoaClone(item)
		}
		return out
	}
	return v
}

func dvoaRandHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Registered services.

var dvoaAuthMethods = map[string]string{
	"oAuthClientCredentials": "oauth-client-credentials", "oAuth3LO": "oauth-3lo", "apiKey": "api-key",
	"bearerToken": "bearer-token", "customHeaders": "custom-headers", "authorizationDiscovery": "oauth-3lo",
}

// dvoaServiceDetails derives the details a registration returns: names,
// endpoints and the auth method in use, never the credentials themselves.
func dvoaServiceDetails(typ string, d map[string]any) (map[string]any, string, *dvoaErr) {
	authKind, auth := "", map[string]any{}
	if cfg := dvoaObj(d, "authorizationConfig"); cfg != nil && typ != "mcpserversigv4" && typ != "remoteagentsigv4" {
		k, obj, derr := dvoaUnion(d, "authorizationConfig")
		if derr != nil {
			return nil, "", derr
		}
		authKind, auth = k, obj
	}
	pick := func(keys ...string) map[string]any {
		out := map[string]any{}
		for _, k := range keys {
			if v, ok := d[k]; ok {
				out[k] = dvoaClone(v)
			}
		}
		return out
	}
	authURL := ""
	if authKind == "oAuth3LO" {
		authURL = dvoaStr(auth, "authorizationUrl")
	}
	switch typ {
	case "mcpserver", "mcpserverdatadog", "mcpserversplunk":
		out := pick("name", "endpoint", "description")
		out["authorizationMethod"] = dvoaAuthMethods[authKind]
		if authKind == "apiKey" {
			out["apiKeyHeader"] = dvoaStr(auth, "apiKeyHeader")
		}
		if authKind == "customHeaders" {
			names := []any{}
			for _, k := range dvoaSortedKeys(dvoaObj(auth, "headers")) {
				names = append(names, k)
			}
			out["customHeaderNames"] = names
		}
		return out, authURL, nil
	case "servicenow":
		return pick("instanceUrl"), authURL, nil
	case "gitlab":
		return pick("targetUrl", "tokenType", "groupId"), authURL, nil
	case "mcpservernewrelic":
		return map[string]any{"accountId": dvoaStr(auth, "accountId"), "region": dvoaStr(auth, "region")}, authURL, nil
	case "mcpservergrafana":
		return map[string]any{"endpoint": dvoaStr(d, "endpoint"), "authorizationMethod": dvoaAuthMethods[authKind]}, authURL, nil
	case "pagerduty":
		return pick("scopes"), authURL, nil
	case "azureidentity":
		return pick("tenantId", "clientId", "webIdentityRoleArn", "webIdentityTokenAudiences"), authURL, nil
	case "mcpserversigv4", "remoteagentsigv4":
		out := pick("name", "endpoint", "description")
		cfg := dvoaObj(d, "authorizationConfig")
		for _, k := range []string{"region", "service", "roleArn", "mcpRoleArn"} {
			if v := dvoaStr(cfg, k); v != "" {
				out[k] = v
			}
		}
		if typ == "mcpserversigv4" && out["roleArn"] == nil {
			out["roleArn"] = ""
		}
		return out, authURL, nil
	case "remoteagent":
		out := pick("name", "endpoint", "description")
		out["authorizationMethod"] = dvoaAuthMethods[authKind]
		if authKind == "apiKey" {
			out["apiKeyHeader"] = dvoaStr(auth, "apiKeyHeader")
		}
		return out, authURL, nil
	}
	return nil, authURL, nil // dynatrace, eventChannel: nothing beyond the type
}

func (svc *dvoaService) json() map[string]any {
	out := map[string]any{
		"serviceId": svc.id, "serviceType": svc.typ, "accessibleResources": []any{},
		"createdAt": dvoaISO(svc.created), "updatedAt": dvoaISO(svc.updated),
	}
	if svc.name != "" {
		out["name"] = svc.name
	}
	if svc.kms != "" {
		out["kmsKeyArn"] = svc.kms
	}
	if svc.conn != "" {
		out["privateConnectionName"] = svc.conn
	}
	if svc.details != nil {
		out["additionalServiceDetails"] = map[string]any{svc.typ: dvoaClone(svc.details)}
	}
	return out
}

func (s *Server) dvoaRegisterService(in map[string]any) (map[string]any, *dvoaErr) {
	typ := dvoaStr(in, "service")
	kind, d, derr := dvoaUnion(in, "serviceDetails")
	if derr != nil {
		return nil, derr
	}
	if kind != typ {
		return nil, dvoaValidation("serviceDetails must describe a %s service, not %s", typ, kind)
	}
	details, authURL, derr := dvoaServiceDetails(typ, d)
	if derr != nil {
		return nil, derr
	}
	tags := dvoaStringMap(in, "tags")
	if derr := dvoaCheckTags(tags); derr != nil {
		return nil, derr
	}
	name := dvoaStr(in, "name")
	if name == "" {
		name = dvoaStr(d, "name")
	}
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.services) >= dvoaMaxServices {
		return nil, dvoaQuota("An account can register at most %d services.", dvoaMaxServices)
	}
	st.tickConnsLocked(st.nowLocked())
	var refs []string
	for _, key := range []string{"privateConnectionName", "targetUrlPrivateConnectionName", "exchangeUrlPrivateConnectionName"} {
		if c := dvoaStr(in, key); c != "" {
			if conn := st.conns[c]; conn == nil || conn.status == "DELETE_IN_PROGRESS" {
				return nil, dvoaNotFound("Private connection %s was not found.", c)
			}
			refs = append(refs, c)
		}
	}
	now := st.nowLocked()
	svc := &dvoaService{id: typ + "-" + dvoaRandHex(8), typ: typ, name: name, kms: dvoaStr(in, "kmsKeyArn"),
		conn: dvoaStr(in, "privateConnectionName"), connRefs: refs, details: details, tags: tags, created: now, updated: now}
	if authURL != "" {
		svc.authURL = authURL + "?state=" + svc.id
	}
	st.services[svc.id] = svc
	out := map[string]any{"serviceId": svc.id, "tags": dvoaCopyTags(tags)}
	if svc.kms != "" {
		out["kmsKeyArn"] = svc.kms
	}
	if svc.authURL != "" {
		out["additionalStep"] = map[string]any{"oauth": map[string]any{"authorizationUrl": svc.authURL}}
	}
	return out, nil
}

func (s *Server) dvoaGetService(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	svc := st.services[dvoaStr(in, "serviceId")]
	if svc == nil {
		return nil, dvoaNotFound("Service %s was not found.", dvoaStr(in, "serviceId"))
	}
	return map[string]any{"service": svc.json(), "tags": dvoaCopyTags(svc.tags)}, nil
}

func (s *Server) dvoaListServices(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	filter := dvoaStr(in, "filterServiceType")
	var svcs []*dvoaService
	for _, id := range dvoaSortedKeys(st.services) {
		if svc := st.services[id]; filter == "" || svc.typ == filter {
			svcs = append(svcs, svc)
		}
	}
	start, end, next, derr := dvoaPage(len(svcs), dvoaStr(in, "nextToken"), dvoaInt(in, "maxResults", dvoaPageDefault))
	if derr != nil {
		return nil, derr
	}
	items := []any{}
	for _, svc := range svcs[start:end] {
		items = append(items, svc.json())
	}
	return dvoaWithNext(map[string]any{"services": items}, next), nil
}

func (s *Server) dvoaDeregisterService(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	id := dvoaStr(in, "serviceId")
	if st.services[id] == nil {
		return nil, dvoaNotFound("Service %s was not found.", id)
	}
	for _, spID := range dvoaSortedKeys(st.spaces) {
		for _, a := range st.spaces[spID].assocs {
			if a.serviceID == id {
				return nil, dvoaConflict("Service %s is still associated with agent space %s.", id, spID)
			}
		}
	}
	delete(st.services, id)
	return map[string]any{}, nil
}

// Associations.

// dvoaBuiltinService names the service ID an association of a kind that
// can't be registered through the API (AWS accounts and the console-connected
// integrations) uses.
func dvoaBuiltinService(kind string) string {
	switch kind {
	case "aws", "sourceAws", "sourceAwsOrg":
		return "aws"
	case "github", "slack", "msteams", "azure", "azuredevops", "releaseManagement":
		return kind
	}
	return ""
}

var dvoaWebhookTypes = map[string]string{
	"eventChannel": "hmac", "gitlab": "gitlab", "pagerduty": "pagerduty", "dynatrace": "apikey", "servicenow": "apikey",
}

func (a *dvoaAssoc) json(spaceID string) map[string]any {
	out := map[string]any{
		"agentSpaceId": spaceID, "associationId": a.id, "serviceId": a.serviceID, "status": a.status,
		"configuration": map[string]any{a.kind: dvoaClone(a.config)},
		"createdAt":     dvoaISO(a.created), "updatedAt": dvoaISO(a.updated),
	}
	if a.caps != nil {
		out["capabilities"] = dvoaClone(a.caps)
	}
	return out
}

func (w *dvoaWebhook) json() map[string]any {
	return map[string]any{"webhookUrl": w.url, "webhookId": w.id, "webhookType": w.typ}
}

// newWebhook creates the association's webhook and returns it with its
// secret: the only time the secret is ever returned.
func (a *dvoaAssoc) newWebhook() map[string]any {
	typ, ok := dvoaWebhookTypes[a.kind]
	if !ok {
		return nil
	}
	id := dvoaNewID()
	a.webhook = &dvoaWebhook{id: id, typ: typ, url: "https://webhooks.aidevops." + dvoaRegion + ".stackyard.localhost/v1/webhooks/" + id}
	out := a.webhook.json()
	if typ == "apikey" {
		out["apiKey"] = dvoaRandHex(24)
	} else {
		out["webhookSecret"] = dvoaRandHex(32)
	}
	return out
}

// checkAssocLocked checks an association's configuration against the
// service it names and the rest of the agent space.
func (st *dvoaStore) checkAssocLocked(sp *dvoaSpace, self *dvoaAssoc, serviceID, kind string, cfg map[string]any) *dvoaErr {
	if svc := st.services[serviceID]; svc != nil {
		want := svc.typ
		if want == "azureidentity" {
			want = "azure"
		}
		if want != kind {
			return dvoaValidation("service %s is a %s service; its configuration can't be %s", serviceID, svc.typ, kind)
		}
	} else if b := dvoaBuiltinService(kind); b == "" {
		return dvoaNotFound("Service %s was not found.", serviceID)
	} else if b != serviceID {
		return dvoaValidation("a %s configuration must use service ID %s", kind, b)
	}
	for _, a := range sp.assocs {
		if a == self {
			continue
		}
		acct := dvoaStr(cfg, "accountId")
		if (kind == "aws" || kind == "sourceAws") && (a.kind == "aws" || a.kind == "sourceAws") && dvoaStr(a.config, "accountId") == acct {
			return dvoaConflict("Account %s is already associated with this agent space.", acct)
		}
		if st.services[serviceID] != nil && a.serviceID == serviceID {
			return dvoaConflict("Service %s is already associated with this agent space.", serviceID)
		}
	}
	if rm := dvoaStr(cfg, "releaseManagementAssociationId"); rm != "" && sp.assocs[rm] == nil {
		return dvoaNotFound("Association %s was not found.", rm)
	}
	if kind == "releaseManagement" {
		_, access, derr := dvoaUnion(cfg, "networkAccess")
		if derr != nil {
			return derr
		}
		name := dvoaStr(access, "privateConnectionName")
		if c := st.conns[name]; c == nil || c.status == "DELETE_IN_PROGRESS" {
			return dvoaNotFound("Private connection %s was not found.", name)
		}
	}
	return nil
}

func dvoaAssocStatus(kind string) string {
	if kind == "aws" || kind == "sourceAws" {
		return "pending-confirmation" // until ValidateAwsAssociations checks its roles
	}
	return "valid"
}

func (s *Server) dvoaAssociateService(in map[string]any) (map[string]any, *dvoaErr) {
	kind, cfg, derr := dvoaUnion(in, "configuration")
	if derr != nil {
		return nil, derr
	}
	if derr := dvoaDocSize(in["capabilities"], "capabilities", dvoaMaxDocBytes); derr != nil {
		return nil, derr
	}
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, derr := st.spaceLocked(dvoaStr(in, "agentSpaceId"))
	if derr != nil {
		return nil, derr
	}
	if len(sp.assocs) >= dvoaMaxAssociations {
		return nil, dvoaQuota("An agent space can have at most %d associations.", dvoaMaxAssociations)
	}
	st.tickConnsLocked(st.nowLocked())
	serviceID := dvoaStr(in, "serviceId")
	if derr := st.checkAssocLocked(sp, nil, serviceID, kind, cfg); derr != nil {
		return nil, derr
	}
	now := st.nowLocked()
	a := &dvoaAssoc{id: dvoaNewID(), serviceID: serviceID, kind: kind, status: dvoaAssocStatus(kind), config: cfg,
		caps: dvoaObj(in, "capabilities"), created: now, updated: now}
	sp.assocs[a.id] = a
	out := map[string]any{"association": a.json(sp.id)}
	if hook := a.newWebhook(); hook != nil {
		out["webhook"] = hook
	}
	return out, nil
}

func (st *dvoaStore) assocLocked(in map[string]any) (*dvoaSpace, *dvoaAssoc, *dvoaErr) {
	sp, derr := st.spaceLocked(dvoaStr(in, "agentSpaceId"))
	if derr != nil {
		return nil, nil, derr
	}
	a := sp.assocs[dvoaStr(in, "associationId")]
	if a == nil {
		return nil, nil, dvoaNotFound("Association %s was not found.", dvoaStr(in, "associationId"))
	}
	return sp, a, nil
}

func (s *Server) dvoaGetAssociation(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, a, derr := st.assocLocked(in)
	if derr != nil {
		return nil, derr
	}
	return map[string]any{"association": a.json(sp.id)}, nil
}

func (s *Server) dvoaListAssociations(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, derr := st.spaceLocked(dvoaStr(in, "agentSpaceId"))
	if derr != nil {
		return nil, derr
	}
	want := map[string]bool{}
	for _, t := range strings.Split(dvoaStr(in, "filterServiceTypes"), ",") {
		if t = strings.TrimSpace(t); t != "" {
			want[t] = true
		}
	}
	var list []*dvoaAssoc
	for _, id := range dvoaSortedKeys(sp.assocs) {
		a := sp.assocs[id]
		typ := a.kind
		if svc := st.services[a.serviceID]; svc != nil {
			typ = svc.typ
		}
		if len(want) == 0 || want[typ] || want[a.kind] {
			list = append(list, a)
		}
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].created.Before(list[j].created) })
	start, end, next, derr := dvoaPage(len(list), dvoaStr(in, "nextToken"), dvoaInt(in, "maxResults", dvoaPageDefault))
	if derr != nil {
		return nil, derr
	}
	items := []any{}
	for _, a := range list[start:end] {
		items = append(items, a.json(sp.id))
	}
	return dvoaWithNext(map[string]any{"associations": items}, next), nil
}

func (s *Server) dvoaUpdateAssociation(in map[string]any) (map[string]any, *dvoaErr) {
	kind, cfg, derr := dvoaUnion(in, "configuration")
	if derr != nil {
		return nil, derr
	}
	if derr := dvoaDocSize(in["capabilities"], "capabilities", dvoaMaxDocBytes); derr != nil {
		return nil, derr
	}
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, a, derr := st.assocLocked(in)
	if derr != nil {
		return nil, derr
	}
	if kind != a.kind {
		return nil, dvoaValidation("an association's configuration stays %s; it can't become %s", a.kind, kind)
	}
	st.tickConnsLocked(st.nowLocked())
	if derr := st.checkAssocLocked(sp, a, a.serviceID, kind, cfg); derr != nil {
		return nil, derr
	}
	a.config, a.status, a.updated = cfg, dvoaAssocStatus(kind), st.nowLocked()
	if caps := dvoaObj(in, "capabilities"); caps != nil {
		a.caps = caps
	}
	out := map[string]any{"association": a.json(sp.id)}
	if a.webhook != nil {
		out["webhook"] = a.webhook.json()
	} else if hook := a.newWebhook(); hook != nil {
		out["webhook"] = hook
	}
	return out, nil
}

func (s *Server) dvoaDisassociateService(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, a, derr := st.assocLocked(in)
	if derr != nil {
		return nil, derr
	}
	for _, other := range sp.assocs {
		if dvoaStr(other.config, "releaseManagementAssociationId") == a.id {
			return nil, dvoaConflict("Association %s is used by association %s.", a.id, other.id)
		}
	}
	delete(sp.assocs, a.id)
	return map[string]any{}, nil
}

func (s *Server) dvoaListWebhooks(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	_, a, derr := st.assocLocked(in)
	if derr != nil {
		return nil, derr
	}
	hooks := []any{}
	if a.webhook != nil {
		hooks = append(hooks, a.webhook.json())
	}
	return map[string]any{"webhooks": hooks}, nil
}

// dvoaRoleExists checks a role ARN against Stackyard IAM. Callers must not
// hold the DevOps Agent lock.
func (s *Server) dvoaRoleExists(arn string) bool {
	rest, ok := strings.CutPrefix(arn, "arn:aws:iam::"+dvoaAccount+":role/")
	if !ok || rest == "" {
		return false
	}
	name := rest[strings.LastIndex(rest, "/")+1:]
	s.iam.mu.Lock()
	defer s.iam.mu.Unlock()
	return s.iam.roles[name] != nil
}

// ValidateAwsAssociations checks every AWS account association's roles
// against Stackyard IAM and marks the association valid or invalid. IAM is
// read with the DevOps Agent lock released.
func (s *Server) dvoaValidateAwsAssociations(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	type check struct {
		id, role, elevated, mgmt string
		updated                  time.Time
	}
	var checks []check
	st.mu.Lock()
	sp, derr := st.spaceLocked(dvoaStr(in, "agentSpaceId"))
	if derr != nil {
		st.mu.Unlock()
		return nil, derr
	}
	spaceID := sp.id
	for _, id := range dvoaSortedKeys(sp.assocs) {
		a := sp.assocs[id]
		if a.kind == "aws" || a.kind == "sourceAws" {
			checks = append(checks, check{id: id, role: dvoaStr(a.config, "assumableRoleArn"),
				elevated: dvoaStr(a.config, "agentElevatedRoleArn"), mgmt: dvoaStr(a.config, "serviceManagementRoleArn"), updated: a.updated})
		}
	}
	st.mu.Unlock()

	type result struct{ ok, elevatedOK bool }
	results := make([]result, len(checks))
	for i, c := range checks {
		results[i].ok = s.dvoaRoleExists(c.role) && (c.mgmt == "" || s.dvoaRoleExists(c.mgmt))
		results[i].elevatedOK = c.elevated == "" || s.dvoaRoleExists(c.elevated)
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	sp = st.spaces[spaceID]
	if sp == nil {
		return nil, dvoaNotFound("Agent space %s was not found.", spaceID)
	}
	now := st.nowLocked()
	for i, c := range checks {
		a := sp.assocs[c.id]
		if a == nil || !a.updated.Equal(c.updated) {
			continue // removed or reconfigured while IAM was read
		}
		cfg := dvoaClone(a.config).(map[string]any)
		a.status = "invalid"
		if results[i].ok {
			a.status = "valid"
		}
		if c.elevated != "" {
			cfg["agentElevatedRoleArnStatus"] = map[bool]string{true: "valid", false: "invalid"}[results[i].elevatedOK]
		}
		a.config, a.updated = cfg, now
		st.addUsageLocked("learning", 60, now)
	}
	for _, a := range sp.assocs {
		if a.kind == "sourceAwsOrg" {
			cfg := dvoaClone(a.config).(map[string]any)
			ou := dvoaObj(cfg, "organizationalUnit")
			cfg["deploymentState"] = map[string]any{"deployedAccountCount": len(dvoaStrings(ou, "accountIds")), "lastEvaluatedAt": dvoaISO(now)}
			a.config, a.status, a.updated = cfg, "valid", now
		}
	}
	return map[string]any{}, nil
}

// Operator app.

func (sp *dvoaSpace) operatorJSON() map[string]any {
	out := map[string]any{"operatorAppUrl": "https://" + sp.id + ".aidevops-app." + dvoaRegion + ".stackyard.localhost"}
	for flow, a := range sp.operator {
		cfg := map[string]any{"operatorAppRoleArn": a.role, "createdAt": dvoaISO(a.created), "updatedAt": dvoaISO(a.updated)}
		switch flow {
		case "idc":
			cfg["idcInstanceArn"] = a.idcInstance
			cfg["idcApplicationArn"] = strings.Replace(a.idcInstance, ":instance/", ":application/", 1) + "/apl-" + sp.id[:8]
		case "idp":
			cfg["issuerUrl"], cfg["clientId"], cfg["provider"] = a.issuer, a.clientID, a.provider
		}
		out[flow] = cfg
	}
	return out
}

func (s *Server) dvoaEnableOperatorApp(in map[string]any) (map[string]any, *dvoaErr) {
	flow := dvoaStr(in, "authFlow")
	a := &dvoaAuth{flow: flow, role: dvoaStr(in, "operatorAppRoleArn"), idcInstance: dvoaStr(in, "idcInstanceArn"),
		issuer: dvoaStr(in, "issuerUrl"), clientID: dvoaStr(in, "idpClientId"), provider: dvoaStr(in, "provider")}
	switch flow {
	case "idc":
		if !strings.HasPrefix(a.idcInstance, "arn:aws:sso:::instance/") {
			return nil, dvoaValidation("the idc auth flow needs an IAM Identity Center idcInstanceArn")
		}
	case "idp":
		if !strings.HasPrefix(a.issuer, "https://") || a.clientID == "" || dvoaStr(in, "idpClientSecret") == "" || a.provider == "" {
			return nil, dvoaValidation("the idp auth flow needs an https issuerUrl, idpClientId, idpClientSecret and provider")
		}
	}
	if len(a.issuer) > 2048 || len(a.provider) > 256 || len(a.idcInstance) > 2048 {
		return nil, dvoaValidation("issuerUrl, provider and idcInstanceArn are too long")
	}
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, derr := st.spaceLocked(dvoaStr(in, "agentSpaceId"))
	if derr != nil {
		return nil, derr
	}
	if sp.operator[flow] != nil {
		return nil, dvoaConflict("The operator app already has the %s auth flow enabled.", flow)
	}
	a.created = st.nowLocked()
	a.updated = a.created
	sp.operator[flow] = a // the IdP client secret is not kept
	out := sp.operatorJSON()
	out["agentSpaceId"] = sp.id
	return out, nil
}

func (s *Server) dvoaGetOperatorApp(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, derr := st.spaceLocked(dvoaStr(in, "agentSpaceId"))
	if derr != nil {
		return nil, derr
	}
	if len(sp.operator) == 0 {
		return nil, dvoaNotFound("The operator app is not enabled for agent space %s.", sp.id)
	}
	return sp.operatorJSON(), nil
}

func (s *Server) dvoaDisableOperatorApp(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, derr := st.spaceLocked(dvoaStr(in, "agentSpaceId"))
	if derr != nil {
		return nil, derr
	}
	flow := dvoaStr(in, "authFlow")
	if flow == "" {
		if len(sp.operator) == 0 {
			return nil, dvoaNotFound("The operator app is not enabled for agent space %s.", sp.id)
		}
		sp.operator = map[string]*dvoaAuth{}
		return map[string]any{}, nil
	}
	if sp.operator[flow] == nil {
		return nil, dvoaNotFound("The %s auth flow is not enabled for agent space %s.", flow, sp.id)
	}
	delete(sp.operator, flow)
	return map[string]any{}, nil
}

func (s *Server) dvoaUpdateOperatorAppIdpConfig(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, derr := st.spaceLocked(dvoaStr(in, "agentSpaceId"))
	if derr != nil {
		return nil, derr
	}
	a := sp.operator["idp"]
	if a == nil {
		return nil, dvoaNotFound("The idp auth flow is not enabled for agent space %s.", sp.id)
	}
	a.updated = st.nowLocked() // the rotated secret is not kept either
	idp, _ := sp.operatorJSON()["idp"].(map[string]any)
	return map[string]any{"agentSpaceId": sp.id, "idp": idp}, nil
}

// Private connections.

func dvoaCertExpiry(cert string) (time.Time, *dvoaErr) {
	block, _ := pem.Decode([]byte(cert))
	if block == nil || block.Type != "CERTIFICATE" {
		return time.Time{}, dvoaValidation("certificate must be a PEM-encoded X.509 certificate")
	}
	c, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return time.Time{}, dvoaValidation("certificate is not a valid X.509 certificate")
	}
	return c.NotAfter.UTC(), nil
}

func (st *dvoaStore) tickConnsLocked(now time.Time) {
	for name, c := range st.conns {
		if now.Sub(c.changed) < dvoaConnDelay {
			continue
		}
		switch c.status {
		case "CREATE_IN_PROGRESS":
			c.status, c.changed = "ACTIVE", c.changed.Add(dvoaConnDelay)
		case "DELETE_IN_PROGRESS":
			delete(st.conns, name)
		}
	}
}

func (c *dvoaConn) json() map[string]any {
	out := map[string]any{"name": c.name, "type": c.typ, "status": c.status}
	for k, v := range map[string]string{"hostAddress": c.host, "vpcId": c.vpc, "resourceGatewayId": c.rgw,
		"resourceConfigurationId": c.rcfg, "dnsResolution": c.dns} {
		if v != "" {
			out[k] = v
		}
	}
	if !c.certExpiry.IsZero() {
		out["certificateExpiryTime"] = dvoaISO(c.certExpiry)
	}
	return out
}

func dvoaLatticeID() string { return dvoaRandHex(9)[:17] }

func (s *Server) dvoaCreatePrivateConnection(in map[string]any) (map[string]any, *dvoaErr) {
	mode, m, derr := dvoaUnion(in, "mode")
	if derr != nil {
		return nil, derr
	}
	tags := dvoaStringMap(in, "tags")
	if derr := dvoaCheckTags(tags); derr != nil {
		return nil, derr
	}
	c := &dvoaConn{name: dvoaStr(in, "name"), tags: tags}
	if cert := dvoaStr(m, "certificate"); cert != "" {
		exp, derr := dvoaCertExpiry(cert)
		if derr != nil {
			return nil, derr
		}
		c.certExpiry = exp
	}
	lattice := "arn:aws:vpc-lattice:" + dvoaRegion + ":" + dvoaAccount + ":"
	if mode == "serviceManaged" {
		if len(dvoaStrings(m, "subnetIds")) == 0 || len(dvoaStrings(m, "subnetIds")) > 20 || len(dvoaStrings(m, "securityGroupIds")) > 5 {
			return nil, dvoaValidation("serviceManaged takes 1-20 subnetIds and at most 5 securityGroupIds")
		}
		c.typ, c.host, c.vpc = "SERVICE_MANAGED", dvoaStr(m, "hostAddress"), dvoaStr(m, "vpcId")
		c.dns = dvoaStr(m, "dnsResolution")
		if c.dns == "" {
			c.dns = "PUBLIC"
		}
		c.rgw = lattice + "resourcegateway/rgw-" + dvoaLatticeID()
		c.rcfg = lattice + "resourceconfiguration/rcfg-" + dvoaLatticeID()
	} else {
		c.typ, c.rcfg = "SELF_MANAGED", dvoaStr(m, "resourceConfigurationId")
	}
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	now := st.nowLocked()
	st.tickConnsLocked(now)
	if st.conns[c.name] != nil {
		return nil, dvoaConflict("Private connection %s already exists.", c.name)
	}
	if len(st.conns) >= dvoaMaxConnections {
		return nil, dvoaQuota("An account can have at most %d private connections.", dvoaMaxConnections)
	}
	c.status, c.changed = "CREATE_IN_PROGRESS", now
	st.conns[c.name] = c
	out := c.json()
	out["tags"] = dvoaCopyTags(tags)
	return out, nil
}

func (st *dvoaStore) connLocked(name string) (*dvoaConn, *dvoaErr) {
	st.tickConnsLocked(st.nowLocked())
	c := st.conns[name]
	if c == nil {
		return nil, dvoaNotFound("Private connection %s was not found.", name)
	}
	return c, nil
}

func (s *Server) dvoaDescribePrivateConnection(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	c, derr := st.connLocked(dvoaStr(in, "name"))
	if derr != nil {
		return nil, derr
	}
	out := c.json()
	out["tags"] = dvoaCopyTags(c.tags)
	return out, nil
}

func (s *Server) dvoaListPrivateConnections(map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	st.tickConnsLocked(st.nowLocked())
	items := []any{}
	for _, name := range dvoaSortedKeys(st.conns) {
		items = append(items, st.conns[name].json())
	}
	return map[string]any{"privateConnections": items}, nil
}

func (s *Server) dvoaUpdatePrivateConnectionCertificate(in map[string]any) (map[string]any, *dvoaErr) {
	exp, derr := dvoaCertExpiry(dvoaStr(in, "certificate"))
	if derr != nil {
		return nil, derr
	}
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	c, derr := st.connLocked(dvoaStr(in, "name"))
	if derr != nil {
		return nil, derr
	}
	if c.status == "DELETE_IN_PROGRESS" {
		return nil, dvoaConflict("Private connection %s is being deleted.", c.name)
	}
	c.certExpiry = exp
	return c.json(), nil
}

func (s *Server) dvoaDeletePrivateConnection(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	c, derr := st.connLocked(dvoaStr(in, "name"))
	if derr != nil {
		return nil, derr
	}
	if c.status == "DELETE_IN_PROGRESS" {
		return nil, dvoaConflict("Private connection %s is already being deleted.", c.name)
	}
	for _, id := range dvoaSortedKeys(st.services) {
		for _, ref := range st.services[id].connRefs {
			if ref == c.name {
				return nil, dvoaConflict("Private connection %s is used by service %s.", c.name, id)
			}
		}
	}
	for _, sp := range st.spaces {
		for _, a := range sp.assocs {
			if a.kind == "releaseManagement" && dvoaStr(dvoaObj(dvoaObj(a.config, "networkAccess"), "privateAccess"), "privateConnectionName") == c.name {
				return nil, dvoaConflict("Private connection %s is used by association %s.", c.name, a.id)
			}
		}
	}
	c.status, c.changed = "DELETE_IN_PROGRESS", st.nowLocked()
	return map[string]any{"name": c.name, "status": c.status}, nil
}
