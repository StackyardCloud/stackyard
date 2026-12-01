package server

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Continuum state: one collector per account, environments with code
// sources, provider integrations (GitHub via the OAuth state handed out by
// StartIntegrationAuthorization, GitLab, or a Stackyard S3 bucket) and
// resource policies. Scans, findings and issues live on their environment
// (continuum_scan.go, continuum_findings.go). Responses are shaped under the
// lock; stored nested maps are replaced, never edited in place.

const (
	ctmMaxEnvironments  = 100
	ctmMaxIntegrations  = 100
	ctmMaxAuthStates    = 100
	ctmAuthLifetime     = 10 * time.Minute
	ctmStageDelay       = 300 * time.Millisecond
	ctmMaxPolicies      = 200
	ctmArnPrefix        = "arn:aws:continuum:" + ctmRegion + ":" + ctmAccount + ":"
	ctmServicePrincipal = "continuum.amazonaws.com"
)

type ctmCollector struct {
	id, typ, name, roleArn, externalID string
	created, updated                   time.Time
}

type ctmEnv struct {
	id, name                         string
	created, updated, statusUpdated  time.Time
	source, config                   map[string]any // sourceConfiguration, environmentConfiguration
	collectorID, collectorRole       string
	scans                            []*ctmScan
	findings                         []*ctmFinding
	issues                           []*ctmIssue
	findingSeq, issueSeq, artifactSq int
}

type ctmIntegration struct {
	id, name, typ           string
	details                 map[string]any // providerDetails
	externalID, accessToken string         // never returned
	created, updated        time.Time
	caller                  s3Caller // who created it; scans read S3 as this caller
}

type ctmPolicy struct{ doc, rev string }

type ctmStore struct {
	mu           sync.Mutex
	delay        time.Duration // per scan/triage stage; tests set 0
	collectors   map[string]*ctmCollector
	envs         map[string]*ctmEnv
	integrations map[string]*ctmIntegration
	auth         map[string]time.Time // OAuth state -> expiry
	policies     map[string]*ctmPolicy
	tokens       map[string]string // op|clientToken -> resource id
	findingBytes int               // see ctmMaxFindingBytes
}

func newContinuumStore() *ctmStore {
	return &ctmStore{
		delay:        ctmStageDelay,
		collectors:   map[string]*ctmCollector{},
		envs:         map[string]*ctmEnv{},
		integrations: map[string]*ctmIntegration{},
		auth:         map[string]time.Time{},
		policies:     map[string]*ctmPolicy{},
		tokens:       map[string]string{},
	}
}

// remember records a client token, dropping an arbitrary old one when full.
func (st *ctmStore) remember(key, id string) {
	if key == "" {
		return
	}
	if len(st.tokens) >= ctmMaxTokens {
		for k := range st.tokens {
			delete(st.tokens, k)
			break
		}
	}
	st.tokens[key] = id
}

func ctmTokenKey(op string, in map[string]any) string {
	if tok := ctmStr(in, "clientToken"); tok != "" {
		return op + "|" + tok
	}
	return ""
}

func ctmCollectorArn(id string) string   { return ctmArnPrefix + "collectors/" + id }
func ctmEnvArn(id string) string         { return ctmArnPrefix + "environments/" + id }
func ctmIntegrationArn(id string) string { return ctmArnPrefix + "integrations/" + id }

// sortedByCreated returns ids ordered by creation time, then id.
func ctmSorted[T any](m map[string]T, created func(T) time.Time) []T {
	out := make([]T, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := created(out[i]), created(out[j])
		return a.Before(b)
	})
	return out
}

// ---- collectors ----

func (c *ctmCollector) view() map[string]any {
	out := map[string]any{
		"collectorId": c.id, "collectorArn": ctmCollectorArn(c.id), "type": c.typ, "status": "ACTIVE",
		"createdAt": ctmEpoch(c.created), "updatedAt": ctmEpoch(c.updated),
	}
	if c.roleArn != "" {
		out["k8ClusterRole"] = c.roleArn
	}
	return out
}

