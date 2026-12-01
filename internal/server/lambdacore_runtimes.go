package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	ecrsvc "github.com/stackyard/stackyard/internal/services/ecr"
)

// Lambda Core custom runtimes. A runtime holds versions (container images
// resolved through Stackyard ECR to a digest and platforms) and aliases that
// point at a version. Versions and aliases are CREATING for the store delay,
// then ACTIVE. Deletes with an x-amzn-runtime-recovery-window-in-days header
// park the item in PENDING_DELETION until RestoreRuntime or the window ends;
// deletes without one remove it at once.

type lcoreRtVersion struct {
	name, imageURI, resolved, notes string
	platforms                       []any
	archs                           []string
	created, modified, ready        time.Time
	pendingDeletion                 time.Time
}

type lcoreRtAlias struct {
	name, version, desc      string
	lifecycle                any
	created, modified, ready time.Time
	updating                 bool
	pendingDeletion          time.Time
}

type lcoreRuntime struct {
	name, id, desc, license string
	lifecycle               any
	tags                    map[string]string
	created, modified       time.Time
	pendingDeletion         time.Time
	versions                map[string]*lcoreRtVersion
	aliases                 map[string]*lcoreRtAlias
}

func lcoreRuntimeArn(name string) string {
	return fmt.Sprintf("arn:aws:lambda:%s:%s:runtime/%s", lcoreRegion, lcoreAccount, name)
}

func (st *lcoreStore) settleRuntimesLocked(now time.Time) {
	for name, rt := range st.runtimes {
		if !rt.pendingDeletion.IsZero() && !now.Before(rt.pendingDeletion) {
			delete(st.runtimes, name)
			continue
		}
		for vn, v := range rt.versions {
			if !v.pendingDeletion.IsZero() && !now.Before(v.pendingDeletion) {
				delete(rt.versions, vn)
			}
		}
		for an, a := range rt.aliases {
			if !a.pendingDeletion.IsZero() && !now.Before(a.pendingDeletion) {
				delete(rt.aliases, an)
				continue
			}
			if a.updating && !now.Before(a.ready) {
				a.updating = false
			}
		}
	}
}

func (v *lcoreRtVersion) state(now time.Time) string {
	switch {
	case !v.pendingDeletion.IsZero():
		return "PENDING_DELETION"
	case now.Before(v.ready):
		return "CREATING"
	}
	return "ACTIVE"
}

func (a *lcoreRtAlias) state(now time.Time) string {
	switch {
	case !a.pendingDeletion.IsZero():
		return "PENDING_DELETION"
	case now.Before(a.ready) && a.updating:
		return "UPDATING"
	case now.Before(a.ready):
		return "CREATING"
	}
	return "ACTIVE"
}

func (rt *lcoreRuntime) state() string {
	if !rt.pendingDeletion.IsZero() {
		return "PENDING_DELETION"
	}
	return "ACTIVE"
}

// runtimeLocked resolves a runtime name or ARN.
func (st *lcoreStore) runtimeLocked(ref string) (*lcoreRuntime, *lcoreErr) {
	name := lcoreArnTail(ref, "runtime")
	if rt := st.runtimes[name]; rt != nil {
		return rt, nil
	}
	return nil, lcoreNotFound("runtime %s not found", name)
}

// liveRuntimeLocked is runtimeLocked for calls that change the runtime.
func (st *lcoreStore) liveRuntimeLocked(ref string) (*lcoreRuntime, *lcoreErr) {
	rt, e := st.runtimeLocked(ref)
	if e == nil && !rt.pendingDeletion.IsZero() {
		return nil, lcoreConflict("runtime %s is pending deletion", rt.name)
	}
	return rt, e
}

func (rt *lcoreRuntime) out() map[string]any {
	out := map[string]any{
		"Arn": lcoreRuntimeArn(rt.name), "Name": rt.name, "Id": rt.id, "State": rt.state(),
		"Created": lcoreISO(rt.created), "LastModified": lcoreISO(rt.modified),
	}
	if rt.desc != "" {
		out["Description"] = rt.desc
	}
	if rt.license != "" {
		out["LicenseInfo"] = rt.license
	}
	if rt.lifecycle != nil {
		out["ReleaseLifecycle"] = rt.lifecycle
	}
	if !rt.pendingDeletion.IsZero() {
		out["PendingDeletionAt"] = lcoreISO(rt.pendingDeletion)
	}
	return out
}

func lcoreCompat(archs []string) map[string]any {
	return map[string]any{"IntegrationModels": []any{"RuntimeAPI"}, "Architectures": c9AnyStrings(archs), "ManagedInstances": "Supported"}
}

