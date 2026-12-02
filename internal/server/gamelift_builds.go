package server

import (
	"encoding/base64"
	"time"
)

// GameLift builds and scripts. A build either names an S3 object the caller
// owns (read through authorizeServiceS3* as gamelift.amazonaws.com) or is
// uploaded to a GameLift-managed location with short-lived credentials that
// only CreateBuild and RequestUploadCredentials return. An uploaded build
// turns READY once its object appears.

type glftBuild struct {
	id, arn, name, version, os, sdk, status string
	size                                    int64
	created                                 time.Time
	bucket, key, objVersion, roleArn        string
	managed                                 bool
	caller                                  s3Caller
}

func (b *glftBuild) payload() map[string]any {
	return glftNonEmpty(map[string]any{
		"BuildId": b.id, "BuildArn": b.arn, "Name": b.name, "Version": b.version, "Status": b.status,
		"SizeOnDisk": float64(b.size), "OperatingSystem": b.os, "CreationTime": glftEpoch(b.created), "ServerSdkVersion": b.sdk,
	})
}

func (b *glftBuild) location() map[string]any {
	return glftNonEmpty(map[string]any{"Bucket": b.bucket, "Key": b.key, "RoleArn": b.roleArn, "ObjectVersion": b.objVersion})
}

// glftNonEmpty drops unset string members.
func glftNonEmpty(m map[string]any) map[string]any {
	for k, v := range m {
		if v == "" {
			delete(m, k)
		}
	}
	return m
}

type glftScript struct {
	id, arn, name, version, node string
	size                         int64
	created                      time.Time
	storage                      map[string]any
}

func (sc *glftScript) payload() map[string]any {
	out := map[string]any{
		"ScriptId": sc.id, "ScriptArn": sc.arn, "SizeOnDisk": float64(sc.size), "CreationTime": glftEpoch(sc.created),
		"NodeJsVersion": sc.node,
	}
	if sc.name != "" {
		out["Name"] = sc.name
	}
	if sc.version != "" {
		out["Version"] = sc.version
	}
	if sc.storage != nil {
		out["StorageLocation"] = sc.storage
	}
	return out
}

// glftUploadCredentials are fresh, random and short-lived; they are never stored.
func glftUploadCredentials() map[string]any {
	return map[string]any{
		"AccessKeyId": "ASIA" + cborRandomID(16), "SecretAccessKey": cborRandomID(40), "SessionToken": "glft-" + cborRandomID(60),
	}
}

// glftReadS3 reads the object a StorageLocation names for caller. A missing
// object and a refused one give the same error.
func (s *Server) glftReadS3(caller s3Caller, loc map[string]any) (int64, *cborErr) {
	bucket, key, version := cborStr(loc, "Bucket"), cborStr(loc, "Key"), cborStr(loc, "ObjectVersion")
	denied := glftBad("unable to access the file at s3://%s/%s", bucket, key)
	if bucket == "" || key == "" {
		return 0, glftBad("StorageLocation needs a Bucket and a Key")
	}
	if !authorizeServiceS3Version(s.s3, caller, glftPrincipal, bucket, key, version, "s3:GetObject") {
		return 0, denied
	}
	obj, err := s.s3.GetObject(bucket, key)
	if version != "" {
		obj, err = s.s3.GetObjectVersion(bucket, key, version)
	}
	if err != nil {
		return 0, denied
	}
	return int64(obj.SizeBytes), nil
}

// glftRefreshUploads marks uploaded builds READY once their object exists.
// S3 is read with the GameLift lock released.
func (s *Server) glftRefreshUploads() {
	st := s.gamelift
	st.mu.Lock()
	var pending []glftBuild
	for _, b := range st.builds {
		if b.managed && b.status == "INITIALIZED" {
			pending = append(pending, *b)
		}
	}
	st.mu.Unlock()
	for _, p := range pending {
		size, err := s.glftReadS3(p.caller, map[string]any{"Bucket": p.bucket, "Key": p.key})
		if err != nil {
			continue
		}
		st.mu.Lock()
		if b := st.builds[p.id]; b != nil && b.status == "INITIALIZED" {
			b.status, b.size = "READY", size
		}
		st.mu.Unlock()
	}
}