func (st *ctmStore) collector(id string) (*ctmCollector, *ctmErr) {
	if c := st.collectors[id]; c != nil {
		return c, nil
	}
	return nil, ctmNotFound("collector", id, "collector %s does not exist", id)
}

// collectorByArn resolves a collector ARN.
func (st *ctmStore) collectorByArn(arn string) (*ctmCollector, *ctmErr) {
	id, ok := strings.CutPrefix(arn, ctmArnPrefix+"collectors/")
	if c := st.collectors[id]; ok && c != nil {
		return c, nil
	}
	return nil, ctmNotFound("collector", arn, "collector %s does not exist", arn)
}

func (s *Server) ctmCreateCollector(in map[string]any) (map[string]any, *ctmErr) {
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	key := ctmTokenKey("CreateCollector", in)
	if c := st.collectors[st.tokens[key]]; key != "" && c != nil {
		return c.view(), nil
	}
	for id := range st.collectors {
		return nil, ctmConflict("collector", id, "this account already has collector %s", id)
	}
	typ := ctmStr(in, "type")
	if typ == "" {
		typ = "AWS_COLLECTOR"
	}
	role := ctmObj(in, "k8ClusterRole")
	now := time.Now().UTC()
	c := &ctmCollector{id: ctmNewID(8), typ: typ, roleArn: ctmStr(role, "roleArn"), externalID: ctmStr(role, "externalId"), created: now, updated: now}
	st.collectors[c.id] = c
	st.remember(key, c.id)
	return c.view(), nil
}

func (s *Server) ctmGetCollector(in map[string]any) (map[string]any, *ctmErr) {
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	c, err := st.collector(ctmStr(in, "collectorId"))
	if err != nil {
		return nil, err
	}
	return c.view(), nil
}

func (s *Server) ctmListCollectors(map[string]any) (map[string]any, *ctmErr) {
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	items := []any{}
	for _, c := range ctmSorted(st.collectors, func(c *ctmCollector) time.Time { return c.created }) {
		items = append(items, c.view())
	}
	return map[string]any{"items": items}, nil
}

func (s *Server) ctmUpdateCollector(in map[string]any) (map[string]any, *ctmErr) {
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	c, err := st.collector(ctmStr(in, "collectorId"))
	if err != nil {
		return nil, err
	}
	next := *c
	if name := ctmStr(in, "name"); name != "" {
		next.name = name
	}
	if upd := ctmObj(in, "k8ClusterRole"); upd != nil {
		kind, n := ctmUnionMember(upd)
		if n != 1 {
			return nil, ctmValidation("k8ClusterRole takes exactly one of set or remove")
		}
		if kind == "set" {
			set := ctmObj(upd, "set")
			next.roleArn, next.externalID = ctmStr(set, "roleArn"), ctmStr(set, "externalId")
		} else {
			next.roleArn, next.externalID = "", ""
		}
	}
	next.updated = time.Now().UTC()
	st.collectors[c.id] = &next
	return next.view(), nil
}

func (s *Server) ctmDeleteCollector(in map[string]any) (map[string]any, *ctmErr) {
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	c, err := st.collector(ctmStr(in, "collectorId"))
	if err != nil {
		return nil, err
	}
	for _, e := range st.envs {
		if e.collectorID == c.id {
			return nil, ctmConflict("collector", c.id, "collector %s is associated with environment %s", c.id, e.id)
		}
	}
	delete(st.collectors, c.id)
	delete(st.policies, ctmCollectorArn(c.id))
	return map[string]any{}, nil
}