func (rt *lcoreRuntime) versionOut(v *lcoreRtVersion, now time.Time) map[string]any {
	out := map[string]any{
		"Name": v.name, "Arn": lcoreRuntimeArn(rt.name) + "/version/" + v.name, "ResolvedUri": v.resolved,
		"State": v.state(now), "Platforms": v.platforms, "Compatibility": lcoreCompat(v.archs),
		"Created": lcoreISO(v.created), "LastModified": lcoreISO(v.modified),
	}
	if v.notes != "" {
		out["ReleaseNotes"] = v.notes
	}
	if !v.pendingDeletion.IsZero() {
		out["PendingDeletionAt"] = lcoreISO(v.pendingDeletion)
	}
	return out
}

func (rt *lcoreRuntime) aliasOut(a *lcoreRtAlias, now time.Time) map[string]any {
	base := lcoreRuntimeArn(rt.name)
	out := map[string]any{
		"Name": a.name, "Arn": base + "/alias/" + a.name, "RuntimeVersion": a.version,
		"RuntimeVersionArn": base + "/version/" + a.version, "State": a.state(now),
		"Created": lcoreISO(a.created), "LastModified": lcoreISO(a.modified),
	}
	if v := rt.versions[a.version]; v != nil {
		out["Compatibility"] = lcoreCompat(v.archs)
	}
	if a.desc != "" {
		out["Description"] = a.desc
	}
	if a.lifecycle != nil {
		out["ReleaseLifecycle"] = a.lifecycle
	}
	if !a.pendingDeletion.IsZero() {
		out["PendingDeletionAt"] = lcoreISO(a.pendingDeletion)
	}
	return out
}

// lcoreImage is a container image resolved through Stackyard ECR.
type lcoreImage struct {
	resolved  string
	platforms []any
	archs     []string // x86_64 / arm64
}

const lcoreMaxPlatforms = 16

// lcoreResolveImage looks an ECR image URI (repo:tag or repo@digest) up in
// the ECR store. It takes only the ECR lock.
func (s *Server) lcoreResolveImage(uri string, invalid func(string, ...any) *lcoreErr) (lcoreImage, *lcoreErr) {
	registry := fmt.Sprintf("%s.dkr.ecr.%s.amazonaws.com", lcoreAccount, lcoreRegion)
	host, ref, ok := strings.Cut(strings.TrimSpace(uri), "/")
	if !ok || host != registry || ref == "" {
		return lcoreImage{}, invalid("image URI %q must name an Amazon ECR image in %s", uri, registry)
	}
	repo, id := ref, ecrsvc.ImageIdentifier{ImageTag: "latest"}
	if r, digest, found := strings.Cut(ref, "@"); found {
		repo, id = r, ecrsvc.ImageIdentifier{ImageDigest: digest}
	} else if i := strings.LastIndex(ref, ":"); i > 0 {
		repo, id = ref[:i], ecrsvc.ImageIdentifier{ImageTag: ref[i+1:]}
	}
	images, _, err := s.ecr.BatchGetImage(repo, []ecrsvc.ImageIdentifier{id}, nil)
	if err != nil && !errors.Is(err, ecrsvc.ErrRepositoryNotFound) {
		return lcoreImage{}, invalid("image URI %q: %v", uri, err)
	}
	if len(images) == 0 {
		return lcoreImage{}, invalid("image %s was not found in Amazon ECR", uri)
	}
	img := images[0]
	out := lcoreImage{resolved: registry + "/" + repo + "@" + img.ImageID.ImageDigest}
	var manifest struct {
		Manifests []struct {
			Digest   string `json:"digest"`
			Platform struct {
				Architecture string `json:"architecture"`
				OS           string `json:"os"`
			} `json:"platform"`
		} `json:"manifests"`
	}
	_ = json.Unmarshal([]byte(img.ImageManifest), &manifest)
	add := func(arch, os, digest string) {
		if len(out.platforms) >= lcoreMaxPlatforms {
			return
		}
		if os == "" {
			os = "linux"
		}
		out.platforms = append(out.platforms, map[string]any{"Architecture": arch, "Os": os, "Digest": digest})
		name := "x86_64"
		if arch == "arm64" {
			name = "arm64"
		}
		if !containsString(out.archs, name) {
			out.archs = append(out.archs, name)
		}
	}
	for _, m := range manifest.Manifests {
		if m.Platform.Architecture == "amd64" || m.Platform.Architecture == "arm64" {
			add(m.Platform.Architecture, m.Platform.OS, m.Digest)
		}
	}
	if len(out.platforms) == 0 {
		add("amd64", "linux", img.ImageID.ImageDigest)
	}
	return out, nil
}

