package server

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/stackyard/stackyard/internal/services/eventbridge"
)

// MediaConvert jobs go SUBMITTED -> PROGRESSING (PROBING, TRANSCODING,
// UPLOADING) -> COMPLETE or ERROR, one step each time they are read
// (GetJob, ListJobs, SearchJobs). A job starts only while its queue is
// ACTIVE and has a free slot (concurrentJobs, or reservedSlots for reserved
// queues); a blocked job hops to its next hop destination once it has waited
// waitMinutes. The upload step runs the job against Stackyard S3 with the
// store lock released (mediaconvert_media.go). State changes are published
// to the default EventBridge bus as "MediaConvert Job State Change".

const (
	mcvMaxRunsPerCall = 5
	mcvMaxFilters     = 10
	mcvMaxFilterVals  = 20
)

var mcvRolePattern = regexp.MustCompile(`^arn:aws[a-z-]*:iam::(\d{12}):role/[\w+=,.@/-]{1,512}$`)

type mcvJob struct {
	id, arn, queue    string
	fields            map[string]any
	status, phase     string
	percent           int
	errCode           int
	errMsg            string
	submitted         time.Time
	started, finished time.Time
	queuedAt          time.Time
	hops              []map[string]any
	transitions       []any
	details           []any
	plan              mcvPlan
	caller            s3Caller
	finishing         bool
	share, shareNote  string
	size              int
}

type mcvQuery struct {
	id, status, next string
	ids              []string
}

func (s *Server) mcvCreateJob(in map[string]any) (map[string]any, *bdaErr) {
	role := fcStr(in, "role")
	m := mcvRolePattern.FindStringSubmatch(role)
	if m == nil {
		return nil, mcvBad("role must be an IAM role ARN")
	}
	// Roles in Stackyard's own account must exist in IAM.
	if m[1] == mcvAccount {
		if _, ok := s.iam.aaccRole(role); !ok {
			return nil, mcvBad("Unable to assume role %s: the role does not exist", role)
		}
	}
	st := s.mediaConvert
	st.mu.Lock()
	defer st.mu.Unlock()
	if id := st.tokens[fcStr(in, "clientRequestToken")]; id != "" && st.jobs[id] != nil {
		return map[string]any{"job": st.renderJob(st.jobs[id])}, nil
	}
	if len(st.jobs) >= mcvMaxJobs {
		return nil, mcvQuota("Stackyard keeps at most %d jobs", mcvMaxJobs)
	}
	fields, err := st.jobFields(in)
	if err != nil {
		return nil, err
	}
	if _, terr := mcvTagMap(in["tags"], nil); terr != nil {
		return nil, terr
	}
	if um, _ := fields["userMetadata"].(map[string]any); len(um) > mcvMaxTags {
		return nil, mcvBad("userMetadata can have at most %d entries", mcvMaxTags)
	}
	now := time.Now().UTC()
	id := fmt.Sprintf("%d-%s", now.UnixMilli(), strings.ReplaceAll(uuid.NewString(), "-", "")[:6])
	plan, err := st.planJob(fcObj(fields, "settings"))
	if err != nil {
		return nil, err
	}
	raw, _ := json.Marshal(fields)
	size := len(raw) + plan.bytes()
	if st.bytes+size > mcvMaxStoredBytes {
		return nil, mcvQuota("Stackyard keeps at most %d bytes of MediaConvert settings", mcvMaxStoredBytes)
	}
	j := &mcvJob{id: id, arn: mcvARN("jobs", id), queue: mcvRefName("queues", fcStr(fields, "queue")), fields: fields,
		status: "SUBMITTED", submitted: now, queuedAt: now, hops: fcObjList(fields["hopDestinations"]), plan: plan,
		caller: s3CallerIn(in), share: "NOT_SHARED", size: size}
	st.bytes += j.size
	st.jobs[id] = j
	st.order = append(st.order, id)
	if tok := fcStr(in, "clientRequestToken"); tok != "" && len(st.tokens) < mcvMaxJobs {
		st.tokens[tok] = id
	}
	if tags, _ := mcvTagMap(in["tags"], nil); len(tags) > 0 {
		st.tags[j.arn] = tags
	}
	return map[string]any{"job": st.renderJob(j)}, nil
}