func (s *Server) ctmAssociateCollector(in map[string]any) (map[string]any, *ctmErr) {
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	e, err := st.env(ctmStr(in, "environmentId"))
	if err != nil {
		return nil, err
	}
	c, err := st.collectorByArn(ctmStr(in, "collectorArn"))
	if err != nil {
		return nil, err
	}
	role := ctmStr(in, "collectorDataAccessRoleArn")
	if e.collectorID != "" && (e.collectorID != c.id || e.collectorRole != role) {
		return nil, ctmConflict("environment", e.id, "environment %s already has collector %s", e.id, e.collectorID)
	}
	e.collectorID, e.collectorRole, e.updated = c.id, role, time.Now().UTC()
	return map[string]any{
		"environmentId": e.id, "environmentArn": ctmEnvArn(e.id),
		"associatedCollector": map[string]any{"collectorId": c.id, "collectorArn": ctmCollectorArn(c.id)},
	}, nil
}

func (s *Server) ctmDisassociateCollector(in map[string]any) (map[string]any, *ctmErr) {
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	id := ctmStr(in, "environmentId")
	e := st.envs[id]
	if e == nil || e.collectorID == "" || ctmCollectorArn(e.collectorID) != ctmStr(in, "collectorArn") {
		return nil, ctmConflict("environment", id, "collector %s is not associated with environment %s", ctmStr(in, "collectorArn"), id)
	}
	e.collectorID, e.collectorRole, e.updated = "", "", time.Now().UTC()
	return map[string]any{}, nil
}

func (s *Server) ctmListAssociatedCollectors(in map[string]any) (map[string]any, *ctmErr) {
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	e, err := st.env(ctmStr(in, "environmentId"))
	if err != nil {
		return nil, err
	}
	items := []any{}
	if e.collectorID != "" {
		items = append(items, map[string]any{"collectorId": e.collectorID, "collectorArn": ctmCollectorArn(e.collectorID)})
	}
	start, end, next, perr := ctmPage(in, len(items), ctmValidation)
	if perr != nil {
		return nil, perr
	}
	return map[string]any{"associatedCollectors": items[start:end], "nextToken": next}, nil
}

func (s *Server) ctmListAssociatedEnvironments(in map[string]any) (map[string]any, *ctmErr) {
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	c, err := st.collector(ctmStr(in, "collectorId"))
	if err != nil {
		return nil, err
	}
	items := []any{}
	for _, e := range ctmSorted(st.envs, func(e *ctmEnv) time.Time { return e.created }) {
		if e.collectorID == c.id {
			items = append(items, e.entry())
		}
	}
	start, end, next, perr := ctmPage(in, len(items), ctmValidation)
	if perr != nil {
		return nil, perr
	}
	return map[string]any{"associatedEnvironments": items[start:end], "nextToken": next}, nil
}

// ctmGetDataAccessAuthorization succeeds only for this account and, when
// an environment is named, only if it is associated with the collector.
func (s *Server) ctmGetDataAccessAuthorization(in map[string]any) (map[string]any, *ctmErr) {
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	id := ctmStr(in, "collectorId")
	if st.collectors[id] == nil {
		return nil, ctmDenied("collector %s is not authorized for data access", id)
	}
	if ctmStr(in, "accountId") != ctmAccount {
		return nil, ctmDenied("account %s may not read data from collector %s", ctmStr(in, "accountId"), id)
	}
	if arn := ctmStr(in, "environmentArn"); arn != "" {
		envID, _ := strings.CutPrefix(arn, ctmArnPrefix+"environments/")
		if e := st.envs[envID]; e == nil || ctmEnvArn(envID) != arn || e.collectorID != id {
			return nil, ctmDenied("environment %s is not associated with collector %s", arn, id)
		}
	}
	return map[string]any{}, nil
}

// ---- environments ----

func (st *ctmStore) env(id string) (*ctmEnv, *ctmErr) {
	if e := st.envs[id]; e != nil {
		return e, nil
	}
	return nil, ctmNotFound("environment", id, "environment %s does not exist", id)
}

