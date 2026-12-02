package server

import (
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// AWS SupportAuthZ: REST JSON signed supportauthz. Support permits authorize
// an AWS support operator to run catalogued support actions on resources,
// signed with a customer-managed KMS key (ECC_NIST_P384, SIGN_VERIFY, checked
// in the KMS store before this store's lock is taken). A permit is ACTIVE
// inside its allowAfter/allowBefore window and INACTIVE outside it; deleting
// one reports DELETING until it is gone. Operator permit requests arrive
// through the Stackyard helper POST /_stackyard/supportauthz/permit-requests,
// are ACCEPTED when a permit is created for their support case and can be
// REJECTED.

const (
	sauthzMaxPermits  = 200
	sauthzMaxRequests = 200
	sauthzMaxTags     = 50
	sauthzDeleteDelay = 300 * time.Millisecond
	sauthzMaxHelper   = 16 << 10
)

var sauthzAPIDef = (&aaccAPI{
	signing: "supportauthz", hostPrefix: "supportauthz.", ownsSigning: true,
	model: awsmodels.SupportAuthZModel, routes: sauthzRoutes, writeError: sauthzWriteError,
	handlers: map[string]aaccHandler{
		"CreateSupportPermit":        (*Server).sauthzCreatePermit,
		"DeleteSupportPermit":        (*Server).sauthzDeletePermit,
		"GetAction":                  (*Server).sauthzGetAction,
		"GetSupportPermit":           (*Server).sauthzGetPermit,
		"ListActions":                (*Server).sauthzListActions,
		"ListSupportPermitRequests":  (*Server).sauthzListRequests,
		"ListSupportPermits":         (*Server).sauthzListPermits,
		"ListTagsForResource":        (*Server).sauthzListTags,
		"RejectSupportPermitRequest": (*Server).sauthzRejectRequest,
		"TagResource":                (*Server).sauthzTagResource,
		"UntagResource":              (*Server).sauthzUntagResource,
	},
}).init()

func (s *Server) handleSupportAuthZRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	return s.aaccServe(w, r, sauthzAPIDef)
}

// sauthzWriteError writes SupportAuthZ's error shapes (message plus
// resourceId/resourceType or fieldList).
func sauthzWriteError(w http.ResponseWriter, e *aaccErr) {
	payload := map[string]any{"message": e.msg}
	for k, v := range e.extra {
		payload[k] = v
	}
	body, _ := json.Marshal(payload)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-ErrorType", e.code)
	w.WriteHeader(e.status)
	_, _ = w.Write(body)
}

func sauthzNotFound(id, typ string) *aaccErr {
	e := aaccNotFound("%s %s was not found", typ, id)
	e.extra = map[string]any{"resourceId": id, "resourceType": typ}
	return e
}

// sauthzActions is the catalog of support actions an operator can be
// permitted, by service.
var sauthzActions = []struct{ action, description string }{
	{"dynamodb:DescribeTable", "Read a table's configuration and status."},
	{"dynamodb:RestoreTableToPointInTime", "Restore a table to a point in time on your behalf."},
	{"ec2:DescribeInstances", "Read instance configuration and state."},
	{"ec2:GetConsoleOutput", "Read an instance's console output for troubleshooting."},
	{"ec2:RebootInstances", "Reboot instances on your behalf."},
	{"lambda:GetFunctionConfiguration", "Read a function's configuration."},
	{"rds:DescribeDBInstances", "Read database instance configuration and status."},
	{"rds:RebootDBInstance", "Reboot a database instance on your behalf."},
	{"s3:GetBucketPolicy", "Read a bucket's policy."},
	{"s3:GetBucketReplication", "Read a bucket's replication configuration."},
}

func sauthzAction(name string) (string, bool) {
	for _, a := range sauthzActions {
		if a.action == name {
			return a.description, true
		}
	}
	return "", false
}

type sauthzStore struct {
	mu       sync.Mutex
	permits  map[string]*sauthzPermit // by arn
	tokens   map[string]string        // client token -> arn
	requests map[string]*sauthzRequest
}

type sauthzPermit struct {
	name, arn, description, kmsKey, caseID string
	permit                                 map[string]any
	window                                 [2]time.Time // allowAfter, allowBefore (zero = open)
	created                                time.Time
	deleting                               time.Time // set while DELETING
	tags                                   map[string]string
}

type sauthzRequest struct {
	arn, caseID, status string
	permit              map[string]any
	created, updated    time.Time
}

func newSupportAuthZStore() *sauthzStore {
	return &sauthzStore{permits: map[string]*sauthzPermit{}, tokens: map[string]string{}, requests: map[string]*sauthzRequest{}}
}

