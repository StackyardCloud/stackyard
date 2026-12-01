package server

import (
	"errors"
	"path"
	"sort"
	"strings"
	"time"
)

// Continuum code scans. CreateCodeScan reads the environment's sources with
// the Continuum lock released: objects under each S3 integration's bucket
// and code prefix (Stackyard S3), and the default branch of each repository
// source, which Stackyard resolves to the CodeCommit repository named after
// the repository's last path segment ("owner/app" -> "app"). The files go
// through CodeGuru Security's built-in rules (codegurusecurity_rules.go),
// bounded by cgsMaxScanFiles, cgsMaxFileBytes and cgsMaxScanBytes. The run
// then walks SUBMITTED -> WAITING_FOR_BUILD -> BUILDING -> WAITING_FOR_SCAN
// -> SCANNING -> SUCCEEDED (or FAILED at the stage that broke), one stage per
// store delay, and its findings appear when it succeeds.

const (
	ctmMaxScans        = 50   // runs kept per environment
	ctmMaxListKeys     = 1000 // S3 keys looked at per source
	ctmMaxScanFindings = 200  // findings one run reports
)

var ctmScanStages = []string{"SUBMITTED", "WAITING_FOR_BUILD", "BUILDING", "WAITING_FOR_SCAN", "SCANNING"}

type ctmHit struct {
	rule          int
	path, snippet string
	line          int
}

type ctmScan struct {
	id, origin        string
	created           time.Time
	failStage, failed string // stage and message of a failed run
	hits              []ctmHit
	done              bool // findings materialized
	delay             time.Duration
}

// ctmSourcePlan is one source to read: an S3 bucket and prefix, or a
// CodeCommit repository and branch.
type ctmSourcePlan struct {
	caller                       s3Caller // the S3 integration's creator
	bucket, prefix               string
	repository, ccRepo, ccBranch string
}

type ctmSourceFile struct {
	path    string
	content []byte
}

// stage returns the run's status at now and when it entered that status.
func (sc *ctmScan) stage(now time.Time) (string, time.Time) {
	k := len(ctmScanStages)
	if sc.delay > 0 {
		k = min(int(now.Sub(sc.created)/sc.delay), len(ctmScanStages))
	}
	end := len(ctmScanStages)
	if sc.failStage != "" {
		for i, s := range ctmScanStages {
			if s == sc.failStage {
				end = i + 1
			}
		}
	}
	if k >= end {
		at := sc.created.Add(time.Duration(end) * sc.delay)
		if sc.failStage != "" {
			return "FAILED", at
		}
		return "SUCCEEDED", at
	}
	return ctmScanStages[k], sc.created.Add(time.Duration(k) * sc.delay)
}

func (sc *ctmScan) terminal(now time.Time) bool {
	st, _ := sc.stage(now)
	return st == "SUCCEEDED" || st == "FAILED"
}

func (sc *ctmScan) viewAt(now time.Time) map[string]any {
	status, at := sc.stage(now)
	out := map[string]any{"scanRunId": sc.id, "status": status, "origin": sc.origin, "createdAt": ctmEpoch(sc.created)}
	if status == "SUCCEEDED" || status == "FAILED" {
		out["completedAt"] = ctmEpoch(at)
	}
	if status == "FAILED" {
		out["failureMessage"], out["failureStage"] = sc.failed, sc.failStage
	}
	return out
}

func (sc *ctmScan) view() map[string]any { return sc.viewAt(time.Now().UTC()) }

// advance materializes the findings of runs that finished and moves
// findings and issues through triage (continuum_findings.go).
func (st *ctmStore) advance(e *ctmEnv, now time.Time) {
	for _, sc := range e.scans {
		if sc.done || !sc.terminal(now) {
			continue
		}
		sc.done = true
		if status, at := sc.stage(now); status == "SUCCEEDED" {
			st.addScanFindings(e, sc, at)
		}
	}
	st.triage(e, now)
}

