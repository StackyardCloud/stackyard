package server

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// Registry records: CREATING -> DRAFT, then the curation workflow
// (PENDING_APPROVAL, APPROVED, REJECTED, DEPRECATED). Approving a record
// snapshots the revision the data plane serves; later updates go through
// UPDATING -> DRAFT while the approved revision stays discoverable, until a
// new revision is approved or the record is deprecated.

type agrcRecord struct {
	agrcState
	id, arn          string
	registry         *agrcRegistry
	doc              map[string]any // name, displayName, description, recordType, descriptors, recordVersion, customMetadata, provenance
	artifactSHA      string
	statusReason     string
	created, updated time.Time
	approved         map[string]any // the discoverable revision, or nil
	size             int
	tags             map[string]string
}

// agrcDescriptorKey is the descriptor each record type carries.
var agrcDescriptorKey = map[string]string{
	"MCP": "mcpServer", "GATEWAY": "mcpServer", "AGENT": "a2aAgentCard", "SKILL": "agentSkillsDefinition",
	"CUSTOM": "custom", "WEB_BOT": "signatureAgentCard",
}

var agrcStableRecord = map[string]bool{"DRAFT": true, "PENDING_APPROVAL": true, "APPROVED": true, "REJECTED": true, "DEPRECATED": true}

var agrcRecordMembers = []string{"name", "displayName", "description", "recordType", "descriptors", "recordVersion", "customMetadata", "provenance"}

func (st *agrcStore) dropRecord(rec *agrcRecord) {
	st.stored -= rec.size
	delete(st.assocs, rec.arn)
}

// record finds a record in a registry by ID or ARN.
func (st *agrcStore) record(registryRef, recordRef string) (*agrcRegistry, *agrcRecord, *agrcErr) {
	reg, err := st.registry(registryRef)
	if err != nil {
		return nil, nil, err
	}
	inReg, id := agrcRecordRef(recordRef)
	rec := reg.records[id]
	if rec == nil || (inReg != "" && inReg != reg.id) {
		return nil, nil, agrcNotFound("record %s does not exist in registry %s", recordRef, reg.id)
	}
	return reg, rec, nil
}

// agrcCheckRecord validates a record document: the descriptor its type
// needs (JSON where the descriptor is a JSON document), s3:// sources only
// for agent skills, and custom metadata of strings and booleans.
func agrcCheckRecord(doc map[string]any) *agrcErr {
	typ := rjdStr(doc, "recordType")
	want := agrcDescriptorKey[typ]
	descriptors := rjdMap(doc, "descriptors")
	if rjdMap(descriptors, want) == nil {
		return agrcInvalid("a %s record needs the descriptors.%s descriptor", typ, want)
	}
	for key, raw := range descriptors {
		d, _ := raw.(map[string]any)
		if key != want && key != "http" && key != "agui" {
			return agrcInvalid("descriptors.%s does not apply to a %s record", key, typ)
		}
		data, hasData := d["data"].(string)
		if !hasData && rjdMap(d, "source") == nil {
			return agrcInvalid("descriptors.%s needs data or a source", key)
		}
		if hasData && key != "custom" && !json.Valid([]byte(data)) {
			return agrcInvalid("descriptors.%s.data must be a JSON document", key)
		}
		if url := rjdStr(rjdMap(rjdMap(d, "source"), "fromUrl"), "url"); strings.HasPrefix(url, "s3://") && key != "agentSkillsDefinition" {
			return agrcInvalid("s3:// sources are accepted only for agent skills")
		}
	}
	meta := rjdMap(doc, "customMetadata")
	if len(meta) > 50 {
		return agrcInvalid("customMetadata takes at most 50 keys")
	}
	for k, v := range meta {
		switch t := v.(type) {
		case bool:
		case string:
			if len(t) > 1024 {
				return agrcInvalid("customMetadata.%s is longer than 1024 characters", k)
			}
		default:
			return agrcInvalid("customMetadata.%s must be a string or a boolean", k)
		}
		if len(k) > 128 {
			return agrcInvalid("customMetadata keys are at most 128 characters")
		}
	}
	return nil
}

// agrcArtifact checks an uploaded skill package and returns its SHA-256.
func agrcArtifact(recordType string, art map[string]any) (string, *agrcErr) {
	if art == nil {
		return "", nil
	}
	if recordType != "SKILL" {
		return "", agrcInvalid("artifact applies only to SKILL records")
	}
	content, err := base64.StdEncoding.DecodeString(rjdStr(art, "content"))
	if err != nil || len(content) == 0 || len(content) > agrcMaxArtifact {
		return "", agrcInvalid("artifact.content must be base64 of 1 to %d bytes", agrcMaxArtifact)
	}
	sum := sha256.Sum256(content)
	digest := hex.EncodeToString(sum[:])
	if want := rjdStr(art, "sha256"); want != "" && want != digest {
		return "", agrcInvalid("artifact.sha256 does not match the content")
	}
	return digest, nil
}

