package server

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// SageMaker jobs (CreateJob and friends) and training sessions. SageMaker
// Job Runtime (sagemakerjobruntime.go) samples and rewards rollouts of
// AgentRFT jobs; SageMaker Training Session Runtime
// (sagemakertrainingsessionruntime.go) runs training and sampling operations
// on a session. The runtimes keep their own state and call the methods at the
// bottom of this file without holding their own locks.

const (
	smjrMaxJobs         = 500
	smjrMaxDocBytes     = 16 << 20
	smtsrMaxSessions    = 500
	smjrMaxTransitions  = 100
	smjrStatusInProg    = "InProgress"
	smtsrStatusCreated  = "Created"
	smtsrStatusRunning  = "Running"
	smtsrStatusStopping = "Stopping"
	smtsrStatusStopped  = "Stopped"
)

type smjrTransition struct {
	Status string
	Start  time.Time
	End    time.Time
}

type smjrJob struct {
	Name, ARN, Role, Category, SchemaVersion, Document string
	Created, Modified, End                             time.Time
	Status, Secondary, Failure                         string
	Transitions                                        []smjrTransition
	uid                                                string
}

type smtsrUsage struct{ Prefill, Sample, Training int64 }

type smtsrSession struct {
	Name, ARN, Role, GroupArn string
	Status, Failure           string
	Created, Modified, End    time.Time
	LastSequence              int64
	Usage                     smtsrUsage
	Lora, Model, Output, Vpc  map[string]any
	uid                       string
}

// smjrWorkStatus is the secondary status a job of category works in.
var smjrWorkStatus = map[string]string{
	"AgentRFT": "Training", "AgentRFTEvaluation": "Evaluating", "SyntheticDataGeneration": "Generating",
	"DataQualityEvaluation": "Evaluating", "DataTransformation": "Transforming",
}

// smjrRollout reports whether jobs of category are driven by rollouts through
// SageMaker Job Runtime; they run until stopped instead of completing.
func smjrRollout(category string) bool {
	return category == "AgentRFT" || category == "AgentRFTEvaluation"
}

func (s *sagemakerStore) smjrInitLocked() {
	if s.smjrJobs == nil {
		s.smjrJobs = map[string]*smjrJob{}
		s.smtsrSessions = map[string]*smtsrSession{}
	}
}

func smjrKey(category, name string) string { return category + "/" + name }

type smjrCreateReq struct {
	JobName, RoleArn, JobCategory, JobConfigSchemaVersion, JobConfigDocument string
	Tags                                                                     []sagemakerTag
}

type smjrNameReq struct{ JobName, JobCategory string }

func smjrCreateJob(st *sagemakerStore, req smjrCreateReq, now time.Time) (any, *sagemakerResourceError) {
	st.smjrInitLocked()
	key := smjrKey(req.JobCategory, req.JobName)
	if st.smjrJobs[key] != nil {
		return nil, sagemakerResErr(sagemakerErrInUse, "Job %s already exists.", req.JobName)
	}
	if len(st.smjrJobs) >= smjrMaxJobs {
		return nil, sagemakerResErr(sagemakerErrLimit, "Stackyard keeps at most %d jobs.", smjrMaxJobs)
	}
	if st.smjrDocBytes+len(req.JobConfigDocument) > smjrMaxDocBytes {
		return nil, sagemakerResErr(sagemakerErrLimit, "Stored job config documents would exceed %d MiB.", smjrMaxDocBytes>>20)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(req.JobConfigDocument), &doc); err != nil || doc == nil {
		return nil, sagemakerResErr(sagemakerErrValidation, "JobConfigDocument must be a JSON object.")
	}
	arn := sagemakerResourceARN("job", key)
	j := &smjrJob{Name: req.JobName, ARN: arn, Role: req.RoleArn, Category: req.JobCategory,
		SchemaVersion: req.JobConfigSchemaVersion, Document: req.JobConfigDocument, Created: now, Modified: now,
		Status: smjrStatusInProg, Secondary: "Starting", Transitions: []smjrTransition{{Status: "Starting", Start: now}},
		uid: fmt.Sprintf("%s#%d", arn, now.UnixNano())}
	st.smjrJobs[key] = j
	st.smjrDocBytes += len(j.Document)
	st.setTagsLocked(arn, req.Tags)
	return map[string]any{"JobArn": arn}, nil
}