func (e *ctmEnv) entry() map[string]any {
	return map[string]any{
		"environmentId": e.id, "environmentArn": ctmEnvArn(e.id), "name": e.name, "status": "ACTIVE", "createdAt": ctmEpoch(e.created),
	}
}

func (e *ctmEnv) view() map[string]any {
	code := map[string]any{}
	if e.source != nil {
		code["sourceConfiguration"] = e.source
	}
	if e.config != nil {
		code["environmentConfiguration"] = e.config
	}
	if e.collectorID != "" {
		code["collectorDetails"] = map[string]any{"collectorDataAccessRoleArn": e.collectorRole}
	}
	if len(e.scans) > 0 {
		code["latestScan"] = e.scans[len(e.scans)-1].view()
	}
	out := e.entry()
	out["statusUpdatedAt"], out["updatedAt"] = ctmEpoch(e.statusUpdated), ctmEpoch(e.updated)
	out["configuration"] = map[string]any{"codeConfiguration": code}
	return out
}

// checkSources validates an environment source configuration against the
// integrations it names.
func (st *ctmStore) checkSources(src map[string]any) *ctmErr {
	for _, raw := range ctmList(src, "s3Sources") {
		item, _ := raw.(map[string]any)
		id := ctmStr(item, "integrationId")
		ig := st.integrations[id]
		if ig == nil {
			return ctmNotFound("integration", id, "integration %s does not exist", id)
		}
		if ig.typ != "S3" {
			return ctmValidation("s3Sources integration %s is a %s integration, not S3", id, ig.typ)
		}
	}
	seen := map[string]bool{}
	for _, raw := range ctmList(src, "repositorySources") {
		item, _ := raw.(map[string]any)
		id, repo := ctmStr(item, "integrationId"), ctmStr(item, "repository")
		ig := st.integrations[id]
		if ig == nil {
			return ctmNotFound("integration", id, "integration %s does not exist", id)
		}
		if ig.typ == "S3" {
			return ctmValidation("repositorySources integration %s is an S3 integration", id)
		}
		if seen[strings.ToLower(repo)] {
			return ctmValidation("repository %s is listed more than once", repo)
		}
		seen[strings.ToLower(repo)] = true
	}
	return nil
}

func (st *ctmStore) nameTaken(name, except string) bool {
	for _, e := range st.envs {
		if e.id != except && strings.EqualFold(e.name, name) {
			return true
		}
	}
	return false
}

func (s *Server) ctmCreateEnvironment(in map[string]any) (map[string]any, *ctmErr) {
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	name := ctmStr(in, "name")
	if st.nameTaken(name, "") {
		return nil, ctmConflict("environment", name, "an environment named %s already exists", name)
	}
	if len(st.envs) >= ctmMaxEnvironments {
		return nil, ctmQuota("environments", "an account has at most %d environments", ctmMaxEnvironments)
	}
	code := ctmObj(ctmObj(in, "configuration"), "codeConfiguration")
	src := ctmObj(code, "sourceConfiguration")
	if err := st.checkSources(src); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	e := &ctmEnv{id: ctmNewID(8), name: name, created: now, updated: now, statusUpdated: now,
		source: ctmCloneMap(src), config: ctmCloneMap(ctmObj(code, "environmentConfiguration"))}
	st.envs[e.id] = e
	out := e.entry()
	delete(out, "name")
	return out, nil
}

func (s *Server) ctmGetEnvironment(in map[string]any) (map[string]any, *ctmErr) {
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	e, err := st.env(ctmStr(in, "environmentId"))
	if err != nil {
		return nil, err
	}
	st.advance(e, time.Now().UTC())
	return e.view(), nil
}

func (s *Server) ctmListEnvironments(in map[string]any) (map[string]any, *ctmErr) {
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	envs := ctmSorted(st.envs, func(e *ctmEnv) time.Time { return e.created })
	start, end, next, err := ctmPage(in, len(envs), ctmValidation)
	if err != nil {
		return nil, err
	}
	items := []any{}
	for _, e := range envs[start:end] {
		items = append(items, e.entry())
	}
	return map[string]any{"items": items, "nextToken": next}, nil
}