// plan lists the sources of e to read, or explains why it has none usable.
func (st *ctmStore) plan(e *ctmEnv) ([]ctmSourcePlan, *ctmErr) {
	var out []ctmSourcePlan
	for _, raw := range ctmList(e.source, "s3Sources") {
		item, _ := raw.(map[string]any)
		ig := st.integrations[ctmStr(item, "integrationId")]
		if ig == nil {
			continue
		}
		out = append(out, ctmSourcePlan{caller: ig.caller, bucket: ctmStr(ctmObj(ig.details, "s3"), "bucket"), prefix: ctmStr(item, "codePrefix")})
	}
	for _, raw := range ctmList(e.source, "repositorySources") {
		item, _ := raw.(map[string]any)
		repo := ctmStr(item, "repository")
		out = append(out, ctmSourcePlan{repository: repo, ccRepo: path.Base(repo), ccBranch: ctmStr(item, "defaultBranch")})
	}
	if len(out) == 0 {
		return nil, ctmValidation("environment %s has no code sources to scan", e.id)
	}
	return out, nil
}

func (s *Server) ctmCreateCodeScan(in map[string]any) (map[string]any, *ctmErr) {
	st := s.continuum
	id := ctmStr(in, "environmentId")
	key := ctmTokenKey("CreateCodeScan|"+id, in)
	now := time.Now().UTC()

	st.mu.Lock()
	e, err := st.env(id)
	var plan []ctmSourcePlan
	var existing map[string]any
	if err == nil {
		st.advance(e, now)
		if sc := e.scan(st.tokens[key]); key != "" && sc != nil {
			existing = sc.view()
		} else if err = e.checkIdle(now); err == nil {
			plan, err = st.plan(e)
		}
	}
	st.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if existing != nil {
		return map[string]any{"scan": existing}, nil
	}

	// S3 and CodeCommit are read with the Continuum lock released.
	hits, failStage, failMsg := s.ctmCollect(plan)

	st.mu.Lock()
	defer st.mu.Unlock()
	e, err = st.env(id)
	if err != nil {
		return nil, err
	}
	if err := e.checkIdle(time.Now().UTC()); err != nil {
		return nil, err
	}
	sc := &ctmScan{id: ctmNewID(8), origin: "MANUAL", created: time.Now().UTC(), hits: hits, failStage: failStage, failed: failMsg, delay: st.delay}
	e.scans = append(e.scans, sc)
	if len(e.scans) > ctmMaxScans {
		e.scans = e.scans[len(e.scans)-ctmMaxScans:]
	}
	st.remember(key, sc.id)
	st.advance(e, sc.created)
	return map[string]any{"scan": sc.viewAt(sc.created)}, nil
}

// checkIdle refuses a new run while one is still in progress.
func (e *ctmEnv) checkIdle(now time.Time) *ctmErr {
	for _, sc := range e.scans {
		if !sc.terminal(now) {
			return ctmConflict("code-scan", sc.id, "scan %s is still running in environment %s", sc.id, e.id)
		}
	}
	return nil
}

func (e *ctmEnv) scan(id string) *ctmScan {
	for _, sc := range e.scans {
		if sc.id == id {
			return sc
		}
	}
	return nil
}

// ctmCollect reads the planned sources and runs the rules over them. A source
// that can't be read fails the run at BUILDING.
func (s *Server) ctmCollect(plan []ctmSourcePlan) ([]ctmHit, string, string) {
	files, budget := 0, cgsMaxScanBytes
	var matches []cgsMatch
	for _, p := range plan {
		var srcs []ctmSourceFile
		var err error
		if p.bucket != "" {
			srcs, err = s.ctmReadBucket(p.caller, p.bucket, p.prefix, cgsMaxScanFiles-files, budget)
		} else {
			srcs, err = s.codecommit.ctmReadFiles(p.ccRepo, p.ccBranch, cgsMaxScanFiles-files, budget)
		}
		if err != nil {
			return nil, "BUILDING", err.Error()
		}
		for _, f := range srcs {
			files++
			budget -= len(f.content)
			name := f.path
			if p.repository != "" {
				name = p.repository + "/" + f.path
			}
			matches = cgsScanFile(name, strings.ToLower(path.Ext(f.path)), f.content, matches)
		}
	}
	hits := make([]ctmHit, 0, min(len(matches), ctmMaxScanFindings))
	for _, m := range matches {
		if len(hits) >= ctmMaxScanFindings {
			break
		}
		var lines []string
		for _, l := range m.snippet {
			lines = append(lines, l.text)
		}
		hits = append(hits, ctmHit{rule: m.rule, path: m.path, line: m.line, snippet: strings.Join(lines, "\n")})
	}
	return hits, "", ""
}

