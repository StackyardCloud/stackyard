package server

import (
	"crypto/sha256"
	"encoding/json"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Speaker enrollment and fraudster registration jobs read a JSON manifest
// from Stackyard S3 when they start (each audio source is checked there
// too); they are SUBMITTED, IN_PROGRESS after the store delay and finish
// after twice the delay, when their requests are applied to the domain.
// EvaluateSession evaluates an Amazon Connect contact (Stackyard's Connect
// chat contacts) deterministically.

const (
	vidMaxManifest = 256 << 10
	vidMaxRequests = 100
)

// vidServicePrincipal is the principal Voice ID reads job data in S3 as;
// bucket policies are evaluated for it and for the caller.
const vidServicePrincipal = "voiceid.amazonaws.com"

var vidS3URI = regexp.MustCompile(`^s3://([a-z0-9][.\-a-z0-9]{1,61}[a-z0-9])/(.+)$`)
var vidCustomerID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*$`)

type vidJob struct {
	id, kind string // kind: "enroll" or "register"
	in       map[string]any
	created  time.Time
	requests []vidRequest
	failure  string // the whole job failed (manifest problems)
	applied  bool
	errors   int
}

type vidRequest struct {
	id, speaker, audio, problem string
}

// vidReadS3 reads an object for caller as Voice ID; a refused read and a
// missing object are indistinguishable to the caller.
func (s *Server) vidReadS3(caller s3Caller, bucket, key string) ([]byte, bool) {
	if !s.authorizeServiceS3As(caller, vidServicePrincipal, bucket, key, "s3:GetObject") {
		return nil, false
	}
	obj, err := s.s3.GetObject(bucket, key)
	return obj.Body, err == nil
}

// vidReadManifest loads and parses a job manifest from S3 (called unlocked),
// checking every read against the caller's and Voice ID's S3 permissions.
func (s *Server) vidReadManifest(caller s3Caller, uri, listKey string) ([]vidRequest, string) {
	m := vidS3URI.FindStringSubmatch(uri)
	if m == nil {
		return nil, "InputDataConfig.S3Uri must name an S3 object"
	}
	body, ok := s.vidReadS3(caller, m[1], m[2])
	if !ok {
		return nil, "the manifest " + uri + " cannot be read"
	}
	if len(body) > vidMaxManifest {
		return nil, "the manifest is larger than 256 KiB"
	}
	var doc map[string]json.RawMessage
	var items []map[string]any
	if json.Unmarshal(body, &doc) != nil || json.Unmarshal(doc[listKey], &items) != nil {
		return nil, "the manifest must be a JSON document with a " + listKey + " list"
	}
	if len(items) == 0 || len(items) > vidMaxRequests {
		return nil, "the manifest must hold 1 to 100 requests"
	}
	out := make([]vidRequest, 0, len(items))
	for i, item := range items {
		req := vidRequest{id: vidStr(item, "RequestId"), speaker: vidStr(item, "SpeakerId"), audio: vidStr(item, "AudioSourceUri")}
		if req.id == "" {
			req.id = "request-" + strconv.Itoa(i+1)
		}
		if a := vidS3URI.FindStringSubmatch(req.audio); a == nil {
			req.problem = "AudioSourceUri must name an S3 object"
		} else if _, ok := s.vidReadS3(caller, a[1], a[2]); !ok {
			req.problem = "audio " + req.audio + " cannot be read"
		}
		if listKey == "SpeakerEnrollmentRequests" && req.problem == "" && !vidCustomerID.MatchString(req.speaker) {
			req.problem = "SpeakerId must be a customer speaker ID"
		}
		out = append(out, req)
	}
	return out, ""
}

func (s *Server) vidStartJob(in map[string]any, kind, listKey, op string) (map[string]any, *vidErr) {
	requests, failure := s.vidReadManifest(s3CallerIn(in), vidStr(vidMap(in, "InputDataConfig"), "S3Uri"), listKey)
	in = lexm1Clone(in)
	delete(in, s3CallerKey)
	st, now := s.voiceID, time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	d, e := st.domainLocked(vidStr(in, "DomainId"), now)
	if e != nil {
		return nil, e
	}
	if id := st.tokenLocked(op, vidStr(in, "ClientToken")); id != "" && d.jobs[id] != nil {
		return map[string]any{"Job": d.jobs[id].out(d, st.delay, now)}, nil
	}
	cfg := vidJobConfig(in, kind)
	for _, item := range lexm1List(cfg, "WatchlistIds") {
		if id, _ := item.(string); d.watchlists[id] == nil {
			return nil, vidNotFound("WATCHLIST", "watchlist %s not found", id)
		}
	}
	if len(d.jobs) >= vidMaxJobs {
		return nil, vidQuota("a domain keeps at most %d jobs", vidMaxJobs)
	}
	job := &vidJob{id: vidID(), kind: kind, in: in, created: now, requests: requests, failure: failure}
	d.jobs[job.id] = job
	d.jobOrder = append(d.jobOrder, job.id)
	st.rememberTokenLocked(op, vidStr(in, "ClientToken"), job.id)
	st.settleJobsLocked(d, now)
	return map[string]any{"Job": job.out(d, st.delay, now)}, nil
}

// vidJobConfig is the job's configuration with its defaults filled in.
func vidJobConfig(in map[string]any, kind string) map[string]any {
	if kind == "register" {
		cfg := lexm1Clone(vidMap(in, "RegistrationConfig"))
		if cfg["DuplicateRegistrationAction"] == nil {
			cfg["DuplicateRegistrationAction"] = "SKIP"
		}
		if cfg["FraudsterSimilarityThreshold"] == nil {
			cfg["FraudsterSimilarityThreshold"] = float64(50)
		}
		return cfg
	}
	cfg := lexm1Clone(vidMap(in, "EnrollmentConfig"))
	if cfg["ExistingEnrollmentAction"] == nil {
		cfg["ExistingEnrollmentAction"] = "SKIP"
	}
	fraud := lexm1Clone(vidMap(cfg, "FraudDetectionConfig"))
	if fraud["FraudDetectionAction"] == nil {
		fraud["FraudDetectionAction"] = "FAIL"
	}
	if fraud["RiskThreshold"] == nil {
		fraud["RiskThreshold"] = float64(50)
	}
	cfg["FraudDetectionConfig"] = fraud
	return cfg
}

func (j *vidJob) status(delay time.Duration, now time.Time) (string, int) {
	switch {
	case now.Before(j.created.Add(delay)):
		return "SUBMITTED", 0
	case now.Before(j.created.Add(2 * delay)):
		return "IN_PROGRESS", 50
	case j.failure != "" || (len(j.requests) > 0 && j.errors == len(j.requests)):
		return "FAILED", 100
	case j.errors > 0:
		return "COMPLETED_WITH_ERRORS", 100
	}
	return "COMPLETED", 100
}

func (j *vidJob) out(d *vidDomain, delay time.Duration, now time.Time) map[string]any {
	status, pct := j.status(delay, now)
	out := map[string]any{"JobId": j.id, "DomainId": d.id, "JobStatus": status, "CreatedAt": vidEpoch(j.created),
		"DataAccessRoleArn": j.in["DataAccessRoleArn"], "InputDataConfig": j.in["InputDataConfig"], "OutputDataConfig": j.in["OutputDataConfig"],
		"JobProgress": map[string]any{"PercentComplete": float64(pct)}}
	if name := vidStr(j.in, "JobName"); name != "" {
		out["JobName"] = name
	}
	if j.kind == "register" {
		out["RegistrationConfig"] = vidJobConfig(j.in, j.kind)
	} else {
		out["EnrollmentConfig"] = vidJobConfig(j.in, j.kind)
	}
	if pct == 100 {
		out["EndedAt"] = vidEpoch(j.created.Add(2 * delay))
		switch msg := j.failure; {
		case msg != "":
			out["FailureDetails"] = map[string]any{"StatusCode": float64(400), "Message": msg}
		case j.errors > 0:
			var problems []string
			for _, r := range j.requests {
				if r.problem != "" {
					problems = append(problems, r.id+": "+r.problem)
				}
			}
			out["FailureDetails"] = map[string]any{"StatusCode": float64(400), "Message": strings.Join(problems, "; ")}
		}
	}
	return out
}

// settleJobsLocked applies every job whose time has come, oldest first.
func (st *vidStore) settleJobsLocked(d *vidDomain, now time.Time) {
	for _, id := range d.jobOrder {
		j := d.jobs[id]
		if j == nil || j.applied || now.Before(j.created.Add(2*st.delay)) {
			continue
		}
		j.applied = true
		if j.failure != "" {
			continue
		}
		at := j.created.Add(2 * st.delay)
		for i := range j.requests {
			r := &j.requests[i]
			if r.problem == "" {
				if j.kind == "register" {
					r.problem = d.registerLocked(j, r, at)
				} else {
					r.problem = d.enrollLocked(j, r, at)
				}
			}
			if r.problem != "" {
				j.errors++
			}
		}
	}
}

// fraudsterByAudio finds a fraudster registered from the same audio, in any
// of watchlists (any watchlist when none is given).
func (d *vidDomain) fraudsterByAudio(audio string, watchlists []string) *vidFraudster {
	for _, id := range lexm1SortedKeys(d.fraudsters) {
		f := d.fraudsters[id]
		if f.audio != audio {
			continue
		}
		for _, wl := range f.watchlists {
			if len(watchlists) == 0 || containsString(watchlists, wl) {
				return f
			}
		}
	}
	return nil
}

func (d *vidDomain) jobWatchlists(cfg map[string]any) []string {
	ids := lcoreStrings(lexm1List(cfg, "WatchlistIds"))
	if len(ids) == 0 {
		ids = []string{d.defaultWatchlist}
	}
	return ids
}

func (d *vidDomain) enrollLocked(j *vidJob, r *vidRequest, at time.Time) string {
	cfg := vidJobConfig(j.in, j.kind)
	fraud := vidMap(cfg, "FraudDetectionConfig")
	sp := d.speaker(r.speaker)
	switch {
	case sp != nil && sp.status == "OPTED_OUT":
		return "speaker " + r.speaker + " has opted out"
	case sp != nil && sp.status == "ENROLLED" && vidStr(cfg, "ExistingEnrollmentAction") == "SKIP":
		return ""
	}
	if vidStr(fraud, "FraudDetectionAction") == "FAIL" && d.fraudsterByAudio(r.audio, d.jobWatchlists(fraud)) != nil {
		return "the audio matches a known fraudster"
	}
	if sp == nil {
		var e *vidErr
		if sp, e = d.newSpeakerLocked(r.speaker, at); e != nil {
			return e.msg
		}
	}
	sp.status, sp.audio, sp.updated = "ENROLLED", r.audio, at
	return ""
}

func (d *vidDomain) registerLocked(j *vidJob, r *vidRequest, at time.Time) string {
	cfg := vidJobConfig(j.in, j.kind)
	watchlists := d.jobWatchlists(cfg)
	for _, id := range watchlists {
		if d.watchlists[id] == nil {
			return "watchlist " + id + " no longer exists"
		}
	}
	if vidStr(cfg, "DuplicateRegistrationAction") == "SKIP" {
		if f := d.fraudsterByAudio(r.audio, nil); f != nil {
			for _, id := range watchlists {
				if !containsString(f.watchlists, id) {
					f.watchlists = append(append([]string{}, f.watchlists...), id)
				}
			}
			sort.Strings(f.watchlists)
			return ""
		}
	}
	if len(d.fraudsters) >= vidMaxFraudsters {
		return "the domain holds the maximum number of fraudsters"
	}
	f := &vidFraudster{id: "id#" + vidID(), audio: r.audio, watchlists: append([]string{}, watchlists...), created: at}
	d.fraudsters[f.id] = f
	return ""
}

func (s *Server) vidStartEnrollmentJob(in map[string]any) (map[string]any, *vidErr) {
	return s.vidStartJob(in, "enroll", "SpeakerEnrollmentRequests", "StartSpeakerEnrollmentJob")
}

func (s *Server) vidStartRegistrationJob(in map[string]any) (map[string]any, *vidErr) {
	if len(lexm1List(vidMap(in, "RegistrationConfig"), "WatchlistIds")) > 1 {
		return nil, vidValidation("RegistrationConfig takes at most one watchlist")
	}
	return s.vidStartJob(in, "register", "FraudsterRegistrationRequests", "StartFraudsterRegistrationJob")
}

func (s *Server) vidDescribeJob(in map[string]any, kind string) (map[string]any, *vidErr) {
	st, now := s.voiceID, time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	d, e := st.domainLocked(vidStr(in, "DomainId"), now)
	if e != nil {
		return nil, e
	}
	j := d.jobs[vidStr(in, "JobId")]
	if j == nil || j.kind != kind {
		return nil, vidNotFound("BATCH_JOB", "job %s not found", vidStr(in, "JobId"))
	}
	return map[string]any{"Job": j.out(d, st.delay, now)}, nil
}

func (s *Server) vidListJobs(in map[string]any, kind string) (map[string]any, *vidErr) {
	st, now := s.voiceID, time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	d, e := st.domainLocked(vidStr(in, "DomainId"), now)
	if e != nil {
		return nil, e
	}
	var items []any
	for _, id := range d.jobOrder {
		j := d.jobs[id]
		if j == nil || j.kind != kind {
			continue
		}
		out := j.out(d, st.delay, now)
		if want := vidStr(in, "JobStatus"); want == "" || out["JobStatus"] == want {
			items = append(items, out)
		}
	}
	return vidPaged(in, "JobSummaries", items)
}

func (s *Server) vidDescribeEnrollmentJob(in map[string]any) (map[string]any, *vidErr) {
	return s.vidDescribeJob(in, "enroll")
}

func (s *Server) vidDescribeRegistrationJob(in map[string]any) (map[string]any, *vidErr) {
	return s.vidDescribeJob(in, "register")
}

func (s *Server) vidListEnrollmentJobs(in map[string]any) (map[string]any, *vidErr) {
	return s.vidListJobs(in, "enroll")
}

func (s *Server) vidListRegistrationJobs(in map[string]any) (map[string]any, *vidErr) {
	return s.vidListJobs(in, "register")
}

// vidContact is what Voice ID needs from a Connect contact.
type vidContact struct {
	id, customer   string
	started, ended time.Time
	speech         int // characters the customer said
}

// vidConnectContact reads a Connect chat contact under the chat store's
// lock (never while holding the Voice ID lock).
func (s *Server) vidConnectContact(id string) (vidContact, bool) {
	st := s.connectParticipant
	st.mu.Lock()
	defer st.mu.Unlock()
	chat := st.chats[id]
	if chat == nil {
		return vidContact{}, false
	}
	c := vidContact{id: id, started: chat.started, ended: chat.ended}
	for _, p := range chat.participants {
		if p.role == "CUSTOMER" {
			c.customer = p.displayName
			break
		}
	}
	for _, item := range chat.items {
		if item.typ == "MESSAGE" && item.participant != nil && item.participant.role == "CUSTOMER" {
			c.speech += len(item.content)
		}
	}
	return c, true
}

// vidSessionContact maps a session name (a Connect contact ID) or a session
// ID issued earlier to the contact ID.
func (st *vidStore) vidSessionContact(domainID, nameOrID string) string {
	if !strings.HasPrefix(nameOrID, "id#") {
		return nameOrID
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if d := st.domains[domainID]; d != nil {
		for contact, id := range d.sessions {
			if id == nameOrID {
				return contact
			}
		}
	}
	return ""
}

// EvaluateSession scores a Connect contact: the customer's display name is
// the customer speaker ID; scores derive from a digest of domain, contact
// and speaker, and a speaker enrolled from a registered fraudster's audio is
// a known fraudster. Under 10 characters of customer speech is not enough.
func (s *Server) vidEvaluateSession(in map[string]any) (map[string]any, *vidErr) {
	domainID := vidStr(in, "DomainId")
	contactID := s.voiceID.vidSessionContact(domainID, vidStr(in, "SessionNameOrId"))
	contact, ok := s.vidConnectContact(contactID)
	st, now := s.voiceID, time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	d, e := st.domainLocked(domainID, now)
	if e != nil {
		return nil, e
	}
	if !ok {
		return nil, vidNotFound("SESSION", "session %s not found", vidStr(in, "SessionNameOrId"))
	}
	sessionID := d.sessions[contact.id]
	if sessionID == "" {
		if len(d.sessions) >= vidMaxSessions {
			return nil, vidQuota("a domain keeps at most %d sessions", vidMaxSessions)
		}
		sessionID = "id#" + vidID()
		d.sessions[contact.id] = sessionID
	}
	ended := now
	streaming := "ONGOING"
	if !contact.ended.IsZero() {
		ended, streaming = contact.ended, "ENDED"
	}
	sum := sha256.Sum256([]byte(d.id + "\x00" + contact.id + "\x00" + contact.customer))
	auth := map[string]any{"AuthenticationResultId": vidID(), "AudioAggregationStartedAt": vidEpoch(contact.started),
		"AudioAggregationEndedAt": vidEpoch(ended), "Configuration": map[string]any{"AcceptanceThreshold": float64(90)}}
	fraud := map[string]any{"FraudDetectionResultId": vidID(), "AudioAggregationStartedAt": vidEpoch(contact.started),
		"AudioAggregationEndedAt": vidEpoch(ended), "Configuration": map[string]any{"RiskThreshold": float64(50), "WatchlistId": d.defaultWatchlist}}
	sp := d.speaker(contact.customer)
	if sp != nil {
		sp.accessed = now
		auth["GeneratedSpeakerId"] = sp.generated
	}
	if vidCustomerID.MatchString(contact.customer) {
		auth["CustomerSpeakerId"] = contact.customer
	}
	switch {
	case contact.speech < 10:
		auth["Decision"], fraud["Decision"] = "NOT_ENOUGH_SPEECH", "NOT_ENOUGH_SPEECH"
	default:
		auth["Decision"] = vidAuthenticate(sp, contact.customer, sum, auth)
		vidDetectFraud(d, sp, sum, fraud)
	}
	return map[string]any{"DomainId": d.id, "SessionId": sessionID, "SessionName": contact.id, "StreamingStatus": streaming,
		"AuthenticationResult": auth, "FraudDetectionResult": fraud}, nil
}

func vidAuthenticate(sp *vidSpeaker, customer string, sum [32]byte, auth map[string]any) string {
	switch {
	case !vidCustomerID.MatchString(customer):
		return "SPEAKER_ID_NOT_PROVIDED"
	case sp == nil || sp.status == "PENDING":
		return "SPEAKER_NOT_ENROLLED"
	case sp.status == "OPTED_OUT":
		return "SPEAKER_OPTED_OUT"
	case sp.status == "EXPIRED":
		return "SPEAKER_EXPIRED"
	}
	score := 70 + int(sum[0])%31
	auth["Score"] = float64(score)
	if score >= 90 {
		return "ACCEPT"
	}
	return "REJECT"
}

func vidDetectFraud(d *vidDomain, sp *vidSpeaker, sum [32]byte, fraud map[string]any) {
	risk := int(sum[1]) % 30
	known := map[string]any{}
	if sp != nil && sp.audio != "" {
		if f := d.fraudsterByAudio(sp.audio, []string{d.defaultWatchlist}); f != nil {
			risk, known["GeneratedFraudsterId"] = 100, f.id
		}
	}
	known["RiskScore"] = float64(risk)
	spoof := float64(int(sum[2]) % 20)
	reasons := []any{}
	if risk >= 50 {
		reasons = append(reasons, "KNOWN_FRAUDSTER")
	}
	fraud["Decision"] = "LOW_RISK"
	if len(reasons) > 0 {
		fraud["Decision"] = "HIGH_RISK"
		fraud["Reasons"] = reasons
	}
	fraud["RiskDetails"] = map[string]any{"KnownFraudsterRisk": known, "VoiceSpoofingRisk": map[string]any{"RiskScore": spoof}}
}
