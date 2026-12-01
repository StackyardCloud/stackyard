package server

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// Assets: versioned sets of files. Every change (content, a file added,
// replaced or removed, new metadata) makes a new version; the newest
// dvoaMaxAssetVersions are kept and older ones are dropped. Files are
// immutable once stored, so versions share them.

const (
	dvoaMaxAssets        = 100 // per agent space
	dvoaMaxAssetVersions = 10
	dvoaMaxAssetFiles    = 100      // per version
	dvoaMaxFileBytes     = 1 << 20  // one file, decoded
	dvoaMaxVersionBytes  = 4 << 20  // all files of one version
	dvoaMaxStoreAssetMB  = 64 << 20 // every retained version of every asset
)

var dvoaAssetTypes = []struct{ typ, desc string }{
	{"runbook", "Step-by-step operational procedures the agent follows during investigations."},
	{"skill", "Reusable instructions and scripts that teach the agent a task."},
	{"knowledge-base", "Reference documents about your systems, architecture and conventions."},
	{"instructions", "Standing guidance applied to every conversation in the agent space."},
}

var dvoaFilePath = regexp.MustCompile(`^[a-zA-Z0-9_./ ()-]{1,512}$`)

type dvoaAssetFile struct {
	path             string
	data             []byte
	text             bool
	meta             any
	version          int
	created, updated time.Time
}

type dvoaAssetVersion struct {
	version          int
	meta             any
	files            map[string]*dvoaAssetFile
	bytes            int
	created, updated time.Time
}

type dvoaAsset struct {
	id, typ, token string
	versions       []*dvoaAssetVersion // oldest first
}

func (a *dvoaAsset) latest() *dvoaAssetVersion { return a.versions[len(a.versions)-1] }

func (a *dvoaAsset) at(in map[string]any) (*dvoaAssetVersion, *dvoaErr) {
	want := dvoaInt(in, "assetVersion", 0)
	if want == 0 {
		return a.latest(), nil
	}
	for _, v := range a.versions {
		if v.version == want {
			return v, nil
		}
	}
	return nil, dvoaNotFound("Version %d of asset %s was not found.", want, a.id)
}

func dvoaCheckPath(p string) *dvoaErr {
	if !dvoaFilePath.MatchString(p) || strings.HasPrefix(p, "/") {
		return dvoaValidation("invalid file path %q", p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return dvoaValidation("invalid file path %q", p)
		}
	}
	return nil
}

// dvoaFileBody decodes an AssetFileBody union (bytes or text).
func dvoaFileBody(body map[string]any) ([]byte, bool, *dvoaErr) {
	if len(body) != 1 {
		return nil, false, dvoaValidation("file content must set exactly one of bytes or text")
	}
	var data []byte
	text := false
	if t, ok := body["text"].(string); ok {
		data, text = []byte(t), true
	} else if b, ok := body["bytes"].(string); ok {
		raw, err := base64.StdEncoding.DecodeString(b)
		if err != nil {
			return nil, false, dvoaValidation("bytes must be base64")
		}
		data = raw
	} else {
		return nil, false, dvoaValidation("file content must set bytes or text")
	}
	if len(data) > dvoaMaxFileBytes {
		return nil, false, dvoaTooLarge("a file can hold at most %d bytes", dvoaMaxFileBytes)
	}
	return data, text, nil
}

// dvoaUnzip reads a zip bundle into files, bounding entries and bytes
// whatever the archive's headers claim.
func dvoaUnzip(b64 string) ([]*dvoaAssetFile, *dvoaErr) {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, dvoaValidation("zipFile must be base64")
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, dvoaValidation("zipFile is not a valid zip archive")
	}
	var files []*dvoaAssetFile
	total := 0
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if len(files) >= dvoaMaxAssetFiles {
			return nil, dvoaTooLarge("an asset can hold at most %d files", dvoaMaxAssetFiles)
		}
		if derr := dvoaCheckPath(f.Name); derr != nil {
			return nil, derr
		}
		rc, err := f.Open()
		if err != nil {
			return nil, dvoaValidation("zip entry %s can't be read", f.Name)
		}
		data, err := io.ReadAll(io.LimitReader(rc, dvoaMaxFileBytes+1))
		_ = rc.Close()
		if err != nil {
			return nil, dvoaValidation("zip entry %s can't be read", f.Name)
		}
		if len(data) > dvoaMaxFileBytes {
			return nil, dvoaTooLarge("a file can hold at most %d bytes", dvoaMaxFileBytes)
		}
		if total += len(data); total > dvoaMaxVersionBytes {
			return nil, dvoaTooLarge("an asset version can hold at most %d bytes", dvoaMaxVersionBytes)
		}
		files = append(files, &dvoaAssetFile{path: f.Name, data: data, text: utf8.Valid(data)})
	}
	return files, nil
}

