package server

import (
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	bksAccount     = "123456789012"
	bksRegion      = "us-east-1"
	bksMaxJobs     = 1000
	bksMaxExports  = 1000
	bksMaxTags     = 50
	bksPrincipal   = "backup-search.amazonaws.com"
	bksSearchKind  = "SearchJob"
	bksExportKind  = "ExportJob"
	bksSearchArnID = ":search-job/"
	bksExportArnID = ":search-export-job/"
)

// bksRunTime is how long a search or export job runs; tests shorten it.
var bksRunTime = 5 * time.Second

// bksStore keeps search jobs, export jobs and their tags under one lock.
// ponytail: one mutex for the service; jobs are small and few.
type bksStore struct {
	mu      sync.Mutex
	jobs    map[string]*bksJob
	exports map[string]*bksExport
	tags    map[string]map[string]string // by ARN
}

type bksJob struct {
	id, arn, name, token, kmsKey string
	scope, filters               map[string]any
	created, due, completed      time.Time
	status                       string // RUNNING, STOPPING, STOPPED, COMPLETED
	stoppedAt                    int    // points scanned when stopped
	points                       []bksPoint
	items                        []bksItem // matching items, at most bksMaxResults
	scanned                      int64     // items scanned in total
}

type bksExport struct {
	id, arn, searchJob, searchArn, token string
	bucket, prefix                       string
	created, due                         time.Time
	failure                              string // set when the S3 write was refused
}

func newBackupSearchStore() *bksStore {
	return &bksStore{jobs: map[string]*bksJob{}, exports: map[string]*bksExport{}, tags: map[string]map[string]string{}}
}

// settle advances j's status by the clock.
func (j *bksJob) settle(now time.Time) {
	switch j.status {
	case "RUNNING":
		if !now.Before(j.due) {
			j.status, j.completed = "COMPLETED", j.due
		}
	case "STOPPING":
		j.status, j.completed = "STOPPED", now
	}
}

// progress is how many of j's points have been scanned.
func (j *bksJob) progress(now time.Time) int {
	switch j.status {
	case "COMPLETED":
		return len(j.points)
	case "STOPPING", "STOPPED":
		return j.stoppedAt
	}
	frac := float64(now.Sub(j.created)) / float64(bksRunTime)
	return min(len(j.points), int(frac*float64(len(j.points))))
}

func (j *bksJob) summary(now time.Time) map[string]any {
	out := map[string]any{
		"SearchJobIdentifier": j.id, "SearchJobArn": j.arn, "Name": j.name, "Status": j.status, "CreationTime": slrEpoch(j.created),
		"SearchScopeSummary": map[string]any{"TotalRecoveryPointsToScanCount": len(j.points), "TotalItemsToScanCount": j.scanned},
	}
	if !j.completed.IsZero() {
		out["CompletionTime"] = slrEpoch(j.completed)
	}
	if j.status == "STOPPED" {
		out["StatusMessage"] = "The search job was stopped"
	}
	return out
}

func (j *bksJob) visibleItems(now time.Time) []bksItem {
	done := j.progress(now)
	n := 0
	for n < len(j.items) && j.items[n].point < done {
		n++
	}
	return j.items[:n]
}

func (e *bksExport) status(now time.Time) string {
	switch {
	case now.Before(e.due):
		return "RUNNING"
	case e.failure != "":
		return "FAILED"
	}
	return "COMPLETED"
}

func (e *bksExport) summary(now time.Time) map[string]any {
	out := map[string]any{"ExportJobIdentifier": e.id, "ExportJobArn": e.arn, "Status": e.status(now), "CreationTime": slrEpoch(e.created), "SearchJobArn": e.searchArn}
	if !now.Before(e.due) {
		out["CompletionTime"] = slrEpoch(e.due)
		if e.failure != "" {
			out["StatusMessage"] = e.failure
		}
	}
	return out
}