// agrcCompliance checks custom metadata against the registry's schema for
// the record type: required keys and string/boolean property types.
func agrcCompliance(reg *agrcRegistry, doc map[string]any) string {
	cfg := rjdMap(reg.doc, "customMetadataSchemaConfiguration")
	if cfg == nil {
		return ""
	}
	text := rjdStr(cfg, "defaultSchema")
	for _, o := range rjdList(cfg, "recordTypeSchemaOverrides") {
		om, _ := o.(map[string]any)
		if rjdStr(om, "recordType") == rjdStr(doc, "recordType") {
			text = rjdStr(om, "schema")
		}
	}
	var schema map[string]any
	if text == "" || json.Unmarshal([]byte(text), &schema) != nil {
		return ""
	}
	meta := rjdMap(doc, "customMetadata")
	for _, k := range rjdStrings(schema, "required") {
		if _, ok := meta[k]; !ok {
			return "NON_COMPLIANT"
		}
	}
	for k, raw := range rjdMap(schema, "properties") {
		v, ok := meta[k]
		if !ok {
			continue
		}
		prop, _ := raw.(map[string]any)
		switch rjdStr(prop, "type") {
		case "string":
			if _, ok := v.(string); !ok {
				return "NON_COMPLIANT"
			}
		case "boolean":
			if _, ok := v.(bool); !ok {
				return "NON_COMPLIANT"
			}
		}
	}
	return "COMPLIANT"
}

func agrcRecordSize(doc map[string]any) int {
	raw, _ := json.Marshal(doc)
	return len(raw) + 512
}

func (rec *agrcRecord) shape() map[string]any {
	out := agrcCopy(rec.doc)
	out["registryArn"], out["recordArn"], out["recordId"] = rec.registry.arn, rec.arn, rec.id
	out["status"], out["createdAt"], out["updatedAt"] = rec.status, c9Epoch(rec.created), c9Epoch(rec.updated)
	out["createdByAutoDetection"], out["createdBy"] = false, agrcAccount
	if rec.statusReason != "" {
		out["statusReason"] = rec.statusReason
	}
	if rec.artifactSHA != "" {
		out["artifact"] = map[string]any{"sha256": rec.artifactSHA}
	}
	if c := agrcCompliance(rec.registry, rec.doc); c != "" {
		out["customMetadataSchemaComplianceStatus"] = c
	}
	return out
}

func (rec *agrcRecord) summary() map[string]any {
	out := rec.shape()
	for _, k := range []string{"descriptors", "customMetadata", "artifact", "statusReason"} {
		delete(out, k)
	}
	if prov := rjdList(rec.doc, "provenance"); len(prov) > 0 {
		list := make([]any, 0, len(prov))
		for _, p := range prov {
			pm, _ := p.(map[string]any)
			list = append(list, map[string]any{"relation": pm["relation"], "sourceId": pm["sourceId"], "sourceType": pm["sourceType"]})
		}
		out["provenanceSummaryList"] = list
	}
	delete(out, "provenance")
	return out
}

// snapshot builds the discoverable revision served by the data plane.
// s3:// sources are never returned there.
func (rec *agrcRecord) snapshot() map[string]any {
	out := agrcCopy(rec.doc)
	delete(out, "provenance")
	descriptors := map[string]any{}
	types := []string{}
	for k, raw := range rjdMap(rec.doc, "descriptors") {
		d, _ := raw.(map[string]any)
		d = agrcCopy(d)
		if strings.HasPrefix(rjdStr(rjdMap(rjdMap(d, "source"), "fromUrl"), "url"), "s3://") {
			delete(d, "source")
		}
		descriptors[k] = d
		types = append(types, k)
	}
	sort.Strings(types)
	out["descriptors"], out["descriptorTypes"] = descriptors, c9AnyStrings(types)
	out["registryArn"], out["recordArn"], out["recordId"] = rec.registry.arn, rec.arn, rec.id
	out["status"], out["createdAt"], out["updatedAt"] = "APPROVED", c9Epoch(rec.created), c9Epoch(rec.updated)
	if rec.artifactSHA != "" {
		out["artifact"] = map[string]any{"sha256": rec.artifactSHA}
	}
	return out
}

func (rec *agrcRecord) approve(now time.Time) {
	rec.status, rec.updated = "APPROVED", now
	rec.approved = rec.snapshot()
}