// lcoreRecovery reads the optional recovery window (days) of a delete.
func lcoreRecovery(in map[string]any, now time.Time) time.Time {
	days, ok := lcoreInt(in, "RecoveryWindowInDays")
	if !ok {
		return time.Time{}
	}
	return now.Add(time.Duration(days) * 24 * time.Hour)
}

func (s *Server) lcoreCreateRuntime(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lcore
	tags, ok := lcoreMergeTags(nil, lcoreObj(in, "Tags"))
	if !ok {
		return nil, lcoreInvalid("at most %d tags are allowed and keys may not start with aws:", lcoreMaxTags)
	}
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	name := lcoreStr(in, "Name")
	if st.runtimes[name] != nil {
		return nil, lcoreConflict("runtime %s already exists", name)
	}
	if len(st.runtimes) >= lcoreMaxRuntimes {
		return nil, lcoreQuota("an account may have at most %d runtimes", lcoreMaxRuntimes)
	}
	rt := &lcoreRuntime{
		name: name, id: randomHex(8), desc: lcoreStr(in, "Description"), license: lcoreStr(in, "LicenseInfo"),
		lifecycle: in["ReleaseLifecycle"], tags: tags, created: now, modified: now,
		versions: map[string]*lcoreRtVersion{}, aliases: map[string]*lcoreRtAlias{},
	}
	st.runtimes[name] = rt
	return rt.out(), nil
}

func (s *Server) lcoreGetRuntime(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lcore
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(time.Now())
	rt, e := st.runtimeLocked(lcoreStr(in, "RuntimeName"))
	if e != nil {
		return nil, e
	}
	return rt.out(), nil
}

func (s *Server) lcoreUpdateRuntime(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lcore
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	rt, e := st.liveRuntimeLocked(lcoreStr(in, "RuntimeName"))
	if e != nil {
		return nil, e
	}
	if v, ok := in["Description"].(string); ok {
		rt.desc = v
	}
	if v, ok := in["LicenseInfo"].(string); ok {
		rt.license = v
	}
	if v, ok := in["ReleaseLifecycle"]; ok {
		rt.lifecycle = v
	}
	rt.modified = now
	return rt.out(), nil
}

func (s *Server) lcoreDeleteRuntime(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lcore
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	rt, e := st.liveRuntimeLocked(lcoreStr(in, "RuntimeName"))
	if e != nil {
		return nil, e
	}
	for _, a := range rt.aliases {
		if a.pendingDeletion.IsZero() {
			return nil, lcoreConflict("runtime %s still has alias %s; delete its aliases first", rt.name, a.name)
		}
	}
	if until := lcoreRecovery(in, now); !until.IsZero() {
		rt.pendingDeletion, rt.modified = until, now
	} else {
		delete(st.runtimes, rt.name)
	}
	return map[string]any{}, nil
}

func (s *Server) lcoreListRuntimes(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lcore
	limit, _ := lcoreInt(in, "MaxResults")
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(time.Now())
	names := lcoreSortedKeys(st.runtimes)
	start, end, next, ok := lcorePage(lcoreStr(in, "NextToken"), len(names), limit, 50)
	if !ok {
		return nil, lcoreInvalid("invalid NextToken")
	}
	items := []any{}
	for _, name := range names[start:end] {
		items = append(items, st.runtimes[name].out())
	}
	out := map[string]any{"Items": items}
	if next != "" {
		out["NextToken"] = next
	}
	return out, nil
}