func (p *sauthzPermit) status(now time.Time) string {
	switch {
	case !p.deleting.IsZero():
		return "DELETING"
	case !p.window[0].IsZero() && now.Before(p.window[0]), !p.window[1].IsZero() && !now.Before(p.window[1]):
		return "INACTIVE"
	}
	return "ACTIVE"
}

// sweepLocked drops permits whose deletion has finished.
func (st *sauthzStore) sweepLocked(now time.Time) {
	for arn, p := range st.permits {
		if !p.deleting.IsZero() && now.After(p.deleting.Add(sauthzDeleteDelay)) {
			delete(st.permits, arn)
		}
	}
}

func (p *sauthzPermit) out(now time.Time, withTags bool) map[string]any {
	out := map[string]any{
		"name": p.name, "arn": p.arn, "permit": aaccDeepCopy(p.permit), "status": p.status(now),
		"signingKeyInfo": map[string]any{"kmsKey": p.kmsKey}, "createdAt": c9Epoch(p.created),
	}
	if p.description != "" {
		out["description"] = p.description
	}
	if p.caseID != "" {
		out["supportCaseDisplayId"] = p.caseID
	}
	if withTags {
		out["tags"] = aaccTagsOut(p.tags)
	}
	return out
}

func aaccDeepCopy(m map[string]any) map[string]any {
	raw, _ := json.Marshal(m)
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	return out
}

// sauthzCheckPermit validates the permit's unions, actions and conditions
// and returns its time window.
func sauthzCheckPermit(p map[string]any) ([2]time.Time, *aaccErr) {
	var window [2]time.Time
	acts, res := aaccMap(p, "actions"), aaccMap(p, "resources")
	if (acts["allActions"] != nil) == (acts["actions"] != nil) {
		return window, aaccInvalid("permit.actions must set exactly one of allActions or actions")
	}
	if (res["allResourcesInRegion"] != nil) == (res["resources"] != nil) {
		return window, aaccInvalid("permit.resources must set exactly one of allResourcesInRegion or resources")
	}
	for _, a := range aaccStrings(acts, "actions") {
		if _, ok := sauthzAction(a); !ok {
			return window, aaccInvalid("%s is not a supported support action", a)
		}
	}
	conds, _ := p["conditions"].([]any)
	for _, raw := range conds {
		c, _ := raw.(map[string]any)
		if t, ok := aaccTime(c, "allowAfter"); ok && (window[0].IsZero() || t.After(window[0])) {
			window[0] = t
		}
		if t, ok := aaccTime(c, "allowBefore"); ok && (window[1].IsZero() || t.Before(window[1])) {
			window[1] = t
		}
	}
	if !window[0].IsZero() && !window[1].IsZero() && !window[0].Before(window[1]) {
		return window, aaccInvalid("allowAfter must be before allowBefore")
	}
	return window, nil
}

// sauthzCheckKey requires an enabled ECC_NIST_P384 SIGN_VERIFY key in KMS.
func (s *Server) sauthzCheckKey(ref string) *aaccErr {
	key, err := s.kms.DescribeKey(ref)
	if err != nil {
		return aaccInvalid("KMS key %s was not found", ref)
	}
	if !key.Enabled || key.KeySpec != "ECC_NIST_P384" || key.KeyUsage != "SIGN_VERIFY" {
		return aaccInvalid("KMS key %s must be an enabled ECC_NIST_P384 key with SIGN_VERIFY usage", ref)
	}
	return nil
}

func (s *Server) sauthzCreatePermit(c *aaccCall) (map[string]any, *aaccErr) {
	permit := aaccMap(c.in, "permit")
	window, err := sauthzCheckPermit(permit)
	if err != nil {
		return nil, err
	}
	kmsKey := aaccStr(aaccMap(c.in, "signingKeyInfo"), "kmsKey")
	if kmsKey == "" {
		return nil, aaccInvalid("signingKeyInfo.kmsKey is required")
	}
	if err := s.sauthzCheckKey(kmsKey); err != nil {
		return nil, err
	}
	tags, err := aaccMergeTags(nil, aaccTags(c.in, "tags"), sauthzMaxTags)
	if err != nil {
		return nil, err
	}
	name, token := aaccStr(c.in, "name"), aaccStr(c.in, "clientToken")
	st := s.supportAuthZ
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now().UTC()
	st.sweepLocked(now)
	if arn, ok := st.tokens[token]; ok && token != "" && st.permits[arn] != nil {
		return st.permits[arn].out(now, true), nil
	}
	for _, p := range st.permits {
		if p.name == name {
			e := aaccConflict("support permit %s already exists", name)
			e.extra = map[string]any{"resourceId": p.arn, "resourceType": "SupportPermit"}
			return nil, e
		}
	}
	if len(st.permits) >= sauthzMaxPermits {
		return nil, aaccQuota("an account can have at most %d support permits", sauthzMaxPermits)
	}
	p := &sauthzPermit{
		name: name, arn: "arn:aws:supportauthz:" + aaccRegion + ":" + aaccAccount + ":support-permit/" + name,
		description: aaccStr(c.in, "description"), kmsKey: kmsKey, caseID: aaccStr(c.in, "supportCaseDisplayId"),
		permit: aaccDeepCopy(permit), window: window, created: now, tags: tags,
	}
	st.permits[p.arn] = p
	if token != "" {
		if len(st.tokens) >= sauthzMaxPermits {
			clear(st.tokens)
		}
		st.tokens[token] = p.arn
	}
	// A permit for a support case answers that case's pending requests.
	for _, r := range st.requests {
		if p.caseID != "" && r.caseID == p.caseID && r.status == "PENDING" {
			r.status, r.updated = "ACCEPTED", now
		}
	}
	return p.out(now, true), nil
}

