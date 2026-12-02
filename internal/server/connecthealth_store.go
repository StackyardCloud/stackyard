package server

import (
	"crypto/rand"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Connect Health state. Domains own subscriptions, medical coding datasets
// (CREATING -> ACTIVE, DELETING -> gone), medical coding and patient insights
// jobs (SUBMITTED -> IN_PROGRESS -> SUCCEEDED), medical scribe sessions whose
// post-stream results go IN_PROGRESS -> COMPLETED, and feedback on those
// artifacts. Transitions are computed from elapsed time when read.

const (
	chlthMaxDomains  = 50
	chlthMaxPerKind  = 200 // datasets, subscriptions, jobs and sessions per domain
	chlthMaxFeedback = 1000
	chlthStep        = 300 * time.Millisecond
)

type chlthDomain struct {
	id, arn, name string
	doc           map[string]any // kmsKeyArn, webAppSetupConfiguration
	created       time.Time
	deleting      time.Time
	subs          map[string]*chlthSub
	datasets      map[string]*chlthDataset
	jobs          map[string]*chlthJob
	sessions      map[string]*chlthSession
	feedback      int
	bytes         int // stored job and session documents
}

type chlthSub struct {
	id, arn                          string
	active                           bool
	created, updated, activated, off time.Time
}

type chlthDataset struct {
	id, arn, name string
	config        map[string]any
	created       time.Time
	deleting      time.Time
}

type chlthJob struct {
	id, arn, kind string // kind: medical-coding-job or patient-insights-job
	doc           map[string]any
	created       time.Time
}

type chlthSession struct {
	id       string
	settings map[string]any
	config   map[string]any
	ended    bool
	created  time.Time
}

type chlthStore struct {
	mu      sync.Mutex
	domains map[string]*chlthDomain
	tags    map[string]map[string]string // by domain or subscription ARN
	bytes   int                          // sum of the domains' bytes
}

// chargeLocked counts a new document of size bytes against d and the store.
func (st *chlthStore) chargeLocked(d *chlthDomain, doc any) *ccmpErr {
	size := ccmpJSONSize(doc)
	if err := ccmpBudget(chlthAPI, st.bytes, 0, size); err != nil {
		return err
	}
	st.bytes += size
	d.bytes += size
	return nil
}

func newConnectHealthStore() *chlthStore {
	return &chlthStore{domains: map[string]*chlthDomain{}, tags: map[string]map[string]string{}}
}

const chlthAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

func chlthRandID(n int, alphabet string) string {
	var b strings.Builder
	for range n {
		i, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			i = big.NewInt(0)
		}
		b.WriteByte(alphabet[i.Int64()])
	}
	return b.String()
}

// domainLocked returns a live domain, dropping one whose deletion finished.
func (st *chlthStore) domainLocked(id string, now time.Time) (*chlthDomain, *ccmpErr) {
	d := st.domains[id]
	if d != nil && !d.deleting.IsZero() && now.Sub(d.deleting) >= chlthStep {
		delete(st.domains, id)
		delete(st.tags, d.arn)
		st.bytes -= d.bytes
		d = nil
	}
	if d == nil {
		return nil, chlthNotFound("domain %s not found", id)
	}
	return d, nil
}

func (st *chlthStore) activeDomainLocked(id string, now time.Time) (*chlthDomain, *ccmpErr) {
	d, err := st.domainLocked(id, now)
	if err == nil && !d.deleting.IsZero() {
		err = chlthConflict("domain %s is being deleted", id)
	}
	return d, err
}

func (d *chlthDomain) status() string {
	if d.deleting.IsZero() {
		return "ACTIVE"
	}
	return "DELETING"
}

// ---- domains ----