func (s *Server) lcoreRestoreRuntime(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lcore
	version, alias := lcoreStr(in, "RuntimeVersion"), lcoreStr(in, "RuntimeAlias")
	if version != "" && alias != "" {
		return nil, lcoreInvalid("specify RuntimeVersion or RuntimeAlias, not both")
	}
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	rt, e := st.runtimeLocked(lcoreStr(in, "RuntimeName"))
	if e != nil {
		return nil, e
	}
	out := map[string]any{"RuntimeName": rt.name, "State": "ACTIVE", "LastModified": lcoreISO(now)}
	switch {
	case version != "":
		v := rt.versions[version]
		if v == nil {
			return nil, lcoreNotFound("version %s of runtime %s not found", version, rt.name)
		}
		if v.pendingDeletion.IsZero() {
			return nil, lcoreConflict("version %s is not pending deletion", version)
		}
		v.pendingDeletion, v.modified = time.Time{}, now
		out["RuntimeVersion"], out["Arn"] = version, lcoreRuntimeArn(rt.name)+"/version/"+version
	case alias != "":
		a := rt.aliases[alias]
		if a == nil {
			return nil, lcoreNotFound("alias %s of runtime %s not found", alias, rt.name)
		}
		if a.pendingDeletion.IsZero() {
			return nil, lcoreConflict("alias %s is not pending deletion", alias)
		}
		if v := rt.versions[a.version]; v == nil || !v.pendingDeletion.IsZero() {
			return nil, lcoreConflict("restore version %s before alias %s", a.version, alias)
		}
		a.pendingDeletion, a.modified = time.Time{}, now
		out["RuntimeAlias"], out["Arn"] = alias, lcoreRuntimeArn(rt.name)+"/alias/"+alias
	default:
		if rt.pendingDeletion.IsZero() {
			return nil, lcoreConflict("runtime %s is not pending deletion", rt.name)
		}
		rt.pendingDeletion, rt.modified = time.Time{}, now
		out["Arn"] = lcoreRuntimeArn(rt.name)
	}
	return out, nil
}

func (s *Server) lcoreCreateVersion(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lcore
	// ECR is consulted before this store's lock is taken.
	img, e := s.lcoreResolveImage(lcoreStr(in, "ImageUri"), lcoreInvalid)
	if e != nil {
		return nil, e
	}
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	rt, e := st.liveRuntimeLocked(lcoreStr(in, "RuntimeName"))
	if e != nil {
		return nil, e
	}
	name := lcoreStr(in, "Name")
	if rt.versions[name] != nil {
		return nil, lcoreConflict("version %s of runtime %s already exists", name, rt.name)
	}
	if len(rt.versions) >= lcoreMaxRuntimeChildren {
		return nil, lcoreQuota("a runtime may have at most %d versions", lcoreMaxRuntimeChildren)
	}
	v := &lcoreRtVersion{
		name: name, imageURI: lcoreStr(in, "ImageUri"), resolved: img.resolved, notes: lcoreStr(in, "ReleaseNotes"),
		platforms: img.platforms, archs: img.archs, created: now, modified: now, ready: now.Add(st.delay),
	}
	if dry, _ := in["DryRun"].(bool); !dry {
		rt.versions[name] = v
	}
	return rt.versionOut(v, now), nil
}

func (s *Server) lcoreGetVersion(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lcore
	now := time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	rt, v, e := st.versionLocked(in)
	if e != nil {
		return nil, e
	}
	return rt.versionOut(v, now), nil
}

func (st *lcoreStore) versionLocked(in map[string]any) (*lcoreRuntime, *lcoreRtVersion, *lcoreErr) {
	rt, e := st.runtimeLocked(lcoreStr(in, "RuntimeName"))
	if e != nil {
		return nil, nil, e
	}
	v := rt.versions[lcoreStr(in, "Name")]
	if v == nil {
		return nil, nil, lcoreNotFound("version %s of runtime %s not found", lcoreStr(in, "Name"), rt.name)
	}
	return rt, v, nil
}

func (s *Server) lcoreUpdateVersion(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lcore
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	rt, v, e := st.versionLocked(in)
	if e != nil {
		return nil, e
	}
	if !v.pendingDeletion.IsZero() {
		return nil, lcoreConflict("version %s is pending deletion", v.name)
	}
	v.notes, v.modified = lcoreStr(in, "ReleaseNotes"), now
	return rt.versionOut(v, now), nil
}

func (s *Server) lcoreDeleteVersion(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lcore
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	rt, v, e := st.versionLocked(in)
	if e != nil {
		return nil, e
	}
	if !v.pendingDeletion.IsZero() {
		return nil, lcoreConflict("version %s is already pending deletion", v.name)
	}
	for _, a := range rt.aliases {
		if a.version == v.name && a.pendingDeletion.IsZero() {
			return nil, lcoreConflict("alias %s points at version %s", a.name, v.name)
		}
	}
	if until := lcoreRecovery(in, now); !until.IsZero() {
		v.pendingDeletion, v.modified = until, now
	} else {
		delete(rt.versions, v.name)
	}
	return map[string]any{}, nil
}

func (s *Server) lcoreListVersions(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lcore
	limit, _ := lcoreInt(in, "MaxResults")
	now := time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	rt, e := st.runtimeLocked(lcoreStr(in, "RuntimeName"))
	if e != nil {
		return nil, e
	}
	names := lcoreSortedKeys(rt.versions)
	start, end, next, ok := lcorePage(lcoreStr(in, "NextToken"), len(names), limit, 50)
	if !ok {
		return nil, lcoreInvalid("invalid NextToken")
	}
	items := []any{}
	for _, name := range names[start:end] {
		items = append(items, rt.versionOut(rt.versions[name], now))
	}
	out := map[string]any{"Items": items}
	if next != "" {
		out["NextToken"] = next
	}
	return out, nil
}