// dvoaContentFiles turns an AssetContent union into files.
func dvoaContentFiles(in map[string]any) ([]*dvoaAssetFile, *dvoaErr) {
	kind, c, derr := dvoaUnion(in, "content")
	if derr != nil {
		return nil, derr
	}
	switch kind {
	case "file":
		p := dvoaStr(c, "path")
		if derr := dvoaCheckPath(p); derr != nil {
			return nil, derr
		}
		data, text, derr := dvoaFileBody(dvoaObj(c, "body"))
		if derr != nil {
			return nil, derr
		}
		if derr := dvoaDocSize(c["metadata"], "metadata", dvoaMaxDocBytes); derr != nil {
			return nil, derr
		}
		return []*dvoaAssetFile{{path: p, data: data, text: text, meta: c["metadata"]}}, nil
	case "zip":
		return dvoaUnzip(dvoaStr(c, "zipFile"))
	default:
		// ponytail: the source URL is recorded, never fetched.
		return []*dvoaAssetFile{{path: "source.url", data: []byte(dvoaStr(c, "url") + "\n"), text: true}}, nil
	}
}

// storeBytesLocked counts every retained version's bytes across the store.
func (st *dvoaStore) assetBytesLocked() int {
	n := 0
	for _, sp := range st.spaces {
		for _, a := range sp.assets {
			for _, v := range a.versions {
				n += v.bytes
			}
		}
	}
	return n
}

// commitLocked adds next as the asset's newest version after checking the
// version, file and byte bounds, dropping the oldest versions beyond the cap.
func (st *dvoaStore) commitLocked(a *dvoaAsset, next *dvoaAssetVersion) *dvoaErr {
	next.bytes = 0
	for _, f := range next.files {
		next.bytes += len(f.data)
	}
	if len(next.files) > dvoaMaxAssetFiles {
		return dvoaTooLarge("an asset can hold at most %d files", dvoaMaxAssetFiles)
	}
	if next.bytes > dvoaMaxVersionBytes {
		return dvoaTooLarge("an asset version can hold at most %d bytes", dvoaMaxVersionBytes)
	}
	if st.assetBytesLocked()+next.bytes > dvoaMaxStoreAssetMB {
		return dvoaQuota("asset storage is full (%d bytes across retained versions)", dvoaMaxStoreAssetMB)
	}
	a.versions = append(a.versions, next)
	if over := len(a.versions) - dvoaMaxAssetVersions; over > 0 {
		a.versions = append([]*dvoaAssetVersion(nil), a.versions[over:]...)
	}
	return nil
}

// nextVersion starts a new version from the latest, sharing its files.
func (a *dvoaAsset) nextVersion(now time.Time) *dvoaAssetVersion {
	cur := a.latest()
	files := make(map[string]*dvoaAssetFile, len(cur.files))
	for p, f := range cur.files {
		files[p] = f
	}
	return &dvoaAssetVersion{version: cur.version + 1, meta: cur.meta, files: files, created: cur.created, updated: now}
}

func (a *dvoaAsset) json(v *dvoaAssetVersion) map[string]any {
	meta := dvoaClone(v.meta)
	if meta == nil {
		meta = map[string]any{}
	}
	return map[string]any{"assetId": a.id, "assetType": a.typ, "metadata": meta, "version": v.version,
		"createdAt": dvoaEpoch(v.created), "updatedAt": dvoaEpoch(v.updated)}
}

