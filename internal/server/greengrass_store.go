package server

import (
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Greengrass V1 groups and the seven definition kinds. Each is a named,
// tagged resource holding immutable versions; a group version names one
// version of each definition kind, and versions of every kind are checked
// before the store lock (Lambda and IAM are other stores).

const (
	ggv1ARNPrefix    = "arn:aws:greengrass:" + ccmpRegion + ":" + ccmpAccount + ":/greengrass/"
	ggv1MaxResources = 5000 // groups and definitions together
	ggv1MaxVersions  = 100  // per group or definition
	ggv1MaxEntries   = 500  // cores, devices, functions... per version
	ggv1MaxName      = 256
	ggv1MaxPage      = 100
)

// ggv1Kind is the group or one definition kind.
type ggv1Kind struct {
	Name    string // operation stem: "Group", "CoreDefinition"
	Path    string // ARN path: "groups", "definition/cores"
	Entries string // version member holding the entries ("" for groups)
	List    string // list output member
}

var ggv1Group = &ggv1Kind{"Group", "groups", "", "Groups"}

var ggv1Kinds = []*ggv1Kind{
	ggv1Group,
	{"CoreDefinition", "definition/cores", "Cores", "Definitions"},
	{"DeviceDefinition", "definition/devices", "Devices", "Definitions"},
	{"FunctionDefinition", "definition/functions", "Functions", "Definitions"},
	{"LoggerDefinition", "definition/loggers", "Loggers", "Definitions"},
	{"ResourceDefinition", "definition/resources", "Resources", "Definitions"},
	{"SubscriptionDefinition", "definition/subscriptions", "Subscriptions", "Definitions"},
	{"ConnectorDefinition", "definition/connectors", "Connectors", "Definitions"},
}

// ggv1GroupRefs maps each group version member to the kind it names.
var ggv1GroupRefs = map[string]string{
	"CoreDefinitionVersionArn":         "CoreDefinition",
	"DeviceDefinitionVersionArn":       "DeviceDefinition",
	"FunctionDefinitionVersionArn":     "FunctionDefinition",
	"LoggerDefinitionVersionArn":       "LoggerDefinition",
	"ResourceDefinitionVersionArn":     "ResourceDefinition",
	"SubscriptionDefinitionVersionArn": "SubscriptionDefinition",
	"ConnectorDefinitionVersionArn":    "ConnectorDefinition",
}

type ggv1Version struct {
	id, arn string
	created time.Time
	doc     map[string]any
	size    int
}

type ggv1Res struct {
	kind             *ggv1Kind
	id, arn, name    string
	created, updated time.Time
	versions         []*ggv1Version
	tags             map[string]string
	// groups only (greengrass_deploy.go)
	role       *ggv1RoleLink
	cas        []*ggv1CA
	certExpiry int64
	deploys    []*ggv1Deploy
}

type ggv1Store struct {
	mu          sync.Mutex
	res         map[string]*ggv1Res
	bytes       int // stored version documents, tags and connectivity info
	serviceRole *ggv1RoleLink
	conn        map[string]*ggv1Conn
	runtime     map[string]*ggv1Runtime
	bulks       map[string]*ggv1Bulk
}

func newGreengrassStore() *ggv1Store {
	return &ggv1Store{
		res: map[string]*ggv1Res{}, conn: map[string]*ggv1Conn{},
		runtime: map[string]*ggv1Runtime{}, bulks: map[string]*ggv1Bulk{},
	}
}

// charge accounts for replacing old stored bytes with size.
func (st *ggv1Store) charge(old, size int) *ccmpErr {
	if cerr := ccmpBudget(ggv1API, st.bytes, old, size); cerr != nil {
		return cerr
	}
	st.bytes += size - old
	return nil
}

func ggv1TagSize(tags map[string]string) int {
	if len(tags) == 0 {
		return 0
	}
	return ccmpJSONSize(tags)
}

// ---- handlers that check other stores before taking the lock ----

func (s *Server) ggv1Create(k *ggv1Kind, in map[string]any) (map[string]any, *ccmpErr) {
	name := ccmpStr(in, "Name")
	if len(name) > ggv1MaxName {
		return nil, ggv1Bad("Name must be at most %d characters", ggv1MaxName)
	}
	tags, cerr := ccmpTagsFrom(ggv1API, ccmpMap(in, "tags"))
	if cerr != nil {
		return nil, cerr
	}
	var doc map[string]any
	if initial := ccmpMap(in, "InitialVersion"); initial != nil {
		if doc, cerr = s.ggv1VersionDoc(k, initial); cerr != nil {
			return nil, cerr
		}
	}
	return s.ggv1.create(k, name, tags, doc)
}

func (s *Server) ggv1CreateVersion(k *ggv1Kind, in map[string]any) (map[string]any, *ccmpErr) {
	doc, cerr := s.ggv1VersionDoc(k, in)
	if cerr != nil {
		return nil, cerr
	}
	return s.ggv1.createVersion(k, ccmpStr(in, k.Name+"Id"), doc)
}

// ggv1VersionDoc builds a version document from src, checking entries
// against the IoT ARN formats and the Lambda store. Group versions are
// checked against this store under its lock (createVersionLocked).
func (s *Server) ggv1VersionDoc(k *ggv1Kind, src map[string]any) (map[string]any, *ccmpErr) {
	doc := map[string]any{}
	if k.Entries == "" {
		for member := range ggv1GroupRefs {
			if v := ccmpStr(src, member); v != "" {
				doc[member] = v
			}
		}
		return doc, nil
	}
	entries := ccmpList(src, k.Entries)
	if len(entries) > ggv1MaxEntries {
		return nil, ggv1Bad("a version can hold at most %d %s", ggv1MaxEntries, k.Entries)
	}
	if k.Name == "CoreDefinition" && len(entries) > 1 {
		return nil, ggv1Bad("a core definition version can contain only one core")
	}
	ids, names := map[string]bool{}, map[string]bool{}
	for _, raw := range entries {
		e, ok := raw.(map[string]any)
		if !ok {
			return nil, ggv1Bad("%s entries must be objects", k.Entries)
		}
		id := ccmpStr(e, "Id")
		if id == "" || len(id) > 128 || ids[id] {
			return nil, ggv1Bad("each of the %s needs a unique Id of at most 128 characters", k.Entries)
		}
		ids[id] = true
		if cerr := s.ggv1CheckEntry(k, e, names); cerr != nil {
			return nil, cerr
		}
	}
	doc[k.Entries] = ccmpCopy(entries)
	if dc := ccmpMap(src, "DefaultConfig"); dc != nil && k.Name == "FunctionDefinition" {
		doc["DefaultConfig"] = ccmpCopy(dc)
	}
	return doc, nil
}

func (s *Server) ggv1CheckEntry(k *ggv1Kind, e map[string]any, names map[string]bool) *ccmpErr {
	switch k.Name {
	case "CoreDefinition", "DeviceDefinition":
		if !ggv1ThingARN.MatchString(ccmpStr(e, "ThingArn")) {
			return ggv1Bad("ThingArn must be an IoT thing ARN")
		}
		if !ggv1CertARN.MatchString(ccmpStr(e, "CertificateArn")) {
			return ggv1Bad("CertificateArn must be an IoT certificate ARN")
		}
	case "FunctionDefinition":
		if arn := ccmpStr(e, "FunctionArn"); arn != "" {
			return s.ggv1CheckLambda(arn)
		}
	case "ResourceDefinition":
		name := ccmpStr(e, "Name")
		if names[name] {
			return ggv1Bad("resource names must be unique within a version")
		}
		names[name] = true
		if len(ccmpMap(e, "ResourceDataContainer")) != 1 {
			return ggv1Bad("ResourceDataContainer must set exactly one kind of resource data")
		}
	case "ConnectorDefinition":
		if !ggv1ConnectorARN.MatchString(ccmpStr(e, "ConnectorArn")) {
			return ggv1Bad("ConnectorArn must be a Greengrass connector version ARN")
		}
	}
	return nil
}

// ---- store ----

func (st *ggv1Store) find(k *ggv1Kind, id string) (*ggv1Res, *ccmpErr) {
	r := st.res[id]
	if r == nil || r.kind != k {
		return nil, ggv1NotFound("%s %s does not exist", k.Name, id)
	}
	return r, nil
}

func (st *ggv1Store) create(k *ggv1Kind, name string, tags map[string]string, doc map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.res) >= ggv1MaxResources {
		return nil, ggv1Bad("at most %d groups and definitions can exist", ggv1MaxResources)
	}
	now := time.Now().UTC()
	id := uuid.NewString()
	r := &ggv1Res{kind: k, id: id, arn: ggv1ARNPrefix + k.Path + "/" + id, name: name,
		created: now, updated: now, tags: map[string]string{}, certExpiry: ggv1DefaultCertExpiry}
	if cerr := st.charge(0, ggv1TagSize(tags)); cerr != nil {
		return nil, cerr
	}
	r.tags = tags
	if doc != nil {
		if _, cerr := st.addVersion(r, doc, now); cerr != nil {
			st.bytes -= ggv1TagSize(tags)
			return nil, cerr
		}
	}
	st.res[id] = r
	return ggv1Info(r), nil
}