func (st *chlthStore) createDomain(in map[string]any) (map[string]any, *ccmpErr) {
	tags, terr := ccmpTagsFrom(chlthAPI, ccmpMap(in, "tags"))
	if terr != nil {
		return nil, terr
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now()
	for id := range st.domains {
		_, _ = st.domainLocked(id, now)
	}
	if len(st.domains) >= chlthMaxDomains {
		return nil, chlthQuota("at most %d domains", chlthMaxDomains)
	}
	id := "dom-" + chlthRandID(18, chlthAlphabet)
	d := &chlthDomain{
		id: id, arn: "arn:aws:health-agent:" + ccmpRegion + ":" + ccmpAccount + ":domain/" + id, name: ccmpStr(in, "name"),
		doc: apintSettings(in, "name", "tags"), created: now.UTC(),
		subs: map[string]*chlthSub{}, datasets: map[string]*chlthDataset{}, jobs: map[string]*chlthJob{}, sessions: map[string]*chlthSession{},
	}
	st.domains[id] = d
	st.tags[d.arn] = tags
	return st.domainOutLocked(d), nil
}

func (st *chlthStore) domainOutLocked(d *chlthDomain) map[string]any {
	out := map[string]any{"domainId": d.id, "arn": d.arn, "name": d.name, "status": d.status(), "createdAt": ccmpTime(d.created)}
	enc := map[string]any{"encryptionType": "AWS_OWNED_KEY"}
	if k := ccmpStr(d.doc, "kmsKeyArn"); k != "" {
		out["kmsKeyArn"] = k
		enc = map[string]any{"encryptionType": "CUSTOMER_MANAGED_KEY", "kmsKeyArn": k}
	}
	out["encryptionContext"] = enc
	if web := ccmpMap(d.doc, "webAppSetupConfiguration"); web != nil {
		out["webAppUrl"] = "https://" + d.id + ".health-agent." + ccmpRegion + ".on.aws"
		out["webAppConfiguration"] = map[string]any{
			"ehrRole": web["ehrRole"], "idcRegion": web["idcRegion"],
			"idcApplicationId": "apl-" + strings.TrimPrefix(d.id, "dom-"),
		}
	}
	return out
}

func (st *chlthStore) getDomain(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	d, err := st.domainLocked(ccmpStr(in, "domainId"), time.Now())
	if err != nil {
		return nil, err
	}
	out := st.domainOutLocked(d)
	out["tags"] = ccmpTagsOut(st.tags[d.arn])
	return out, nil
}

func (st *chlthStore) deleteDomain(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	d, err := st.activeDomainLocked(ccmpStr(in, "domainId"), time.Now())
	if err != nil {
		return nil, err
	}
	d.deleting = time.Now()
	for _, sub := range d.subs {
		delete(st.tags, sub.arn)
	}
	return map[string]any{"domainId": d.id, "arn": d.arn, "status": d.status()}, nil
}

func (st *chlthStore) listDomains(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now()
	var match []*chlthDomain
	for _, id := range ccmpSortedKeys(st.domains) {
		d, err := st.domainLocked(id, now)
		if err == nil && (ccmpStr(in, "status") == "" || ccmpStr(in, "status") == d.status()) {
			match = append(match, d)
		}
	}
	start, end, next, err := ccmpPage(chlthAPI, ccmpStr(in, "nextToken"), ccmpInt(in, "maxResults", 50), len(match))
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, end-start)
	for _, d := range match[start:end] {
		items = append(items, map[string]any{"domainId": d.id, "arn": d.arn, "name": d.name, "status": d.status(), "createdAt": ccmpTime(d.created)})
	}
	return chlthPageOut("domains", items, next), nil
}

func chlthPageOut(key string, items []any, next string) map[string]any {
	out := map[string]any{key: items}
	if next != "" {
		out["nextToken"] = next
	}
	return out
}

// ---- subscriptions ----

func (sub *chlthSub) out(domain string) map[string]any {
	status := "INACTIVE"
	if sub.active {
		status = "ACTIVE"
	}
	out := map[string]any{"domainId": domain, "subscriptionId": sub.id, "arn": sub.arn, "status": status,
		"createdAt": ccmpTime(sub.created), "lastUpdatedAt": ccmpTime(sub.updated)}
	if !sub.activated.IsZero() {
		out["activatedAt"] = ccmpTime(sub.activated)
	}
	if !sub.off.IsZero() {
		out["deactivatedAt"] = ccmpTime(sub.off)
	}
	return out
}

