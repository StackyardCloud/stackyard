package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// Lambda MicroVMs: images built from a code artifact (an image in Stackyard
// ECR or an object in Stackyard S3) on a managed or custom base image, and
// microVMs run from an image version. Image versions build for the store
// delay (IN_PROGRESS, one build per CPU architecture) and then succeed;
// microVMs go PENDING -> RUNNING, can be suspended and resumed, follow their
// idle policy and maximum duration, and end TERMINATED. Auth and shell
// tokens are random, expire within an hour and are returned only by the two
// token operations; they are never stored.

const (
	lmvmMaxImages        = 100
	lmvmMaxVersions      = 50
	lmvmMaxLiveMicrovms  = 50
	lmvmMaxStoredVMs     = 200
	lmvmMaxTokenMinutes  = 60
	lmvmMaxPortSpecs     = 10
	lmvmMaxEnvVars       = 100
	lmvmMaxMemoryMiB     = 32768
	lmvmDefaultDuration  = 28800
	lmvmManagedAccount   = "aws"
	lmvmManagedCreatedAt = 1767225600 // 2026-01-01T00:00:00Z
)

func lmvmValidation(format string, args ...any) *lcoreErr {
	return &lcoreErr{status: http.StatusBadRequest, code: "ValidationException", msg: fmt.Sprintf(format, args...)}
}

func lmvmNotFound(resType, id string) *lcoreErr {
	return &lcoreErr{status: http.StatusNotFound, code: "ResourceNotFoundException", msg: fmt.Sprintf("%s %s not found", resType, id), resID: id, resType: resType}
}

func lmvmConflict(resType, id, format string, args ...any) *lcoreErr {
	return &lcoreErr{status: http.StatusConflict, code: "ConflictException", msg: fmt.Sprintf(format, args...), resID: id, resType: resType}
}

func lmvmQuota(resType, format string, args ...any) *lcoreErr {
	return &lcoreErr{status: http.StatusPaymentRequired, code: "ServiceQuotaExceededException", msg: fmt.Sprintf(format, args...), resType: resType}
}

func respondLmvmError(w http.ResponseWriter, e *lcoreErr) {
	payload := map[string]string{"message": e.msg}
	if e.resType != "" {
		payload["resourceType"] = e.resType
	}
	if e.resID != "" {
		payload["resourceId"] = e.resID
	}
	body, _ := json.Marshal(payload)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-ErrorType", e.code)
	w.WriteHeader(e.status)
	_, _ = w.Write(body)
}

var lmvmService = &lcoreAPI{
	ops:   lmvmOperations,
	model: awsmodels.LambdaMicrovmsModel,
	handlers: map[string]lcoreHandler{
		"CreateMicrovmAuthToken":          (*Server).lmvmCreateAuthToken,
		"CreateMicrovmImage":              (*Server).lmvmCreateImage,
		"CreateMicrovmShellAuthToken":     (*Server).lmvmCreateShellToken,
		"DeleteMicrovmImage":              (*Server).lmvmDeleteImage,
		"DeleteMicrovmImageVersion":       (*Server).lmvmDeleteImageVersion,
		"GetMicrovm":                      (*Server).lmvmGetMicrovm,
		"GetMicrovmImage":                 (*Server).lmvmGetImage,
		"GetMicrovmImageBuild":            (*Server).lmvmGetBuild,
		"GetMicrovmImageVersion":          (*Server).lmvmGetImageVersion,
		"ListManagedMicrovmImageVersions": (*Server).lmvmListManagedVersions,
		"ListManagedMicrovmImages":        (*Server).lmvmListManagedImages,
		"ListMicrovmImageBuilds":          (*Server).lmvmListBuilds,
		"ListMicrovmImageVersions":        (*Server).lmvmListImageVersions,
		"ListMicrovmImages":               (*Server).lmvmListImages,
		"ListMicrovms":                    (*Server).lmvmListMicrovms,
		"ListTags":                        (*Server).lmvmListTags,
		"ResumeMicrovm":                   (*Server).lmvmResume,
		"RunMicrovm":                      (*Server).lmvmRun,
		"SuspendMicrovm":                  (*Server).lmvmSuspend,
		"TagResource":                     (*Server).lmvmTagResource,
		"TerminateMicrovm":                (*Server).lmvmTerminate,
		"UntagResource":                   (*Server).lmvmUntagResource,
		"UpdateMicrovmImage":              (*Server).lmvmUpdateImage,
		"UpdateMicrovmImageVersion":       (*Server).lmvmUpdateImageVersion,
	},
	invalid: lmvmValidation,
	fail:    respondLmvmError,
}