func (st *bksStore) job(id string) (*bksJob, *slrErr) {
	if i := strings.Index(id, bksSearchArnID); i >= 0 {
		id = id[i+len(bksSearchArnID):]
	}
	j := st.jobs[id]
	if j == nil {
		return nil, bksNotFound(bksSearchKind, id)
	}
	j.settle(time.Now())
	return j, nil
}

// --- search jobs ---

func (s *Server) bksStartSearchJob(c slrCall) (map[string]any, *slrErr) {
	in := c.in
	scope := slrMap(in, "SearchScope")
	filters := slrMap(in, "ItemFilters")
	if filters == nil {
		filters = map[string]any{}
	}
	rtype := ""
	if types := slrStrings(slrList(scope, "BackupResourceTypes")); len(types) == 1 {
		rtype = types[0]
	}
	if rtype == "S3" && len(slrList(filters, "EBSItemFilters")) > 0 || rtype == "EBS" && len(slrList(filters, "S3ItemFilters")) > 0 {
		return nil, bksInvalid("ItemFilters must match the %s resource type of the search scope", rtype)
	}
	window := slrMap(scope, "BackupResourceCreationTime")
	after, hasAfter := slrTime(window["CreatedAfter"])
	before, hasBefore := slrTime(window["CreatedBefore"])
	if hasAfter && hasBefore && after.After(before) {
		return nil, bksInvalid("CreatedAfter must not be later than CreatedBefore")
	}
	if len(slrMap(scope, "BackupResourceTags")) > bksMaxTags {
		return nil, bksInvalid("BackupResourceTags takes at most %d tags", bksMaxTags)
	}
	if err := bksCheckTags(slrMap(in, "Tags")); err != nil {
		return nil, err
	}
	st := s.backupSearch
	token := slrStr(in, "ClientToken")
	if out := st.byToken(token); out != nil {
		return out, nil
	}
	// Read Backup, S3 and EC2 with this store's lock released.
	points := bksSelect(s.bksRecoveryPoints(), scope)
	all := s.bksItems(points)
	var items []bksItem
	for _, it := range all {
		if len(items) < bksMaxResults && bksMatches(it, rtype, filters) {
			items = append(items, it)
		}
	}
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	if out := st.byTokenLocked(token); out != nil {
		return out, nil
	}
	if len(st.jobs) >= bksMaxJobs {
		return nil, bksQuota(bksSearchKind, "at most %d search jobs can exist", bksMaxJobs)
	}
	id := uuid.NewString()
	j := &bksJob{
		id: id, arn: "arn:aws:backup-search:" + bksRegion + ":" + bksAccount + bksSearchArnID + id,
		name: slrStr(in, "Name"), token: token, kmsKey: slrStr(in, "EncryptionKeyArn"), scope: slrCloneMap(scope), filters: slrCloneMap(filters),
		created: now, due: now.Add(bksRunTime), status: "RUNNING", points: points, items: items, scanned: int64(len(all)),
	}
	st.jobs[id] = j
	st.tags[j.arn] = bksTagMap(slrMap(in, "Tags"))
	return map[string]any{"SearchJobArn": j.arn, "SearchJobIdentifier": id, "CreationTime": slrEpoch(now)}, nil
}

