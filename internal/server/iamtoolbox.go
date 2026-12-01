package server

import (
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// IAM Toolbox: REST JSON signed iam. The IAM query API also signs as iam,
// so only this service's own paths (GET /authorization-details/{id} and
// /authorization-details/{id}/policy) are claimed and IAM keeps the rest.
//
// Authorization details are recorded by Stackyard services when they deny a
// request on policy grounds — the AWS Sign-In resource-based policy
// (signin_policy.go) — and the denial message carries the authorization ID.
// Each record keeps the request context, the evaluation and a copy of every
// policy evaluated, as it was at the time.

const (
	iamtbMaxRecords = 500
	iamtbRecordTTL  = 24 * time.Hour
	iamtbPageSize   = 20
)

var iamtbAPIDef = (&aaccAPI{
	signing: "iam", hostPrefix: "iam-toolbox.",
	model: awsmodels.IAMToolboxModel, routes: iamtbRoutes, writeError: aaccWriteError,
	handlers: map[string]aaccHandler{
		"GetRequestAuthorizationDetails": (*Server).iamtbGetDetails,
		"GetRequestAuthorizationPolicy":  (*Server).iamtbGetPolicy,
	},
}).init()

func (s *Server) handleIAMToolboxRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	return s.aaccServe(w, r, iamtbAPIDef)
}

type iamtbStore struct {
	mu      sync.Mutex
	records map[string]*iamtbRecord
	order   []string
}

// iamtbPolicy is one evaluated policy, captured with its document.
type iamtbPolicy struct {
	typ, uri, attachedTo string
	source               map[string]string
	document             map[string]any
}

// iamtbEvaluation is one action/resource evaluation of a denied request.
type iamtbEvaluation struct {
	action, resource, effect, checkType string
	matched                             map[string][]string // policy uri -> matched statement sids
}

type iamtbRecord struct {
	id          string
	created     time.Time
	context     map[string]string
	evaluations []iamtbEvaluation
	policies    []iamtbPolicy
}

func newIAMToolboxStore() *iamtbStore {
	return &iamtbStore{records: map[string]*iamtbRecord{}}
}

// record stores a denied request's authorization details and returns its
// ID. The caller hands over ownership of rec's maps.
func (st *iamtbStore) record(rec *iamtbRecord) string {
	st.mu.Lock()
	defer st.mu.Unlock()
	rec.id = aaccRandomFrom("abcdefghijklmnopqrstuvwxyz0123456789", 32)
	rec.created = time.Now().UTC()
	for len(st.order) >= iamtbMaxRecords {
		delete(st.records, st.order[0])
		st.order = st.order[1:]
	}
	st.records[rec.id] = rec
	st.order = append(st.order, rec.id)
	return rec.id
}

func (st *iamtbStore) getLocked(id string) (*iamtbRecord, *aaccErr) {
	rec := st.records[id]
	if rec == nil || time.Since(rec.created) > iamtbRecordTTL {
		return nil, aaccNotFound("no authorization details for %s", id)
	}
	return rec, nil
}

func (e iamtbEvaluation) out() map[string]any {
	var matched []any
	for uri, sids := range e.matched {
		stmts := make([]any, 0, len(sids))
		for _, sid := range sids {
			stmts = append(stmts, map[string]any{"sid": sid, "evaluatedEffect": "DENY"})
		}
		matched = append(matched, map[string]any{"uri": uri, "matchedStatements": stmts})
	}
	check := map[string]any{"checkType": e.checkType, "evaluatedEffect": e.effect, "relevantPolicyTypes": []any{"RESOURCE_BASED_POLICY"}}
	if matched != nil {
		check["matchedPolicies"] = matched
	}
	return map[string]any{
		"action": e.action, "resource": e.resource, "evaluatedEffect": e.effect,
		"checks": []any{check},
	}
}

func (s *Server) iamtbGetDetails(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.iamToolbox
	st.mu.Lock()
	defer st.mu.Unlock()
	rec, err := st.getLocked(aaccStr(c.in, "authorizationId"))
	if err != nil {
		return nil, err
	}
	start, end, next, err := aaccPage(aaccStr(c.in, "nextToken"), len(rec.evaluations), iamtbPageSize)
	if err != nil {
		return nil, err
	}
	ctx := make(map[string]any, len(rec.context))
	for k, v := range rec.context {
		ctx[k] = v
	}
	evals := make([]any, 0, end-start)
	for _, e := range rec.evaluations[start:end] {
		evals = append(evals, e.out())
	}
	policies := make([]any, 0, len(rec.policies))
	for _, p := range rec.policies {
		src := make(map[string]any, len(p.source))
		for k, v := range p.source {
			src[k] = v
		}
		policies = append(policies, map[string]any{
			"type": p.typ, "inline": true, "uri": p.uri, "policySource": src,
			"attachedTo": []any{map[string]any{"arn": p.attachedTo}},
		})
	}
	return map[string]any{"requestContext": ctx, "evaluations": evals, "policies": policies, "nextToken": next}, nil
}

func (s *Server) iamtbGetPolicy(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.iamToolbox
	st.mu.Lock()
	defer st.mu.Unlock()
	rec, err := st.getLocked(aaccStr(c.in, "authorizationId"))
	if err != nil {
		return nil, err
	}
	uri := aaccStr(c.in, "policyUri")
	if !strings.HasPrefix(uri, "arn:") {
		return nil, aaccInvalid("policyUri %q is not a policy ARN", uri)
	}
	for _, p := range rec.policies {
		if p.uri == uri {
			return map[string]any{"policyDocument": aaccDeepCopy(p.document)}, nil
		}
	}
	return nil, aaccNotFound("policy %s was not evaluated for %s", uri, rec.id)
}