// lmvmTaggedType returns the resource type of a /2017-03-31/tags/{arn}
// path ("microvm-image" or "network-connector"), or "" for any other path.
// Every other tag ARN (functions, layers, ...) stays with Lambda.
func lmvmTaggedType(path string) string {
	rest, ok := strings.CutPrefix(path, "/2017-03-31/tags/")
	if !ok || strings.Contains(rest, "/") {
		return ""
	}
	parts := strings.Split(lcoreUnescape(rest), ":")
	if len(parts) < 7 || parts[0] != "arn" || parts[2] != "lambda" {
		return ""
	}
	if parts[5] == "microvm-image" || parts[5] == "network-connector" {
		return parts[5]
	}
	return ""
}

func (s *Server) handleLambdaMicrovmsRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	if !lcoreSignedForLambda(r) {
		return false
	}
	path := rawRequestPath(r)
	if !lcoreHasPrefix(path, "/2025-09-09/microvms", "/2025-09-09/microvm-images", "/2025-09-09/managed-microvm-images") && lmvmTaggedType(path) == "" {
		return false
	}
	return s.lcoreServe(w, r, lmvmService)
}

type lmvmBuild struct{ id, arch, chipset, generation string }

type lmvmImageVersion struct {
	version                 string
	cfg                     map[string]any // conformed image configuration; never mutated
	status                  string
	created, updated, ready time.Time
	deleting                time.Time
	builds                  []lmvmBuild
}

type lmvmImage struct {
	name                     string
	tags                     map[string]string
	created, updated         time.Time
	deleting                 time.Time
	versions                 []*lmvmImageVersion // oldest first
	next                     int
	createToken, updateToken string
}

type lmvmStore struct {
	mu       sync.Mutex
	delay    time.Duration
	images   map[string]*lmvmImage
	microvms map[string]*lmvmMicrovm
	order    []string // microVM IDs, oldest first
}

func newLmvmStore() *lmvmStore {
	return &lmvmStore{delay: lcoreDefaultDelay, images: map[string]*lmvmImage{}, microvms: map[string]*lmvmMicrovm{}}
}

func lmvmImageArn(name string) string {
	return fmt.Sprintf("arn:aws:lambda:%s:%s:microvm-image:%s", lcoreRegion, lcoreAccount, name)
}

// lmvmManaged is the built-in catalog of managed base images.
var lmvmManaged = []struct {
	name     string
	versions [][2]string // version, status
}{
	{"amazonlinux-2023", [][2]string{{"1.0", "DEPRECATED"}, {"2.0", "AVAILABLE"}}},
	{"ubuntu-24-04", [][2]string{{"1.0", "AVAILABLE"}}},
}

func lmvmManagedArn(name string) string {
	return fmt.Sprintf("arn:aws:lambda:%s:%s:microvm-image:%s", lcoreRegion, lmvmManagedAccount, name)
}

// lmvmManagedVersion resolves a managed image (name or ARN) and version
// ("" for the newest AVAILABLE one). ok is false when the image isn't managed.
func lmvmManagedVersion(ref, version string) (arn, resolved, status string, ok bool) {
	for _, m := range lmvmManaged {
		if ref != m.name && ref != lmvmManagedArn(m.name) {
			continue
		}
		for _, v := range m.versions {
			if v[0] == version || (version == "" && v[1] == "AVAILABLE") {
				resolved, status = v[0], v[1]
			}
		}
		return lmvmManagedArn(m.name), resolved, status, true
	}
	return "", "", "", false
}

