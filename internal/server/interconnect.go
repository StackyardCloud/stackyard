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

// AWS Interconnect: rpc-v2-cbor and awsJson1_0 (cbor_rpc.go), target prefix
// Interconnect, signed interconnect. Connections between this account's
// Direct Connect gateways (the attach points) and partner cloud or last-mile
// environments; their state moves on by itself:
//
//	requested (last-mile, waiting for the remote party) -> pending -> available
//	available -> updating -> available (bandwidth change)
//	* -> deleting -> deleted
//
// Activation keys have the form ICX1:<environmentId>:<bandwidth>:<nonce>; a
// partner hands one over and AcceptConnectionProposal turns it into a
// connection. Keys issued by CreateConnection follow the same form.

const (
	icxAccount = "123456789012"
	icxRegion  = "us-east-1"
	// ponytail: live connections per account and tags per connection; deleted
	// connections stay readable for icxDeletedTTL and are then forgotten.
	icxMaxConnections = 50
	icxMaxTags        = 50
	icxDeletedTTL     = 10 * time.Minute
)

var icxAPI = &cborAPI{
	service: "Interconnect", namespace: "com.amazonaws.interconnect", signing: "interconnect", host: "interconnect.",
	messageKey: "message", invalid: icxInvalid, model: awsmodels.InterconnectModel,
}

func init() {
	icxAPI.handlers = map[string]cborHandler{
		"AcceptConnectionProposal":   (*Server).icxAcceptProposal,
		"CreateConnection":           (*Server).icxCreateConnection,
		"DeleteConnection":           (*Server).icxDeleteConnection,
		"DescribeConnectionProposal": (*Server).icxDescribeProposal,
		"GetConnection":              (*Server).icxGetConnection,
		"GetEnvironment":             (*Server).icxGetEnvironment,
		"ListAttachPoints":           (*Server).icxListAttachPoints,
		"ListConnections":            (*Server).icxListConnections,
		"ListEnvironments":           (*Server).icxListEnvironments,
		"ListTagsForResource":        (*Server).icxListTags,
		"TagResource":                (*Server).icxTagResource,
		"UntagResource":              (*Server).icxUntagResource,
		"UpdateConnection":           (*Server).icxUpdateConnection,
	}
}

func (s *Server) handleInterconnectRouter(w http.ResponseWriter, r *http.Request) bool {
	return s.cborServe(w, r, icxAPI)
}

func icxInvalid(msg string) *cborErr {
	return cborErrorf(http.StatusBadRequest, "InterconnectValidationException", "%s", msg)
}

func icxClientError(format string, args ...any) *cborErr {
	return cborErrorf(http.StatusBadRequest, "InterconnectClientException", format, args...)
}

func icxNotFound(format string, args ...any) *cborErr {
	return cborErrorf(http.StatusNotFound, "ResourceNotFoundException", format, args...)
}

// ---- catalog: environments and attach points ----

type icxEnvironment struct {
	id, providerKind, provider, location, kind, state, remoteType string
	supported, available                                          []string
}

var icxEnvironments = []icxEnvironment{
	{id: "aws-azure-eastus", providerKind: "cloudServiceProvider", provider: "azure", location: "eastus", kind: "Cloud", state: "available",
		supported: []string{"1Gbps", "2Gbps", "5Gbps", "10Gbps"}, available: []string{"1Gbps", "2Gbps", "5Gbps", "10Gbps"}},
	{id: "aws-gcp-us-east4", providerKind: "cloudServiceProvider", provider: "google-cloud", location: "us-east4", kind: "Cloud", state: "available",
		supported: []string{"1Gbps", "2Gbps", "5Gbps", "10Gbps"}, available: []string{"1Gbps", "2Gbps", "5Gbps", "10Gbps"}},
	{id: "aws-oci-us-ashburn-1", providerKind: "cloudServiceProvider", provider: "oracle-cloud", location: "us-ashburn-1", kind: "Cloud", state: "limited",
		supported: []string{"1Gbps", "10Gbps"}, available: []string{"1Gbps"}},
	{id: "lumen-us-east-1", providerKind: "lastMileProvider", provider: "lumen", location: "us-east-1", kind: "LastMile", state: "available", remoteType: "email",
		supported: []string{"50Mbps", "100Mbps", "500Mbps", "1Gbps"}, available: []string{"50Mbps", "100Mbps", "500Mbps", "1Gbps"}},
}

