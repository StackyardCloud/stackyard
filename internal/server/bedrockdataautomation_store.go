package server

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// Bedrock Data Automation state: projects and blueprints (here), libraries
// and their ingestion jobs (bedrockdataautomation_library.go) and blueprint
// optimization invocations (bedrockdataautomation_optimize.go), all under one
// lock. Handlers run under the lock and their output is conformed and
// marshalled before it is released. Stored config documents are conformed
// copies that are replaced, never modified, on update.

const (
	bdaAccount       = "123456789012"
	bdaRegion        = "us-east-1"
	bdaMaxProjects   = 200
	bdaMaxBlueprints = 500
	bdaMaxVersions   = 100
	bdaMaxTags       = 200
	bdaMaxTokens     = 5000
	bdaMaxPageItems  = 1000
	// bdaMaxBytes bounds the stored schemas, project configurations,
	// vocabulary phrases and optimized schemas together.
	bdaMaxBytes      = 64 << 20
	bdaDefaultPage   = 100
	bdaMaxCustomBPs  = 40
	bdaStageLive     = "LIVE"
	bdaStageDev      = "DEVELOPMENT"
	bdaKindProject   = "data-automation-project"
	bdaKindBlueprint = "blueprint"
	bdaKindOptimize  = "blueprint-optimization-invocation"
	bdaKindLibrary   = "data-automation-library"
	bdaKindIngestion = "data-automation-library-ingestion-job"
)

type bdaBlueprintStage struct {
	schema       string
	modified     time.Time
	samples      []any // optimization samples of the last successful optimization
	optimizedAt  time.Time
	optimizedSet bool
}

type bdaBlueprintVersion struct {
	version, stage, schema string
	created                time.Time
}

type bdaBlueprint struct {
	arn, name, kind string
	created         time.Time
	stages          map[string]*bdaBlueprintStage
	versions        []*bdaBlueprintVersion
	kmsKey          string
	kmsContext      map[string]any
}

type bdaProjectStage struct {
	description string
	config      map[string]any // standard/custom/override/library configuration
	status      string
	modified    time.Time
}

type bdaProject struct {
	arn, name, ptype string
	created          time.Time
	stages           map[string]*bdaProjectStage
	kmsKey           string
	kmsContext       map[string]any
}

type bdaStore struct {
	mu            sync.Mutex
	projects      map[string]*bdaProject
	blueprints    map[string]*bdaBlueprint
	libraries     map[string]*bdaLibrary
	optimizations map[string]*bdaOptimization
	tags          map[string]map[string]string
	tokens        map[string]string // operation + client token -> ARN
	bytes         int               // stored document bytes, at most bdaMaxBytes
}

// charge reserves delta stored bytes (negative releases them).
func (st *bdaStore) charge(delta int) *bdaErr {
	if delta > 0 && st.bytes+delta > bdaMaxBytes {
		return bdaQuota("Stackyard stores at most %d MiB of Data Automation documents", bdaMaxBytes>>20)
	}
	st.bytes += delta
	return nil
}

func (bp *bdaBlueprint) size() int {
	n := 0
	for _, s := range bp.stages {
		n += len(s.schema)
	}
	for _, v := range bp.versions {
		n += len(v.schema)
	}
	return n
}

func (s *bdaBlueprintStage) size() int {
	if s == nil {
		return 0
	}
	return len(s.schema)
}

func (ps *bdaProjectStage) size() int {
	if ps == nil {
		return 0
	}
	raw, _ := json.Marshal(ps.config)
	return len(ps.description) + len(raw)
}

func newBedrockDataAutomationStore() *bdaStore {
	return &bdaStore{projects: map[string]*bdaProject{}, blueprints: map[string]*bdaBlueprint{},
		libraries: map[string]*bdaLibrary{}, optimizations: map[string]*bdaOptimization{},
		tags: map[string]map[string]string{}, tokens: map[string]string{}}
}

func bdaNewID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80 // RFC 4122 version 4
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

func bdaARN(kind, id string) string {
	return "arn:aws:bedrock:" + bdaRegion + ":" + bdaAccount + ":" + kind + "/" + id
}

// bdaKindOf returns the resource type of a Bedrock Data Automation ARN.
func bdaKindOf(arn string) (string, bool) {
	if !strings.HasPrefix(arn, "arn:aws") || !strings.Contains(arn, ":bedrock:") {
		return "", false
	}
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) != 6 {
		return "", false
	}
	kind, _, ok := strings.Cut(parts[5], "/")
	switch kind {
	case bdaKindProject, bdaKindBlueprint, bdaKindOptimize, bdaKindLibrary, bdaKindIngestion:
		return kind, ok
	}
	return "", false
}

