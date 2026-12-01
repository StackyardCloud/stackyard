package server

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	s3fAccount        = "123456789012"
	s3fRegion         = "us-east-1"
	s3fMaxFileSystems = 1000
	s3fMaxMounts      = 1000
	s3fMaxAccess      = 1000
	s3fMaxTags        = 50
	s3fMaxPolicy      = 20000
	s3fMaxGroups      = 5
)

// s3fSettle is how long a new file system or mount target stays "creating".
var s3fSettle = 500 * time.Millisecond

// s3fStore keeps file systems, mount targets and access points under one lock.
// ponytail: one mutex for the service.
type s3fStore struct {
	mu           sync.Mutex
	fileSystems  map[string]*s3fFS
	mountTargets map[string]*s3fMount
	accessPoints map[string]*s3fAccessPoint
}

type s3fTag struct{ key, value string }

type s3fFS struct {
	id, arn, bucket, prefix, kms, role, token, policy string
	created                                           time.Time
	tags                                              []s3fTag
	importRules, expirationRules                      []any
	syncVersion                                       int
}

func newS3FilesStore() *s3fStore {
	return &s3fStore{fileSystems: map[string]*s3fFS{}, mountTargets: map[string]*s3fMount{}, accessPoints: map[string]*s3fAccessPoint{}}
}

func s3fStatus(created time.Time) string {
	if time.Since(created) < s3fSettle {
		return "creating"
	}
	return "available"
}

func s3fTagName(tags []s3fTag) string {
	for _, t := range tags {
		if t.key == "Name" {
			return t.value
		}
	}
	return ""
}

func s3fTagList(tags []s3fTag) []any {
	out := make([]any, 0, len(tags))
	for _, t := range tags {
		out = append(out, map[string]any{"key": t.key, "value": t.value})
	}
	return out
}

// s3fParseTags checks a tag list: unique keys, no aws: prefix, at most 50.
func s3fParseTags(raw []any) ([]s3fTag, *slrErr) {
	if len(raw) > s3fMaxTags {
		return nil, s3fInvalid("at most %d tags are allowed", s3fMaxTags)
	}
	out := make([]s3fTag, 0, len(raw))
	seen := map[string]bool{}
	for _, item := range raw {
		m, _ := item.(map[string]any)
		k, v := slrStr(m, "key"), slrStr(m, "value")
		if seen[k] || strings.HasPrefix(strings.ToLower(k), "aws:") {
			return nil, s3fInvalid("tag key %q is duplicated or reserved", k)
		}
		seen[k] = true
		out = append(out, s3fTag{k, v})
	}
	return out, nil
}

// s3fMergeTags sets add on tags, keeping order; the result is a new slice.
func s3fMergeTags(tags, add []s3fTag) ([]s3fTag, *slrErr) {
	out := append([]s3fTag(nil), tags...)
	for _, a := range add {
		replaced := false
		for i := range out {
			if out[i].key == a.key {
				out[i].value, replaced = a.value, true
			}
		}
		if !replaced {
			out = append(out, a)
		}
	}
	if len(out) > s3fMaxTags {
		return nil, s3fInvalid("a resource can have at most %d tags", s3fMaxTags)
	}
	return out, nil
}

func s3fLastSegment(id, marker string) string {
	if i := strings.LastIndex(id, marker); i >= 0 {
		return id[i+len(marker):]
	}
	return id
}

func (st *s3fStore) fs(id string) (*s3fFS, *slrErr) {
	id = s3fLastSegment(id, "file-system/")
	if i := strings.Index(id, "/"); i >= 0 {
		id = id[:i]
	}
	f := st.fileSystems[id]
	if f == nil {
		return nil, s3fNotFound("File system", id)
	}
	return f, nil
}

func (f *s3fFS) describe() map[string]any {
	out := map[string]any{
		"creationTime": slrEpoch(f.created), "fileSystemArn": f.arn, "fileSystemId": f.id, "bucket": "arn:aws:s3:::" + f.bucket,
		"prefix": f.prefix, "clientToken": f.token, "status": s3fStatus(f.created), "roleArn": f.role, "ownerId": s3fAccount,
		"tags": s3fTagList(f.tags), "name": s3fTagName(f.tags),
	}
	if f.kms != "" {
		out["kmsKeyId"] = f.kms
	}
	return out
}