func (st *ggv1Store) createVersion(k *ggv1Kind, id string, doc map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	r, cerr := st.find(k, id)
	if cerr != nil {
		return nil, cerr
	}
	v, cerr := st.addVersion(r, doc, time.Now().UTC())
	if cerr != nil {
		return nil, cerr
	}
	return ggv1VersionInfo(r, v), nil
}

// addVersion appends a version to r; group versions must name existing
// definition versions of the right kinds.
func (st *ggv1Store) addVersion(r *ggv1Res, doc map[string]any, now time.Time) (*ggv1Version, *ccmpErr) {
	if len(r.versions) >= ggv1MaxVersions {
		return nil, ggv1Bad("a %s can have at most %d versions", r.kind.Name, ggv1MaxVersions)
	}
	if r.kind == ggv1Group {
		for member, kind := range ggv1GroupRefs {
			if arn, ok := doc[member].(string); ok && !st.versionExists(kind, arn) {
				return nil, ggv1Bad("%s does not name an existing %s version", member, kind)
			}
		}
	}
	size := ccmpJSONSize(doc)
	if cerr := st.charge(0, size); cerr != nil {
		return nil, cerr
	}
	vid := uuid.NewString()
	v := &ggv1Version{id: vid, arn: r.arn + "/versions/" + vid, created: now, doc: doc, size: size}
	r.versions = append(r.versions, v)
	r.updated = now
	return v, nil
}