func (st *lmvmStore) settleLocked(now time.Time) {
	for name, img := range st.images {
		if !img.deleting.IsZero() && now.Sub(img.deleting) >= st.delay {
			delete(st.images, name)
			continue
		}
		kept := img.versions[:0:0]
		for _, v := range img.versions {
			if v.deleting.IsZero() || now.Sub(v.deleting) < st.delay {
				kept = append(kept, v)
			}
		}
		img.versions = kept
	}
	st.settleMicrovmsLocked(now)
}

func (v *lmvmImageVersion) state(now time.Time) string {
	switch {
	case !v.deleting.IsZero():
		return "DELETING"
	case now.Before(v.ready):
		return "IN_PROGRESS"
	}
	return "SUCCESSFUL"
}

func (img *lmvmImage) state(now time.Time) string {
	if !img.deleting.IsZero() {
		return "DELETING"
	}
	if len(img.versions) == 0 {
		return "CREATED"
	}
	building := img.versions[len(img.versions)-1].state(now) == "IN_PROGRESS"
	switch {
	case img.next == 1 && building:
		return "CREATING"
	case building:
		return "UPDATING"
	case img.next > 1:
		return "UPDATED"
	}
	return "CREATED"
}

// latestActive is the newest built, ACTIVE version, or nil.
func (img *lmvmImage) latestActive(now time.Time) *lmvmImageVersion {
	for i := len(img.versions) - 1; i >= 0; i-- {
		if v := img.versions[i]; v.status == "ACTIVE" && v.state(now) == "SUCCESSFUL" {
			return v
		}
	}
	return nil
}

func (img *lmvmImage) version(v string) *lmvmImageVersion {
	for _, iv := range img.versions {
		if iv.version == v {
			return iv
		}
	}
	return nil
}

func (img *lmvmImage) summary(now time.Time) map[string]any {
	out := map[string]any{"imageArn": lmvmImageArn(img.name), "name": img.name, "state": img.state(now), "createdAt": c9Epoch(img.created)}
	if v := img.latestActive(now); v != nil {
		out["latestActiveImageVersion"] = v.version
	}
	return out
}

func (img *lmvmImage) versionOut(v *lmvmImageVersion, now time.Time) map[string]any {
	out := map[string]any{}
	for k, val := range v.cfg {
		out[k] = val
	}
	state := v.state(now)
	out["imageArn"], out["imageVersion"], out["state"], out["status"] = lmvmImageArn(img.name), v.version, state, v.status
	out["createdAt"], out["updatedAt"] = c9Epoch(v.created), c9Epoch(v.updated)
	out["tags"] = lcoreTagsOut(img.tags)
	if state == "IN_PROGRESS" {
		out["stateReason"] = "The image version is being built."
	}
	return out
}

func (st *lmvmStore) imageLocked(ref string) (*lmvmImage, *lcoreErr) {
	name := ref
	if strings.HasPrefix(ref, "arn:") {
		tail, ok := strings.CutPrefix(ref, "arn:aws:lambda:"+lcoreRegion+":"+lcoreAccount+":microvm-image:")
		if !ok {
			return nil, lmvmNotFound("MicrovmImage", ref)
		}
		name = tail
	}
	if img := st.images[name]; img != nil {
		return img, nil
	}
	return nil, lmvmNotFound("MicrovmImage", ref)
}

func (st *lmvmStore) liveImageLocked(ref string) (*lmvmImage, *lcoreErr) {
	img, e := st.imageLocked(ref)
	if e == nil && !img.deleting.IsZero() {
		return nil, lmvmConflict("MicrovmImage", img.name, "image %s is being deleted", img.name)
	}
	return img, e
}