// jobFields resolves the job template, queue, hops, engine version and
// input policy into the members a job stores.
func (st *mcvStore) jobFields(in map[string]any) (map[string]any, *bdaErr) {
	f := mcvFields(nil, in)
	delete(f, "clientRequestToken")
	if ref := fcStr(in, "jobTemplate"); ref != "" {
		t := st.res["jobTemplates"][mcvRefName("jobTemplates", ref)]
		if t == nil {
			return nil, mcvBad("job template %s does not exist", ref)
		}
		for _, k := range []string{"queue", "priority", "accelerationSettings", "statusUpdateInterval", "hopDestinations", "elementalInferenceSettings"} {
			if _, ok := f[k]; !ok && t.fields[k] != nil {
				f[k] = t.fields[k]
			}
		}
		f["settings"] = mcvMergeSettings(fcObj(t.fields, "settings"), fcObj(in, "settings"))
	}
	if tok := fcStr(in, "clientRequestToken"); tok != "" {
		f["clientRequestToken"] = tok
	}
	queue := mcvRefName("queues", fcStr(f, "queue"))
	if queue == "" {
		queue = mcvDefaultQueue
	}
	if st.res["queues"][queue] == nil {
		return nil, mcvBad("queue %s does not exist", fcStr(f, "queue"))
	}
	f["queue"] = mcvARN("queues", queue)
	if err := st.checkHops(f["hopDestinations"]); err != nil {
		return nil, err
	}
	if v := fcStr(f, "jobEngineVersion"); v != "" && !mcvKnownVersion(v) {
		return nil, mcvBad("job engine version %s is not available; see ListVersions", v)
	}
	policy := st.currentPolicy()
	for _, input := range fcObjList(fcObj(f, "settings")["inputs"]) {
		uri := fcStr(input, "fileInput")
		kind := "s3Inputs"
		switch {
		case uri == "":
			return nil, mcvBad("every input needs a fileInput")
		case strings.HasPrefix(uri, "https://"):
			kind = "httpsInputs"
		case strings.HasPrefix(uri, "http://"):
			kind = "httpInputs"
		}
		if fcStr(policy, kind) == "DISALLOWED" {
			return nil, mcvBad("your MediaConvert policy disallows %s such as %s", kind, uri)
		}
	}
	if fcStr(f, "billingTagsSource") == "" {
		f["billingTagsSource"] = "JOB"
	}
	if fcStr(f, "statusUpdateInterval") == "" {
		f["statusUpdateInterval"] = "SECONDS_60"
	}
	if _, ok := f["priority"]; !ok {
		f["priority"] = 0.0
	}
	return f, nil
}

// mcvMergeSettings lays a job's settings over its template's: objects
// merge member by member, and lists of objects (inputs, output groups,
// outputs) merge item by item, so a job can add just its inputs and
// destinations to a template. The result shares no maps with either side.
func mcvMergeSettings(tmpl, job map[string]any) map[string]any {
	out, _ := mcvMerge(tmpl, job).(map[string]any)
	return out
}

func mcvMerge(base, over any) any {
	switch o := over.(type) {
	case map[string]any:
		b, _ := base.(map[string]any)
		out := make(map[string]any, len(b)+len(o))
		for k, v := range b {
			out[k] = v
		}
		for k, v := range o {
			out[k] = mcvMerge(b[k], v)
		}
		return out
	case []any:
		b, _ := base.([]any)
		out := make([]any, len(o))
		for i, v := range o {
			var prev any
			if i < len(b) {
				prev = b[i]
			}
			out[i] = mcvMerge(prev, v)
		}
		return out
	case nil:
		return base
	}
	return over
}

func (st *mcvStore) renderJob(j *mcvJob) map[string]any {
	out := mcvFields(j.fields, nil)
	delete(out, "tags")
	delete(out, "jobEngineVersion")
	out["id"], out["arn"], out["status"], out["createdAt"] = j.id, j.arn, j.status, mcvEpoch(j.submitted)
	out["timing"] = map[string]any{"submitTime": mcvEpoch(j.submitted), "startTime": mcvEpoch(j.started), "finishTime": mcvEpoch(j.finished)}
	out["retryCount"], out["shareStatus"] = 0, j.share
	if j.shareNote != "" {
		out["lastShareDetails"] = j.shareNote
	}
	if v := fcStr(j.fields, "jobEngineVersion"); v != "" {
		out["jobEngineVersionRequested"] = v
	}
	out["jobEngineVersionUsed"] = mcvVersionUsed(fcStr(j.fields, "jobEngineVersion"))
	out["queueTransitions"] = append([]any(nil), j.transitions...)
	out["accelerationStatus"] = j.accelerationStatus()
	switch j.status {
	case "PROGRESSING":
		out["currentPhase"], out["jobPercentComplete"] = j.phase, j.percent
	case "COMPLETE":
		out["outputGroupDetails"] = j.details
	case "ERROR":
		out["errorCode"], out["errorMessage"] = j.errCode, j.errMsg
	}
	out["messages"] = map[string]any{"info": []any{fmt.Sprintf("Job %s on queue %s", strings.ToLower(j.status), j.queue)}, "warning": []any{}}
	return out
}