func (st *chlthStore) createSubscription(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now().UTC()
	d, err := st.activeDomainLocked(ccmpStr(in, "domainId"), now)
	if err != nil {
		return nil, err
	}
	if len(d.subs) >= chlthMaxPerKind {
		return nil, chlthQuota("at most %d subscriptions per domain", chlthMaxPerKind)
	}
	id := "sub-" + chlthRandID(21, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789")
	sub := &chlthSub{id: id, arn: d.arn + "/subscription/" + id, active: true, created: now, updated: now, activated: now}
	next := make(map[string]*chlthSub, len(d.subs)+1)
	for k, v := range d.subs {
		next[k] = v
	}
	next[id] = sub
	d.subs = next
	st.tags[sub.arn] = map[string]string{}
	return sub.out(d.id), nil
}

func (st *chlthStore) subLocked(in map[string]any) (*chlthDomain, *chlthSub, *ccmpErr) {
	d, err := st.domainLocked(ccmpStr(in, "domainId"), time.Now())
	if err != nil {
		return nil, nil, err
	}
	sub := d.subs[ccmpStr(in, "subscriptionId")]
	if sub == nil {
		return nil, nil, chlthNotFound("subscription %s not found", ccmpStr(in, "subscriptionId"))
	}
	return d, sub, nil
}

func (st *chlthStore) getSubscription(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	d, sub, err := st.subLocked(in)
	if err != nil {
		return nil, err
	}
	return map[string]any{"subscription": sub.out(d.id)}, nil
}

func (st *chlthStore) setSubscription(in map[string]any, active bool) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	d, sub, err := st.subLocked(in)
	if err != nil {
		return nil, err
	}
	if sub.active == active {
		return nil, chlthConflict("subscription %s is already %s", sub.id, map[bool]string{true: "active", false: "inactive"}[active])
	}
	now := time.Now().UTC()
	sub.active, sub.updated = active, now
	if active {
		sub.activated = now
	} else {
		sub.off = now
	}
	return map[string]any{"subscription": sub.out(d.id)}, nil
}

func (st *chlthStore) activateSubscription(in map[string]any) (map[string]any, *ccmpErr) {
	return st.setSubscription(in, true)
}

func (st *chlthStore) deactivateSubscription(in map[string]any) (map[string]any, *ccmpErr) {
	return st.setSubscription(in, false)
}

func (st *chlthStore) listSubscriptions(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	d, err := st.domainLocked(ccmpStr(in, "domainId"), time.Now())
	if err != nil {
		return nil, err
	}
	ids := ccmpSortedKeys(d.subs)
	start, end, next, perr := ccmpPage(chlthAPI, ccmpStr(in, "nextToken"), ccmpInt(in, "maxResults", 50), len(ids))
	if perr != nil {
		return nil, perr
	}
	items := make([]any, 0, end-start)
	for _, id := range ids[start:end] {
		items = append(items, d.subs[id].out(d.id))
	}
	return chlthPageOut("subscriptions", items, next), nil
}

// ---- datasets ----

func (ds *chlthDataset) status(now time.Time) string {
	switch {
	case !ds.deleting.IsZero():
		return "DELETING"
	case now.Sub(ds.created) < chlthStep:
		return "CREATING"
	}
	return "ACTIVE"
}

// datasetLocked returns a dataset, dropping one whose deletion finished.
func (st *chlthStore) datasetLocked(d *chlthDomain, id string, now time.Time) (*chlthDataset, *ccmpErr) {
	ds := d.datasets[id]
	if ds != nil && !ds.deleting.IsZero() && now.Sub(ds.deleting) >= chlthStep {
		next := make(map[string]*chlthDataset, len(d.datasets))
		for k, v := range d.datasets {
			if k != id {
				next[k] = v
			}
		}
		d.datasets, ds = next, nil
	}
	if ds == nil {
		return nil, chlthNotFound("dataset %s not found", id)
	}
	return ds, nil
}