// permitLocked finds a permit by ARN or name.
func (st *sauthzStore) permitLocked(id string, now time.Time) (*sauthzPermit, *aaccErr) {
	st.sweepLocked(now)
	if p := st.permits[id]; p != nil {
		return p, nil
	}
	for _, p := range st.permits {
		if p.name == id {
			return p, nil
		}
	}
	return nil, sauthzNotFound(id, "SupportPermit")
}

func (s *Server) sauthzGetPermit(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.supportAuthZ
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now().UTC()
	p, err := st.permitLocked(aaccStr(c.in, "supportPermitIdentifier"), now)
	if err != nil {
		return nil, err
	}
	return p.out(now, true), nil
}

func (s *Server) sauthzDeletePermit(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.supportAuthZ
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now().UTC()
	p, err := st.permitLocked(aaccStr(c.in, "supportPermitIdentifier"), now)
	if err != nil {
		return nil, err
	}
	if p.deleting.IsZero() {
		p.deleting = now
	}
	return p.out(now, false), nil
}

func (s *Server) sauthzListPermits(c *aaccCall) (map[string]any, *aaccErr) {
	want := map[string]bool{}
	for _, v := range aaccStrings(c.in, "supportPermitStatuses") {
		want[v] = true
	}
	st := s.supportAuthZ
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now().UTC()
	st.sweepLocked(now)
	matches := make([]*sauthzPermit, 0, len(st.permits))
	for _, p := range st.permits {
		if len(want) == 0 || want[p.status(now)] {
			matches = append(matches, p)
		}
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i].name < matches[j].name })
	start, end, next, err := aaccPage(aaccStr(c.in, "nextToken"), len(matches), aaccInt(c.in, "maxResults", 100))
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, end-start)
	for _, p := range matches[start:end] {
		items = append(items, p.out(now, false))
	}
	return map[string]any{"supportPermits": items, "nextToken": next}, nil
}

// ---- actions ----

func (s *Server) sauthzGetAction(c *aaccCall) (map[string]any, *aaccErr) {
	name := aaccStr(c.in, "action")
	desc, ok := sauthzAction(name)
	if !ok {
		return nil, sauthzNotFound(name, "Action")
	}
	service, _, _ := strings.Cut(name, ":")
	return map[string]any{"action": name, "service": service, "description": desc}, nil
}

func (s *Server) sauthzListActions(c *aaccCall) (map[string]any, *aaccErr) {
	service := aaccStr(c.in, "service")
	var items []any
	for _, a := range sauthzActions {
		if strings.HasPrefix(a.action, service+":") {
			items = append(items, map[string]any{"action": a.action, "service": service, "description": a.description})
		}
	}
	start, end, next, err := aaccPage(aaccStr(c.in, "nextToken"), len(items), aaccInt(c.in, "maxResults", 100))
	if err != nil {
		return nil, err
	}
	return map[string]any{"actionSummaries": append([]any{}, items[start:end]...), "nextToken": next}, nil
}

// ---- operator permit requests ----

func (r *sauthzRequest) out() map[string]any {
	return map[string]any{
		"requestArn": r.arn, "permit": aaccDeepCopy(r.permit), "supportCaseDisplayId": r.caseID,
		"status": r.status, "createdAt": c9Epoch(r.created), "updatedAt": c9Epoch(r.updated),
	}
}

func (s *Server) sauthzListRequests(c *aaccCall) (map[string]any, *aaccErr) {
	caseID := aaccStr(c.in, "supportCaseDisplayId")
	st := s.supportAuthZ
	st.mu.Lock()
	defer st.mu.Unlock()
	matches := make([]*sauthzRequest, 0, len(st.requests))
	for _, r := range st.requests {
		if caseID == "" || r.caseID == caseID {
			matches = append(matches, r)
		}
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i].arn < matches[j].arn })
	start, end, next, err := aaccPage(aaccStr(c.in, "nextToken"), len(matches), aaccInt(c.in, "maxResults", 100))
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, end-start)
	for _, r := range matches[start:end] {
		items = append(items, r.out())
	}
	return map[string]any{"supportPermitRequests": items, "nextToken": next}, nil
}