func (s *Server) ctmUpdateEnvironment(in map[string]any) (map[string]any, *ctmErr) {
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	e, err := st.env(ctmStr(in, "environmentId"))
	if err != nil {
		return nil, err
	}
	name := ctmStr(in, "name")
	if name != "" && st.nameTaken(name, e.id) {
		return nil, ctmConflict("environment", name, "an environment named %s already exists", name)
	}
	code := ctmObj(ctmObj(in, "configuration"), "codeConfiguration")
	src := ctmObj(code, "sourceConfiguration")
	if src != nil {
		if err := st.checkSources(src); err != nil {
			return nil, err
		}
		e.source = ctmCloneMap(src)
	}
	if name != "" {
		e.name = name
	}
	if cfg := ctmObj(code, "environmentConfiguration"); cfg != nil {
		e.config = ctmCloneMap(cfg)
	}
	e.updated = time.Now().UTC()
	return e.view(), nil
}

func (s *Server) ctmDeleteEnvironment(in map[string]any) (map[string]any, *ctmErr) {
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	e, err := st.env(ctmStr(in, "environmentId"))
	if err != nil {
		return nil, err
	}
	delete(st.envs, e.id)
	for _, f := range e.findings {
		st.findingBytes -= f.size
	}
	prefix := ctmEnvArn(e.id)
	for arn := range st.policies {
		if arn == prefix || strings.HasPrefix(arn, prefix+"/") {
			delete(st.policies, arn)
		}
	}
	return map[string]any{}, nil
}

// ---- integrations ----

func (ig *ctmIntegration) view() map[string]any {
	return map[string]any{
		"integrationId": ig.id, "integrationArn": ctmIntegrationArn(ig.id), "name": ig.name, "integrationType": ig.typ,
		"providerDetails": ig.details, "createdAt": ctmEpoch(ig.created), "updatedAt": ctmEpoch(ig.updated),
	}
}

func (st *ctmStore) integration(id string) (*ctmIntegration, *ctmErr) {
	if ig := st.integrations[id]; ig != nil {
		return ig, nil
	}
	return nil, ctmNotFound("integration", id, "integration %s does not exist", id)
}

func (s *Server) ctmStartIntegrationAuthorization(map[string]any) (map[string]any, *ctmErr) {
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now().UTC()
	for state, exp := range st.auth {
		if now.After(exp) {
			delete(st.auth, state)
		}
	}
	if len(st.auth) >= ctmMaxAuthStates {
		return nil, ctmConflict("integration-authorization", "", "at most %d authorizations may be pending", ctmMaxAuthStates)
	}
	state, verifier := ctmNewID(16), ctmNewID(32)
	sum := sha256.Sum256([]byte(verifier))
	exp := now.Add(ctmAuthLifetime)
	st.auth[state] = exp
	return map[string]any{
		"state": state, "codeChallenge": base64.RawURLEncoding.EncodeToString(sum[:]),
		"codeChallengeMethod": "S256", "expiresAt": ctmEpoch(exp),
	}, nil
}