func bdaEpoch(t time.Time) float64 { return float64(t.UnixMilli()) / 1000 }

type bdaHandler func(st *bdaStore, in map[string]any, now time.Time) (map[string]any, *bdaErr)

var bdaHandlers map[string]bdaHandler

func init() {
	bdaHandlers = map[string]bdaHandler{
		"CreateBlueprint":                        bdaCreateBlueprint,
		"CreateBlueprintVersion":                 bdaCreateBlueprintVersion,
		"GetBlueprint":                           bdaGetBlueprint,
		"UpdateBlueprint":                        bdaUpdateBlueprint,
		"CopyBlueprintStage":                     bdaCopyBlueprintStage,
		"DeleteBlueprint":                        bdaDeleteBlueprint,
		"ListBlueprints":                         bdaListBlueprints,
		"CreateDataAutomationProject":            bdaCreateProject,
		"GetDataAutomationProject":               bdaGetProject,
		"UpdateDataAutomationProject":            bdaUpdateProject,
		"DeleteDataAutomationProject":            bdaDeleteProject,
		"ListDataAutomationProjects":             bdaListProjects,
		"CreateDataAutomationLibrary":            bdaCreateLibrary,
		"GetDataAutomationLibrary":               bdaGetLibrary,
		"UpdateDataAutomationLibrary":            bdaUpdateLibrary,
		"DeleteDataAutomationLibrary":            bdaDeleteLibrary,
		"ListDataAutomationLibraries":            bdaListLibraries,
		"GetDataAutomationLibraryEntity":         bdaGetEntity,
		"ListDataAutomationLibraryEntities":      bdaListEntities,
		"GetDataAutomationLibraryIngestionJob":   bdaGetIngestionJob,
		"ListDataAutomationLibraryIngestionJobs": bdaListIngestionJobs,
		"GetBlueprintOptimizationStatus":         bdaGetOptimization,
		"ListTagsForResource":                    bdaListTags,
		"TagResource":                            bdaTagResource,
		"UntagResource":                          bdaUntagResource,
	}
}

// bdaRun runs op: the two operations that touch S3 read it before and write
// it after the lock; every other operation runs wholly under the lock.
func (s *Server) bdaRun(op string, in map[string]any) ([]byte, *bdaErr) {
	switch op {
	case "InvokeDataAutomationLibraryIngestionJob":
		return s.bdaInvokeIngestion(in)
	case "InvokeBlueprintOptimizationAsync":
		return s.bdaInvokeOptimization(in)
	}
	h := bdaHandlers[op]
	if h == nil {
		return nil, bdaError(404, "UnknownOperationException", "operation %s is not supported", op)
	}
	return s.bedrockDataAutomation.run(op, in, h)
}