// versionExists checks a definition version ARN
// (arn:...:/greengrass/definition/<kind>/<id>/versions/<vid>).
func (st *ggv1Store) versionExists(kind, arn string) bool {
	base, vid, ok := strings.Cut(arn, "/versions/")
	if !ok {
		return false
	}
	id := base[strings.LastIndexByte(base, '/')+1:]
	r := st.res[id]
	if r == nil || r.kind.Name != kind || r.arn != base {
		return false
	}
	return r.version(vid) != nil
}

func (r *ggv1Res) version(vid string) *ggv1Version {
	for _, v := range r.versions {
		if v.id == vid {
			return v
		}
	}
	return nil
}

func (st *ggv1Store) get(k *ggv1Kind, id string) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	r, cerr := st.find(k, id)
	if cerr != nil {
		return nil, cerr
	}
	return ggv1Info(r), nil
}

func (st *ggv1Store) getVersion(k *ggv1Kind, id, vid string) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	r, cerr := st.find(k, id)
	if cerr != nil {
		return nil, cerr
	}
	v := r.version(vid)
	if v == nil {
		return nil, ggv1NotFound("version %s of %s %s does not exist", vid, k.Name, id)
	}
	out := ggv1VersionInfo(r, v)
	out["Definition"] = ccmpCopyMap(v.doc)
	return out, nil
}

func (st *ggv1Store) list(k *ggv1Kind, in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	var all []*ggv1Res
	for _, r := range st.res {
		if r.kind == k {
			all = append(all, r)
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if !all[i].created.Equal(all[j].created) {
			return all[i].created.Before(all[j].created)
		}
		return all[i].id < all[j].id
	})
	start, end, next, cerr := ggv1PageOf(in, len(all))
	if cerr != nil {
		return nil, cerr
	}
	items := []any{} // at most one page
	for _, r := range all[start:end] {
		items = append(items, ggv1Info(r))
	}
	return map[string]any{k.List: items, "NextToken": next}, nil
}

func (st *ggv1Store) listVersions(k *ggv1Kind, id string, in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	r, cerr := st.find(k, id)
	if cerr != nil {
		return nil, cerr
	}
	start, end, next, cerr := ggv1PageOf(in, len(r.versions))
	if cerr != nil {
		return nil, cerr
	}
	items := []any{} // at most one page
	for _, v := range r.versions[start:end] {
		items = append(items, ggv1VersionInfo(r, v))
	}
	return map[string]any{"Versions": items, "NextToken": next}, nil
}