func (st *chlthStore) createDataset(in map[string]any) (map[string]any, *ccmpErr) {
	if _, _, ok := ccmpUnion(ccmpMap(in, "config")); !ok {
		return nil, chlthInvalid("config must set exactly one member")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now().UTC()
	d, err := st.activeDomainLocked(ccmpStr(in, "domainId"), now)
	if err != nil {
		return nil, err
	}
	if len(d.datasets) >= chlthMaxPerKind {
		return nil, chlthQuota("at most %d datasets per domain", chlthMaxPerKind)
	}
	for _, ds := range d.datasets {
		if ds.name == ccmpStr(in, "name") && ds.deleting.IsZero() {
			return nil, chlthConflict("a dataset named %s already exists", ds.name)
		}
	}
	id := chlthRandID(12, chlthAlphabet)
	ds := &chlthDataset{id: id, arn: d.arn + "/dataset/" + id, name: ccmpStr(in, "name"), config: ccmpCopyMap(ccmpMap(in, "config")), created: now}
	next := make(map[string]*chlthDataset, len(d.datasets)+1)
	for k, v := range d.datasets {
		next[k] = v
	}
	next[id] = ds
	d.datasets = next
	return map[string]any{"arn": ds.arn, "datasetId": id, "type": "MEDICAL_CODING", "status": ds.status(now), "createdAt": ccmpTime(now)}, nil
}

func (ds *chlthDataset) summary(now time.Time) map[string]any {
	updated := ds.created.Add(chlthStep)
	if !ds.deleting.IsZero() {
		updated = ds.deleting
	} else if now.Sub(ds.created) < chlthStep {
		updated = ds.created
	}
	return map[string]any{"arn": ds.arn, "datasetId": ds.id, "name": ds.name, "type": "MEDICAL_CODING",
		"status": ds.status(now), "createdAt": ccmpTime(ds.created), "updatedAt": ccmpTime(updated)}
}

func (st *chlthStore) getDataset(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now()
	d, err := st.domainLocked(ccmpStr(in, "domainId"), now)
	if err != nil {
		return nil, err
	}
	ds, err := st.datasetLocked(d, ccmpStr(in, "datasetId"), now)
	if err != nil {
		return nil, err
	}
	out := ds.summary(now)
	out["config"] = ccmpCopyMap(ds.config)
	if ds.status(now) == "ACTIVE" {
		path := strings.TrimSuffix(ccmpStr(ccmpMap(ds.config, "medicalCoding"), "s3OutputPath"), "/")
		out["artifacts"] = map[string]any{"medicalCoding": map[string]any{"evaluationS3Uri": path + "/" + ds.id + "/evaluation.json"}}
	}
	return out, nil
}

func (st *chlthStore) deleteDataset(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now()
	d, err := st.domainLocked(ccmpStr(in, "domainId"), now)
	if err != nil {
		return nil, err
	}
	ds, err := st.datasetLocked(d, ccmpStr(in, "datasetId"), now)
	if err != nil {
		return nil, err
	}
	if !ds.deleting.IsZero() {
		return nil, chlthConflict("dataset %s is already being deleted", ds.id)
	}
	ds.deleting = now
	return map[string]any{"arn": ds.arn, "datasetId": ds.id, "status": ds.status(now)}, nil
}

func (st *chlthStore) listDatasets(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now()
	d, err := st.domainLocked(ccmpStr(in, "domainId"), now)
	if err != nil {
		return nil, err
	}
	var match []*chlthDataset
	for _, id := range ccmpSortedKeys(d.datasets) {
		if ds, derr := st.datasetLocked(d, id, now); derr == nil {
			match = append(match, ds)
		}
	}
	start, end, next, perr := ccmpPage(chlthAPI, ccmpStr(in, "nextToken"), ccmpInt(in, "maxResults", 50), len(match))
	if perr != nil {
		return nil, perr
	}
	items := make([]any, 0, end-start)
	for _, ds := range match[start:end] {
		items = append(items, ds.summary(now))
	}
	return chlthPageOut("items", items, next), nil
}

// ---- jobs ----

func chlthJobStatus(created, now time.Time) string {
	switch age := now.Sub(created); {
	case age < chlthStep:
		return "SUBMITTED"
	case age < 2*chlthStep:
		return "IN_PROGRESS"
	}
	return "SUCCEEDED"
}

func (st *chlthStore) startJob(in map[string]any, kind string, check func(d *chlthDomain, now time.Time) *ccmpErr) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now().UTC()
	d, err := st.activeDomainLocked(ccmpStr(in, "domainId"), now)
	if err != nil {
		return nil, err
	}
	if tok := ccmpStr(in, "clientToken"); tok != "" {
		for _, j := range d.jobs {
			if j.kind == kind && ccmpStr(j.doc, "clientToken") == tok {
				return map[string]any{"jobArn": j.arn, "jobId": j.id, "creationTime": ccmpTime(j.created)}, nil
			}
		}
	}
	if check != nil {
		if err := check(d, now); err != nil {
			return nil, err
		}
	}
	if len(d.jobs) >= chlthMaxPerKind {
		return nil, chlthQuota("at most %d jobs per domain", chlthMaxPerKind)
	}
	id := uuid.NewString()
	j := &chlthJob{id: id, arn: d.arn + "/" + kind + "/" + id, kind: kind, doc: apintSettings(in, "domainId"), created: now}
	j.doc["clientToken"] = in["clientToken"]
	if err := st.chargeLocked(d, j.doc); err != nil {
		return nil, err
	}
	next := make(map[string]*chlthJob, len(d.jobs)+1)
	for k, v := range d.jobs {
		next[k] = v
	}
	next[id] = j
	d.jobs = next
	return map[string]any{"jobArn": j.arn, "jobId": id, "creationTime": ccmpTime(now)}, nil
}