func (st *bksStore) byToken(token string) map[string]any {
	if token == "" {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.byTokenLocked(token)
}

func (st *bksStore) byTokenLocked(token string) map[string]any {
	if token == "" {
		return nil
	}
	for _, j := range st.jobs {
		if j.token == token {
			return map[string]any{"SearchJobArn": j.arn, "SearchJobIdentifier": j.id, "CreationTime": slrEpoch(j.created)}
		}
	}
	return nil
}

func (s *Server) bksGetSearchJob(c slrCall) (map[string]any, *slrErr) {
	st := s.backupSearch
	st.mu.Lock()
	defer st.mu.Unlock()
	j, err := st.job(slrStr(c.in, "SearchJobIdentifier"))
	if err != nil {
		return nil, err
	}
	now := time.Now()
	out := j.summary(now)
	done := j.progress(now)
	scanned, matched := int64(0), len(j.visibleItems(now))
	for _, p := range j.points[:done] {
		scanned += int64(p.count)
	}
	out["CurrentSearchProgress"] = map[string]any{"RecoveryPointsScannedCount": done, "ItemsScannedCount": scanned, "ItemsMatchedCount": matched}
	out["SearchScope"] = slrCloneMap(j.scope)
	out["ItemFilters"] = slrCloneMap(j.filters)
	if j.kmsKey != "" {
		out["EncryptionKeyArn"] = j.kmsKey
	}
	return out, nil
}

func (s *Server) bksStopSearchJob(c slrCall) (map[string]any, *slrErr) {
	st := s.backupSearch
	st.mu.Lock()
	defer st.mu.Unlock()
	j, err := st.job(slrStr(c.in, "SearchJobIdentifier"))
	if err != nil {
		return nil, err
	}
	if j.status != "RUNNING" {
		return nil, bksConflict(bksSearchKind, j.id, "search job %s is %s and cannot be stopped", j.id, j.status)
	}
	j.stoppedAt = j.progress(time.Now())
	j.status = "STOPPING"
	return map[string]any{}, nil
}

func (s *Server) bksListSearchJobs(c slrCall) (map[string]any, *slrErr) {
	st := s.backupSearch
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now()
	jobs := make([]*bksJob, 0, len(st.jobs))
	for _, j := range st.jobs {
		j.settle(now)
		if want := slrStr(c.in, "ByStatus"); want == "" || j.status == want {
			jobs = append(jobs, j)
		}
	}
	sort.Slice(jobs, func(a, b int) bool {
		if !jobs[a].created.Equal(jobs[b].created) {
			return jobs[a].created.After(jobs[b].created)
		}
		return jobs[a].id < jobs[b].id
	})
	limit, _ := slrInt(c.in, "MaxResults")
	start, end, next, err := slrPage(len(jobs), slrStr(c.in, "NextToken"), int(limit), 100)
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, end-start)
	for _, j := range jobs[start:end] {
		out = append(out, j.summary(now))
	}
	return map[string]any{"SearchJobs": out, "NextToken": next}, nil
}

func (s *Server) bksListSearchJobBackups(c slrCall) (map[string]any, *slrErr) {
	st := s.backupSearch
	st.mu.Lock()
	defer st.mu.Unlock()
	j, err := st.job(slrStr(c.in, "SearchJobIdentifier"))
	if err != nil {
		return nil, err
	}
	limit, _ := slrInt(c.in, "MaxResults")
	start, end, next, err := slrPage(len(j.points), slrStr(c.in, "NextToken"), int(limit), 100)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	done := j.progress(now)
	out := make([]any, 0, end-start)
	for i := start; i < end; i++ {
		p := j.points[i]
		status := "COMPLETED"
		switch {
		case p.failure != "" && i < done:
			status = "FAILED"
		case i >= done && j.status == "RUNNING":
			status = "RUNNING"
		case i >= done:
			status = "STOPPED"
		}
		item := map[string]any{"Status": status, "ResourceType": p.rtype, "BackupResourceArn": p.arn, "SourceResourceArn": p.source,
			"IndexCreationTime": slrEpoch(p.indexed), "BackupCreationTime": slrEpoch(p.created)}
		if status == "FAILED" {
			item["StatusMessage"] = p.failure
		}
		out = append(out, item)
	}
	return map[string]any{"Results": out, "NextToken": next}, nil
}

func (s *Server) bksListSearchJobResults(c slrCall) (map[string]any, *slrErr) {
	st := s.backupSearch
	st.mu.Lock()
	defer st.mu.Unlock()
	j, err := st.job(slrStr(c.in, "SearchJobIdentifier"))
	if err != nil {
		return nil, err
	}
	items := j.visibleItems(time.Now())
	limit, _ := slrInt(c.in, "MaxResults")
	start, end, next, err := slrPage(len(items), slrStr(c.in, "NextToken"), int(limit), 100)
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, end-start)
	for _, it := range items[start:end] {
		out = append(out, bksResultItem(j.points[it.point], it))
	}
	return map[string]any{"Results": out, "NextToken": next}, nil
}