func (j *smjrJob) moveTo(secondary string, now time.Time) {
	if j.Secondary == secondary {
		return
	}
	if n := len(j.Transitions); n > 0 {
		j.Transitions[n-1].End = now
	}
	if len(j.Transitions) < smjrMaxTransitions {
		j.Transitions = append(j.Transitions, smjrTransition{Status: secondary, Start: now})
	}
	j.Secondary, j.Modified = secondary, now
}

// advance moves a job one step along its lifecycle each time it is read:
// Starting -> working; non-rollout jobs then complete; Stopping -> Stopped.
func (j *smjrJob) advance(now time.Time) {
	switch {
	case j.Status == "Stopping":
		j.Status, j.End = "Stopped", now
		j.moveTo("Stopped", now)
	case j.Status != smjrStatusInProg:
	case j.Secondary == "Starting":
		j.moveTo(smjrWorkStatus[j.Category], now)
	case !smjrRollout(j.Category):
		j.Status, j.End = "Completed", now
		j.moveTo("Completed", now)
	}
}

func (st *sagemakerStore) smjrFind(req smjrNameReq) (*smjrJob, *sagemakerResourceError) {
	st.smjrInitLocked()
	if j := st.smjrJobs[smjrKey(req.JobCategory, req.JobName)]; j != nil {
		return j, nil
	}
	return nil, sagemakerResErr(sagemakerErrNotFound, "Job %s of category %s does not exist.", req.JobName, req.JobCategory)
}

func smjrDescribeJob(st *sagemakerStore, req smjrNameReq, now time.Time) (any, *sagemakerResourceError) {
	j, err := st.smjrFind(req)
	if err != nil {
		return nil, err
	}
	j.advance(now)
	trans := make([]any, 0, len(j.Transitions))
	for _, t := range j.Transitions {
		item := map[string]any{"Status": t.Status, "StartTime": sagemakerEpoch(t.Start)}
		if !t.End.IsZero() {
			item["EndTime"] = sagemakerEpoch(t.End)
		}
		trans = append(trans, item)
	}
	out := map[string]any{"JobName": j.Name, "JobArn": j.ARN, "RoleArn": j.Role, "JobCategory": j.Category,
		"JobConfigSchemaVersion": j.SchemaVersion, "JobConfigDocument": j.Document,
		"CreationTime": sagemakerEpoch(j.Created), "LastModifiedTime": sagemakerEpoch(j.Modified),
		"JobStatus": j.Status, "SecondaryStatus": j.Secondary, "SecondaryStatusTransitions": trans,
		"Tags": st.tagsList(st.ensureTagsLocked(j.ARN))}
	if !j.End.IsZero() {
		out["EndTime"] = sagemakerEpoch(j.End)
	}
	if j.Failure != "" {
		out["FailureReason"] = j.Failure
	}
	return out, nil
}

func smjrStopJob(st *sagemakerStore, req smjrNameReq, now time.Time) (any, *sagemakerResourceError) {
	j, err := st.smjrFind(req)
	if err != nil {
		return nil, err
	}
	if j.Status != smjrStatusInProg {
		return nil, sagemakerResErr(sagemakerErrValidation, "Job %s is %s and can't be stopped.", j.Name, j.Status)
	}
	j.Status = "Stopping"
	j.moveTo("Stopping", now)
	return map[string]any{}, nil
}

func smjrDeleteJob(st *sagemakerStore, req smjrNameReq, _ time.Time) (any, *sagemakerResourceError) {
	j, err := st.smjrFind(req)
	if err != nil {
		return nil, err
	}
	if j.Status == smjrStatusInProg || j.Status == "Stopping" {
		return nil, sagemakerResErr(sagemakerErrInUse, "Job %s is %s; stop it before deleting it.", j.Name, j.Status)
	}
	delete(st.smjrJobs, smjrKey(j.Category, j.Name))
	delete(st.tags, j.ARN)
	st.smjrDocBytes -= len(j.Document)
	return map[string]any{}, nil
}