var lmvmImageConfigKeys = []string{
	"baseImageArn", "baseImageVersion", "buildRoleArn", "description", "codeArtifact", "logging", "egressNetworkConnectors",
	"cpuConfigurations", "resources", "additionalOsCapabilities", "hooks", "environmentVariables", "kmsKeyIdentifier",
}

// lmvmCheckImageConfig checks an image configuration against ECR or S3, the
// base image catalog and Lambda Core. It runs before the MicroVMs lock is
// taken (base images that are custom images are rechecked under it).
func (s *Server) lmvmCheckImageConfig(in map[string]any) (map[string]any, []lmvmBuild, *lcoreErr) {
	cfg := map[string]any{}
	for _, k := range lmvmImageConfigKeys {
		if v, ok := in[k]; ok {
			cfg[k] = v
		}
	}
	uri := lcoreStr(lcoreObj(in, "codeArtifact"), "uri")
	if bucketKey, ok := strings.CutPrefix(uri, "s3://"); ok {
		bucket, key, _ := strings.Cut(bucketKey, "/")
		if _, err := s.s3.GetObject(bucket, key); err != nil {
			return nil, nil, lmvmValidation("codeArtifact.uri %s is not readable: %v", uri, err)
		}
	} else if _, e := s.lcoreResolveImage(uri, lmvmValidation); e != nil {
		return nil, nil, e
	}
	if _, version, status, managed := lmvmManagedVersion(lcoreStr(in, "baseImageArn"), lcoreStr(in, "baseImageVersion")); managed {
		if version == "" {
			return nil, nil, lmvmNotFound("MicrovmImageVersion", lcoreStr(in, "baseImageVersion"))
		}
		if status == "RECALLED" {
			return nil, nil, lmvmValidation("base image version %s has been recalled", version)
		}
		cfg["baseImageVersion"] = version
	}
	for _, ref := range lcoreStrings(lcoreList(in, "egressNetworkConnectors")) {
		if _, e := s.lcore.usable(ref, "MicroVm"); e != nil {
			return nil, nil, lmvmFrom(e)
		}
	}
	if env := lcoreObj(in, "environmentVariables"); len(env) > lmvmMaxEnvVars {
		return nil, nil, lmvmValidation("at most %d environment variables are allowed", lmvmMaxEnvVars)
	}
	for _, r := range lcoreList(in, "resources") {
		m, _ := r.(map[string]any)
		mem, _ := lcoreInt(m, "minimumMemoryInMiB")
		if mem < 128 || mem > lmvmMaxMemoryMiB {
			return nil, nil, lmvmValidation("minimumMemoryInMiB must be between 128 and %d", lmvmMaxMemoryMiB)
		}
	}
	cpus := lcoreList(in, "cpuConfigurations")
	if len(cpus) == 0 {
		cpus = []any{map[string]any{"architecture": "X86_64"}}
		cfg["cpuConfigurations"] = cpus
	}
	var builds []lmvmBuild
	for _, c := range cpus {
		m, _ := c.(map[string]any)
		arch := lcoreStr(m, "architecture")
		for _, b := range builds {
			if b.arch == arch {
				return nil, nil, lmvmValidation("architecture %s is listed twice in cpuConfigurations", arch)
			}
		}
		b := lmvmBuild{id: "build-" + randomHex(8), arch: arch, chipset: "INTEL", generation: "sapphire-rapids"}
		if arch == "ARM_64" {
			b.chipset, b.generation = "GRAVITON", "graviton4"
		}
		builds = append(builds, b)
	}
	return cfg, builds, nil
}

// lmvmFrom maps a Lambda Core error (a connector lookup) onto MicroVMs codes.
func lmvmFrom(e *lcoreErr) *lcoreErr {
	switch e.code {
	case "ResourceNotFoundException":
		return &lcoreErr{status: e.status, code: e.code, msg: e.msg, resType: "NetworkConnector"}
	case "ResourceConflictException":
		return &lcoreErr{status: http.StatusConflict, code: "ConflictException", msg: e.msg, resType: "NetworkConnector"}
	}
	return lmvmValidation("%s", e.msg)
}

