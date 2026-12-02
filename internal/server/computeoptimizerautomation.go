package server

import (
	"net/http"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// AWS Compute Optimizer Automation: rpc-v2-cbor and awsJson1_0 (cbor_rpc.go),
// target prefix ComputeOptimizerAutomationService, signed aco-automation.
//
// This account is the organization's management account. Nothing but the
// enrollment calls works until UpdateEnrollmentConfiguration sets Active
// (OptInRequiredException). Recommended actions are derived from the EC2
// store's EBS volumes on every read (computeoptimizerautomation_actions.go);
// automation events apply them to EC2 and roll them back. Automation rules
// (computeoptimizerautomation_rules.go) carry a revision every change bumps.
//
// Lock order: EC2 is read or changed with coaStore.mu released.

const (
	coaAccount = "123456789012"
	coaRegion  = "us-east-1"
	// ponytail: per-store caps on what callers can make.
	coaMaxAccounts   = 1000
	coaMaxOrgConfigs = 1000
	coaMaxRules      = 100
	coaMaxEvents     = 1000
)

var coaAPI = &cborAPI{
	service: "ComputeOptimizerAutomationService", namespace: "com.amazonaws.computeoptimizerautomation",
	signing: "aco-automation", host: "aco-automation.", messageKey: "message", invalid: coaInvalid,
	model: awsmodels.ComputeOptimizerAutomationModel,
}

func init() {
	coaAPI.handlers = map[string]cborHandler{
		"AssociateAccounts":                         coaEnrolled((*Server).coaAssociateAccounts),
		"CreateAutomationRule":                      coaEnrolled((*Server).coaCreateRule),
		"DeleteAutomationRule":                      coaEnrolled((*Server).coaDeleteRule),
		"DeleteOrganizationEnrollmentConfiguration": coaEnrolled((*Server).coaDeleteOrgConfig),
		"DisassociateAccounts":                      coaEnrolled((*Server).coaDisassociateAccounts),
		"GetAutomationEvent":                        coaEnrolled((*Server).coaGetEvent),
		"GetAutomationRule":                         coaEnrolled((*Server).coaGetRule),
		"GetEnrollmentConfiguration":                (*Server).coaGetEnrollment,
		"ListAccounts":                              coaEnrolled((*Server).coaListAccounts),
		"ListAutomationEventSteps":                  coaEnrolled((*Server).coaListEventSteps),
		"ListAutomationEventSummaries":              coaEnrolled((*Server).coaListEventSummaries),
		"ListAutomationEvents":                      coaEnrolled((*Server).coaListEvents),
		"ListAutomationRulePreview":                 coaEnrolled((*Server).coaRulePreview),
		"ListAutomationRulePreviewSummaries":        coaEnrolled((*Server).coaRulePreviewSummaries),
		"ListAutomationRules":                       coaEnrolled((*Server).coaListRules),
		"ListOrganizationEnrollmentConfigurations":  coaEnrolled((*Server).coaListOrgConfigs),
		"ListOrganizationalUnits":                   coaEnrolled((*Server).coaListOrgUnits),
		"ListRecommendedActionSummaries":            coaEnrolled((*Server).coaListActionSummaries),
		"ListRecommendedActions":                    coaEnrolled((*Server).coaListActions),
		"ListTagsForResource":                       coaEnrolled((*Server).coaListTags),
		"PutOrganizationEnrollmentConfiguration":    coaEnrolled((*Server).coaPutOrgConfig),
		"RollbackAutomationEvent":                   coaEnrolled((*Server).coaRollbackEvent),
		"StartAutomationEvent":                      coaEnrolled((*Server).coaStartEvent),
		"TagResource":                               coaEnrolled((*Server).coaTagResource),
		"UntagResource":                             coaEnrolled((*Server).coaUntagResource),
		"UpdateAutomationRule":                      coaEnrolled((*Server).coaUpdateRule),
		"UpdateEnrollmentConfiguration":             (*Server).coaUpdateEnrollment,
	}
}

func (s *Server) handleComputeOptimizerAutomationRouter(w http.ResponseWriter, r *http.Request) bool {
	return s.cborServe(w, r, coaAPI)
}

func coaInvalid(msg string) *cborErr {
	return cborErrorf(http.StatusBadRequest, "InvalidParameterValueException", "%s", msg)
}

func coaNotFound(format string, args ...any) *cborErr {
	return cborErrorf(http.StatusNotFound, "ResourceNotFoundException", format, args...)
}

func coaMismatch() *cborErr {
	return cborErrorf(http.StatusConflict, "IdempotentParameterMismatchException", "clientToken was already used with different parameters")
}

// coaEnrolled refuses calls until the account has opted in.
func coaEnrolled(h cborHandler) cborHandler {
	return func(s *Server, req cborRequest) (map[string]any, *cborErr) {
		st := s.computeOptimizerAutomation
		st.mu.Lock()
		active := st.status == "Active"
		st.mu.Unlock()
		if !active {
			return nil, cborErrorf(http.StatusForbidden, "OptInRequiredException", "the account must be enrolled in Compute Optimizer Automation first")
		}
		return h(s, req)
	}
}

type coaAccountInfo struct {
	status  string
	updated time.Time
}

type coaOrgConfig struct {
	targetType, ruleMode string
}

type coaStore struct {
	mu         sync.Mutex
	status     string
	updated    time.Time
	accounts   map[string]*coaAccountInfo
	orgConfigs map[string]coaOrgConfig // target ID -> configuration
	rules      map[string]*coaRule
	events     map[string]*coaEvent
	eventOrder []string
	tokens     cborTokens
	now        func() time.Time
	step       time.Duration
}

func newComputeOptimizerAutomationStore() *coaStore {
	return &coaStore{
		status: "Inactive", accounts: map[string]*coaAccountInfo{}, orgConfigs: map[string]coaOrgConfig{},
		rules: map[string]*coaRule{}, events: map[string]*coaEvent{}, now: time.Now, step: time.Second,
	}
}

// ruleModeLocked resolves a target's organization rule mode and its source.
func (st *coaStore) ruleModeLocked(target string) (string, map[string]any) {
	if c, ok := st.orgConfigs[target]; ok {
		return c.ruleMode, map[string]any{"sourceType": "Direct", "sourceTargetId": target}
	}
	return "AnyAllowed", map[string]any{"sourceType": "Default"}
}

// ---- enrollment ----

func (s *Server) coaGetEnrollment(req cborRequest) (map[string]any, *cborErr) {
	st := s.computeOptimizerAutomation
	st.mu.Lock()
	defer st.mu.Unlock()
	mode, _ := st.ruleModeLocked(coaAccount)
	orgStatus := "Inactive"
	if len(st.orgConfigs) > 0 {
		orgStatus = "Active"
	}
	out := map[string]any{"status": st.status, "organizationRuleMode": mode, "organizationEnrollmentConfigurationStatus": orgStatus}
	if !st.updated.IsZero() {
		out["lastUpdatedTimestamp"] = cborEpoch(st.updated)
	}
	return out, nil
}

func (s *Server) coaUpdateEnrollment(req cborRequest) (map[string]any, *cborErr) {
	status := cborStr(req.in, "status")
	if status != "Active" && status != "Inactive" {
		return nil, coaInvalid("status must be Active or Inactive")
	}
	st := s.computeOptimizerAutomation
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, _, mismatch := st.tokens.lookup("UpdateEnrollmentConfiguration", cborStr(req.in, "clientToken"), req.in); mismatch {
		return nil, coaMismatch()
	}
	if st.status != status {
		st.status, st.updated = status, st.now()
	}
	if st.updated.IsZero() {
		st.updated = st.now()
	}
	st.tokens.remember("UpdateEnrollmentConfiguration", cborStr(req.in, "clientToken"), req.in, status)
	return map[string]any{"status": st.status, "lastUpdatedTimestamp": cborEpoch(st.updated)}, nil
}

// ---- member accounts ----

func (s *Server) coaAssociateAccounts(req cborRequest) (map[string]any, *cborErr) {
	return s.coaChangeAccounts(req, "AssociateAccounts")
}

func (s *Server) coaDisassociateAccounts(req cborRequest) (map[string]any, *cborErr) {
	return s.coaChangeAccounts(req, "DisassociateAccounts")
}

// coaChangeAccounts associates or disassociates member accounts; accounts it
// can't change are reported in errors, not failed.
func (s *Server) coaChangeAccounts(req cborRequest, op string) (map[string]any, *cborErr) {
	ids := cborStrings(req.in, "accountIds")
	if len(ids) == 0 || len(ids) > 100 {
		return nil, coaInvalid("accountIds must list 1-100 accounts")
	}
	st := s.computeOptimizerAutomation
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, _, mismatch := st.tokens.lookup(op, cborStr(req.in, "clientToken"), req.in); mismatch {
		return nil, coaMismatch()
	}
	done, errs := []any{}, []any{}
	for _, id := range ids {
		_, known := st.accounts[id]
		switch {
		case id == coaAccount:
			errs = append(errs, id+": the management account can't be associated or disassociated")
		case op == "AssociateAccounts" && known:
			errs = append(errs, id+": the account is already associated")
		case op == "AssociateAccounts" && len(st.accounts) >= coaMaxAccounts:
			errs = append(errs, id+": the organization already has the maximum number of associated accounts")
		case op == "AssociateAccounts":
			st.accounts[id] = &coaAccountInfo{status: "Active", updated: st.now()}
			done = append(done, id)
		case !known:
			errs = append(errs, id+": the account is not associated")
		default:
			delete(st.accounts, id)
			done = append(done, id)
		}
	}
	st.tokens.remember(op, cborStr(req.in, "clientToken"), req.in, "")
	return map[string]any{"accountIds": done, "errors": errs}, nil
}

func (s *Server) coaListAccounts(req cborRequest) (map[string]any, *cborErr) {
	st := s.computeOptimizerAutomation
	st.mu.Lock()
	defer st.mu.Unlock()
	ids := make([]string, 0, len(st.accounts))
	for id := range st.accounts {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	start, end, next, err := cborPage(cborStr(req.in, "nextToken"), len(ids), cborNum(req.in, "maxResults", 1000), coaInvalid)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, end-start)
	for _, id := range ids[start:end] {
		a := st.accounts[id]
		mode, source := st.ruleModeLocked(id)
		items = append(items, map[string]any{
			"accountId": id, "status": a.status, "organizationRuleMode": mode, "organizationRuleModeSource": source,
			"lastUpdatedTimestamp": cborEpoch(a.updated),
		})
	}
	return map[string]any{"accounts": items, "nextToken": next}, nil
}

// ---- organization enrollment configurations ----

func coaTarget(in map[string]any) (string, string, *cborErr) {
	kind, id, err := cborUnion(in, "target", coaInvalid)
	if err != nil {
		return "", "", err
	}
	if kind == "accountId" {
		if len(id) != 12 {
			return "", "", coaInvalid("target.accountId must be a 12-digit account ID")
		}
		return "Account", id, nil
	}
	if !coaOURe.MatchString(id) {
		return "", "", coaInvalid("target.organizationalUnitId is not a valid organizational unit ID")
	}
	return "OrganizationalUnit", id, nil
}

func (s *Server) coaPutOrgConfig(req cborRequest) (map[string]any, *cborErr) {
	targetType, id, cerr := coaTarget(req.in)
	if cerr != nil {
		return nil, cerr
	}
	mode := cborStr(req.in, "organizationRuleMode")
	if mode == "" {
		mode = "AnyAllowed"
	}
	st := s.computeOptimizerAutomation
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, _, mismatch := st.tokens.lookup("PutOrganizationEnrollmentConfiguration", cborStr(req.in, "clientToken"), req.in); mismatch {
		return nil, coaMismatch()
	}
	if _, ok := st.orgConfigs[id]; !ok && len(st.orgConfigs) >= coaMaxOrgConfigs {
		return nil, cborErrorf(http.StatusPaymentRequired, "ServiceQuotaExceededException", "at most %d enrollment configurations", coaMaxOrgConfigs)
	}
	st.orgConfigs[id] = coaOrgConfig{targetType: targetType, ruleMode: mode}
	st.tokens.remember("PutOrganizationEnrollmentConfiguration", cborStr(req.in, "clientToken"), req.in, id)
	return map[string]any{}, nil
}

func (s *Server) coaDeleteOrgConfig(req cborRequest) (map[string]any, *cborErr) {
	_, id, cerr := coaTarget(req.in)
	if cerr != nil {
		return nil, cerr
	}
	st := s.computeOptimizerAutomation
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, ok := st.orgConfigs[id]; !ok {
		return nil, cborErrorf(http.StatusConflict, "ConflictException", "%s has no enrollment configuration", id)
	}
	delete(st.orgConfigs, id)
	return map[string]any{}, nil
}

func (s *Server) coaListOrgConfigs(req cborRequest) (map[string]any, *cborErr) {
	targetType := cborStr(req.in, "targetType")
	st := s.computeOptimizerAutomation
	st.mu.Lock()
	defer st.mu.Unlock()
	ids := []string{}
	for id, c := range st.orgConfigs {
		if targetType == "" || c.targetType == targetType {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	start, end, next, err := cborPage(cborStr(req.in, "nextToken"), len(ids), cborNum(req.in, "maxResults", 1000), coaInvalid)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, end-start)
	for _, id := range ids[start:end] {
		c := st.orgConfigs[id]
		items = append(items, map[string]any{"targetId": id, "targetType": c.targetType, "organizationRuleMode": c.ruleMode})
	}
	return map[string]any{"organizationEnrollmentConfigurations": items, "nextToken": next}, nil
}

// coaListOrgUnits lists the requested OUs, or every OU with a configuration.
func (s *Server) coaListOrgUnits(req cborRequest) (map[string]any, *cborErr) {
	st := s.computeOptimizerAutomation
	st.mu.Lock()
	defer st.mu.Unlock()
	ids := cborStrings(req.in, "organizationalUnitIds")
	if len(ids) == 0 {
		for id, c := range st.orgConfigs {
			if c.targetType == "OrganizationalUnit" {
				ids = append(ids, id)
			}
		}
	}
	sort.Strings(ids)
	ids = slices.Compact(ids)
	start, end, next, err := cborPage(cborStr(req.in, "nextToken"), len(ids), cborNum(req.in, "maxResults", 1000), coaInvalid)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, end-start)
	for _, id := range ids[start:end] {
		mode, source := st.ruleModeLocked(id)
		items = append(items, map[string]any{
			"organizationalUnitId": id, "autoEnrollMemberAccounts": "None", "organizationRuleMode": mode, "organizationRuleModeSource": source,
		})
	}
	return map[string]any{"organizationalUnits": items, "nextToken": next}, nil
}