func (f *dvoaAssetFile) summary() map[string]any {
	out := map[string]any{"path": f.path, "version": f.version, "createdAt": dvoaEpoch(f.created), "updatedAt": dvoaEpoch(f.updated)}
	if f.meta != nil {
		out["metadata"] = dvoaClone(f.meta)
	}
	return out
}

func (f *dvoaAssetFile) json() map[string]any {
	out := f.summary()
	if f.text {
		out["content"] = map[string]any{"text": string(f.data)}
	} else {
		out["content"] = map[string]any{"bytes": base64.StdEncoding.EncodeToString(f.data)}
	}
	return out
}

func (st *dvoaStore) assetLocked(in map[string]any) (*dvoaSpace, *dvoaAsset, *dvoaErr) {
	sp, derr := st.spaceLocked(dvoaStr(in, "agentSpaceId"))
	if derr != nil {
		return nil, nil, derr
	}
	a := sp.assets[dvoaStr(in, "assetId")]
	if a == nil {
		return nil, nil, dvoaNotFound("Asset %s was not found.", dvoaStr(in, "assetId"))
	}
	return sp, a, nil
}

func (s *Server) dvoaCreateAsset(in map[string]any) (map[string]any, *dvoaErr) {
	typ := dvoaStr(in, "assetType")
	known := false
	for _, t := range dvoaAssetTypes {
		known = known || t.typ == typ
	}
	if !known {
		return nil, dvoaValidation("unknown assetType %q; see ListAssetTypes", typ)
	}
	if derr := dvoaDocSize(in["metadata"], "metadata", dvoaMaxDocBytes); derr != nil {
		return nil, derr
	}
	files, derr := dvoaContentFiles(in)
	if derr != nil {
		return nil, derr
	}
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, derr := st.spaceLocked(dvoaStr(in, "agentSpaceId"))
	if derr != nil {
		return nil, derr
	}
	token := dvoaStr(in, "clientToken")
	for _, a := range sp.assets {
		if token != "" && a.token == token {
			return map[string]any{"asset": a.json(a.latest())}, nil
		}
	}
	if len(sp.assets) >= dvoaMaxAssets {
		return nil, dvoaQuota("An agent space can hold at most %d assets.", dvoaMaxAssets)
	}
	now := st.nowLocked()
	v := &dvoaAssetVersion{version: 1, meta: in["metadata"], files: map[string]*dvoaAssetFile{}, created: now, updated: now}
	for _, f := range files {
		f.version, f.created, f.updated = 1, now, now
		v.files[f.path] = f
	}
	a := &dvoaAsset{id: "asset-" + dvoaRandHex(10), typ: typ, token: token}
	if derr := st.commitLocked(a, v); derr != nil {
		return nil, derr
	}
	sp.assets[a.id] = a
	return map[string]any{"asset": a.json(v)}, nil
}

func (s *Server) dvoaGetAsset(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	_, a, derr := st.assetLocked(in)
	if derr != nil {
		return nil, derr
	}
	v, derr := a.at(in)
	if derr != nil {
		return nil, derr
	}
	return map[string]any{"asset": a.json(v)}, nil
}

func (s *Server) dvoaListAssets(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, derr := st.spaceLocked(dvoaStr(in, "agentSpaceId"))
	if derr != nil {
		return nil, derr
	}
	after, hasAfter := dvoaTimeIn(in, "updatedAfter")
	before, hasBefore := dvoaTimeIn(in, "updatedBefore")
	var list []*dvoaAsset
	for _, id := range dvoaSortedKeys(sp.assets) {
		a := sp.assets[id]
		up := a.latest().updated.Truncate(time.Second)
		if (dvoaStr(in, "assetType") != "" && a.typ != dvoaStr(in, "assetType")) || (hasAfter && up.Before(after)) || (hasBefore && up.After(before)) {
			continue
		}
		list = append(list, a)
	}
	start, end, next, derr := dvoaPage(len(list), dvoaStr(in, "nextToken"), dvoaInt(in, "maxResults", dvoaPageDefault))
	if derr != nil {
		return nil, derr
	}
	items := []any{}
	for _, a := range list[start:end] {
		items = append(items, a.json(a.latest()))
	}
	return dvoaWithNext(map[string]any{"items": items}, next), nil
}