// checkCustomBaseLocked checks a base image that is one of this account's images.
func (st *lmvmStore) checkCustomBaseLocked(cfg map[string]any, now time.Time) *lcoreErr {
	ref := lcoreStr(cfg, "baseImageArn")
	if _, _, _, managed := lmvmManagedVersion(ref, ""); managed {
		return nil
	}
	base, e := st.liveImageLocked(ref)
	if e != nil {
		return e
	}
	if want := lcoreStr(cfg, "baseImageVersion"); want != "" {
		if v := base.version(want); v == nil || v.state(now) != "SUCCESSFUL" {
			return lmvmValidation("base image version %s is not built", want)
		}
	} else if base.latestActive(now) == nil {
		return lmvmValidation("base image %s has no active version", base.name)
	}
	return nil
}

func (st *lmvmStore) addVersionLocked(img *lmvmImage, cfg map[string]any, builds []lmvmBuild, now time.Time) (*lmvmImageVersion, *lcoreErr) {
	if len(img.versions) >= lmvmMaxVersions {
		return nil, lmvmQuota("MicrovmImageVersion", "an image may have at most %d versions", lmvmMaxVersions)
	}
	img.next++
	v := &lmvmImageVersion{version: strconv.Itoa(img.next), cfg: cfg, status: "ACTIVE", created: now, updated: now, ready: now.Add(st.delay), builds: builds}
	img.versions = append(img.versions, v)
	img.updated = now
	return v, nil
}

func (img *lmvmImage) writeOut(v *lmvmImageVersion, now time.Time) map[string]any {
	out := img.versionOut(v, now)
	for k, val := range img.summary(now) {
		out[k] = val
	}
	out["tags"], out["updatedAt"] = lcoreTagsOut(img.tags), c9Epoch(img.updated)
	return out
}

func (s *Server) lmvmCreateImage(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lmvm
	tags, ok := lcoreMergeTags(nil, lcoreObj(in, "tags"))
	if !ok {
		return nil, lmvmValidation("at most %d tags are allowed and keys may not start with aws:", lcoreMaxTags)
	}
	cfg, builds, e := s.lmvmCheckImageConfig(in)
	if e != nil {
		return nil, e
	}
	name, token := lcoreStr(in, "name"), lcoreStr(in, "clientToken")
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	if img := st.images[name]; img != nil {
		if token != "" && token == img.createToken && len(img.versions) > 0 {
			return img.writeOut(img.versions[0], now), nil
		}
		return nil, lmvmConflict("MicrovmImage", name, "image %s already exists", name)
	}
	if len(st.images) >= lmvmMaxImages {
		return nil, lmvmQuota("MicrovmImage", "an account may have at most %d images", lmvmMaxImages)
	}
	if e := st.checkCustomBaseLocked(cfg, now); e != nil {
		return nil, e
	}
	img := &lmvmImage{name: name, tags: tags, created: now, updated: now, createToken: token}
	v, _ := st.addVersionLocked(img, cfg, builds, now)
	st.images[name] = img
	return img.writeOut(v, now), nil
}

func (s *Server) lmvmUpdateImage(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lmvm
	cfg, builds, e := s.lmvmCheckImageConfig(in)
	if e != nil {
		return nil, e
	}
	token := lcoreStr(in, "clientToken")
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	img, e := st.liveImageLocked(lcoreStr(in, "imageIdentifier"))
	if e != nil {
		return nil, e
	}
	if token != "" && token == img.updateToken && len(img.versions) > 0 {
		return img.writeOut(img.versions[len(img.versions)-1], now), nil
	}
	if lcoreStr(cfg, "baseImageArn") == lmvmImageArn(img.name) {
		return nil, lmvmValidation("an image can't be its own base image")
	}
	if e := st.checkCustomBaseLocked(cfg, now); e != nil {
		return nil, e
	}
	v, e := st.addVersionLocked(img, cfg, builds, now)
	if e != nil {
		return nil, e
	}
	img.updateToken = token
	return img.writeOut(v, now), nil
}