func (s *Server) agrcCreateRecord(req agrcRequest) (map[string]any, *agrcErr) {
	doc := map[string]any{"recordVersion": "1.0"}
	for _, k := range agrcRecordMembers {
		if v, ok := req.in[k]; ok {
			doc[k] = v
		}
	}
	if err := agrcCheckRecord(doc); err != nil {
		return nil, err
	}
	sha, err := agrcArtifact(rjdStr(doc, "recordType"), rjdMap(req.in, "artifact"))
	if err != nil {
		return nil, err
	}
	tags, err := agrcTagsIn(rjdMap(req.in, "tags"))
	if err != nil {
		return nil, err
	}
	st := s.agentRegistry
	defer st.lock()()
	reg, err := st.registry(rjdStr(req.in, "registryId"))
	if err != nil {
		return nil, err
	}
	token := rjdStr(req.in, "clientToken")
	if arn := st.agrcToken(req.op, token); arn != "" {
		if _, rec, err := st.record(reg.id, arn); err == nil {
			return map[string]any{"recordArn": rec.arn, "status": rec.status}, nil
		}
	}
	if reg.status != "READY" && reg.status != "UPDATING" {
		return nil, agrcConflict("registry %s is %s", reg.id, reg.status)
	}
	for _, other := range reg.records {
		if rjdStr(other.doc, "name") == rjdStr(doc, "name") {
			return nil, agrcConflict("registry %s already has a record named %s", reg.id, rjdStr(doc, "name"))
		}
	}
	size := agrcRecordSize(doc)
	if len(reg.records) >= agrcMaxRecords || st.stored+size > agrcMaxStored {
		return nil, agrcQuota("registry %s can hold at most %d records", reg.id, agrcMaxRecords)
	}
	now := time.Now().UTC()
	id := agrcID(12, agrcAlnum)
	rec := &agrcRecord{id: id, arn: reg.arn + "/record/" + id, registry: reg, doc: doc, artifactSHA: sha,
		created: now, updated: now, size: size, tags: tags}
	rec.begin("CREATING", "DRAFT", now.Add(st.settle))
	reg.records[id] = rec
	reg.order = append(reg.order, id)
	st.stored += size
	st.remember(req.op, token, rec.arn)
	return map[string]any{"recordArn": rec.arn, "status": rec.status}, nil
}

func (s *Server) agrcGetRecord(req agrcRequest) (map[string]any, *agrcErr) {
	st := s.agentRegistry
	defer st.lock()()
	_, rec, err := st.record(rjdStr(req.in, "registryId"), rjdStr(req.in, "recordId"))
	if err != nil {
		return nil, err
	}
	return rec.shape(), nil
}

// agrcRecords lists a registry's live records in creation order.
func (reg *agrcRegistry) agrcRecords() []*agrcRecord {
	out := make([]*agrcRecord, 0, len(reg.records))
	for _, id := range reg.order {
		if rec := reg.records[id]; rec != nil {
			out = append(out, rec)
		}
	}
	return out
}

func (s *Server) agrcListRecords(req agrcRequest) (map[string]any, *agrcErr) {
	filters := agrcFilters(req.in)
	st := s.agentRegistry
	defer st.lock()()
	reg, err := st.registry(rjdStr(req.in, "registryId"))
	if err != nil {
		return nil, err
	}
	var items []any
	for _, rec := range reg.agrcRecords() {
		if agrcMatches(filters, "name", rjdStr(rec.doc, "name")) && agrcMatches(filters, "status", rec.status) &&
			agrcMatches(filters, "recordType", rjdStr(rec.doc, "recordType")) {
			items = append(items, rec.summary())
		}
	}
	return agrcPageOut(items, "registryRecords", req.in, 100)
}

func (s *Server) agrcUpdateRecord(req agrcRequest) (map[string]any, *agrcErr) {
	model := awsmodels.AgentRegistryControlModel()
	st := s.agentRegistry
	st.mu.Lock()
	_, rec, err := st.record(rjdStr(req.in, "registryId"), rjdStr(req.in, "recordId"))
	var cur map[string]any
	if err == nil {
		cur = rec.doc
	}
	st.mu.Unlock()
	if err != nil {
		return nil, err
	}
	skip := map[string]bool{"artifact": true, "triggerSynchronization": true, "forceAuthentication": true}
	doc := agrcPatch(model, "UpdateRegistryRecordRequest", cur, req.in, skip)
	if err := agrcCheckRecord(doc); err != nil {
		return nil, err
	}
	var sha string
	artWrap, hasArt := req.in["artifact"].(map[string]any)
	if hasArt {
		if sha, err = agrcArtifact(rjdStr(doc, "recordType"), rjdMap(artWrap, "optionalValue")); err != nil {
			return nil, err
		}
	}
	defer st.lock()()
	if _, rec, err = st.record(rjdStr(req.in, "registryId"), rjdStr(req.in, "recordId")); err != nil {
		return nil, err
	}
	if !agrcStableRecord[rec.status] {
		return nil, agrcConflict("record %s is %s", rec.id, rec.status)
	}
	for _, other := range rec.registry.records {
		if other != rec && rjdStr(other.doc, "name") == rjdStr(doc, "name") {
			return nil, agrcConflict("registry %s already has a record named %s", rec.registry.id, rjdStr(doc, "name"))
		}
	}
	size := agrcRecordSize(doc)
	if st.stored-rec.size+size > agrcMaxStored {
		return nil, agrcQuota("registry record storage is full")
	}
	st.stored += size - rec.size
	now := time.Now().UTC()
	rec.doc, rec.size, rec.updated, rec.statusReason = doc, size, now, ""
	if hasArt {
		rec.artifactSHA = sha
	}
	rec.begin("UPDATING", "DRAFT", now.Add(st.settle))
	return rec.shape(), nil
}