func (j *mcvJob) accelerationStatus() string {
	mode := fcStr(fcObj(j.fields, "accelerationSettings"), "mode")
	if mode == "" || mode == "DISABLED" {
		return "NOT_APPLICABLE"
	}
	switch j.status {
	case "COMPLETE":
		return "ACCELERATED"
	case "PROGRESSING":
		return "IN_PROGRESS"
	}
	return "NOT_ACCELERATED"
}

// mcvEvent describes a job state change for EventBridge.
func (st *mcvStore) mcvEvent(j *mcvJob, status string, extra map[string]any) eventbridge.EventEntry {
	detail := map[string]any{"timestamp": time.Now().UnixMilli(), "accountId": mcvAccount, "queue": mcvARN("queues", j.queue),
		"jobId": j.id, "status": status, "userMetadata": fcObj(j.fields, "userMetadata")}
	for k, v := range extra {
		detail[k] = v
	}
	raw, _ := json.Marshal(detail)
	return eventbridge.EventEntry{Source: "aws.mediaconvert", DetailType: "MediaConvert Job State Change", Detail: string(raw), Resources: []string{j.arn}}
}

func (s *Server) mcvEmit(events []eventbridge.EventEntry) {
	if len(events) > 0 && s.eventbridge != nil {
		_, _ = s.eventbridge.PutEvents(events)
	}
}

// mcvAdvance moves the named jobs (every unfinished job when all is set) one
// step, running at most mcvMaxRunsPerCall uploads with the lock released.
func (s *Server) mcvAdvance(ids []string, all bool) {
	st := s.mediaConvert
	runs, events := st.step(ids, all)
	results := make([]mcvResult, 0, len(runs))
	for _, run := range runs {
		results = append(results, s.mcvExecute(run))
	}
	events = append(events, st.finish(results)...)
	s.mcvEmit(events)
}

func (st *mcvStore) step(ids []string, all bool) ([]mcvRun, []eventbridge.EventEntry) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if all {
		ids = st.order
	}
	counts := st.queueCounts()
	var runs []mcvRun
	var events []eventbridge.EventEntry
	now := time.Now().UTC()
	for _, id := range ids {
		j := st.jobs[id]
		if j == nil {
			continue
		}
		if j.share == "INITIATED" {
			j.share = "SHARED"
		}
		switch {
		case j.status == "SUBMITTED":
			q := st.res["queues"][j.queue]
			if q != nil && fcStr(q.fields, "status") == "ACTIVE" && counts[j.queue][1] < st.queueLimit(q) {
				c := counts[j.queue]
				c[0], c[1] = c[0]-1, c[1]+1
				counts[j.queue] = c
				j.status, j.phase, j.percent, j.started = "PROGRESSING", "PROBING", 0, now
				events = append(events, st.mcvEvent(j, "PROGRESSING", nil))
			} else if ev, ok := st.hop(j, now); ok {
				events = append(events, ev)
			}
		case j.status != "PROGRESSING" || j.finishing:
		case j.phase == "PROBING":
			j.phase, j.percent = "TRANSCODING", 50
		case len(runs) < mcvMaxRunsPerCall:
			j.finishing, j.phase, j.percent = true, "UPLOADING", 90
			runs = append(runs, mcvRun{id: j.id, plan: j.plan, caller: j.caller})
		}
	}
	return runs, events
}

// hop moves a blocked job to its next hop destination once it has waited
// that destination's waitMinutes in its current queue.
func (st *mcvStore) hop(j *mcvJob, now time.Time) (eventbridge.EventEntry, bool) {
	if len(j.hops) == 0 {
		return eventbridge.EventEntry{}, false
	}
	next := j.hops[0]
	wait, _ := fcNum(next, "waitMinutes")
	queue := mcvRefName("queues", fcStr(next, "queue"))
	if now.Sub(j.queuedAt) < time.Duration(wait)*time.Minute || st.res["queues"][queue] == nil {
		return eventbridge.EventEntry{}, false
	}
	from := j.queue
	j.transitions = append(append([]any(nil), j.transitions...), map[string]any{"sourceQueue": mcvARN("queues", from),
		"destinationQueue": mcvARN("queues", queue), "timestamp": mcvEpoch(now)})
	j.queue, j.hops, j.queuedAt = queue, j.hops[1:], now
	fields := mcvFields(j.fields, nil)
	fields["queue"] = mcvARN("queues", queue)
	if p, ok := fcNum(next, "priority"); ok {
		fields["priority"] = p
	}
	j.fields = fields
	return st.mcvEvent(j, "QUEUE_HOP", map[string]any{"previousQueue": mcvARN("queues", from)}), true
}