func (s *Server) lmvmGetImage(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lmvm
	now := time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	img, e := st.imageLocked(lcoreStr(in, "imageIdentifier"))
	if e != nil {
		return nil, e
	}
	out := img.summary(now)
	out["tags"], out["updatedAt"] = lcoreTagsOut(img.tags), c9Epoch(img.updated)
	return out, nil
}

// inUseLocked reports a live microVM running img (version "" for any).
func (st *lmvmStore) inUseLocked(img *lmvmImage, version string) string {
	arn := lmvmImageArn(img.name)
	for _, vm := range st.microvms {
		if vm.imageArn == arn && (version == "" || vm.version == version) && vm.state != "TERMINATED" {
			return vm.id
		}
	}
	return ""
}

func (s *Server) lmvmDeleteImage(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lmvm
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	img, e := st.imageLocked(lcoreStr(in, "imageIdentifier"))
	if e != nil {
		return nil, e
	}
	if id := st.inUseLocked(img, ""); id != "" {
		return nil, lmvmConflict("MicrovmImage", img.name, "microVM %s is running image %s", id, img.name)
	}
	if img.deleting.IsZero() {
		img.deleting = now
	}
	return map[string]any{"imageIdentifier": lcoreStr(in, "imageIdentifier"), "state": "DELETING"}, nil
}

func (st *lmvmStore) imageVersionLocked(in map[string]any) (*lmvmImage, *lmvmImageVersion, *lcoreErr) {
	img, e := st.imageLocked(lcoreStr(in, "imageIdentifier"))
	if e != nil {
		return nil, nil, e
	}
	want := lcoreStr(in, "imageVersion")
	v := img.version(want)
	if v == nil {
		return nil, nil, lmvmNotFound("MicrovmImageVersion", want)
	}
	return img, v, nil
}

func (s *Server) lmvmGetImageVersion(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lmvm
	now := time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	img, v, e := st.imageVersionLocked(in)
	if e != nil {
		return nil, e
	}
	return img.versionOut(v, now), nil
}

func (s *Server) lmvmUpdateImageVersion(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lmvm
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	img, v, e := st.imageVersionLocked(in)
	if e != nil {
		return nil, e
	}
	if !v.deleting.IsZero() {
		return nil, lmvmConflict("MicrovmImageVersion", v.version, "image version %s is being deleted", v.version)
	}
	v.status, v.updated = lcoreStr(in, "status"), now
	return img.versionOut(v, now), nil
}

func (s *Server) lmvmDeleteImageVersion(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lmvm
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	img, v, e := st.imageVersionLocked(in)
	if e != nil {
		return nil, e
	}
	if id := st.inUseLocked(img, v.version); id != "" {
		return nil, lmvmConflict("MicrovmImageVersion", v.version, "microVM %s is running version %s", id, v.version)
	}
	if v.deleting.IsZero() {
		v.deleting = now
	}
	return map[string]any{"imageIdentifier": lcoreStr(in, "imageIdentifier"), "imageVersion": v.version, "state": "DELETING"}, nil
}

func (s *Server) lmvmListImages(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lmvm
	limit, _ := lcoreInt(in, "maxResults")
	filter := lcoreStr(in, "nameFilter")
	now := time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	items := []any{}
	for _, name := range lcoreSortedKeys(st.images) {
		if strings.Contains(name, filter) {
			items = append(items, st.images[name].summary(now))
		}
	}
	return lmvmPage(in, items, limit)
}

func lmvmPage(in map[string]any, items []any, limit int) (map[string]any, *lcoreErr) {
	start, end, next, ok := lcorePage(lcoreStr(in, "nextToken"), len(items), limit, 50)
	if !ok {
		return nil, lmvmValidation("invalid nextToken")
	}
	out := map[string]any{"items": items[start:end]}
	if next != "" {
		out["nextToken"] = next
	}
	return out, nil
}