func (s *Server) sauthzRejectRequest(c *aaccCall) (map[string]any, *aaccErr) {
	arn := aaccStr(c.in, "requestArn")
	st := s.supportAuthZ
	st.mu.Lock()
	defer st.mu.Unlock()
	r := st.requests[arn]
	if r == nil {
		return nil, sauthzNotFound(arn, "SupportPermitRequest")
	}
	switch r.status {
	case "REJECTED":
	case "PENDING":
		r.status, r.updated = "REJECTED", time.Now().UTC()
	default:
		e := aaccConflict("permit request %s is %s", arn, r.status)
		e.extra = map[string]any{"resourceId": arn, "resourceType": "SupportPermitRequest"}
		return nil, e
	}
	return map[string]any{"requestArn": arn}, nil
}

// handleSupportAuthZPermitRequest simulates an AWS support operator asking
// for a permit on a support case.
func (s *Server) handleSupportAuthZPermitRequest(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength < 0 || r.ContentLength > sauthzMaxHelper {
		sauthzWriteError(w, aaccInvalid("request body must declare a Content-Length of at most %d bytes", sauthzMaxHelper))
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, sauthzMaxHelper))
	in := map[string]any{}
	if err != nil || json.Unmarshal(raw, &in) != nil {
		sauthzWriteError(w, aaccInvalid("body must be a JSON object"))
		return
	}
	m := awsmodels.SupportAuthZModel()
	caseID := aaccStr(in, "supportCaseDisplayId")
	permit := aaccMap(in, "permit")
	if problems := m.Validate("Permit", permit); len(problems) > 0 || permit == nil || len(m.Validate("SupportCaseDisplayId", caseID)) > 0 || caseID == "" {
		sauthzWriteError(w, aaccInvalid("supportCaseDisplayId and a valid permit are required"))
		return
	}
	if _, err := sauthzCheckPermit(permit); err != nil {
		sauthzWriteError(w, err)
		return
	}
	conformed, _ := m.Conform("Permit", permit).(map[string]any)
	st := s.supportAuthZ
	st.mu.Lock()
	if len(st.requests) >= sauthzMaxRequests {
		st.mu.Unlock()
		sauthzWriteError(w, aaccQuota("too many support permit requests"))
		return
	}
	now := time.Now().UTC()
	req := &sauthzRequest{
		arn:    "arn:aws:supportauthz:" + aaccRegion + ":" + aaccAccount + ":support-permit-request/" + strings.ToLower(aaccRandomFrom(aaccAlnum, 20)),
		caseID: caseID, status: "PENDING", permit: conformed, created: now, updated: now,
	}
	st.requests[req.arn] = req
	out := req.out()
	st.mu.Unlock()
	out["createdAt"], out["updatedAt"] = now.Format(time.RFC3339), now.Format(time.RFC3339)
	body, _ := json.Marshal(out)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// ---- tags ----

func (s *Server) sauthzTagged(c *aaccCall, apply func(p *sauthzPermit) *aaccErr) (map[string]any, *aaccErr) {
	st := s.supportAuthZ
	st.mu.Lock()
	defer st.mu.Unlock()
	arn := aaccStr(c.in, "resourceArn")
	st.sweepLocked(time.Now().UTC())
	p := st.permits[arn]
	if p == nil {
		return nil, sauthzNotFound(arn, "SupportPermit")
	}
	if err := apply(p); err != nil {
		return nil, err
	}
	return map[string]any{"tags": aaccTagsOut(p.tags)}, nil
}

func (s *Server) sauthzListTags(c *aaccCall) (map[string]any, *aaccErr) {
	return s.sauthzTagged(c, func(*sauthzPermit) *aaccErr { return nil })
}

func (s *Server) sauthzTagResource(c *aaccCall) (map[string]any, *aaccErr) {
	return s.sauthzTagged(c, func(p *sauthzPermit) *aaccErr {
		tags, err := aaccMergeTags(p.tags, aaccTags(c.in, "tags"), sauthzMaxTags)
		if err == nil {
			p.tags = tags
		}
		return err
	})
}

func (s *Server) sauthzUntagResource(c *aaccCall) (map[string]any, *aaccErr) {
	return s.sauthzTagged(c, func(p *sauthzPermit) *aaccErr {
		p.tags = aaccWithoutTags(p.tags, aaccStrings(c.in, "tagKeys"))
		return nil
	})
}