// --- export jobs ---

func (s *Server) bksStartExportJob(c slrCall) (map[string]any, *slrErr) {
	in := c.in
	spec := slrMap(slrMap(in, "ExportSpecification"), "s3ExportSpecification")
	if spec == nil {
		return nil, bksInvalid("ExportSpecification must name an s3ExportSpecification")
	}
	bucket, prefix := slrStr(spec, "DestinationBucket"), slrStr(spec, "DestinationPrefix")
	if len(prefix) > 512 || strings.Contains(prefix, "..") {
		return nil, bksInvalid("DestinationPrefix must be at most 512 characters with no '..'")
	}
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	if err := bksCheckTags(slrMap(in, "Tags")); err != nil {
		return nil, err
	}
	st := s.backupSearch
	token := slrStr(in, "ClientToken")
	st.mu.Lock()
	for _, e := range st.exports {
		if token != "" && e.token == token {
			st.mu.Unlock()
			return map[string]any{"ExportJobArn": e.arn, "ExportJobIdentifier": e.id}, nil
		}
	}
	j, err := st.job(slrStr(in, "SearchJobIdentifier"))
	if err != nil {
		st.mu.Unlock()
		return nil, err
	}
	if j.status != "COMPLETED" {
		st.mu.Unlock()
		return nil, bksConflict(bksSearchKind, j.id, "search job %s is %s; only completed search jobs can be exported", j.id, j.status)
	}
	if len(st.exports) >= bksMaxExports {
		st.mu.Unlock()
		return nil, bksQuota(bksExportKind, "at most %d export jobs can exist", bksMaxExports)
	}
	// A completed job's points and items no longer change.
	points, items, rtype, searchID, searchArn := j.points, j.items, "S3", j.id, j.arn
	if types := slrStrings(slrList(j.scope, "BackupResourceTypes")); len(types) == 1 {
		rtype = types[0]
	}
	st.mu.Unlock()

	if !s.s3.HasBucket(bucket) {
		return nil, bksNotFound("Bucket", bucket)
	}
	id := uuid.NewString()
	key := prefix + searchID + "/" + id + "/results.csv"
	e := &bksExport{id: id, arn: "arn:aws:backup-search:" + bksRegion + ":" + bksAccount + bksExportArnID + id,
		searchJob: searchID, searchArn: searchArn, token: token, bucket: bucket, prefix: prefix}
	if !s.authorizeServiceS3(c.r, bksPrincipal, bucket, key, "s3:PutObject") {
		e.failure = "Access denied writing s3://" + bucket + "/" + key
	} else if _, werr := s.s3.PutObject(bucket, key, "text/csv", bksCSV(points, items, rtype), nil, "", ""); werr != nil {
		e.failure = "Writing s3://" + bucket + "/" + key + " failed: " + werr.Error()
	}
	now := time.Now().UTC()
	e.created, e.due = now, now.Add(bksRunTime)

	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.exports) >= bksMaxExports {
		return nil, bksQuota(bksExportKind, "at most %d export jobs can exist", bksMaxExports)
	}
	st.exports[id] = e
	st.tags[e.arn] = bksTagMap(slrMap(in, "Tags"))
	return map[string]any{"ExportJobArn": e.arn, "ExportJobIdentifier": id}, nil
}

func (s *Server) bksGetExportJob(c slrCall) (map[string]any, *slrErr) {
	st := s.backupSearch
	st.mu.Lock()
	defer st.mu.Unlock()
	id := slrStr(c.in, "ExportJobIdentifier")
	if i := strings.Index(id, bksExportArnID); i >= 0 {
		id = id[i+len(bksExportArnID):]
	}
	e := st.exports[id]
	if e == nil {
		return nil, bksNotFound(bksExportKind, id)
	}
	out := e.summary(time.Now())
	spec := map[string]any{"DestinationBucket": e.bucket}
	if e.prefix != "" {
		spec["DestinationPrefix"] = e.prefix
	}
	out["ExportSpecification"] = map[string]any{"s3ExportSpecification": spec}
	return out, nil
}