func (s *Server) ctmCreateIntegration(in map[string]any) (map[string]any, *ctmErr) {
	pc := ctmObj(in, "providerConfiguration")
	kind, n := ctmUnionMember(pc)
	if n != 1 {
		return nil, ctmValidation("providerConfiguration takes exactly one of github, gitlab or s3")
	}
	cfg := ctmObj(pc, kind)
	caller := s3CallerIn(in)
	if kind == "s3" {
		// S3 is consulted before taking the Continuum lock. A missing bucket
		// and one the caller or Continuum may not list get the same error, so
		// the answer doesn't reveal which buckets exist.
		bucket := ctmStr(cfg, "bucket")
		if _, err := s.s3.GetBucket(bucket); err != nil || !s.authorizeServiceS3As(caller, ctmServicePrincipal, bucket, "", "s3:ListBucket") {
			return nil, ctmValidation("bucket %s does not exist or Continuum is not allowed to list it", bucket)
		}
	}
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	key := ctmTokenKey("CreateIntegration", in)
	if ig := st.integrations[st.tokens[key]]; key != "" && ig != nil {
		return map[string]any{"integrationId": ig.id, "integrationArn": ctmIntegrationArn(ig.id), "createdAt": ctmEpoch(ig.created)}, nil
	}
	name := ctmStr(in, "name")
	for _, ig := range st.integrations {
		if strings.EqualFold(ig.name, name) {
			return nil, ctmConflict("integration", ig.id, "an integration named %s already exists", name)
		}
	}
	if len(st.integrations) >= ctmMaxIntegrations {
		return nil, ctmQuota("integrations", "an account has at most %d integrations", ctmMaxIntegrations)
	}
	now := time.Now().UTC()
	ig := &ctmIntegration{id: ctmNewID(8), name: name, created: now, updated: now, caller: caller}
	switch kind {
	case "github":
		state := ctmStr(ctmObj(cfg, "authorization"), "state")
		exp, ok := st.auth[state]
		if !ok || now.After(exp) {
			return nil, ctmValidation("authorization state is unknown or expired; call StartIntegrationAuthorization first")
		}
		delete(st.auth, state)
		ig.typ = "GITHUB"
		details := map[string]any{}
		if org := ctmStr(cfg, "organizationName"); org != "" {
			details["organizationName"] = org
		}
		ig.details = map[string]any{"github": details}
	case "gitlab":
		ig.typ, ig.accessToken = "GITLAB", ctmStr(cfg, "accessToken")
		ig.details = map[string]any{"gitlab": map[string]any{
			"instanceUrl": ctmStr(cfg, "instanceUrl"), "targetType": ctmStr(cfg, "targetType"),
			"targetPath": ctmStr(cfg, "targetPath"), "tokenRotation": "NONE",
		}}
	default:
		ig.typ, ig.externalID = "S3", ctmStr(cfg, "externalId")
		ig.details = map[string]any{"s3": map[string]any{"bucket": ctmStr(cfg, "bucket"), "roleArn": ctmStr(cfg, "roleArn")}}
	}
	st.integrations[ig.id] = ig
	st.remember(key, ig.id)
	return map[string]any{"integrationId": ig.id, "integrationArn": ctmIntegrationArn(ig.id), "createdAt": ctmEpoch(now)}, nil
}

func (s *Server) ctmGetIntegration(in map[string]any) (map[string]any, *ctmErr) {
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	ig, err := st.integration(ctmStr(in, "integrationId"))
	if err != nil {
		return nil, err
	}
	return ig.view(), nil
}

func (s *Server) ctmListIntegrations(in map[string]any) (map[string]any, *ctmErr) {
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	all := ctmSorted(st.integrations, func(ig *ctmIntegration) time.Time { return ig.created })
	start, end, next, err := ctmPage(in, len(all), ctmValidation)
	if err != nil {
		return nil, err
	}
	items := []any{}
	for _, ig := range all[start:end] {
		items = append(items, ig.view())
	}
	return map[string]any{"items": items, "nextToken": next}, nil
}

func (s *Server) ctmUpdateIntegration(in map[string]any) (map[string]any, *ctmErr) {
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	ig, err := st.integration(ctmStr(in, "integrationId"))
	if err != nil {
		return nil, err
	}
	upd := ctmObj(ctmObj(in, "providerConfiguration"), "s3")
	if upd == nil {
		return nil, ctmValidation("providerConfiguration must set s3")
	}
	if ig.typ != "S3" {
		return nil, ctmValidation("integration %s is a %s integration; only S3 integrations can be updated", ig.id, ig.typ)
	}
	next := *ig
	bucket := ctmStr(ctmObj(ig.details, "s3"), "bucket")
	next.details = map[string]any{"s3": map[string]any{"bucket": bucket, "roleArn": ctmStr(upd, "roleArn")}}
	if ext := ctmStr(upd, "externalId"); ext != "" {
		next.externalID = ext
	}
	next.updated = time.Now().UTC()
	st.integrations[ig.id] = &next
	return next.view(), nil
}