// release drops a finished job's write list and gives its bytes back to
// the store budget. A run already in flight keeps its own copy.
func (st *mcvStore) release(j *mcvJob) {
	freed := j.plan.writeBytes()
	j.plan.writes = nil
	j.size -= freed
	st.bytes -= freed
}

func (st *mcvStore) finish(results []mcvResult) []eventbridge.EventEntry {
	if len(results) == 0 {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	var events []eventbridge.EventEntry
	now := time.Now().UTC()
	for _, res := range results {
		j := st.jobs[res.id]
		if j == nil {
			continue
		}
		j.finishing = false
		if j.status != "PROGRESSING" {
			continue // canceled while uploading
		}
		j.finished, j.phase = now, ""
		st.release(j)
		if res.errCode != 0 {
			j.status, j.errCode, j.errMsg = "ERROR", res.errCode, res.errMsg
			events = append(events, st.mcvEvent(j, "ERROR", map[string]any{"errorCode": res.errCode, "errorMessage": res.errMsg}))
			continue
		}
		j.status, j.percent, j.details = "COMPLETE", 100, j.plan.details
		events = append(events, st.mcvEvent(j, "COMPLETE", map[string]any{"outputGroupDetails": j.plan.details}))
	}
	return events
}

func (s *Server) mcvGetJob(id string) (map[string]any, *bdaErr) {
	s.mcvAdvance([]string{id}, false)
	st := s.mediaConvert
	st.mu.Lock()
	defer st.mu.Unlock()
	j := st.jobs[id]
	if j == nil {
		return nil, mcvNotFound("job %s does not exist", id)
	}
	return map[string]any{"job": st.renderJob(j)}, nil
}

func (s *Server) mcvCancelJob(id string) (map[string]any, *bdaErr) {
	st := s.mediaConvert
	st.mu.Lock()
	j := st.jobs[id]
	if j == nil {
		st.mu.Unlock()
		return nil, mcvNotFound("job %s does not exist", id)
	}
	if j.status != "SUBMITTED" && j.status != "PROGRESSING" {
		st.mu.Unlock()
		return nil, mcvConflict("job %s is %s and can't be canceled", id, j.status)
	}
	j.status, j.finished, j.phase = "CANCELED", time.Now().UTC(), ""
	st.release(j)
	ev := st.mcvEvent(j, "CANCELED", nil)
	st.mu.Unlock()
	s.mcvEmit([]eventbridge.EventEntry{ev})
	return map[string]any{}, nil
}

// jobsInOrder returns the stored jobs, newest first unless ascending.
func (st *mcvStore) jobsInOrder(order string) []*mcvJob {
	out := make([]*mcvJob, 0, len(st.order))
	for _, id := range st.order {
		if j := st.jobs[id]; j != nil {
			out = append(out, j)
		}
	}
	if order != "ASCENDING" {
		for i, k := 0, len(out)-1; i < k; i, k = i+1, k-1 {
			out[i], out[k] = out[k], out[i]
		}
	}
	return out
}

func (s *Server) mcvListJobs(op string, in map[string]any) (map[string]any, *bdaErr) {
	s.mcvAdvance(nil, true)
	st := s.mediaConvert
	st.mu.Lock()
	defer st.mu.Unlock()
	queue, status, input := mcvRefName("queues", fcStr(in, "Queue")), fcStr(in, "Status"), fcStr(in, "InputFile")
	var matched []*mcvJob
	for _, j := range st.jobsInOrder(fcStr(in, "Order")) {
		if (queue != "" && j.queue != queue) || (status != "" && j.status != status) {
			continue
		}
		if op == "SearchJobs" && input != "" && !mcvContainsAny(j.plan.inputs, input) {
			continue
		}
		matched = append(matched, j)
	}
	size, _ := fcNum(in, "MaxResults")
	start, end, next, err := mcvPage(len(matched), fcStr(in, "NextToken"), size)
	if err != nil {
		return nil, err
	}
	jobs := make([]any, 0, min(end-start, mcvMaxPage))
	for _, j := range matched[start:end] {
		jobs = append(jobs, st.renderJob(j))
	}
	out := map[string]any{"jobs": jobs}
	if next != "" {
		out["nextToken"] = next
	}
	return out, nil
}

func mcvContainsAny(items []string, sub string) bool {
	for _, item := range items {
		if strings.Contains(item, sub) {
			return true
		}
	}
	return false
}

// facet returns a job's values for a jobs-query filter key.
func (j *mcvJob) facet(key string) []string {
	switch key {
	case "queue":
		return []string{j.queue, mcvARN("queues", j.queue)}
	case "status":
		return []string{j.status}
	case "fileInput":
		return j.plan.inputs
	case "jobEngineVersionRequested":
		return []string{fcStr(j.fields, "jobEngineVersion")}
	case "jobEngineVersionUsed":
		return []string{mcvVersionUsed(fcStr(j.fields, "jobEngineVersion"))}
	case "audioCodec":
		return j.plan.audioCodecs
	case "videoCodec":
		return j.plan.videoCodecs
	case "errorCode":
		if j.errCode != 0 {
			return []string{strconv.Itoa(j.errCode)}
		}
	}
	return nil
}

func (st *mcvStore) startQuery(in map[string]any) (map[string]any, *bdaErr) {
	filters := fcObjList(in["filterList"])
	if len(filters) > mcvMaxFilters {
		return nil, mcvBad("a jobs query takes at most %d filters", mcvMaxFilters)
	}
	for _, f := range filters {
		if len(fcStrs(f, "values")) > mcvMaxFilterVals {
			return nil, mcvBad("a filter takes at most %d values", mcvMaxFilterVals)
		}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	var ids []string
	for _, j := range st.jobsInOrder(fcStr(in, "order")) {
		if mcvMatches(j, filters) {
			ids = append(ids, j.id)
		}
	}
	size, _ := fcNum(in, "maxResults")
	start, end, next, err := mcvPage(len(ids), fcStr(in, "nextToken"), size)
	if err != nil {
		return nil, err
	}
	if len(st.qorder) >= mcvMaxQueries {
		delete(st.queries, st.qorder[0])
		st.qorder = st.qorder[1:]
	}
	q := &mcvQuery{id: uuid.NewString(), status: "SUBMITTED", next: next, ids: append([]string(nil), ids[start:end]...)}
	st.queries[q.id] = q
	st.qorder = append(st.qorder, q.id)
	return map[string]any{"id": q.id}, nil
}

func mcvMatches(j *mcvJob, filters []map[string]any) bool {
	for _, f := range filters {
		have := j.facet(fcStr(f, "key"))
		hit := false
		for _, want := range fcStrs(f, "values") {
			for _, h := range have {
				hit = hit || h == want
			}
		}
		if !hit {
			return false
		}
	}
	return true
}

// queryResults moves a query SUBMITTED -> PROGRESSING -> COMPLETE, one step
// per read; jobs come back once it is COMPLETE.
func (st *mcvStore) queryResults(id string) (map[string]any, *bdaErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	q := st.queries[id]
	if q == nil {
		return nil, mcvNotFound("jobs query %s does not exist", id)
	}
	switch q.status {
	case "SUBMITTED":
		q.status = "PROGRESSING"
	case "PROGRESSING":
		q.status = "COMPLETE"
	}
	out := map[string]any{"status": q.status}
	if q.status == "COMPLETE" {
		jobs := make([]any, 0, len(q.ids))
		for _, jid := range q.ids {
			if j := st.jobs[jid]; j != nil {
				jobs = append(jobs, st.renderJob(j))
			}
		}
		out["jobs"] = jobs
		if q.next != "" {
			out["nextToken"] = q.next
		}
	}
	return out, nil
}

func (st *mcvStore) shareJob(id, caseID string) (map[string]any, *bdaErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	j := st.jobs[id]
	if j == nil {
		return nil, mcvNotFound("job %s does not exist", id)
	}
	if j.share == "INITIATED" {
		return nil, mcvConflict("job %s is already being shared", id)
	}
	if caseID == "" || len(caseID) > 64 {
		return nil, mcvBad("supportCaseId must be 1-64 characters")
	}
	j.share = "INITIATED"
	j.shareNote = fmt.Sprintf("Shared with AWS Support case %s at %s", caseID, time.Now().UTC().Format(time.RFC3339))
	return map[string]any{}, nil
}