func (s *Server) bksListExportJobs(c slrCall) (map[string]any, *slrErr) {
	st := s.backupSearch
	st.mu.Lock()
	defer st.mu.Unlock()
	searchID := slrStr(c.in, "SearchJobIdentifier")
	if searchID != "" {
		j, err := st.job(searchID)
		if err != nil {
			return nil, err
		}
		searchID = j.id
	}
	now := time.Now()
	var list []*bksExport
	for _, e := range st.exports {
		if (searchID == "" || e.searchJob == searchID) && (slrStr(c.in, "Status") == "" || e.status(now) == slrStr(c.in, "Status")) {
			list = append(list, e)
		}
	}
	sort.Slice(list, func(a, b int) bool {
		if !list[a].created.Equal(list[b].created) {
			return list[a].created.After(list[b].created)
		}
		return list[a].id < list[b].id
	})
	limit, _ := slrInt(c.in, "MaxResults")
	start, end, next, err := slrPage(len(list), slrStr(c.in, "NextToken"), int(limit), 100)
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, end-start)
	for _, e := range list[start:end] {
		out = append(out, e.summary(now))
	}
	return map[string]any{"ExportJobs": out, "NextToken": next}, nil
}

// --- tags ---

func bksCheckTags(tags map[string]any) *slrErr {
	if len(tags) > bksMaxTags {
		return bksInvalid("at most %d tags are allowed", bksMaxTags)
	}
	for k, v := range tags {
		value, ok := v.(string)
		if !ok || k == "" || len(k) > 128 || len(value) > 256 || strings.HasPrefix(strings.ToLower(k), "aws:") {
			return bksInvalid("tag %q is invalid: keys are 1-128 characters not starting with aws:, values at most 256", k)
		}
	}
	return nil
}

func bksTagMap(tags map[string]any) map[string]string {
	out := map[string]string{}
	for k, v := range tags {
		out[k], _ = v.(string)
	}
	return out
}

func (st *bksStore) tagged(arn string) (map[string]string, *slrErr) {
	tags, ok := st.tags[arn]
	if !ok {
		return nil, bksNotFound("Resource", arn)
	}
	return tags, nil
}

func (s *Server) bksTagResource(c slrCall) (map[string]any, *slrErr) {
	add := slrMap(c.in, "Tags")
	if err := bksCheckTags(add); err != nil {
		return nil, err
	}
	st := s.backupSearch
	st.mu.Lock()
	defer st.mu.Unlock()
	tags, err := st.tagged(slrStr(c.in, "ResourceArn"))
	if err != nil {
		return nil, err
	}
	merged := map[string]string{}
	for k, v := range tags {
		merged[k] = v
	}
	for k, v := range bksTagMap(add) {
		merged[k] = v
	}
	if len(merged) > bksMaxTags {
		return nil, bksInvalid("a resource can have at most %d tags", bksMaxTags)
	}
	st.tags[slrStr(c.in, "ResourceArn")] = merged
	return map[string]any{}, nil
}

func (s *Server) bksUntagResource(c slrCall) (map[string]any, *slrErr) {
	st := s.backupSearch
	st.mu.Lock()
	defer st.mu.Unlock()
	arn := slrStr(c.in, "ResourceArn")
	tags, err := st.tagged(arn)
	if err != nil {
		return nil, err
	}
	kept := map[string]string{}
	drop := slrStrings(slrList(c.in, "TagKeys"))
	for k, v := range tags {
		if !containsString(drop, k) {
			kept[k] = v
		}
	}
	st.tags[arn] = kept
	return map[string]any{}, nil
}

func (s *Server) bksListTags(c slrCall) (map[string]any, *slrErr) {
	st := s.backupSearch
	st.mu.Lock()
	defer st.mu.Unlock()
	tags, err := st.tagged(slrStr(c.in, "ResourceArn"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"Tags": slrClone(tags)}, nil
}