func icxFindEnvironment(id string) *icxEnvironment {
	for i := range icxEnvironments {
		if icxEnvironments[i].id == id {
			return &icxEnvironments[i]
		}
	}
	return nil
}

func (e *icxEnvironment) payload() map[string]any {
	out := map[string]any{
		"provider": map[string]any{e.providerKind: e.provider}, "location": e.location, "environmentId": e.id,
		"state": e.state, "type": e.kind,
		"bandwidths":        map[string]any{"available": cborAnyStrings(e.available), "supported": cborAnyStrings(e.supported)},
		"activationPageUrl": "https://interconnect.console.stackyard.local/activate/" + e.id,
	}
	if e.remoteType != "" {
		out["remoteIdentifierType"] = e.remoteType
	}
	return out
}

// The account's Direct Connect gateways that connections attach to.
var icxGateways = []struct{ id, name string }{
	{"5f1a6c2e-3b4d-4e8f-9a0b-1c2d3e4f5a6b", "stackyard-dxgw-primary"},
	{"7c8d9e0f-1a2b-4c3d-8e5f-6a7b8c9d0e1f", "stackyard-dxgw-secondary"},
}

// attachLocked resolves an attach point union: a Direct Connect gateway of
// this account, or (the model's ARN form) an existing Interconnect connection.
func (st *icxStore) attachLocked(kind, value string) *cborErr {
	if kind == "arn" {
		c, err := st.lookupLocked(value)
		if err == nil && (c.state == "deleting" || c.state == "deleted") {
			err = icxClientError("connection %s is %s and can't be an attach point", c.id, c.state)
		}
		return err
	}
	for _, g := range icxGateways {
		if g.id == value {
			return nil
		}
	}
	return icxNotFound("Direct Connect gateway %s was not found", value)
}

// ---- store ----

type icxStep struct {
	state string
	at    time.Time
}

type icxConn struct {
	id, arn, sharedID, description, bandwidth, envID string
	attachKind, attachValue, remote, key             string
	state                                            string
	steps                                            []icxStep
	deletedAt                                        time.Time
	tags                                             map[string]string
}

type icxStore struct {
	mu     sync.Mutex
	conns  map[string]*icxConn
	keys   map[string]string // activation key -> connection ID
	tokens cborTokens
	now    func() time.Time
	step   time.Duration // time each transitional state lasts
}

func newInterconnectStore() *icxStore {
	return &icxStore{conns: map[string]*icxConn{}, keys: map[string]string{}, now: time.Now, step: time.Second}
}

// settle applies transitions that are due and forgets long-deleted connections.
func (st *icxStore) settleLocked() {
	now := st.now()
	for id, c := range st.conns {
		for len(c.steps) > 0 && !now.Before(c.steps[0].at) {
			c.state = c.steps[0].state
			c.steps = c.steps[1:]
			if c.state == "deleted" {
				c.deletedAt = now
			}
		}
		if c.state == "deleted" && now.Sub(c.deletedAt) > icxDeletedTTL {
			delete(st.conns, id)
			delete(st.keys, c.key)
		}
	}
}

// schedule sets state now and queues the following states one step apart.
func (st *icxStore) scheduleLocked(c *icxConn, state string, next ...string) {
	c.state = state
	c.steps = nil
	at := st.now()
	for _, n := range next {
		at = at.Add(st.step)
		c.steps = append(c.steps, icxStep{state: n, at: at})
	}
}

func icxBillingTier(bandwidth string) int {
	tiers := map[string]int{"50Mbps": 1, "100Mbps": 1, "500Mbps": 2, "1Gbps": 3, "2Gbps": 4, "5Gbps": 5, "10Gbps": 6, "25Gbps": 7, "100Gbps": 8}
	return tiers[bandwidth]
}

func (c *icxConn) summary() map[string]any {
	env := icxFindEnvironment(c.envID)
	return map[string]any{
		"id": c.id, "arn": c.arn, "description": c.description, "bandwidth": c.bandwidth,
		"attachPoint":   map[string]any{c.attachKind: c.attachValue},
		"environmentId": c.envID, "provider": map[string]any{env.providerKind: env.provider}, "location": env.location,
		"type": env.kind, "state": c.state, "sharedId": c.sharedID, "billingTier": float64(icxBillingTier(c.bandwidth)),
	}
}