// ctmReadBucket returns the source files under prefix in a Stackyard S3
// bucket, at most maxFiles of them and budget bytes in all. The listing and
// every object read are authorized for the integration's creator and the
// Continuum service principal; a refusal fails the run instead of skipping
// the file, so a scan never reports clean code it wasn't allowed to read.
func (s *Server) ctmReadBucket(c s3Caller, bucket, prefix string, maxFiles, budget int) ([]ctmSourceFile, error) {
	if !s.authorizeServiceS3As(c, ctmServicePrincipal, bucket, "", "s3:ListBucket") {
		return nil, errors.New("access denied: Continuum may not list s3://" + bucket + "/" + prefix)
	}
	objs, _, _, err := s.s3.ListObjectsPaged(bucket, prefix, "", "", ctmMaxListKeys)
	if err != nil {
		return nil, errors.New("S3 source bucket " + bucket + " can't be read")
	}
	var out []ctmSourceFile
	for _, o := range objs {
		if len(out) >= maxFiles || budget <= 0 {
			break
		}
		if !cgsSourceExts[strings.ToLower(path.Ext(o.Key))] || o.SizeBytes > cgsMaxFileBytes || len(o.Key) > cgsMaxPath {
			continue
		}
		if !s.authorizeServiceS3As(c, ctmServicePrincipal, bucket, o.Key, "s3:GetObject") {
			return nil, errors.New("access denied: Continuum may not read s3://" + bucket + "/" + o.Key)
		}
		obj, err := s.s3.GetObject(bucket, o.Key)
		if err != nil {
			continue
		}
		body := obj.Body[:min(len(obj.Body), budget, cgsMaxFileBytes)]
		budget -= len(body)
		out = append(out, ctmSourceFile{path: "s3://" + bucket + "/" + o.Key, content: body})
	}
	return out, nil
}

// ctmReadFiles returns the source files at the tip of branch (the default
// branch when empty) of a CodeCommit repository, bounded like ctmReadBucket.
// It takes only the CodeCommit lock.
func (st *ccStore) ctmReadFiles(repo, branch string, maxFiles, budget int) ([]ctmSourceFile, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	r := st.repos[repo]
	if r == nil {
		return nil, errors.New("repository " + repo + " was not found in CodeCommit")
	}
	c, cerr := r.resolve(branch)
	if cerr != nil || c == nil {
		return nil, errors.New("repository " + repo + " has no commit on branch " + branch)
	}
	paths := make([]string, 0, len(c.files))
	for p := range c.files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var out []ctmSourceFile
	for _, p := range paths {
		if len(out) >= maxFiles || budget <= 0 {
			break
		}
		entry := c.files[p]
		blob := r.blobs[entry.blob]
		if entry.mode == "SYMLINK" || len(p) > cgsMaxPath || !cgsSourceExts[strings.ToLower(path.Ext(p))] || len(blob) > cgsMaxFileBytes {
			continue
		}
		body := append([]byte(nil), blob[:min(len(blob), budget)]...)
		budget -= len(body)
		out = append(out, ctmSourceFile{path: p, content: body})
	}
	return out, nil
}

func (s *Server) ctmGetCodeScan(in map[string]any) (map[string]any, *ctmErr) {
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	e, err := st.env(ctmStr(in, "environmentId"))
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	st.advance(e, now)
	id := ctmStr(in, "scanRunId")
	sc := e.scan(id)
	if sc == nil {
		return nil, ctmNotFound("code-scan", id, "scan %s does not exist in environment %s", id, e.id)
	}
	return map[string]any{"scan": sc.viewAt(now)}, nil
}

func (s *Server) ctmListCodeScans(in map[string]any) (map[string]any, *ctmErr) {
	st := s.continuum
	st.mu.Lock()
	defer st.mu.Unlock()
	e, err := st.env(ctmStr(in, "environmentId"))
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	st.advance(e, now)
	start, end, next, perr := ctmPage(in, len(e.scans), ctmValidation)
	if perr != nil {
		return nil, perr
	}
	items := []any{}
	// Newest first.
	for i := start; i < end; i++ {
		items = append(items, e.scans[len(e.scans)-1-i].viewAt(now))
	}
	return map[string]any{"scans": items, "nextToken": next}, nil
}