func (st *chlthStore) startMedicalCodingJob(in map[string]any) (map[string]any, *ccmpErr) {
	return st.startJob(in, "medical-coding-job", func(d *chlthDomain, now time.Time) *ccmpErr {
		id := ccmpStr(in, "datasetId")
		if id == "" {
			return nil
		}
		ds, err := st.datasetLocked(d, id, now)
		if err != nil {
			return err
		}
		if ds.status(now) != "ACTIVE" {
			return chlthConflict("dataset %s is %s", id, ds.status(now))
		}
		return nil
	})
}

func (st *chlthStore) startPatientInsightsJob(in map[string]any) (map[string]any, *ccmpErr) {
	src := ccmpMap(in, "inputDataConfig")
	if ccmpMap(src, "fhirServer") == nil && len(ccmpList(src, "s3Sources")) == 0 {
		return nil, chlthInvalid("inputDataConfig needs a fhirServer or s3Sources")
	}
	return st.startJob(in, "patient-insights-job", nil)
}

func (st *chlthStore) jobLocked(in map[string]any, kind string) (*chlthJob, *ccmpErr) {
	d, err := st.domainLocked(ccmpStr(in, "domainId"), time.Now())
	if err != nil {
		return nil, err
	}
	j := d.jobs[ccmpStr(in, "jobId")]
	if j == nil || j.kind != kind {
		return nil, chlthNotFound("job %s not found", ccmpStr(in, "jobId"))
	}
	return j, nil
}

func (st *chlthStore) jobOut(j *chlthJob, outKey string) map[string]any {
	now := time.Now()
	status := chlthJobStatus(j.created, now)
	out := ccmpCopyMap(j.doc)
	delete(out, "clientToken")
	out["jobId"], out["jobArn"], out["jobStatus"] = j.id, j.arn, status
	out["creationTime"] = ccmpTime(j.created)
	out["updatedTime"] = ccmpTime(j.created.Add(min(now.Sub(j.created), 2*chlthStep)))
	if status == "SUCCEEDED" {
		path := strings.TrimSuffix(ccmpStr(ccmpMap(j.doc, "outputDataConfig"), "s3OutputPath"), "/")
		out[outKey] = map[string]any{"uri": path + "/" + j.id + ".json"}
	}
	return out
}

func (st *chlthStore) getMedicalCodingJob(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	j, err := st.jobLocked(in, "medical-coding-job")
	if err != nil {
		return nil, err
	}
	return st.jobOut(j, "medicalCodingOutput"), nil
}

func (st *chlthStore) getPatientInsightsJob(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	j, err := st.jobLocked(in, "patient-insights-job")
	if err != nil {
		return nil, err
	}
	out := st.jobOut(j, "insightsOutput")
	// The FHIR OAuth token is a credential and is never returned.
	if fhir := ccmpMap(ccmpMap(out, "inputDataConfig"), "fhirServer"); fhir != nil {
		delete(fhir, "oauthToken")
	}
	return out, nil
}

// ---- medical scribe sessions ----

func (st *chlthStore) startScribeSession(settings, config map[string]any, ended bool) *ccmpErr {
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now().UTC()
	d, err := st.activeDomainLocked(ccmpStr(settings, "domainId"), now)
	if err != nil {
		return err
	}
	sub := d.subs[ccmpStr(settings, "subscriptionId")]
	if sub == nil {
		return chlthNotFound("subscription %s not found", ccmpStr(settings, "subscriptionId"))
	}
	if !sub.active {
		return chlthConflict("subscription %s is not active", sub.id)
	}
	id := ccmpStr(settings, "sessionId")
	if d.sessions[id] != nil {
		return chlthConflict("session %s already exists", id)
	}
	if len(d.sessions) >= chlthMaxPerKind {
		return chlthQuota("at most %d sessions per domain", chlthMaxPerKind)
	}
	if err := st.chargeLocked(d, config); err != nil {
		return err
	}
	next := make(map[string]*chlthSession, len(d.sessions)+1)
	for k, v := range d.sessions {
		next[k] = v
	}
	next[id] = &chlthSession{id: id, settings: ccmpCopyMap(settings), config: config, ended: ended, created: now}
	d.sessions = next
	return nil
}