type smjrListReq struct {
	JobCategory, NextToken, NameContains, SortBy, SortOrder, StatusEquals string
	MaxResults                                                            int
	CreationTimeAfter, CreationTimeBefore                                 *sagemakerTimestamp
	LastModifiedTimeAfter, LastModifiedTimeBefore                         *sagemakerTimestamp
}

func smjrTimeOK(t time.Time, after, before *sagemakerTimestamp) bool {
	return (after == nil || t.After(after.Time)) && (before == nil || t.Before(before.Time))
}

func smjrListJobs(st *sagemakerStore, req smjrListReq, _ time.Time) (any, *sagemakerResourceError) {
	st.smjrInitLocked()
	var jobs []*smjrJob
	for _, j := range st.smjrJobs {
		if j.Category == req.JobCategory && strings.Contains(j.Name, req.NameContains) &&
			(req.StatusEquals == "" || j.Status == req.StatusEquals) &&
			smjrTimeOK(j.Created, req.CreationTimeAfter, req.CreationTimeBefore) &&
			smjrTimeOK(j.Modified, req.LastModifiedTimeAfter, req.LastModifiedTimeBefore) {
			jobs = append(jobs, j)
		}
	}
	desc := req.SortOrder != "Ascending"
	sort.Slice(jobs, func(a, b int) bool {
		x, y := jobs[a], jobs[b]
		if desc {
			x, y = y, x
		}
		switch {
		case req.SortBy == "Status" && x.Status != y.Status:
			return x.Status < y.Status
		case req.SortBy != "Name" && req.SortBy != "Status" && !x.Created.Equal(y.Created):
			return x.Created.Before(y.Created)
		}
		return x.Name < y.Name
	})
	start, end, next, err := sagemakerPage(len(jobs), req.NextToken, req.MaxResults)
	if err != nil {
		return nil, err
	}
	items := []any{}
	for _, j := range jobs[start:end] {
		item := map[string]any{"JobArn": j.ARN, "JobName": j.Name, "JobCategory": j.Category, "JobStatus": j.Status,
			"JobSecondaryStatus": j.Secondary, "CreationTime": sagemakerEpoch(j.Created), "LastModifiedTime": sagemakerEpoch(j.Modified)}
		if !j.End.IsZero() {
			item["EndTime"] = sagemakerEpoch(j.End)
		}
		items = append(items, item)
	}
	out := map[string]any{"JobSummaries": items}
	if next != "" {
		out["NextToken"] = next
	}
	return out, nil
}

type smtsrCreateReq struct {
	TrainingSessionName, RoleArn, ModelPackageGroupArn string
	LoraConfig, ModelConfig, OutputConfig, VpcConfig   map[string]any
	Tags                                               []sagemakerTag
}

type smtsrNameReq struct{ TrainingSessionName string }

func smtsrCreateSession(st *sagemakerStore, req smtsrCreateReq, now time.Time) (any, *sagemakerResourceError) {
	st.smjrInitLocked()
	if st.smtsrSessions[req.TrainingSessionName] != nil {
		return nil, sagemakerResErr(sagemakerErrInUse, "Training session %s already exists.", req.TrainingSessionName)
	}
	if len(st.smtsrSessions) >= smtsrMaxSessions {
		return nil, sagemakerResErr(sagemakerErrLimit, "Stackyard keeps at most %d training sessions.", smtsrMaxSessions)
	}
	if alpha, _ := req.LoraConfig["Alpha"].(float64); alpha > 1<<20 {
		return nil, sagemakerResErr(sagemakerErrValidation, "LoraConfig.Alpha must be at most %d.", 1<<20)
	}
	arn := sagemakerResourceARN("training-session", req.TrainingSessionName)
	sess := &smtsrSession{Name: req.TrainingSessionName, ARN: arn, Role: req.RoleArn, GroupArn: req.ModelPackageGroupArn,
		Status: smtsrStatusCreated, Created: now, Modified: now, Lora: req.LoraConfig, Model: req.ModelConfig,
		Output: req.OutputConfig, Vpc: req.VpcConfig, uid: fmt.Sprintf("%s#%d", arn, now.UnixNano())}
	st.smtsrSessions[sess.Name] = sess
	st.setTagsLocked(arn, req.Tags)
	return map[string]any{"TrainingSessionArn": arn}, nil
}