func (st *bdaStore) run(op string, in map[string]any, h bdaHandler) ([]byte, *bdaErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	out, err := h(st, in, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	return bdaMarshal(op, out), nil
}

// bdaMarshal conforms out to op's output shape (a deep copy) and marshals it.
func bdaMarshal(op string, out map[string]any) []byte {
	if out == nil {
		out = map[string]any{}
	}
	if fcStr(out, "nextToken") == "" {
		delete(out, "nextToken")
	}
	m := awsmodels.BedrockDataAutomationModel()
	body, _ := json.Marshal(m.Conform(m.Operations[op].Output, out))
	return body
}

// bdaToken returns the ARN an earlier call with the same client token made.
func (st *bdaStore) bdaToken(op string, in map[string]any) (string, string) {
	tok := fcStr(in, "clientToken")
	if tok == "" {
		return "", ""
	}
	key := op + "\x00" + tok
	return key, st.tokens[key]
}

func (st *bdaStore) rememberToken(key, arn string) {
	if key != "" && len(st.tokens) < bdaMaxTokens {
		st.tokens[key] = arn
	}
}

// bdaPage pages total items with an offset token and maxResults.
func bdaPage(total int, in map[string]any) (int, int, string, *bdaErr) {
	start := 0
	if tok := fcStr(in, "nextToken"); tok != "" {
		n, err := strconv.ParseInt(tok, 10, 32)
		if err != nil || n < 0 || int(n) > total {
			return 0, 0, "", bdaInvalid("invalid nextToken")
		}
		start = int(n)
	}
	size := bdaDefaultPage
	if n, ok := fcNum(in, "maxResults"); ok && n > 0 {
		size = min(int(n), bdaMaxPageItems)
	}
	end := min(total, start+size)
	next := ""
	if end < total {
		next = strconv.Itoa(end)
	}
	return start, end, next, nil
}

// bdaPickStage is the stage a call addresses: the requested one, else LIVE
// when it exists, else DEVELOPMENT.
func bdaPickStage[V any](stages map[string]V, requested string) string {
	if requested != "" {
		return requested
	}
	if _, ok := stages[bdaStageLive]; ok {
		return bdaStageLive
	}
	return bdaStageDev
}

func (st *bdaStore) setTags(arn string, in map[string]any) *bdaErr {
	list := fcObjList(in["tags"])
	if len(list) == 0 {
		return nil
	}
	cur := st.tags[arn]
	next := make(map[string]string, len(cur)+len(list))
	for k, v := range cur {
		next[k] = v
	}
	for _, t := range list {
		next[fcStr(t, "key")] = fcStr(t, "value")
	}
	if len(next) > bdaMaxTags {
		return bdaQuota("a resource can have at most %d tags", bdaMaxTags)
	}
	st.tags[arn] = next
	return nil
}

func bdaTagList(tags map[string]string) []any {
	keys := make([]string, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, map[string]any{"key": k, "value": tags[k]})
	}
	return out
}

// ---- blueprints ----

// bdaCheckSchema requires a blueprint schema to be a JSON object.
func bdaCheckSchema(schema string) *bdaErr {
	var doc map[string]any
	if err := json.Unmarshal([]byte(schema), &doc); err != nil || doc == nil {
		return bdaInvalid("schema must be a JSON object")
	}
	return nil
}

func (st *bdaStore) blueprint(arn string) (*bdaBlueprint, *bdaErr) {
	if bp := st.blueprints[arn]; bp != nil {
		return bp, nil
	}
	return nil, bdaNotFound("blueprint %s does not exist", arn)
}

// bdaBlueprintView is a blueprint stage or version as the API shows it.
func (bp *bdaBlueprint) view(stage string, version *bdaBlueprintVersion) map[string]any {
	out := map[string]any{"blueprintArn": bp.arn, "blueprintName": bp.name, "type": bp.kind,
		"creationTime": bdaEpoch(bp.created)}
	if bp.kmsKey != "" {
		out["kmsKeyId"] = bp.kmsKey
		if bp.kmsContext != nil {
			out["kmsEncryptionContext"] = bp.kmsContext
		}
	}
	if version != nil {
		out["blueprintVersion"], out["blueprintStage"], out["schema"] = version.version, version.stage, version.schema
		out["lastModifiedTime"] = bdaEpoch(version.created)
		return out
	}
	s := bp.stages[stage]
	out["blueprintStage"], out["schema"], out["lastModifiedTime"] = stage, s.schema, bdaEpoch(s.modified)
	if s.optimizedSet {
		out["optimizationSamples"] = s.samples
		out["optimizationTime"] = bdaEpoch(s.optimizedAt)
	}
	return out
}

func (bp *bdaBlueprint) stage(requested string) (string, *bdaErr) {
	stage := bdaPickStage(bp.stages, requested)
	if bp.stages[stage] == nil {
		return "", bdaNotFound("blueprint %s has no %s stage", bp.arn, stage)
	}
	return stage, nil
}