func (s *Server) lmvmListImageVersions(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lmvm
	limit, _ := lcoreInt(in, "maxResults")
	now := time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	img, e := st.imageLocked(lcoreStr(in, "imageIdentifier"))
	if e != nil {
		return nil, e
	}
	items := []any{}
	for i := len(img.versions) - 1; i >= 0; i-- {
		items = append(items, img.versionOut(img.versions[i], now))
	}
	return lmvmPage(in, items, limit)
}

func (img *lmvmImage) buildOut(v *lmvmImageVersion, b lmvmBuild, now time.Time) map[string]any {
	state := "SUCCESSFUL"
	if v.state(now) == "IN_PROGRESS" {
		state = "IN_PROGRESS"
	}
	out := map[string]any{
		"imageArn": lmvmImageArn(img.name), "imageVersion": v.version, "buildId": b.id, "buildState": state,
		"architecture": b.arch, "chipset": b.chipset, "chipsetGeneration": b.generation, "createdAt": c9Epoch(v.created),
	}
	if state == "SUCCESSFUL" {
		mem := float64(512 << 20)
		for _, r := range lcoreList(v.cfg, "resources") {
			if m, _ := r.(map[string]any); m != nil {
				n, _ := lcoreInt(m, "minimumMemoryInMiB")
				mem = float64(n) * (1 << 20)
			}
		}
		out["snapshotBuild"] = map[string]any{"memorySnapshotSizeInBytes": mem, "codeInstallSizeInBytes": float64(64 << 20), "diskSnapshotSizeInBytes": float64(1 << 30)}
	}
	return out
}

func (s *Server) lmvmGetBuild(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lmvm
	now := time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	img, v, e := st.imageVersionLocked(in)
	if e != nil {
		return nil, e
	}
	id := lcoreStr(in, "buildId")
	for _, b := range v.builds {
		if b.id == id {
			return img.buildOut(v, b, now), nil
		}
	}
	return nil, lmvmNotFound("MicrovmImageBuild", id)
}

func (s *Server) lmvmListBuilds(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lmvm
	limit, _ := lcoreInt(in, "maxResults")
	now := time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	img, v, e := st.imageVersionLocked(in)
	if e != nil {
		return nil, e
	}
	items := []any{}
	for _, b := range v.builds {
		if a := lcoreStr(in, "architecture"); a != "" && a != b.arch {
			continue
		}
		if c := lcoreStr(in, "chipset"); c != "" && c != b.chipset {
			continue
		}
		if g := lcoreStr(in, "chipsetGeneration"); g != "" && g != b.generation {
			continue
		}
		items = append(items, img.buildOut(v, b, now))
	}
	return lmvmPage(in, items, limit)
}

func (s *Server) lmvmListManagedImages(in map[string]any) (map[string]any, *lcoreErr) {
	limit, _ := lcoreInt(in, "maxResults")
	items := []any{}
	for _, m := range lmvmManaged {
		items = append(items, map[string]any{"imageArn": lmvmManagedArn(m.name), "createdAt": float64(lmvmManagedCreatedAt)})
	}
	return lmvmPage(in, items, limit)
}

func (s *Server) lmvmListManagedVersions(in map[string]any) (map[string]any, *lcoreErr) {
	limit, _ := lcoreInt(in, "maxResults")
	ref := lcoreStr(in, "imageIdentifier")
	for _, m := range lmvmManaged {
		if ref != m.name && ref != lmvmManagedArn(m.name) {
			continue
		}
		items := []any{}
		for _, v := range m.versions {
			items = append(items, map[string]any{
				"imageArn": lmvmManagedArn(m.name), "imageVersion": v[0], "status": v[1], "createdAt": float64(lmvmManagedCreatedAt),
				"supportedCpuConfigurations": []any{map[string]any{"architecture": "ARM_64"}, map[string]any{"architecture": "X86_64"}},
			})
		}
		return lmvmPage(in, items, limit)
	}
	return nil, lmvmNotFound("ManagedMicrovmImage", ref)
}