// --- file systems ---

const s3fPrincipal = "s3files.amazonaws.com"

// s3fBucketActions are what a file system does with its bucket: list and
// read its versioning on the bucket, read and write objects under the prefix.
var s3fBucketActions = []struct{ action, onKey string }{
	{"s3:ListBucket", ""}, {"s3:GetBucketVersioning", ""}, {"s3:GetObject", "prefix"}, {"s3:PutObject", "prefix"},
}

// s3fBucketAllowed reports whether the bucket exists and the caller, together
// with the S3 Files service principal, may perform every action a file
// system needs on it (a Deny for either refuses).
func (s *Server) s3fBucketAllowed(r *http.Request, bucket, prefix string) bool {
	if !s.s3.HasBucket(bucket) {
		return false
	}
	caller := s.s3CallerOf(r)
	// A Deny anywhere at or under the prefix refuses serving it.
	if serviceS3DeniesUnder(s.s3, caller, s3fPrincipal, bucket, prefix, []string{"s3:GetObject", "s3:PutObject"}) {
		return false
	}
	for _, a := range s3fBucketActions {
		allowed := false
		if a.onKey == "prefix" {
			// Object actions must be granted over the whole prefix.
			allowed = serviceS3AllowsPrefix(s.s3, caller, s3fPrincipal, bucket, prefix, a.action)
		} else {
			allowed = s.authorizeServiceS3As(caller, s3fPrincipal, bucket, "", a.action)
		}
		if !allowed {
			return false
		}
	}
	return true
}

// s3fBucketUnavailable is the one answer for a bucket that is missing or that
// the caller may not use. ResourceNotFoundException is the model's error for
// a missing referenced resource (CreateFileSystem defines no AccessDenied),
// and answering a refused bucket the same way keeps callers from probing
// which buckets exist.
func s3fBucketUnavailable(bucket string) *slrErr {
	return slrError(http.StatusNotFound, "ResourceNotFoundException", "bucket %s does not exist or S3 Files can't use it", bucket)
}

func (s *Server) s3fCreateFileSystem(c slrCall) (map[string]any, *slrErr) {
	in := c.in
	_, bucket, _ := strings.Cut(slrStr(in, "bucket"), ":::")
	if bucket == "" || strings.Contains(bucket, "/") {
		return nil, s3fInvalid("bucket must be an S3 bucket ARN (arn:aws:s3:::name)")
	}
	tags, err := s3fParseTags(slrList(in, "tags"))
	if err != nil {
		return nil, err
	}
	// S3 is read with this store's lock released, and only once the caller
	// and the S3 Files service principal may use the bucket and prefix.
	if !s.s3fBucketAllowed(c.r, bucket, slrStr(in, "prefix")) {
		return nil, s3fBucketUnavailable(bucket)
	}
	versioning, verr := s.s3.GetBucketVersioning(bucket)
	if verr != nil {
		return nil, s3fBucketUnavailable(bucket)
	}
	if versioning != "Enabled" && !slrBool(in, "acceptBucketWarning") {
		return nil, s3fInvalid("bucket %s does not have versioning enabled, so changes made through the file system can't be recovered; set acceptBucketWarning to create it anyway", bucket)
	}
	st := s.s3Files
	st.mu.Lock()
	defer st.mu.Unlock()
	token, prefix := slrStr(in, "clientToken"), slrStr(in, "prefix")
	for _, f := range st.fileSystems {
		if token != "" && f.token == token {
			return f.describe(), nil
		}
		if f.bucket == bucket && f.prefix == prefix {
			return nil, s3fConflict("FileSystem", f.id, "file system %s already serves s3://%s/%s", f.id, bucket, prefix)
		}
	}
	if len(st.fileSystems) >= s3fMaxFileSystems {
		return nil, s3fQuota("at most %d file systems can exist", s3fMaxFileSystems)
	}
	if token == "" {
		token = uuid.NewString()
	}
	id := "fs-" + slrHex(9)[:17]
	f := &s3fFS{
		id: id, arn: "arn:aws:s3files:" + s3fRegion + ":" + s3fAccount + ":file-system/" + id, bucket: bucket, prefix: prefix,
		kms: slrStr(in, "kmsKeyId"), role: slrStr(in, "roleArn"), token: token, created: time.Now().UTC(), tags: tags,
		importRules:     []any{map[string]any{"prefix": "", "trigger": "ON_DIRECTORY_FIRST_ACCESS", "sizeLessThan": float64(128 << 10)}},
		expirationRules: []any{map[string]any{"daysAfterLastAccess": float64(30)}},
	}
	st.fileSystems[id] = f
	return f.describe(), nil
}