func bdaCreateBlueprint(st *bdaStore, in map[string]any, now time.Time) (map[string]any, *bdaErr) {
	key, prior := st.bdaToken("CreateBlueprint", in)
	if bp := st.blueprints[prior]; bp != nil {
		stage, _ := bp.stage("")
		return map[string]any{"blueprint": bp.view(stage, nil)}, nil
	}
	name := fcStr(in, "blueprintName")
	for _, bp := range st.blueprints {
		if bp.name == name {
			return nil, bdaConflict("a blueprint named %s already exists", name)
		}
	}
	if len(st.blueprints) >= bdaMaxBlueprints {
		return nil, bdaQuota("Stackyard keeps at most %d blueprints", bdaMaxBlueprints)
	}
	if err := bdaCheckSchema(fcStr(in, "schema")); err != nil {
		return nil, err
	}
	stage := fcStr(in, "blueprintStage")
	if stage == "" {
		stage = bdaStageLive
	}
	bp := &bdaBlueprint{arn: bdaARN(bdaKindBlueprint, bdaNewID()), name: name, kind: fcStr(in, "type"), created: now,
		stages: map[string]*bdaBlueprintStage{stage: {schema: fcStr(in, "schema"), modified: now}}}
	if err := st.charge(bp.size()); err != nil {
		return nil, err
	}
	if enc := fcObj(in, "encryptionConfiguration"); enc != nil {
		bp.kmsKey, bp.kmsContext = fcStr(enc, "kmsKeyId"), fcObj(enc, "kmsEncryptionContext")
	}
	if err := st.setTags(bp.arn, in); err != nil {
		return nil, err
	}
	st.blueprints[bp.arn] = bp
	st.rememberToken(key, bp.arn)
	return map[string]any{"blueprint": bp.view(stage, nil)}, nil
}

func bdaCreateBlueprintVersion(st *bdaStore, in map[string]any, now time.Time) (map[string]any, *bdaErr) {
	bp, err := st.blueprint(fcStr(in, "blueprintArn"))
	if err != nil {
		return nil, err
	}
	key, prior := st.bdaToken("CreateBlueprintVersion", in)
	for _, v := range bp.versions {
		if prior == bp.arn+"#"+v.version {
			return map[string]any{"blueprint": bp.view("", v)}, nil
		}
	}
	if len(bp.versions) >= bdaMaxVersions {
		return nil, bdaQuota("a blueprint can have at most %d versions", bdaMaxVersions)
	}
	stage, err := bp.stage("")
	if err != nil {
		return nil, err
	}
	n := 1
	if len(bp.versions) > 0 {
		last, _ := strconv.Atoi(bp.versions[len(bp.versions)-1].version)
		n = last + 1
	}
	v := &bdaBlueprintVersion{version: strconv.Itoa(n), stage: stage, schema: bp.stages[stage].schema, created: now}
	if err := st.charge(len(v.schema)); err != nil {
		return nil, err
	}
	bp.versions = append(bp.versions, v)
	st.rememberToken(key, bp.arn+"#"+v.version)
	return map[string]any{"blueprint": bp.view("", v)}, nil
}

func (bp *bdaBlueprint) version(v string) *bdaBlueprintVersion {
	for _, ver := range bp.versions {
		if ver.version == v {
			return ver
		}
	}
	return nil
}