func (st *sagemakerStore) smtsrFind(name string) (*smtsrSession, *sagemakerResourceError) {
	st.smjrInitLocked()
	if sess := st.smtsrSessions[sagemakerNameFromARN(name, "training-session")]; sess != nil {
		return sess, nil
	}
	return nil, sagemakerResErr(sagemakerErrNotFound, "Training session %s does not exist.", name)
}

// advance moves a session one step each time it is described:
// Created -> Running, Stopping -> Stopped.
func (sess *smtsrSession) advance(now time.Time) {
	switch sess.Status {
	case smtsrStatusCreated:
		sess.Status, sess.Modified = smtsrStatusRunning, now
	case smtsrStatusStopping:
		sess.Status, sess.Modified, sess.End = smtsrStatusStopped, now, now
	}
}

func smtsrDescribeSession(st *sagemakerStore, req smtsrNameReq, now time.Time) (any, *sagemakerResourceError) {
	sess, err := st.smtsrFind(req.TrainingSessionName)
	if err != nil {
		return nil, err
	}
	sess.advance(now)
	// Stored config maps are never modified, so the response may share them
	// until it is marshalled under the lock.
	d := map[string]any{"TrainingSessionArn": sess.ARN, "TrainingSessionName": sess.Name,
		"TrainingSessionStatus": sess.Status, "CreationTime": sagemakerEpoch(sess.Created),
		"LastModifiedTime": sagemakerEpoch(sess.Modified), "RoleArn": sess.Role, "LoraConfig": sess.Lora,
		"ModelConfig": sess.Model, "OutputConfig": sess.Output, "LastReceivedSequenceNumber": sess.LastSequence,
		"BillableTokenUsage": map[string]any{"PrefillTokenCount": sess.Usage.Prefill,
			"SampleTokenCount": sess.Usage.Sample, "TrainingTokenCount": sess.Usage.Training},
		"Tags": st.tagsList(st.ensureTagsLocked(sess.ARN))}
	if sess.GroupArn != "" {
		d["ModelPackageGroupArn"] = sess.GroupArn
	}
	if sess.Vpc != nil {
		d["VpcConfig"] = sess.Vpc
	}
	if !sess.End.IsZero() {
		d["EndTime"] = sagemakerEpoch(sess.End)
	}
	if sess.Failure != "" {
		d["ErrorDetails"] = sess.Failure
	}
	return map[string]any{"TrainingSessionDetail": d}, nil
}

func smtsrStopSession(st *sagemakerStore, req smtsrNameReq, now time.Time) (any, *sagemakerResourceError) {
	sess, err := st.smtsrFind(req.TrainingSessionName)
	if err != nil {
		return nil, err
	}
	if sess.Status != smtsrStatusCreated && sess.Status != smtsrStatusRunning {
		return nil, sagemakerResErr(sagemakerErrValidation, "Training session %s is %s and can't be stopped.", sess.Name, sess.Status)
	}
	sess.Status, sess.Modified = smtsrStatusStopping, now
	return map[string]any{}, nil
}

func smtsrDeleteSession(st *sagemakerStore, req smtsrNameReq, _ time.Time) (any, *sagemakerResourceError) {
	sess, err := st.smtsrFind(req.TrainingSessionName)
	if err != nil {
		return nil, err
	}
	delete(st.smtsrSessions, sess.Name)
	delete(st.tags, sess.ARN)
	return map[string]any{}, nil
}

type smtsrListReq struct {
	NextToken, NameContains, StatusEquals string
	MaxResults                            int
	CreationTimeAfter, CreationTimeBefore *sagemakerTimestamp
}