// aliasTargetLocked checks that version exists and is not being deleted.
func (rt *lcoreRuntime) aliasTargetLocked(version string) *lcoreErr {
	v := rt.versions[version]
	if v == nil {
		return lcoreNotFound("version %s of runtime %s not found", version, rt.name)
	}
	if !v.pendingDeletion.IsZero() {
		return lcoreConflict("version %s is pending deletion", version)
	}
	return nil
}

func (s *Server) lcoreCreateAlias(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lcore
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	rt, e := st.liveRuntimeLocked(lcoreStr(in, "RuntimeName"))
	if e != nil {
		return nil, e
	}
	name, version := lcoreStr(in, "Name"), lcoreStr(in, "RuntimeVersion")
	if rt.aliases[name] != nil {
		return nil, lcoreConflict("alias %s of runtime %s already exists", name, rt.name)
	}
	if len(rt.aliases) >= lcoreMaxRuntimeChildren {
		return nil, lcoreQuota("a runtime may have at most %d aliases", lcoreMaxRuntimeChildren)
	}
	if e := rt.aliasTargetLocked(version); e != nil {
		return nil, e
	}
	a := &lcoreRtAlias{name: name, version: version, desc: lcoreStr(in, "Description"), lifecycle: in["ReleaseLifecycle"], created: now, modified: now, ready: now.Add(st.delay)}
	rt.aliases[name] = a
	return rt.aliasOut(a, now), nil
}

func (st *lcoreStore) aliasLocked(in map[string]any) (*lcoreRuntime, *lcoreRtAlias, *lcoreErr) {
	rt, e := st.runtimeLocked(lcoreStr(in, "RuntimeName"))
	if e != nil {
		return nil, nil, e
	}
	a := rt.aliases[lcoreStr(in, "Name")]
	if a == nil {
		return nil, nil, lcoreNotFound("alias %s of runtime %s not found", lcoreStr(in, "Name"), rt.name)
	}
	return rt, a, nil
}

func (s *Server) lcoreGetAlias(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lcore
	now := time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	rt, a, e := st.aliasLocked(in)
	if e != nil {
		return nil, e
	}
	return rt.aliasOut(a, now), nil
}

func (s *Server) lcoreUpdateAlias(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lcore
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	rt, a, e := st.aliasLocked(in)
	if e != nil {
		return nil, e
	}
	if !a.pendingDeletion.IsZero() {
		return nil, lcoreConflict("alias %s is pending deletion", a.name)
	}
	version := lcoreStr(in, "RuntimeVersion")
	if e := rt.aliasTargetLocked(version); e != nil {
		return nil, e
	}
	a.version, a.modified = version, now
	if v, ok := in["Description"].(string); ok {
		a.desc = v
	}
	if v, ok := in["ReleaseLifecycle"]; ok {
		a.lifecycle = v
	}
	if !now.Before(a.ready) {
		a.updating, a.ready = true, now.Add(st.delay)
	}
	out := rt.aliasOut(a, now)
	out["RuntimeName"] = rt.name
	return out, nil
}

func (s *Server) lcoreDeleteAlias(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lcore
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	rt, a, e := st.aliasLocked(in)
	if e != nil {
		return nil, e
	}
	if !a.pendingDeletion.IsZero() {
		return nil, lcoreConflict("alias %s is already pending deletion", a.name)
	}
	if until := lcoreRecovery(in, now); !until.IsZero() {
		a.pendingDeletion, a.modified = until, now
	} else {
		delete(rt.aliases, a.name)
	}
	return map[string]any{}, nil
}

func (s *Server) lcoreListAliases(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lcore
	limit, _ := lcoreInt(in, "MaxResults")
	now := time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	rt, e := st.runtimeLocked(lcoreStr(in, "RuntimeName"))
	if e != nil {
		return nil, e
	}
	names := lcoreSortedKeys(rt.aliases)
	start, end, next, ok := lcorePage(lcoreStr(in, "NextToken"), len(names), limit, 50)
	if !ok {
		return nil, lcoreInvalid("invalid NextToken")
	}
	items := []any{}
	for _, name := range names[start:end] {
		items = append(items, rt.aliasOut(rt.aliases[name], now))
	}
	out := map[string]any{"Items": items}
	if next != "" {
		out["NextToken"] = next
	}
	return out, nil
}