// glftWithUploads is glftWith for handlers that read build status.
func glftWithUploads(fn glftFn) cborHandler {
	inner := glftWith(fn)
	return func(s *Server, req cborRequest) (map[string]any, *cborErr) {
		s.glftRefreshUploads()
		return inner(s, req)
	}
}

func (s *Server) glftCreateBuild(req cborRequest) (map[string]any, *cborErr) {
	caller := s3CallerIn(req.in)
	loc := cborObj(req.in, "StorageLocation")
	var size int64
	if loc != nil {
		if cborStr(loc, "RoleArn") == "" {
			return nil, glftBad("StorageLocation.RoleArn is required")
		}
		n, err := s.glftReadS3(caller, loc)
		if err != nil {
			return nil, err
		}
		size = n
	} else if _, err := s.s3.GetBucket(glftUploadBucket); err != nil {
		// The managed upload location lives in Stackyard's S3; a concurrent
		// create of the same bucket is harmless.
		_, _ = s.s3.CreateBucket(glftUploadBucket)
	}
	tags, terr := glftTagsIn(req.in)
	if terr != nil {
		return nil, terr
	}
	st := s.gamelift
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	if len(st.builds) >= glftMaxBuilds {
		return nil, glftLimit("an account can have at most %d builds", glftMaxBuilds)
	}
	id := glftNewID("build")
	b := &glftBuild{
		id: id, arn: glftArn("build", id), name: cborStr(req.in, "Name"), version: cborStr(req.in, "Version"),
		os: cborStr(req.in, "OperatingSystem"), sdk: cborStr(req.in, "ServerSdkVersion"), created: st.now(), caller: caller,
	}
	if b.os == "" {
		b.os = "AMAZON_LINUX_2023"
	}
	if b.sdk == "" {
		b.sdk = "5.2.0"
	}
	out := map[string]any{}
	if loc != nil {
		b.status, b.size = "READY", size
		b.bucket, b.key, b.objVersion, b.roleArn = cborStr(loc, "Bucket"), cborStr(loc, "Key"), cborStr(loc, "ObjectVersion"), cborStr(loc, "RoleArn")
	} else {
		b.status, b.managed = "INITIALIZED", true
		b.bucket, b.key = glftUploadBucket, id+"/build.zip"
		out["UploadCredentials"] = glftUploadCredentials()
	}
	st.builds[id] = b
	st.setTagsLocked(b.arn, tags)
	out["Build"] = b.payload()
	out["StorageLocation"] = b.location()
	return out, nil
}

func (st *glftStore) buildLocked(idOrArn string) (*glftBuild, *cborErr) {
	b := st.builds[glftTail(idOrArn)]
	if b == nil {
		return nil, glftNotFound("build %s was not found", idOrArn)
	}
	return b, nil
}