func (c *icxConn) payload() map[string]any {
	out := c.summary()
	out["ownerAccount"] = icxAccount
	out["activationKey"] = c.key
	tags := make(map[string]any, len(c.tags))
	for k, v := range c.tags {
		tags[k] = v
	}
	out["tags"] = tags
	return out
}

// lookupLocked finds a connection by ID or ARN.
func (st *icxStore) lookupLocked(identifier string) (*icxConn, *cborErr) {
	id := identifier
	if i := strings.LastIndex(identifier, "connection/"); strings.HasPrefix(identifier, "arn:") && i >= 0 {
		id = identifier[i+len("connection/"):]
	}
	c := st.conns[id]
	if c == nil {
		return nil, icxNotFound("connection %s was not found", identifier)
	}
	return c, nil
}

func (st *icxStore) liveCountLocked() int {
	n := 0
	for _, c := range st.conns {
		if c.state != "deleted" {
			n++
		}
	}
	return n
}

func icxTagsIn(in map[string]any) (map[string]string, *cborErr) {
	raw := cborObj(in, "tags")
	if len(raw) > icxMaxTags {
		return nil, icxInvalid("a connection can have at most 50 tags")
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		s, _ := v.(string)
		out[k] = s
	}
	return out, nil
}

// icxParseKey splits an activation key into its environment and bandwidth.
func icxParseKey(key string) (*icxEnvironment, string, *cborErr) {
	parts := strings.Split(key, ":")
	if len(parts) != 4 || parts[0] != "ICX1" || parts[3] == "" {
		return nil, "", icxInvalid("the activation key is not valid")
	}
	env := icxFindEnvironment(parts[1])
	if env == nil || !slices.Contains(env.supported, parts[2]) {
		return nil, "", icxInvalid("the activation key is not valid")
	}
	return env, parts[2], nil
}

// newConnLocked validates and stores a connection. key is "" to issue one.
func (st *icxStore) newConnLocked(in map[string]any, env *icxEnvironment, bandwidth, key string) (*icxConn, *cborErr) {
	if env.state == "unavailable" {
		return nil, icxClientError("environment %s is unavailable", env.id)
	}
	if !slices.Contains(env.available, bandwidth) {
		return nil, icxInvalid("bandwidth " + bandwidth + " is not available in environment " + env.id)
	}
	kind, value, err := cborUnion(in, "attachPoint", icxInvalid)
	if err != nil {
		return nil, err
	}
	if err := st.attachLocked(kind, value); err != nil {
		return nil, err
	}
	remote := ""
	if r := cborObj(in, "remoteAccount"); r != nil {
		remote = cborStr(r, "identifier")
	}
	switch {
	case env.remoteType == "email" && !strings.Contains(remote, "@"):
		return nil, icxInvalid("environment " + env.id + " needs remoteAccount.identifier to be an email address")
	case env.remoteType == "" && remote != "":
		return nil, icxInvalid("environment " + env.id + " doesn't take a remote account")
	}
	tags, err := icxTagsIn(in)
	if err != nil {
		return nil, err
	}
	if st.liveCountLocked() >= icxMaxConnections {
		return nil, cborErrorf(http.StatusPaymentRequired, "ServiceQuotaExceededException", "an account can have at most %d connections", icxMaxConnections)
	}
	id := "mcc-" + cborRandomID(8)
	if key == "" {
		key = "ICX1:" + env.id + ":" + bandwidth + ":" + id
	}
	description := cborStr(in, "description")
	if description == "" {
		description = id
	}
	c := &icxConn{
		id: id, arn: "arn:aws:interconnect:" + icxRegion + ":" + icxAccount + ":connection/" + id, sharedID: uuid.NewString(),
		description: description, bandwidth: bandwidth, envID: env.id, attachKind: kind, attachValue: value,
		remote: remote, key: key, tags: tags,
	}
	if remote != "" {
		st.scheduleLocked(c, "requested", "pending", "available")
	} else {
		st.scheduleLocked(c, "pending", "available")
	}
	st.conns[id] = c
	st.keys[key] = id
	return c, nil
}

// idempotentLocked replays a create-like call seen before with the same token.
func (st *icxStore) idempotentLocked(op string, in map[string]any) (map[string]any, *cborErr, bool) {
	id, hit, mismatch := st.tokens.lookup(op, cborStr(in, "clientToken"), in)
	if mismatch {
		return nil, icxInvalid("clientToken was already used with different parameters"), true
	}
	if c := st.conns[id]; hit && c != nil {
		return map[string]any{"connection": c.payload()}, nil, true
	}
	return nil, nil, false
}