func (s *Server) s3fGetFileSystem(c slrCall) (map[string]any, *slrErr) {
	st := s.s3Files
	st.mu.Lock()
	defer st.mu.Unlock()
	f, err := st.fs(slrStr(c.in, "fileSystemId"))
	if err != nil {
		return nil, err
	}
	return f.describe(), nil
}

func (s *Server) s3fListFileSystems(c slrCall) (map[string]any, *slrErr) {
	st := s.s3Files
	st.mu.Lock()
	defer st.mu.Unlock()
	bucket := strings.TrimPrefix(slrStr(c.in, "bucket"), "arn:aws:s3:::")
	var list []*s3fFS
	for _, f := range st.fileSystems {
		if bucket == "" || f.bucket == bucket {
			list = append(list, f)
		}
	}
	sort.Slice(list, func(a, b int) bool { return list[a].id < list[b].id })
	limit, _ := slrInt(c.in, "maxResults")
	start, end, next, err := slrPage(len(list), slrStr(c.in, "nextToken"), int(limit), 100)
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, end-start)
	for _, f := range list[start:end] {
		out = append(out, f.describe())
	}
	return map[string]any{"fileSystems": out, "nextToken": next}, nil
}

func (s *Server) s3fDeleteFileSystem(c slrCall) (map[string]any, *slrErr) {
	st := s.s3Files
	st.mu.Lock()
	defer st.mu.Unlock()
	f, err := st.fs(slrStr(c.in, "fileSystemId"))
	if err != nil {
		return nil, err
	}
	var mounts, aps []string
	for id, m := range st.mountTargets {
		if m.fs == f.id {
			mounts = append(mounts, id)
		}
	}
	for id, a := range st.accessPoints {
		if a.fs == f.id {
			aps = append(aps, id)
		}
	}
	if (len(mounts) > 0 || len(aps) > 0) && !slrBool(c.in, "forceDelete") {
		return nil, s3fConflict("FileSystem", f.id, "file system %s still has %d mount targets and %d access points; delete them or set forceDelete", f.id, len(mounts), len(aps))
	}
	for _, id := range mounts {
		delete(st.mountTargets, id)
	}
	for _, id := range aps {
		delete(st.accessPoints, id)
	}
	delete(st.fileSystems, f.id)
	return map[string]any{}, nil
}

// --- policy ---

func (s *Server) s3fPutPolicy(c slrCall) (map[string]any, *slrErr) {
	policy := slrStr(c.in, "policy")
	if len(policy) > s3fMaxPolicy {
		return nil, s3fInvalid("policy must be at most %d bytes", s3fMaxPolicy)
	}
	var doc map[string]any
	if json.Unmarshal([]byte(policy), &doc) != nil || doc["Statement"] == nil {
		return nil, s3fInvalid("policy must be a JSON policy document with a Statement")
	}
	st := s.s3Files
	st.mu.Lock()
	defer st.mu.Unlock()
	f, err := st.fs(slrStr(c.in, "fileSystemId"))
	if err != nil {
		return nil, err
	}
	f.policy = policy
	return map[string]any{}, nil
}

func (s *Server) s3fGetPolicy(c slrCall) (map[string]any, *slrErr) {
	st := s.s3Files
	st.mu.Lock()
	defer st.mu.Unlock()
	f, err := st.fs(slrStr(c.in, "fileSystemId"))
	if err != nil {
		return nil, err
	}
	if f.policy == "" {
		return nil, s3fNotFound("Policy for file system", f.id)
	}
	return map[string]any{"fileSystemId": f.id, "policy": f.policy}, nil
}