func (st *chlthStore) getScribeSession(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	d, err := st.domainLocked(ccmpStr(in, "domainId"), time.Now())
	if err != nil {
		return nil, err
	}
	ses := d.sessions[ccmpStr(in, "sessionId")]
	if ses == nil || ccmpStr(ses.settings, "subscriptionId") != ccmpStr(in, "subscriptionId") {
		return nil, chlthNotFound("session %s not found", ccmpStr(in, "sessionId"))
	}
	out := ccmpCopyMap(ses.settings)
	post := ccmpMap(ses.config, "postStreamActionSettings")
	out["postStreamActionSettings"] = ccmpCopyMap(post)
	if defs, ok := ses.config["channelDefinitions"]; ok {
		out["channelDefinitions"] = ccmpCopy(defs)
	}
	ctx := ccmpMap(ses.config, "encounterContext")
	out["encounterContextProvided"] = ctx != nil
	out["medicalCodingContextProvided"] = ccmpMap(ctx, "medicalCodingContext") != nil
	out["streamStatus"] = "COMPLETED"
	out["streamCreationTime"] = ccmpTime(ses.created)
	out["streamEndTime"] = ccmpTime(ses.created)
	status := "IN_PROGRESS"
	if time.Since(ses.created) >= chlthStep {
		status = "COMPLETED"
	}
	base := strings.TrimSuffix(ccmpStr(post, "outputS3Uri"), "/") + "/" + ses.id + "/"
	result := func(name string) map[string]any {
		r := map[string]any{"status": status}
		if status == "COMPLETED" {
			r["outputLocation"] = base + name
		}
		return r
	}
	res := map[string]any{"clinicalNoteGenerationResult": map[string]any{
		"noteResult": result("clinical-note.json"), "transcriptResult": result("transcript.json"),
		"afterVisitSummaryResult": result("after-visit-summary.json"),
	}}
	if ccmpMap(post, "medicalCodeGenerationSettings")["enabled"] == true {
		res["medicalCodeGenerationResult"] = map[string]any{"medicalCodesResult": result("medical-codes.json")}
	}
	out["postStreamActionResult"] = res
	return map[string]any{"medicalScribeListeningSessionDetails": out}, nil
}

// ---- feedback ----

func (st *chlthStore) submitFeedback(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	d, err := st.activeDomainLocked(ccmpStr(in, "domainId"), time.Now())
	if err != nil {
		return nil, err
	}
	src := ccmpStr(in, "artifactSourceId")
	if d.sessions[src] == nil && d.jobs[src] == nil {
		return nil, chlthNotFound("artifact source %s not found", src)
	}
	if sub := ccmpStr(in, "subscriptionId"); sub != "" && d.subs[sub] == nil {
		return nil, chlthNotFound("subscription %s not found", sub)
	}
	if d.feedback >= chlthMaxFeedback {
		return nil, chlthQuota("at most %d feedback submissions per domain", chlthMaxFeedback)
	}
	d.feedback++
	return map[string]any{}, nil
}

// ---- tags ----

func (st *chlthStore) taggableLocked(arn string) *ccmpErr {
	if _, ok := st.tags[arn]; !ok {
		return chlthNotFound("resource %s not found", arn)
	}
	return nil
}

func (st *chlthStore) listTags(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	arn := ccmpStr(in, "resourceArn")
	if err := st.taggableLocked(arn); err != nil {
		return nil, err
	}
	return map[string]any{"tags": ccmpTagsOut(st.tags[arn])}, nil
}

func (st *chlthStore) tagResource(in map[string]any) (map[string]any, *ccmpErr) {
	add, terr := ccmpTagsFrom(chlthAPI, ccmpMap(in, "tags"))
	if terr != nil {
		return nil, terr
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	arn := ccmpStr(in, "resourceArn")
	if err := st.taggableLocked(arn); err != nil {
		return nil, err
	}
	merged, err := ccmpMergeTags(chlthAPI, st.tags[arn], add)
	if err != nil {
		return nil, err
	}
	st.tags[arn] = merged
	return map[string]any{}, nil
}

func (st *chlthStore) untagResource(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	arn := ccmpStr(in, "resourceArn")
	if err := st.taggableLocked(arn); err != nil {
		return nil, err
	}
	st.tags[arn] = ccmpWithoutTags(st.tags[arn], ccmpList(in, "tagKeys"))
	return map[string]any{}, nil
}