// ---- handlers ----

func (s *Server) icxCreateConnection(req cborRequest) (map[string]any, *cborErr) {
	st := s.interconnect
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	if out, err, done := st.idempotentLocked("CreateConnection", req.in); done {
		return out, err
	}
	env := icxFindEnvironment(cborStr(req.in, "environmentId"))
	if env == nil {
		return nil, icxNotFound("environment %s was not found", cborStr(req.in, "environmentId"))
	}
	c, err := st.newConnLocked(req.in, env, cborStr(req.in, "bandwidth"), "")
	if err != nil {
		return nil, err
	}
	st.tokens.remember("CreateConnection", cborStr(req.in, "clientToken"), req.in, c.id)
	return map[string]any{"connection": c.payload()}, nil
}

func (s *Server) icxDescribeProposal(req cborRequest) (map[string]any, *cborErr) {
	env, bandwidth, err := icxParseKey(cborStr(req.in, "activationKey"))
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"bandwidth": bandwidth, "environmentId": env.id, "location": env.location,
		"provider": map[string]any{env.providerKind: env.provider},
	}, nil
}

func (s *Server) icxAcceptProposal(req cborRequest) (map[string]any, *cborErr) {
	key := cborStr(req.in, "activationKey")
	env, bandwidth, err := icxParseKey(key)
	if err != nil {
		return nil, err
	}
	st := s.interconnect
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	if out, err, done := st.idempotentLocked("AcceptConnectionProposal", req.in); done {
		return out, err
	}
	if id, used := st.keys[key]; used {
		return nil, icxClientError("the activation key was already used by connection %s", id)
	}
	c, err := st.newConnLocked(req.in, env, bandwidth, key)
	if err != nil {
		return nil, err
	}
	st.tokens.remember("AcceptConnectionProposal", cborStr(req.in, "clientToken"), req.in, c.id)
	return map[string]any{"connection": c.payload()}, nil
}

func (s *Server) icxGetConnection(req cborRequest) (map[string]any, *cborErr) {
	st := s.interconnect
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	c, err := st.lookupLocked(cborStr(req.in, "identifier"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"connection": c.payload()}, nil
}

func (s *Server) icxUpdateConnection(req cborRequest) (map[string]any, *cborErr) {
	st := s.interconnect
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	c, err := st.lookupLocked(cborStr(req.in, "identifier"))
	if err != nil {
		return nil, err
	}
	if _, hit, mismatch := st.tokens.lookup("UpdateConnection", cborStr(req.in, "clientToken"), req.in); mismatch {
		return nil, icxInvalid("clientToken was already used with different parameters")
	} else if hit {
		return map[string]any{"connection": c.payload()}, nil
	}
	if c.state != "available" {
		return nil, icxClientError("connection %s is %s; only available connections can be updated", c.id, c.state)
	}
	bandwidth, hasBandwidth := req.in["bandwidth"].(string)
	if hasBandwidth && bandwidth != c.bandwidth {
		if env := icxFindEnvironment(c.envID); !slices.Contains(env.available, bandwidth) {
			return nil, icxInvalid("bandwidth " + bandwidth + " is not available in environment " + c.envID)
		}
		c.bandwidth = bandwidth
		st.scheduleLocked(c, "updating", "available")
	}
	if d, ok := req.in["description"].(string); ok {
		c.description = d
	}
	st.tokens.remember("UpdateConnection", cborStr(req.in, "clientToken"), req.in, c.id)
	return map[string]any{"connection": c.payload()}, nil
}

func (s *Server) icxDeleteConnection(req cborRequest) (map[string]any, *cborErr) {
	st := s.interconnect
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	c, err := st.lookupLocked(cborStr(req.in, "identifier"))
	if err != nil {
		return nil, err
	}
	if _, hit, _ := st.tokens.lookup("DeleteConnection", cborStr(req.in, "clientToken"), req.in); hit {
		return map[string]any{"connection": c.payload()}, nil
	}
	if c.state == "deleting" || c.state == "deleted" {
		return nil, icxClientError("connection %s is already %s", c.id, c.state)
	}
	st.scheduleLocked(c, "deleting", "deleted")
	st.tokens.remember("DeleteConnection", cborStr(req.in, "clientToken"), req.in, c.id)
	return map[string]any{"connection": c.payload()}, nil
}

func (s *Server) icxListConnections(req cborRequest) (map[string]any, *cborErr) {
	stateFilter, envFilter := cborStr(req.in, "state"), cborStr(req.in, "environmentId")
	provider, attach := cborObj(req.in, "provider"), cborObj(req.in, "attachPoint")
	st := s.interconnect
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	matched := []*icxConn{}
	for _, c := range st.conns {
		env := icxFindEnvironment(c.envID)
		switch {
		case stateFilter != "" && c.state != stateFilter,
			envFilter != "" && c.envID != envFilter,
			provider != nil && cborStr(provider, env.providerKind) != env.provider,
			attach != nil && cborStr(attach, c.attachKind) != c.attachValue:
			continue
		}
		matched = append(matched, c)
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].id < matched[j].id })
	start, end, next, err := cborPage(cborStr(req.in, "nextToken"), len(matched), cborNum(req.in, "maxResults", 100), icxInvalid)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, end-start)
	for _, c := range matched[start:end] {
		items = append(items, c.summary())
	}
	return map[string]any{"connections": items, "nextToken": next}, nil
}