func (s *Server) s3fDeletePolicy(c slrCall) (map[string]any, *slrErr) {
	st := s.s3Files
	st.mu.Lock()
	defer st.mu.Unlock()
	f, err := st.fs(slrStr(c.in, "fileSystemId"))
	if err != nil {
		return nil, err
	}
	f.policy = ""
	return map[string]any{}, nil
}

// --- synchronization configuration ---

func (s *Server) s3fGetSync(c slrCall) (map[string]any, *slrErr) {
	st := s.s3Files
	st.mu.Lock()
	defer st.mu.Unlock()
	f, err := st.fs(slrStr(c.in, "fileSystemId"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"latestVersionNumber": f.syncVersion, "importDataRules": slrClone(f.importRules), "expirationDataRules": slrClone(f.expirationRules)}, nil
}

// s3fPutSync replaces the rules; latestVersionNumber, when given, must be the
// current version (optimistic concurrency).
func (s *Server) s3fPutSync(c slrCall) (map[string]any, *slrErr) {
	rules := slrList(c.in, "importDataRules")
	seen := map[string]bool{}
	for _, raw := range rules {
		rule, _ := raw.(map[string]any)
		prefix := slrStr(rule, "prefix")
		if seen[prefix] {
			return nil, s3fInvalid("importDataRules has more than one rule for prefix %q", prefix)
		}
		seen[prefix] = true
	}
	st := s.s3Files
	st.mu.Lock()
	defer st.mu.Unlock()
	f, err := st.fs(slrStr(c.in, "fileSystemId"))
	if err != nil {
		return nil, err
	}
	if v, ok := slrInt(c.in, "latestVersionNumber"); ok && v != int64(f.syncVersion) {
		return nil, s3fConflict("SynchronizationConfiguration", f.id, "latestVersionNumber %d is not the current version %d", v, f.syncVersion)
	}
	f.importRules, _ = slrClone(rules).([]any)
	f.expirationRules, _ = slrClone(slrList(c.in, "expirationDataRules")).([]any)
	f.syncVersion++
	return map[string]any{}, nil
}

// --- tags (file systems and access points) ---

// tagTarget returns the tag list holder for a file system or access point ID or ARN.
func (st *s3fStore) tagTarget(id string) (*[]s3fTag, *slrErr) {
	if strings.Contains(id, "fsap-") {
		ap, err := st.accessPoint(id)
		if err != nil {
			return nil, err
		}
		return &ap.tags, nil
	}
	f, err := st.fs(id)
	if err != nil {
		return nil, err
	}
	return &f.tags, nil
}

func (s *Server) s3fTagResource(c slrCall) (map[string]any, *slrErr) {
	add, err := s3fParseTags(slrList(c.in, "tags"))
	if err != nil {
		return nil, err
	}
	st := s.s3Files
	st.mu.Lock()
	defer st.mu.Unlock()
	tags, err := st.tagTarget(slrStr(c.in, "resourceId"))
	if err != nil {
		return nil, err
	}
	merged, err := s3fMergeTags(*tags, add)
	if err != nil {
		return nil, err
	}
	*tags = merged
	return map[string]any{}, nil
}

func (s *Server) s3fUntagResource(c slrCall) (map[string]any, *slrErr) {
	st := s.s3Files
	st.mu.Lock()
	defer st.mu.Unlock()
	tags, err := st.tagTarget(slrStr(c.in, "resourceId"))
	if err != nil {
		return nil, err
	}
	drop := slrStrings(slrList(c.in, "tagKeys"))
	kept := make([]s3fTag, 0, len(*tags))
	for _, t := range *tags {
		if !containsString(drop, t.key) {
			kept = append(kept, t)
		}
	}
	*tags = kept
	return map[string]any{}, nil
}

func (s *Server) s3fListTags(c slrCall) (map[string]any, *slrErr) {
	st := s.s3Files
	st.mu.Lock()
	defer st.mu.Unlock()
	tags, err := st.tagTarget(slrStr(c.in, "resourceId"))
	if err != nil {
		return nil, err
	}
	limit, _ := slrInt(c.in, "maxResults")
	start, end, next, err := slrPage(len(*tags), slrStr(c.in, "nextToken"), int(limit), 50)
	if err != nil {
		return nil, err
	}
	return map[string]any{"tags": s3fTagList((*tags)[start:end]), "nextToken": next}, nil
}