func (s *Server) dvoaListAssetTypes(in map[string]any) (map[string]any, *dvoaErr) {
	start, end, next, derr := dvoaPage(len(dvoaAssetTypes), dvoaStr(in, "nextToken"), dvoaInt(in, "maxResults", dvoaPageDefault))
	if derr != nil {
		return nil, derr
	}
	items := []any{}
	for _, t := range dvoaAssetTypes[start:end] {
		items = append(items, map[string]any{"assetType": t.typ, "description": t.desc})
	}
	return dvoaWithNext(map[string]any{"items": items}, next), nil
}

func (s *Server) dvoaListAssetVersions(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	_, a, derr := st.assetLocked(in)
	if derr != nil {
		return nil, derr
	}
	start, end, next, derr := dvoaPage(len(a.versions), dvoaStr(in, "nextToken"), dvoaInt(in, "maxResults", dvoaPageDefault))
	if derr != nil {
		return nil, derr
	}
	items := []any{}
	for i := len(a.versions) - 1 - start; i > len(a.versions)-1-end; i-- { // newest first
		v := a.versions[i]
		items = append(items, map[string]any{"version": v.version, "createdAt": dvoaEpoch(v.created), "updatedAt": dvoaEpoch(v.updated)})
	}
	return dvoaWithNext(map[string]any{"items": items}, next), nil
}

func (s *Server) dvoaUpdateAsset(in map[string]any) (map[string]any, *dvoaErr) {
	if in["metadata"] == nil && in["content"] == nil {
		return nil, dvoaValidation("set metadata, content or both")
	}
	if derr := dvoaDocSize(in["metadata"], "metadata", dvoaMaxDocBytes); derr != nil {
		return nil, derr
	}
	var files []*dvoaAssetFile
	if in["content"] != nil {
		var derr *dvoaErr
		if files, derr = dvoaContentFiles(in); derr != nil {
			return nil, derr
		}
	}
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	_, a, derr := st.assetLocked(in)
	if derr != nil {
		return nil, derr
	}
	now := st.nowLocked()
	v := a.nextVersion(now)
	if in["metadata"] != nil {
		v.meta = in["metadata"]
	}
	if files != nil {
		v.files = map[string]*dvoaAssetFile{}
		for _, f := range files {
			f.version, f.created, f.updated = v.version, now, now
			v.files[f.path] = f
		}
	}
	if derr := st.commitLocked(a, v); derr != nil {
		return nil, derr
	}
	return map[string]any{"asset": a.json(v)}, nil
}

func (s *Server) dvoaDeleteAsset(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	sp, a, derr := st.assetLocked(in)
	if derr != nil {
		return nil, derr
	}
	delete(sp.assets, a.id)
	return map[string]any{}, nil
}

// Asset files.

func (s *Server) dvoaWriteAssetFile(in map[string]any, create bool) (map[string]any, *dvoaErr) {
	p := dvoaStr(in, "path")
	if derr := dvoaCheckPath(p); derr != nil {
		return nil, derr
	}
	if derr := dvoaDocSize(in["metadata"], "metadata", dvoaMaxDocBytes); derr != nil {
		return nil, derr
	}
	var data []byte
	text, hasBody := false, in["content"] != nil
	if hasBody {
		var derr *dvoaErr
		if data, text, derr = dvoaFileBody(dvoaObj(in, "content")); derr != nil {
			return nil, derr
		}
	} else if in["metadata"] == nil {
		return nil, dvoaValidation("set content, metadata or both")
	}
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	_, a, derr := st.assetLocked(in)
	if derr != nil {
		return nil, derr
	}
	old := a.latest().files[p]
	if create && old != nil {
		return nil, dvoaConflict("File %s already exists in asset %s.", p, a.id)
	}
	if !create && old == nil {
		return nil, dvoaNotFound("File %s was not found in asset %s.", p, a.id)
	}
	now := st.nowLocked()
	v := a.nextVersion(now)
	f := &dvoaAssetFile{path: p, data: data, text: text, meta: in["metadata"], version: v.version, created: now, updated: now}
	if old != nil {
		f.created = old.created
		if !hasBody {
			f.data, f.text = old.data, old.text
		}
		if in["metadata"] == nil {
			f.meta = old.meta
		}
	}
	v.files[p] = f
	if derr := st.commitLocked(a, v); derr != nil {
		return nil, derr
	}
	return map[string]any{"file": f.json()}, nil
}