func bdaGetBlueprint(st *bdaStore, in map[string]any, _ time.Time) (map[string]any, *bdaErr) {
	bp, err := st.blueprint(fcStr(in, "blueprintArn"))
	if err != nil {
		return nil, err
	}
	if v := fcStr(in, "blueprintVersion"); v != "" {
		ver := bp.version(v)
		if ver == nil {
			return nil, bdaNotFound("blueprint %s has no version %s", bp.arn, v)
		}
		return map[string]any{"blueprint": bp.view("", ver)}, nil
	}
	stage, err := bp.stage(fcStr(in, "blueprintStage"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"blueprint": bp.view(stage, nil)}, nil
}

func bdaUpdateBlueprint(st *bdaStore, in map[string]any, now time.Time) (map[string]any, *bdaErr) {
	bp, err := st.blueprint(fcStr(in, "blueprintArn"))
	if err != nil {
		return nil, err
	}
	if err := bdaCheckSchema(fcStr(in, "schema")); err != nil {
		return nil, err
	}
	stage := bdaPickStage(bp.stages, fcStr(in, "blueprintStage"))
	if err := st.charge(len(fcStr(in, "schema")) - bp.stages[stage].size()); err != nil {
		return nil, err
	}
	bp.stages[stage] = &bdaBlueprintStage{schema: fcStr(in, "schema"), modified: now}
	if enc := fcObj(in, "encryptionConfiguration"); enc != nil {
		bp.kmsKey, bp.kmsContext = fcStr(enc, "kmsKeyId"), fcObj(enc, "kmsEncryptionContext")
	}
	return map[string]any{"blueprint": bp.view(stage, nil)}, nil
}

func bdaCopyBlueprintStage(st *bdaStore, in map[string]any, now time.Time) (map[string]any, *bdaErr) {
	bp, err := st.blueprint(fcStr(in, "blueprintArn"))
	if err != nil {
		return nil, err
	}
	src, dst := fcStr(in, "sourceStage"), fcStr(in, "targetStage")
	if src == dst {
		return nil, bdaInvalid("sourceStage and targetStage must differ")
	}
	from := bp.stages[src]
	if from == nil {
		return nil, bdaNotFound("blueprint %s has no %s stage", bp.arn, src)
	}
	if err := st.charge(len(from.schema) - bp.stages[dst].size()); err != nil {
		return nil, err
	}
	bp.stages[dst] = &bdaBlueprintStage{schema: from.schema, modified: now}
	return map[string]any{}, nil
}

func bdaDeleteBlueprint(st *bdaStore, in map[string]any, _ time.Time) (map[string]any, *bdaErr) {
	bp, err := st.blueprint(fcStr(in, "blueprintArn"))
	if err != nil {
		return nil, err
	}
	if v := fcStr(in, "blueprintVersion"); v != "" {
		kept := make([]*bdaBlueprintVersion, 0, len(bp.versions))
		for _, ver := range bp.versions {
			if ver.version != v {
				kept = append(kept, ver)
			} else {
				_ = st.charge(-len(ver.schema))
			}
		}
		if len(kept) == len(bp.versions) {
			return nil, bdaNotFound("blueprint %s has no version %s", bp.arn, v)
		}
		bp.versions = kept
		return map[string]any{}, nil
	}
	_ = st.charge(-bp.size())
	delete(st.blueprints, bp.arn)
	delete(st.tags, bp.arn)
	return map[string]any{}, nil
}

// bdaProjectBlueprints lists the blueprint items of a project stage's
// custom output configuration.
func bdaProjectBlueprints(cfg map[string]any) []map[string]any {
	custom := fcObj(cfg, "customOutputConfiguration")
	items := fcObjList(custom["blueprints"])
	return append(items, fcObjList(fcObj(custom, "document")["fallbackBlueprints"])...)
}

func bdaListBlueprints(st *bdaStore, in map[string]any, _ time.Time) (map[string]any, *bdaErr) {
	type row struct {
		bp    *bdaBlueprint
		stage string
	}
	var only map[string]bool
	if pf := fcObj(in, "projectFilter"); pf != nil {
		p := st.projects[fcStr(pf, "projectArn")]
		if p == nil {
			return nil, bdaNotFound("project %s does not exist", fcStr(pf, "projectArn"))
		}
		ps := p.stages[bdaPickStage(p.stages, fcStr(pf, "projectStage"))]
		only = map[string]bool{}
		if ps != nil {
			for _, item := range bdaProjectBlueprints(ps.config) {
				only[fcStr(item, "blueprintArn")] = true
			}
		}
	}
	filter := fcStr(in, "blueprintStageFilter")
	var rows []row
	if fcStr(in, "resourceOwner") != "SERVICE" { // ponytail: no service-owned blueprints are modelled
		for _, bp := range st.blueprints {
			if (fcStr(in, "blueprintArn") != "" && bp.arn != fcStr(in, "blueprintArn")) || (only != nil && !only[bp.arn]) {
				continue
			}
			for stage := range bp.stages {
				if filter == "" || filter == "ALL" || filter == stage {
					rows = append(rows, row{bp, stage})
				}
			}
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if !a.bp.created.Equal(b.bp.created) {
			return a.bp.created.Before(b.bp.created)
		}
		if a.bp.arn != b.bp.arn {
			return a.bp.arn < b.bp.arn
		}
		return a.stage < b.stage
	})
	start, end, next, err := bdaPage(len(rows), in)
	if err != nil {
		return nil, err
	}
	items := []any{}
	for _, r := range rows[start:end] {
		items = append(items, map[string]any{"blueprintArn": r.bp.arn, "blueprintName": r.bp.name, "blueprintStage": r.stage,
			"creationTime": bdaEpoch(r.bp.created), "lastModifiedTime": bdaEpoch(r.bp.stages[r.stage].modified)})
	}
	return map[string]any{"blueprints": items, "nextToken": next}, nil
}

// ---- projects ----

// bdaIsPublicBlueprint reports whether arn names an AWS-managed blueprint,
// which a project may reference without it being stored here.
func bdaIsPublicBlueprint(arn string) bool {
	return strings.Contains(arn, ":aws:blueprint/bedrock-data-automation-public-") ||
		strings.Contains(arn, ":aws:blueprint/bedrock-data-insights-public-")
}

// checkProjectRefs verifies a project configuration's blueprints and libraries.
func (st *bdaStore) checkProjectRefs(cfg map[string]any) *bdaErr {
	items := bdaProjectBlueprints(cfg)
	if len(items) > bdaMaxCustomBPs {
		return bdaInvalid("a project can use at most %d blueprints", bdaMaxCustomBPs)
	}
	for _, item := range items {
		arn := fcStr(item, "blueprintArn")
		if bdaIsPublicBlueprint(arn) {
			continue
		}
		bp := st.blueprints[arn]
		if bp == nil {
			return bdaInvalid("blueprint %s does not exist", arn)
		}
		if v := fcStr(item, "blueprintVersion"); v != "" && bp.version(v) == nil {
			return bdaInvalid("blueprint %s has no version %s", arn, v)
		}
		if s := fcStr(item, "blueprintStage"); s != "" && bp.stages[s] == nil {
			return bdaInvalid("blueprint %s has no %s stage", arn, s)
		}
	}
	for _, lib := range fcObjList(fcObj(cfg, "dataAutomationLibraryConfiguration")["libraries"]) {
		if st.libraries[fcStr(lib, "libraryArn")] == nil {
			return bdaInvalid("library %s does not exist", fcStr(lib, "libraryArn"))
		}
	}
	return nil
}

func bdaProjectConfig(in map[string]any) map[string]any {
	cfg := map[string]any{}
	for _, k := range []string{"standardOutputConfiguration", "customOutputConfiguration", "overrideConfiguration", "dataAutomationLibraryConfiguration"} {
		if v, ok := in[k]; ok {
			cfg[k] = v
		}
	}
	return cfg
}

func (st *bdaStore) project(arn string) (*bdaProject, *bdaErr) {
	if p := st.projects[arn]; p != nil {
		return p, nil
	}
	return nil, bdaNotFound("project %s does not exist", arn)
}

func bdaCreateProject(st *bdaStore, in map[string]any, now time.Time) (map[string]any, *bdaErr) {
	key, prior := st.bdaToken("CreateDataAutomationProject", in)
	if p := st.projects[prior]; p != nil {
		stage := bdaPickStage(p.stages, "")
		return map[string]any{"projectArn": p.arn, "projectStage": stage, "status": p.stages[stage].status}, nil
	}
	name := fcStr(in, "projectName")
	for _, p := range st.projects {
		if p.name == name {
			return nil, bdaConflict("a project named %s already exists", name)
		}
	}
	if len(st.projects) >= bdaMaxProjects {
		return nil, bdaQuota("Stackyard keeps at most %d projects", bdaMaxProjects)
	}
	cfg := bdaProjectConfig(in)
	if err := st.checkProjectRefs(cfg); err != nil {
		return nil, err
	}
	stage, ptype := fcStr(in, "projectStage"), fcStr(in, "projectType")
	if stage == "" {
		stage = bdaStageLive
	}
	if ptype == "" {
		ptype = "ASYNC"
	}
	p := &bdaProject{arn: bdaARN(bdaKindProject, bdaNewID()), name: name, ptype: ptype, created: now,
		stages: map[string]*bdaProjectStage{stage: {description: fcStr(in, "projectDescription"), config: cfg, status: "IN_PROGRESS", modified: now}}}
	if err := st.charge(p.stages[stage].size()); err != nil {
		return nil, err
	}
	if enc := fcObj(in, "encryptionConfiguration"); enc != nil {
		p.kmsKey, p.kmsContext = fcStr(enc, "kmsKeyId"), fcObj(enc, "kmsEncryptionContext")
	}
	if err := st.setTags(p.arn, in); err != nil {
		return nil, err
	}
	st.projects[p.arn] = p
	st.rememberToken(key, p.arn)
	return map[string]any{"projectArn": p.arn, "projectStage": stage, "status": "IN_PROGRESS"}, nil
}

func bdaGetProject(st *bdaStore, in map[string]any, now time.Time) (map[string]any, *bdaErr) {
	p, err := st.project(fcStr(in, "projectArn"))
	if err != nil {
		return nil, err
	}
	stage := bdaPickStage(p.stages, fcStr(in, "projectStage"))
	ps := p.stages[stage]
	if ps == nil {
		return nil, bdaNotFound("project %s has no %s stage", p.arn, stage)
	}
	if ps.status == "IN_PROGRESS" { // settles the first time it is read
		ps.status = "COMPLETED"
	}
	out := map[string]any{"projectArn": p.arn, "projectName": p.name, "projectStage": stage, "projectType": p.ptype,
		"creationTime": bdaEpoch(p.created), "lastModifiedTime": bdaEpoch(ps.modified), "status": ps.status}
	if ps.description != "" {
		out["projectDescription"] = ps.description
	}
	for k, v := range ps.config {
		out[k] = v
	}
	if p.kmsKey != "" {
		out["kmsKeyId"] = p.kmsKey
		if p.kmsContext != nil {
			out["kmsEncryptionContext"] = p.kmsContext
		}
	}
	return map[string]any{"project": out}, nil
}

func bdaUpdateProject(st *bdaStore, in map[string]any, now time.Time) (map[string]any, *bdaErr) {
	p, err := st.project(fcStr(in, "projectArn"))
	if err != nil {
		return nil, err
	}
	cfg := bdaProjectConfig(in)
	if err := st.checkProjectRefs(cfg); err != nil {
		return nil, err
	}
	stage := bdaPickStage(p.stages, fcStr(in, "projectStage"))
	desc := fcStr(in, "projectDescription")
	if old := p.stages[stage]; old != nil && desc == "" {
		desc = old.description
	}
	next := &bdaProjectStage{description: desc, config: cfg, status: "IN_PROGRESS", modified: now}
	if err := st.charge(next.size() - p.stages[stage].size()); err != nil {
		return nil, err
	}
	p.stages[stage] = next
	if enc := fcObj(in, "encryptionConfiguration"); enc != nil {
		p.kmsKey, p.kmsContext = fcStr(enc, "kmsKeyId"), fcObj(enc, "kmsEncryptionContext")
	}
	return map[string]any{"projectArn": p.arn, "projectStage": stage, "status": "IN_PROGRESS"}, nil
}

func bdaDeleteProject(st *bdaStore, in map[string]any, _ time.Time) (map[string]any, *bdaErr) {
	p, err := st.project(fcStr(in, "projectArn"))
	if err != nil {
		return nil, err
	}
	for _, ps := range p.stages {
		_ = st.charge(-ps.size())
	}
	delete(st.projects, p.arn)
	delete(st.tags, p.arn)
	return map[string]any{"projectArn": p.arn, "status": "COMPLETED"}, nil
}

// projectUses reports whether a project stage's configuration matches the
// blueprint and library filters.
func bdaProjectUses(cfg map[string]any, bf, lf map[string]any) bool {
	if bf != nil {
		found := false
		for _, item := range bdaProjectBlueprints(cfg) {
			if fcStr(item, "blueprintArn") == fcStr(bf, "blueprintArn") &&
				(fcStr(bf, "blueprintVersion") == "" || fcStr(item, "blueprintVersion") == fcStr(bf, "blueprintVersion")) &&
				(fcStr(bf, "blueprintStage") == "" || fcStr(item, "blueprintStage") == fcStr(bf, "blueprintStage")) {
				found = true
			}
		}
		if !found {
			return false
		}
	}
	if lf != nil {
		for _, lib := range fcObjList(fcObj(cfg, "dataAutomationLibraryConfiguration")["libraries"]) {
			if fcStr(lib, "libraryArn") == fcStr(lf, "libraryArn") {
				return true
			}
		}
		return false
	}
	return true
}

func bdaListProjects(st *bdaStore, in map[string]any, _ time.Time) (map[string]any, *bdaErr) {
	type row struct {
		p     *bdaProject
		stage string
	}
	filter := fcStr(in, "projectStageFilter")
	var rows []row
	if fcStr(in, "resourceOwner") != "SERVICE" {
		for _, p := range st.projects {
			for stage, ps := range p.stages {
				if (filter == "" || filter == "ALL" || filter == stage) &&
					bdaProjectUses(ps.config, fcObj(in, "blueprintFilter"), fcObj(in, "libraryFilter")) {
					rows = append(rows, row{p, stage})
				}
			}
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if !a.p.created.Equal(b.p.created) {
			return a.p.created.Before(b.p.created)
		}
		if a.p.arn != b.p.arn {
			return a.p.arn < b.p.arn
		}
		return a.stage < b.stage
	})
	start, end, next, err := bdaPage(len(rows), in)
	if err != nil {
		return nil, err
	}
	items := []any{}
	for _, r := range rows[start:end] {
		items = append(items, map[string]any{"projectArn": r.p.arn, "projectName": r.p.name, "projectStage": r.stage,
			"projectType": r.p.ptype, "creationTime": bdaEpoch(r.p.created)})
	}
	return map[string]any{"projects": items, "nextToken": next}, nil
}

// ---- tags ----

func (st *bdaStore) exists(arn string) bool {
	kind, _ := bdaKindOf(arn)
	switch kind {
	case bdaKindProject:
		return st.projects[arn] != nil
	case bdaKindBlueprint:
		return st.blueprints[arn] != nil
	case bdaKindOptimize:
		return st.optimizations[arn] != nil
	case bdaKindLibrary:
		return st.libraries[arn] != nil
	case bdaKindIngestion:
		return st.ingestionJob(arn) != nil
	}
	return false
}

func bdaListTags(st *bdaStore, in map[string]any, _ time.Time) (map[string]any, *bdaErr) {
	arn := fcStr(in, "resourceARN")
	if !st.exists(arn) {
		return nil, bdaNotFound("resource %s does not exist", arn)
	}
	return map[string]any{"tags": bdaTagList(st.tags[arn])}, nil
}

func bdaTagResource(st *bdaStore, in map[string]any, _ time.Time) (map[string]any, *bdaErr) {
	arn := fcStr(in, "resourceARN")
	if !st.exists(arn) {
		return nil, bdaNotFound("resource %s does not exist", arn)
	}
	return map[string]any{}, st.setTags(arn, in)
}

func bdaUntagResource(st *bdaStore, in map[string]any, _ time.Time) (map[string]any, *bdaErr) {
	arn := fcStr(in, "resourceARN")
	if !st.exists(arn) {
		return nil, bdaNotFound("resource %s does not exist", arn)
	}
	next := map[string]string{}
	for k, v := range st.tags[arn] {
		next[k] = v
	}
	for _, k := range fcStrs(in, "tagKeys") {
		delete(next, k)
	}
	st.tags[arn] = next
	return map[string]any{}, nil
}

// ---- read access for Bedrock Data Automation Runtime ----

// bdaBlueprintRef is a blueprint resolved for an invocation.
type bdaBlueprintRef struct {
	arn, name, kind, schema string
}

// bdaProjectSnapshot is what an invocation needs from a project stage.
type bdaProjectSnapshot struct {
	ptype      string
	config     []byte // the stage's configuration, marshalled under the lock
	blueprints []bdaBlueprintRef
}

func (st *bdaStore) resolveBlueprint(item map[string]any) (bdaBlueprintRef, bool) {
	arn := fcStr(item, "blueprintArn")
	bp := st.blueprints[arn]
	if bp == nil {
		return bdaBlueprintRef{}, false
	}
	ref := bdaBlueprintRef{arn: arn, name: bp.name, kind: bp.kind}
	if v := fcStr(item, "blueprintVersion"); v != "" {
		ver := bp.version(v)
		if ver == nil {
			return bdaBlueprintRef{}, false
		}
		ref.schema = ver.schema
		return ref, true
	}
	stage := bp.stages[bdaPickStage(bp.stages, fcStr(item, "blueprintStage"))]
	if stage == nil {
		return bdaBlueprintRef{}, false
	}
	ref.schema = stage.schema
	return ref, true
}

// snapshotProject resolves a project stage and its blueprints for the runtime.
func (st *bdaStore) snapshotProject(arn, stage string) (bdaProjectSnapshot, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	p := st.projects[arn]
	if p == nil {
		return bdaProjectSnapshot{}, false
	}
	ps := p.stages[bdaPickStage(p.stages, stage)]
	if ps == nil {
		return bdaProjectSnapshot{}, false
	}
	snap := bdaProjectSnapshot{ptype: p.ptype}
	snap.config, _ = json.Marshal(ps.config)
	for _, item := range bdaProjectBlueprints(ps.config) {
		if ref, ok := st.resolveBlueprint(item); ok {
			snap.blueprints = append(snap.blueprints, ref)
		}
	}
	return snap, true
}

// snapshotBlueprints resolves blueprint items; ok is false when one is missing.
func (st *bdaStore) snapshotBlueprints(items []map[string]any) ([]bdaBlueprintRef, string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make([]bdaBlueprintRef, 0, len(items))
	for _, item := range items {
		ref, ok := st.resolveBlueprint(item)
		if !ok {
			return nil, fcStr(item, "blueprintArn")
		}
		out = append(out, ref)
	}
	return out, ""
}