func (s *Server) ctmDeleteIntegration(in map[string]any) (map[string]any, *ctmErr) {
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	ig, err := st.integration(ctmStr(in, "integrationId"))
	if err != nil {
		return nil, err
	}
	for _, e := range st.envs {
		for _, key := range []string{"s3Sources", "repositorySources"} {
			for _, raw := range ctmList(e.source, key) {
				if item, _ := raw.(map[string]any); ctmStr(item, "integrationId") == ig.id {
					return nil, ctmConflict("integration", ig.id, "integration %s is used by environment %s", ig.id, e.id)
				}
			}
		}
	}
	delete(st.integrations, ig.id)
	delete(st.policies, ctmIntegrationArn(ig.id))
	return map[string]any{}, nil
}

// ---- resource policies ----

// resourceExists reports whether arn names a Continuum resource.
func (st *ctmStore) resourceExists(arn string) bool {
	rest, ok := strings.CutPrefix(arn, ctmArnPrefix)
	if !ok {
		return false
	}
	parts := strings.Split(rest, "/")
	switch {
	case len(parts) == 2 && parts[0] == "collectors":
		return st.collectors[parts[1]] != nil
	case len(parts) == 2 && parts[0] == "integrations":
		return st.integrations[parts[1]] != nil
	case len(parts) >= 2 && parts[0] == "environments":
		e := st.envs[parts[1]]
		if e == nil || len(parts) == 2 {
			return e != nil
		}
		if len(parts) != 4 {
			return false
		}
		switch parts[2] {
		case "code-findings":
			return e.finding(parts[3]) != nil
		case "code-issues":
			return e.issue(parts[3]) != nil
		}
	}
	return false
}

func (s *Server) ctmGetResourcePolicy(in map[string]any) (map[string]any, *ctmErr) {
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	arn := ctmStr(in, "arn")
	p := st.policies[arn]
	if p == nil {
		return nil, ctmNotFound("resource-policy", arn, "no resource policy is attached to %s", arn)
	}
	return map[string]any{"arn": arn, "policy": p.doc, "revisionId": p.rev}, nil
}

func (s *Server) ctmPutResourcePolicy(in map[string]any) (map[string]any, *ctmErr) {
	arn, doc := ctmStr(in, "arn"), ctmStr(in, "policy")
	if doc != "" {
		var parsed map[string]any
		if err := json.Unmarshal([]byte(doc), &parsed); err != nil {
			return nil, ctmValidation("policy is not a valid JSON policy document")
		}
	}
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.resourceExists(arn) {
		return nil, ctmNotFound("resource", arn, "resource %s does not exist", arn)
	}
	cur := st.policies[arn]
	if cur == nil && len(st.policies) >= ctmMaxPolicies {
		return nil, ctmConflict("resource-policy", arn, "at most %d resources can carry a resource policy", ctmMaxPolicies)
	}
	if want := ctmStr(in, "expectedRevisionId"); want != "" && (cur == nil || cur.rev != want) {
		return nil, ctmConflict("resource-policy", arn, "revision %s is not the current revision of the policy on %s", want, arn)
	}
	rev := 1
	if cur != nil {
		fmt.Sscanf(cur.rev, "%d", &rev)
		rev++
	}
	p := &ctmPolicy{doc: doc, rev: fmt.Sprintf("%d", rev)}
	st.policies[arn] = p
	return map[string]any{"arn": arn, "policy": p.doc, "revisionId": p.rev}, nil
}