func (s *Server) icxGetEnvironment(req cborRequest) (map[string]any, *cborErr) {
	env := icxFindEnvironment(cborStr(req.in, "id"))
	if env == nil {
		return nil, icxNotFound("environment %s was not found", cborStr(req.in, "id"))
	}
	return map[string]any{"environment": env.payload()}, nil
}

func (s *Server) icxListEnvironments(req cborRequest) (map[string]any, *cborErr) {
	provider, location := cborObj(req.in, "provider"), cborStr(req.in, "location")
	matched := []any{}
	for i := range icxEnvironments {
		env := &icxEnvironments[i]
		if (provider != nil && cborStr(provider, env.providerKind) != env.provider) || (location != "" && env.location != location) {
			continue
		}
		matched = append(matched, env.payload())
	}
	start, end, next, err := cborPage(cborStr(req.in, "nextToken"), len(matched), cborNum(req.in, "maxResults", 100), icxInvalid)
	if err != nil {
		return nil, err
	}
	return map[string]any{"environments": matched[start:end], "nextToken": next}, nil
}

func (s *Server) icxListAttachPoints(req cborRequest) (map[string]any, *cborErr) {
	if icxFindEnvironment(cborStr(req.in, "environmentId")) == nil {
		return nil, icxNotFound("environment %s was not found", cborStr(req.in, "environmentId"))
	}
	start, end, next, err := cborPage(cborStr(req.in, "nextToken"), len(icxGateways), cborNum(req.in, "maxResults", 100), icxInvalid)
	if err != nil {
		return nil, err
	}
	items := []any{}
	for _, g := range icxGateways[start:end] {
		items = append(items, map[string]any{"type": "DirectConnectGateway", "identifier": g.id, "name": g.name})
	}
	return map[string]any{"attachPoints": items, "nextToken": next}, nil
}

func (s *Server) icxListTags(req cborRequest) (map[string]any, *cborErr) {
	st := s.interconnect
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	c, err := st.lookupLocked(cborStr(req.in, "arn"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"tags": c.payload()["tags"]}, nil
}

func (s *Server) icxTagResource(req cborRequest) (map[string]any, *cborErr) {
	st := s.interconnect
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	c, err := st.lookupLocked(cborStr(req.in, "arn"))
	if err != nil {
		return nil, err
	}
	merged := make(map[string]string, len(c.tags))
	for k, v := range c.tags {
		merged[k] = v
	}
	for k, v := range cborObj(req.in, "tags") {
		s, _ := v.(string)
		merged[k] = s
	}
	if len(merged) > icxMaxTags {
		return nil, icxInvalid("a connection can have at most 50 tags")
	}
	c.tags = merged
	return map[string]any{}, nil
}

func (s *Server) icxUntagResource(req cborRequest) (map[string]any, *cborErr) {
	st := s.interconnect
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	c, err := st.lookupLocked(cborStr(req.in, "arn"))
	if err != nil {
		return nil, err
	}
	kept := make(map[string]string, len(c.tags))
	for k, v := range c.tags {
		kept[k] = v
	}
	for _, k := range cborStrings(req.in, "tagKeys") {
		delete(kept, k)
	}
	c.tags = kept
	return map[string]any{}, nil
}