func (s *Server) dvoaCreateAssetFile(in map[string]any) (map[string]any, *dvoaErr) {
	if in["content"] == nil {
		return nil, dvoaValidation("missing required member content")
	}
	return s.dvoaWriteAssetFile(in, true)
}

func (s *Server) dvoaUpdateAssetFile(in map[string]any) (map[string]any, *dvoaErr) {
	return s.dvoaWriteAssetFile(in, false)
}

func (s *Server) dvoaDeleteAssetFile(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	_, a, derr := st.assetLocked(in)
	if derr != nil {
		return nil, derr
	}
	p := dvoaStr(in, "path")
	if a.latest().files[p] == nil {
		return nil, dvoaNotFound("File %s was not found in asset %s.", p, a.id)
	}
	v := a.nextVersion(st.nowLocked())
	delete(v.files, p)
	if derr := st.commitLocked(a, v); derr != nil {
		return nil, derr
	}
	return map[string]any{}, nil
}

func (s *Server) dvoaGetAssetFile(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	_, a, derr := st.assetLocked(in)
	if derr != nil {
		return nil, derr
	}
	v, derr := a.at(in)
	if derr != nil {
		return nil, derr
	}
	f := v.files[dvoaStr(in, "path")]
	if f == nil {
		return nil, dvoaNotFound("File %s was not found in version %d of asset %s.", dvoaStr(in, "path"), v.version, a.id)
	}
	return map[string]any{"file": f.json()}, nil
}

func (s *Server) dvoaListAssetFiles(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	defer st.mu.Unlock()
	_, a, derr := st.assetLocked(in)
	if derr != nil {
		return nil, derr
	}
	v, derr := a.at(in)
	if derr != nil {
		return nil, derr
	}
	paths := dvoaSortedKeys(v.files)
	start, end, next, derr := dvoaPage(len(paths), dvoaStr(in, "nextToken"), dvoaInt(in, "maxResults", dvoaPageDefault))
	if derr != nil {
		return nil, derr
	}
	items := []any{}
	for _, p := range paths[start:end] {
		items = append(items, v.files[p].summary())
	}
	return dvoaWithNext(map[string]any{"items": items}, next), nil
}

// GetAssetContent zips one version's files. The files are immutable, so the
// zip is built from a snapshot after the lock is released.
func (s *Server) dvoaGetAssetContent(in map[string]any) (map[string]any, *dvoaErr) {
	st := s.devOpsAgent
	st.mu.Lock()
	_, a, derr := st.assetLocked(in)
	if derr != nil {
		st.mu.Unlock()
		return nil, derr
	}
	v, derr := a.at(in)
	if derr != nil {
		st.mu.Unlock()
		return nil, derr
	}
	files := make([]*dvoaAssetFile, 0, len(v.files))
	for _, f := range v.files {
		files = append(files, f)
	}
	version := v.version
	st.mu.Unlock()

	sort.Slice(files, func(i, j int) bool { return files[i].path < files[j].path })
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range files {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: f.path, Method: zip.Deflate, Modified: f.updated})
		if err != nil {
			return nil, &dvoaErr{status: 500, code: "InternalServerException", msg: "could not build the asset bundle"}
		}
		_, _ = w.Write(f.data)
	}
	if err := zw.Close(); err != nil {
		return nil, &dvoaErr{status: 500, code: "InternalServerException", msg: "could not build the asset bundle"}
	}
	return map[string]any{"content": map[string]any{"zipFile": base64.StdEncoding.EncodeToString(buf.Bytes())}, "version": version}, nil
}
