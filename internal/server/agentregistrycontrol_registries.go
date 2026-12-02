package server

import (
	"encoding/json"
	"sort"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// Registries: CREATING -> READY, UPDATING -> READY, DELETING -> removed
// (with their records and publisher associations), each after st.settle.

// agrcState is a status with an optional pending transition.
type agrcState struct {
	status, pending string
	at              time.Time
}

func (x *agrcState) settle(now time.Time) {
	if x.pending != "" && !now.Before(x.at) {
		x.status, x.pending = x.pending, ""
	}
}

func (x *agrcState) begin(transient, final string, at time.Time) {
	x.status, x.pending, x.at = transient, final, at
}

type agrcRegistry struct {
	agrcState
	id, arn          string
	doc              map[string]any // the registry's configuration members
	autoDetection    map[string]any
	created, updated time.Time
	tags             map[string]string
	records          map[string]*agrcRecord
	order            []string
}

// agrcDeleted marks a registry whose deletion has finished.
const agrcDeleted = "DELETED"

// sweep settles every pending transition and drops deleted registries.
// Called with the lock held at the start of each operation.
func (st *agrcStore) sweep(now time.Time) {
	for id, reg := range st.registries {
		reg.settle(now)
		if reg.status == agrcDeleted {
			for _, rec := range reg.records {
				st.dropRecord(rec)
			}
			delete(st.registries, id)
			continue
		}
		for _, rec := range reg.records {
			rec.settle(now)
		}
	}
	for _, p := range st.publishers {
		p.settle(now)
	}
}

func (st *agrcStore) lock() func() {
	st.mu.Lock()
	st.sweep(time.Now().UTC())
	return st.mu.Unlock
}

// registry finds a registry by ID or ARN; deleting registries are still found.
func (st *agrcStore) registry(ref string) (*agrcRegistry, *agrcErr) {
	reg := st.registries[agrcRegistryID(ref)]
	if reg == nil {
		return nil, agrcNotFound("registry %s does not exist", ref)
	}
	return reg, nil
}

func (reg *agrcRegistry) shape(summary bool) map[string]any {
	out := agrcCopy(reg.doc)
	if summary {
		for _, k := range []string{"encryptionConfiguration", "approvalConfiguration", "customMetadataSchemaConfiguration"} {
			delete(out, k)
		}
	}
	out["registryId"], out["registryArn"], out["status"] = reg.id, reg.arn, reg.status
	out["createdAt"], out["updatedAt"] = c9Epoch(reg.created), c9Epoch(reg.updated)
	if reg.autoDetection != nil {
		status := "INACTIVE"
		if on, _ := reg.autoDetection["enabled"].(bool); on {
			status = "ACTIVE"
		}
		out["autoDetection"] = map[string]any{"configuration": reg.autoDetection, "status": status}
	}
	return out
}

// agrcRegistryConfig checks a registry's configuration members: a KMS key in
// the Stackyard KMS store, and a discovery authorizer type that matches its
// authorizer configuration. Called without the Agent Registry lock.
func (s *Server) agrcRegistryConfig(doc map[string]any) (map[string]any, *agrcErr) {
	doc = agrcCopy(doc)
	if arn := rjdStr(rjdMap(doc, "encryptionConfiguration"), "kmsKeyArn"); arn != "" {
		key, err := s.kms.DescribeKey(arn)
		if err != nil {
			return nil, agrcInvalid("KMS key %s does not exist", arn)
		}
		if !key.Enabled {
			return nil, agrcInvalid("KMS key %s is not enabled", arn)
		}
	}
	disc := agrcCopy(rjdMap(doc, "discoveryConfiguration"))
	hasJWT := rjdMap(rjdMap(disc, "authorizerConfiguration"), "customJWTAuthorizer") != nil
	switch rjdStr(disc, "authorizerType") {
	case "":
		disc["authorizerType"] = "AWS_IAM"
		if hasJWT {
			disc["authorizerType"] = "CUSTOM_JWT"
		}
	case "CUSTOM_JWT":
		if !hasJWT {
			return nil, agrcInvalid("authorizerType CUSTOM_JWT needs an authorizerConfiguration.customJWTAuthorizer")
		}
	case "AWS_IAM":
		if hasJWT {
			return nil, agrcInvalid("authorizerType AWS_IAM takes no authorizerConfiguration")
		}
	}
	doc["discoveryConfiguration"] = disc
	if schema := rjdMap(doc, "customMetadataSchemaConfiguration"); schema != nil {
		texts := []string{rjdStr(schema, "defaultSchema")}
		for _, o := range rjdList(schema, "recordTypeSchemaOverrides") {
			om, _ := o.(map[string]any)
			texts = append(texts, rjdStr(om, "schema"))
		}
		for _, t := range texts {
			var v map[string]any
			if t != "" && json.Unmarshal([]byte(t), &v) != nil {
				return nil, agrcInvalid("custom metadata schemas must be JSON objects")
			}
		}
	}
	return doc, nil
}

var agrcRegistryMembers = []string{"name", "description", "discoveryConfiguration", "encryptionConfiguration", "approvalConfiguration", "customMetadataSchemaConfiguration"}

func (s *Server) agrcCreateRegistry(req agrcRequest) (map[string]any, *agrcErr) {
	doc := map[string]any{}
	for _, k := range agrcRegistryMembers {
		if v, ok := req.in[k]; ok {
			doc[k] = v
		}
	}
	doc, err := s.agrcRegistryConfig(doc)
	if err != nil {
		return nil, err
	}
	tags, err := agrcTagsIn(rjdMap(req.in, "tags"))
	if err != nil {
		return nil, err
	}
	st := s.agentRegistry
	defer st.lock()()
	token := rjdStr(req.in, "clientToken")
	if arn := st.agrcToken(req.op, token); arn != "" {
		return map[string]any{"registryArn": arn}, nil
	}
	name := rjdStr(doc, "name")
	for _, reg := range st.registries {
		if rjdStr(reg.doc, "name") == name && reg.status != "DELETING" {
			return nil, agrcConflict("a registry named %s already exists", name)
		}
	}
	if len(st.registries) >= agrcMaxRegistries {
		return nil, agrcQuota("an account can have at most %d registries", agrcMaxRegistries)
	}
	now := time.Now().UTC()
	id := agrcID(16, agrcAlnum)
	reg := &agrcRegistry{id: id, arn: agrcRegistryArn(id), doc: doc, autoDetection: rjdMap(req.in, "autoDetectionConfiguration"),
		created: now, updated: now, tags: tags, records: map[string]*agrcRecord{}}
	reg.begin("CREATING", "READY", now.Add(st.settle))
	st.registries[id] = reg
	st.remember(req.op, token, reg.arn)
	return map[string]any{"registryArn": reg.arn}, nil
}

func (s *Server) agrcGetRegistry(req agrcRequest) (map[string]any, *agrcErr) {
	st := s.agentRegistry
	defer st.lock()()
	reg, err := st.registry(rjdStr(req.in, "registryId"))
	if err != nil {
		return nil, err
	}
	return reg.shape(false), nil
}

func (s *Server) agrcListRegistries(req agrcRequest) (map[string]any, *agrcErr) {
	filters := agrcFilters(req.in)
	st := s.agentRegistry
	defer st.lock()()
	regs := make([]*agrcRegistry, 0, len(st.registries))
	for _, reg := range st.registries {
		authType := rjdStr(rjdMap(reg.doc, "discoveryConfiguration"), "authorizerType")
		if agrcMatches(filters, "status", reg.status) && agrcMatches(filters, "discoveryConfiguration.authorizerType", authType) {
			regs = append(regs, reg)
		}
	}
	sort.Slice(regs, func(i, j int) bool {
		return regs[i].created.Before(regs[j].created) || (regs[i].created.Equal(regs[j].created) && regs[i].id < regs[j].id)
	})
	items := make([]any, 0, len(regs))
	for _, reg := range regs {
		items = append(items, reg.shape(true))
	}
	return agrcPageOut(items, "registries", req.in, 100)
}

func (s *Server) agrcUpdateRegistry(req agrcRequest) (map[string]any, *agrcErr) {
	model := awsmodels.AgentRegistryControlModel()
	st := s.agentRegistry
	st.mu.Lock()
	reg, err := st.registry(rjdStr(req.in, "registryId"))
	var cur map[string]any
	if err == nil {
		cur = reg.doc
	}
	st.mu.Unlock()
	if err != nil {
		return nil, err
	}
	doc := agrcPatch(model, "UpdateRegistryRequest", cur, req.in, map[string]bool{"autoDetectionConfiguration": true})
	if disc := rjdMap(doc, "discoveryConfiguration"); disc != nil {
		// The authorizer type follows the configuration that remains.
		disc = agrcCopy(disc)
		delete(disc, "authorizerType")
		doc["discoveryConfiguration"] = disc
	}
	if doc, err = s.agrcRegistryConfig(doc); err != nil {
		return nil, err
	}
	defer st.lock()()
	if reg, err = st.registry(rjdStr(req.in, "registryId")); err != nil {
		return nil, err
	}
	if reg.status != "READY" {
		return nil, agrcConflict("registry %s is %s", reg.id, reg.status)
	}
	name := rjdStr(doc, "name")
	for _, other := range st.registries {
		if other != reg && rjdStr(other.doc, "name") == name && other.status != "DELETING" {
			return nil, agrcConflict("a registry named %s already exists", name)
		}
	}
	if w, ok := req.in["autoDetectionConfiguration"].(map[string]any); ok {
		reg.autoDetection, _ = w["optionalValue"].(map[string]any)
	}
	now := time.Now().UTC()
	reg.doc, reg.updated = doc, now
	reg.begin("UPDATING", "READY", now.Add(st.settle))
	return reg.shape(false), nil
}

func (s *Server) agrcDeleteRegistry(req agrcRequest) (map[string]any, *agrcErr) {
	st := s.agentRegistry
	defer st.lock()()
	reg, err := st.registry(rjdStr(req.in, "registryId"))
	if err != nil {
		return nil, err
	}
	if reg.status == "DELETING" {
		return nil, agrcConflict("registry %s is already being deleted", reg.id)
	}
	now := time.Now().UTC()
	reg.updated = now
	reg.begin("DELETING", agrcDeleted, now.Add(st.settle))
	return map[string]any{"status": "DELETING"}, nil
}