func glftDescribeBuild(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	b, err := st.buildLocked(cborStr(in, "BuildId"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"Build": b.payload()}, nil
}

func glftUpdateBuild(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	b, err := st.buildLocked(cborStr(in, "BuildId"))
	if err != nil {
		return nil, err
	}
	if v, ok := in["Name"].(string); ok {
		b.name = v
	}
	if v, ok := in["Version"].(string); ok {
		b.version = v
	}
	return map[string]any{"Build": b.payload()}, nil
}

func glftDeleteBuild(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	b, err := st.buildLocked(cborStr(in, "BuildId"))
	if err != nil {
		return nil, err
	}
	delete(st.builds, b.id)
	delete(st.tags, b.arn)
	return map[string]any{}, nil
}

func glftListBuilds(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	status := cborStr(in, "Status")
	items := []any{}
	for _, id := range glftSortedKeys(st.builds) {
		if b := st.builds[id]; status == "" || b.status == status {
			items = append(items, b.payload())
		}
	}
	page, next, err := glftPage(in, items)
	if err != nil {
		return nil, err
	}
	return map[string]any{"Builds": page, "NextToken": next}, nil
}

func glftRequestUploadCredentials(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	b, err := st.buildLocked(cborStr(in, "BuildId"))
	if err != nil {
		return nil, err
	}
	if !b.managed || b.status != "INITIALIZED" {
		return nil, glftBad("build %s is %s and takes no further uploads", b.id, b.status)
	}
	return map[string]any{"UploadCredentials": glftUploadCredentials(), "StorageLocation": b.location()}, nil
}

// glftScriptSource validates a script's StorageLocation or ZipFile and returns
// its size and stored location.
func (s *Server) glftScriptSource(in map[string]any, required bool) (int64, map[string]any, bool, *cborErr) {
	loc, zip := cborObj(in, "StorageLocation"), cborStr(in, "ZipFile")
	switch {
	case loc != nil && zip != "":
		return 0, nil, false, glftBad("give either StorageLocation or ZipFile, not both")
	case loc != nil:
		n, err := s.glftReadS3(s3CallerIn(in), loc)
		if err != nil {
			return 0, nil, false, err
		}
		return n, glftPick(loc, "Bucket", "Key", "RoleArn", "ObjectVersion"), true, nil
	case zip != "":
		raw, err := base64.StdEncoding.DecodeString(zip)
		if err != nil {
			return 0, nil, false, glftBad("ZipFile must be base64")
		}
		return int64(len(raw)), nil, true, nil
	case required:
		return 0, nil, false, glftBad("a script needs a StorageLocation or a ZipFile")
	}
	return 0, nil, false, nil
}

func (s *Server) glftCreateScript(req cborRequest) (map[string]any, *cborErr) {
	size, storage, _, err := s.glftScriptSource(req.in, true)
	if err != nil {
		return nil, err
	}
	tags, err := glftTagsIn(req.in)
	if err != nil {
		return nil, err
	}
	st := s.gamelift
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	if len(st.scripts) >= glftMaxScripts {
		return nil, glftLimit("an account can have at most %d scripts", glftMaxScripts)
	}
	id := glftNewID("script")
	sc := &glftScript{id: id, arn: glftArn("script", id), name: cborStr(req.in, "Name"), version: cborStr(req.in, "Version"),
		node: cborStr(req.in, "NodeJsVersion"), size: size, storage: storage, created: st.now()}
	if sc.node == "" {
		sc.node = "10.x"
	}
	st.scripts[id] = sc
	st.setTagsLocked(sc.arn, tags)
	return map[string]any{"Script": sc.payload()}, nil
}

func (st *glftStore) scriptLocked(idOrArn string) (*glftScript, *cborErr) {
	sc := st.scripts[glftTail(idOrArn)]
	if sc == nil {
		return nil, glftNotFound("script %s was not found", idOrArn)
	}
	return sc, nil
}

func (s *Server) glftUpdateScript(req cborRequest) (map[string]any, *cborErr) {
	size, storage, changed, err := s.glftScriptSource(req.in, false)
	if err != nil {
		return nil, err
	}
	st := s.gamelift
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	sc, err := st.scriptLocked(cborStr(req.in, "ScriptId"))
	if err != nil {
		return nil, err
	}
	if changed {
		sc.size, sc.storage = size, storage
	}
	if v, ok := req.in["Name"].(string); ok {
		sc.name = v
	}
	if v, ok := req.in["Version"].(string); ok {
		sc.version = v
	}
	return map[string]any{"Script": sc.payload()}, nil
}

func glftDescribeScript(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	sc, err := st.scriptLocked(cborStr(in, "ScriptId"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"Script": sc.payload()}, nil
}

func glftDeleteScript(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	sc, err := st.scriptLocked(cborStr(in, "ScriptId"))
	if err != nil {
		return nil, err
	}
	delete(st.scripts, sc.id)
	delete(st.tags, sc.arn)
	return map[string]any{}, nil
}

func glftListScripts(st *glftStore, in map[string]any) (map[string]any, *cborErr) {
	items := []any{}
	for _, id := range glftSortedKeys(st.scripts) {
		items = append(items, st.scripts[id].payload())
	}
	page, next, err := glftPage(in, items)
	if err != nil {
		return nil, err
	}
	return map[string]any{"Scripts": page, "NextToken": next}, nil
}