func (s *Server) agrcDeleteRecord(req agrcRequest) (map[string]any, *agrcErr) {
	st := s.agentRegistry
	defer st.lock()()
	reg, rec, err := st.record(rjdStr(req.in, "registryId"), rjdStr(req.in, "recordId"))
	if err != nil {
		return nil, err
	}
	st.dropRecord(rec)
	delete(reg.records, rec.id)
	order := make([]string, 0, len(reg.order))
	for _, id := range reg.order {
		if id != rec.id {
			order = append(order, id)
		}
	}
	reg.order = order
	return map[string]any{}, nil
}

func agrcStatusOut(rec *agrcRecord) map[string]any {
	out := map[string]any{"registryArn": rec.registry.arn, "recordArn": rec.arn, "recordId": rec.id, "status": rec.status, "updatedAt": c9Epoch(rec.updated)}
	out["statusReason"] = rec.statusReason
	return out
}

// agrcAutoApproves reports whether the registry approves submissions itself.
func (reg *agrcRegistry) agrcAutoApproves() bool {
	for _, rule := range rjdStrings(rjdMap(reg.doc, "approvalConfiguration"), "autoApprovalRules") {
		if rule == "APPROVE_ALL" {
			return true
		}
	}
	return false
}

func (s *Server) agrcSubmitRecord(req agrcRequest) (map[string]any, *agrcErr) {
	st := s.agentRegistry
	defer st.lock()()
	reg, rec, err := st.record(rjdStr(req.in, "registryId"), rjdStr(req.in, "recordId"))
	if err != nil {
		return nil, err
	}
	if rec.status != "DRAFT" {
		return nil, agrcConflict("only DRAFT records can be submitted; record %s is %s", rec.id, rec.status)
	}
	now := time.Now().UTC()
	if reg.agrcAutoApproves() {
		rec.approve(now)
		rec.statusReason = "Approved by the registry's APPROVE_ALL rule"
	} else {
		rec.status, rec.updated, rec.statusReason = "PENDING_APPROVAL", now, ""
	}
	return agrcStatusOut(rec), nil
}

// agrcTransitions lists the statuses each curation target may come from.
var agrcTransitions = map[string][]string{
	"PENDING_APPROVAL": {"DRAFT", "REJECTED"},
	"APPROVED":         {"PENDING_APPROVAL"},
	"REJECTED":         {"PENDING_APPROVAL"},
	"DEPRECATED":       {"APPROVED"},
	"DRAFT":            {"REJECTED", "DEPRECATED"},
}

func (s *Server) agrcUpdateRecordStatus(req agrcRequest) (map[string]any, *agrcErr) {
	target := rjdStr(req.in, "status")
	from, ok := agrcTransitions[target]
	if !ok {
		return nil, agrcInvalid("status %s can't be set directly", target)
	}
	st := s.agentRegistry
	defer st.lock()()
	_, rec, err := st.record(rjdStr(req.in, "registryId"), rjdStr(req.in, "recordId"))
	if err != nil {
		return nil, err
	}
	allowed := false
	for _, f := range from {
		allowed = allowed || rec.status == f
	}
	// A record whose newer revision is a draft can still deprecate the approved one.
	if target == "DEPRECATED" && rec.approved != nil && agrcStableRecord[rec.status] {
		allowed = true
	}
	if !allowed {
		return nil, agrcConflict("record %s can't move from %s to %s", rec.id, rec.status, target)
	}
	now := time.Now().UTC()
	switch target {
	case "APPROVED":
		rec.approve(now)
	case "DEPRECATED":
		rec.approved = nil
		rec.status, rec.updated = target, now
	default:
		rec.status, rec.updated = target, now
	}
	rec.statusReason = rjdStr(req.in, "statusReason")
	return agrcStatusOut(rec), nil
}