func smtsrListSessions(st *sagemakerStore, req smtsrListReq, _ time.Time) (any, *sagemakerResourceError) {
	st.smjrInitLocked()
	keep := map[string]*smtsrSession{}
	for name, sess := range st.smtsrSessions {
		if strings.Contains(name, req.NameContains) && (req.StatusEquals == "" || sess.Status == req.StatusEquals) &&
			smjrTimeOK(sess.Created, req.CreationTimeAfter, req.CreationTimeBefore) {
			keep[name] = sess
		}
	}
	names := sagemakerSortNames(keep, true, true, func(s *smtsrSession) time.Time { return s.Created })
	start, end, next, err := sagemakerPage(len(names), req.NextToken, req.MaxResults)
	if err != nil {
		return nil, err
	}
	items := []any{}
	for _, name := range names[start:end] {
		sess := keep[name]
		items = append(items, map[string]any{"TrainingSessionArn": sess.ARN, "TrainingSessionStatus": sess.Status,
			"CreationTime": sagemakerEpoch(sess.Created), "LastModifiedTime": sagemakerEpoch(sess.Modified)})
	}
	out := map[string]any{"TrainingSessionSummaries": items}
	if next != "" {
		out["NextToken"] = next
	}
	return out, nil
}

// smjrJobView is what SageMaker Job Runtime learns about a job.
type smjrJobView struct {
	uid, category, status string
}

// smjrJobByARN looks up the job an ARN names (arn:...:job/<category>/<name>).
func (s *sagemakerStore) smjrJobByARN(arn string) (smjrJobView, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.smjrInitLocked()
	_, key, ok := strings.Cut(arn, ":job/")
	if !ok {
		return smjrJobView{}, false
	}
	j := s.smjrJobs[key]
	if j == nil || j.ARN != arn {
		return smjrJobView{}, false
	}
	return smjrJobView{uid: j.uid, category: j.Category, status: j.Status}, true
}

// smtsrUseErr is why a training session can't take a runtime operation.
type smtsrUseErr struct {
	notFound bool
	msg      string
}

// smtsrUse admits a runtime operation on a session: the session must be
// Created or Running (it becomes Running), seq (when not 0) must be the next
// sequence number, and usage is added to its billable token counts. It
// returns the session's identity and base model.
func (s *sagemakerStore) smtsrUse(name string, seq int64, usage smtsrUsage) (string, string, *smtsrUseErr) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.smjrInitLocked()
	sess := s.smtsrSessions[name]
	if sess == nil {
		return "", "", &smtsrUseErr{true, fmt.Sprintf("Training session %s does not exist.", name)}
	}
	if sess.Status != smtsrStatusCreated && sess.Status != smtsrStatusRunning {
		return "", "", &smtsrUseErr{false, fmt.Sprintf("Training session %s is %s.", name, sess.Status)}
	}
	if seq != 0 && seq != sess.LastSequence+1 {
		return "", "", &smtsrUseErr{false, fmt.Sprintf("Expected sequence number %d, got %d.", sess.LastSequence+1, seq)}
	}
	now := time.Now().UTC()
	if sess.Status == smtsrStatusCreated {
		sess.Status = smtsrStatusRunning
	}
	if seq != 0 {
		sess.LastSequence = seq
	}
	sess.Usage.Prefill += usage.Prefill
	sess.Usage.Sample += usage.Sample
	sess.Usage.Training += usage.Training
	sess.Modified = now
	uid, base := sess.identity()
	return uid, base, nil
}

// identity is a session's runtime key (unique per creation, ending in the
// model package group its saves go to) and its base model.
func (sess *smtsrSession) identity() (string, string) {
	base, _ := sess.Model["BaseModelArn"].(string)
	group := sess.Name
	if sess.GroupArn != "" {
		group = sess.GroupArn[strings.LastIndex(sess.GroupArn, "/")+1:]
	}
	return sess.uid + "|" + group, base
}

// smtsrLookup finds a session's identity without admitting an operation.
func (s *sagemakerStore) smtsrLookup(name string) (string, string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.smjrInitLocked()
	sess := s.smtsrSessions[name]
	if sess == nil {
		return "", "", false
	}
	uid, base := sess.identity()
	return uid, base, true
}