func (st *ggv1Store) rename(k *ggv1Kind, id, name string) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	r, cerr := st.find(k, id)
	if cerr != nil {
		return nil, cerr
	}
	if k == ggv1Group && name == "" {
		return nil, ggv1Bad("a group needs a Name")
	}
	r.name, r.updated = name, time.Now().UTC()
	return map[string]any{}, nil
}

func (st *ggv1Store) remove(k *ggv1Kind, id string) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	r, cerr := st.find(k, id)
	if cerr != nil {
		return nil, cerr
	}
	if k == ggv1Group && r.deployed() {
		return nil, ggv1Bad("group %s is deployed; reset its deployments before deleting it", id)
	}
	freed := ggv1TagSize(r.tags)
	for _, v := range r.versions {
		freed += v.size
	}
	st.bytes -= freed
	delete(st.res, id)
	return map[string]any{}, nil
}

func ggv1Info(r *ggv1Res) map[string]any {
	out := map[string]any{
		"Arn": r.arn, "Id": r.id, "Name": r.name, "tags": ccmpTagsOut(r.tags),
		"CreationTimestamp": ccmpTime(r.created), "LastUpdatedTimestamp": ccmpTime(r.updated),
	}
	if n := len(r.versions); n > 0 {
		out["LatestVersion"] = r.versions[n-1].id
		out["LatestVersionArn"] = r.versions[n-1].arn
	}
	return out
}

func ggv1VersionInfo(r *ggv1Res, v *ggv1Version) map[string]any {
	return map[string]any{"Arn": v.arn, "CreationTimestamp": ccmpTime(v.created), "Id": r.id, "Version": v.id}
}

// ---- tags (groups, definitions and bulk deployments) ----

// tagsOf finds the tag map of the resource named by arn.
// ponytail: linear scan over at most ggv1MaxResources; index by ARN if it shows.
func (st *ggv1Store) tagsOf(arn string) (*map[string]string, *ccmpErr) {
	for _, r := range st.res {
		if r.arn == arn {
			return &r.tags, nil
		}
	}
	for _, b := range st.bulks {
		if b.arn == arn {
			return &b.tags, nil
		}
	}
	return nil, ggv1NotFound("resource %s does not exist", arn)
}

func (s *Server) ggv1TagResource(in map[string]any) (map[string]any, *ccmpErr) {
	add, cerr := ccmpTagsFrom(ggv1API, ccmpMap(in, "tags"))
	if cerr != nil {
		return nil, cerr
	}
	st := s.ggv1
	st.mu.Lock()
	defer st.mu.Unlock()
	tags, cerr := st.tagsOf(ccmpStr(in, "ResourceArn"))
	if cerr != nil {
		return nil, cerr
	}
	merged, cerr := ccmpMergeTags(ggv1API, *tags, add)
	if cerr != nil {
		return nil, cerr
	}
	if cerr := st.charge(ggv1TagSize(*tags), ggv1TagSize(merged)); cerr != nil {
		return nil, cerr
	}
	*tags = merged
	return map[string]any{}, nil
}

func (s *Server) ggv1UntagResource(in map[string]any) (map[string]any, *ccmpErr) {
	st := s.ggv1
	st.mu.Lock()
	defer st.mu.Unlock()
	tags, cerr := st.tagsOf(ccmpStr(in, "ResourceArn"))
	if cerr != nil {
		return nil, cerr
	}
	left := ccmpWithoutTags(*tags, ccmpList(in, "TagKeys"))
	st.bytes -= ggv1TagSize(*tags) - ggv1TagSize(left)
	*tags = left
	return map[string]any{}, nil
}

func (s *Server) ggv1ListTags(in map[string]any) (map[string]any, *ccmpErr) {
	st := s.ggv1
	st.mu.Lock()
	defer st.mu.Unlock()
	tags, cerr := st.tagsOf(ccmpStr(in, "ResourceArn"))
	if cerr != nil {
		return nil, cerr
	}
	return map[string]any{"tags": ccmpTagsOut(*tags)}, nil
}

// ggv1JSON is json.Marshal for values built here (never fails on them).
func ggv1JSON(v any) []byte {
	raw, _ := json.Marshal(v)
	return raw
}
