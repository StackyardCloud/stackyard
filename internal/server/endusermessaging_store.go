package server

import (
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	eumAccount          = "123456789012"
	eumRegion           = "us-east-1"
	eumMaxBrands        = 1000
	eumMaxAttributes    = 100 // per brand profile
	eumMaxConfigs       = 1000
	eumMaxJobs          = 5000
	eumMaxVerifications = 1000
	eumMaxRegistrations = 1000 // created in SMS Voice v2 by this service
	eumMaxRegsPerBrand  = 100
	eumMaxMediaBytes    = 64 << 20
	eumMaxTags          = 50
	eumMaxTokens        = 1000
)

// eumJobTime is how long a brand profile job stays PROCESSING; tests shorten it.
var eumJobTime = time.Second

// eumStore keeps brand profiles, notify code configurations, jobs and
// pending verifications under one lock.
// ponytail: one mutex for the service.
type eumStore struct {
	mu            sync.Mutex
	brands        map[string]*eumBrand
	configs       map[string]*eumConfig
	jobs          map[string]*eumJob
	verifications []*eumVerification
	tokens        map[string]map[string]any // op+clientToken -> response
	mediaBytes    int64
	registrations int // created in SMS Voice v2
}

type eumTag struct{ key, value string }

type eumBrand struct {
	id, arn, name, token string
	protect              bool
	created, updated     time.Time
	attrs                map[string]*eumAttr
	regs                 []eumReg
	tags                 []eumTag
}

type eumAttr struct {
	name, typ, value, desc, category, contentType, mediaToken string
	body                                                      []byte
	created, updated                                          time.Time
}

type eumReg struct {
	id, typ string
	created time.Time
	smart   bool
}

type eumJob struct {
	id, op, brand string
	created       time.Time
	resources     []any
}

func newEndUserMessagingStore() *eumStore {
	return &eumStore{brands: map[string]*eumBrand{}, configs: map[string]*eumConfig{}, jobs: map[string]*eumJob{}, tokens: map[string]map[string]any{}}
}

func (st *eumStore) remembered(op, token string) map[string]any {
	if token == "" {
		return nil
	}
	if out := st.tokens[op+"\x00"+token]; out != nil {
		return slrCloneMap(out)
	}
	return nil
}

func (st *eumStore) remember(op, token string, out map[string]any) {
	if token != "" && len(st.tokens) < eumMaxTokens {
		st.tokens[op+"\x00"+token] = slrCloneMap(out)
	}
}

// media returns an attachment by its download token.
func (st *eumStore) media(token string) ([]byte, string, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if token == "" {
		return nil, "", false
	}
	for _, b := range st.brands {
		for _, a := range b.attrs {
			if a.mediaToken == token {
				return append([]byte(nil), a.body...), a.contentType, true
			}
		}
	}
	return nil, "", false
}

func eumTagList(tags []eumTag) []any {
	out := make([]any, 0, len(tags))
	for _, t := range tags {
		out = append(out, map[string]any{"key": t.key, "value": t.value})
	}
	return out
}

func eumParseTags(raw []any) ([]eumTag, *slrErr) {
	if len(raw) > eumMaxTags {
		return nil, eumInvalid("at most %d tags are allowed", eumMaxTags)
	}
	out := make([]eumTag, 0, len(raw))
	for _, item := range raw {
		m, _ := item.(map[string]any)
		k := slrStr(m, "key")
		if strings.HasPrefix(strings.ToLower(k), "aws:") {
			return nil, eumInvalid("tag key %q is reserved", k)
		}
		out = eumSetTag(out, eumTag{k, slrStr(m, "value")})
	}
	return out, nil
}

// eumSetTag returns tags with t set (a new slice).
func eumSetTag(tags []eumTag, t eumTag) []eumTag {
	out := append([]eumTag(nil), tags...)
	for i := range out {
		if out[i].key == t.key {
			out[i].value = t.value
			return out
		}
	}
	return append(out, t)
}

// tagged returns the tag list of a brand profile or notify code configuration ARN.
func (st *eumStore) tagged(arn string) (*[]eumTag, *slrErr) {
	for _, b := range st.brands {
		if b.arn == arn {
			return &b.tags, nil
		}
	}
	for _, c := range st.configs {
		if c.arn == arn {
			return &c.tags, nil
		}
	}
	return nil, eumNotFound("Resource", arn)
}

func (s *Server) eumTagResource(c slrCall) (map[string]any, *slrErr) {
	add, err := eumParseTags(slrList(c.in, "tags"))
	if err != nil {
		return nil, err
	}
	st := s.endUserMessaging
	st.mu.Lock()
	defer st.mu.Unlock()
	tags, err := st.tagged(slrStr(c.in, "resourceArn"))
	if err != nil {
		return nil, err
	}
	merged := *tags
	for _, t := range add {
		merged = eumSetTag(merged, t)
	}
	if len(merged) > eumMaxTags {
		return nil, eumQuota("a resource can have at most %d tags", eumMaxTags)
	}
	*tags = merged
	return map[string]any{}, nil
}

func (s *Server) eumUntagResource(c slrCall) (map[string]any, *slrErr) {
	st := s.endUserMessaging
	st.mu.Lock()
	defer st.mu.Unlock()
	tags, err := st.tagged(slrStr(c.in, "resourceArn"))
	if err != nil {
		return nil, err
	}
	drop := slrStrings(slrList(c.in, "tagKeys"))
	kept := make([]eumTag, 0, len(*tags))
	for _, t := range *tags {
		if !containsString(drop, t.key) {
			kept = append(kept, t)
		}
	}
	*tags = kept
	return map[string]any{}, nil
}

func (s *Server) eumListTags(c slrCall) (map[string]any, *slrErr) {
	st := s.endUserMessaging
	st.mu.Lock()
	defer st.mu.Unlock()
	tags, err := st.tagged(slrStr(c.in, "resourceArn"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"tags": eumTagList(*tags)}, nil
}

// --- jobs ---

func (j *eumJob) describe(now time.Time) map[string]any {
	status := "PROCESSING"
	updated := j.created
	if now.Sub(j.created) >= eumJobTime {
		status, updated = "SUCCESS", j.created.Add(eumJobTime)
	}
	out := map[string]any{"jobId": j.id, "status": status, "operationType": j.op, "createdAt": slrEpoch(j.created), "updatedAt": slrEpoch(updated), "resources": slrClone(j.resources)}
	if j.brand != "" {
		out["brandProfileId"] = j.brand
	}
	return out
}

// addJob records a job for op on brand about one resource; callers hold st.mu.
func (st *eumStore) addJob(op, brand, resourceType, resourceID, resourceArn string) (*eumJob, *slrErr) {
	if len(st.jobs) >= eumMaxJobs {
		return nil, eumQuota("at most %d jobs can exist", eumMaxJobs)
	}
	j := &eumJob{id: "job-" + slrHex(16), op: op, brand: brand, created: time.Now().UTC(),
		resources: []any{map[string]any{"resourceType": resourceType, "resourceId": resourceID, "resourceArn": resourceArn}}}
	st.jobs[j.id] = j
	return j, nil
}

func (s *Server) eumGetJob(c slrCall) (map[string]any, *slrErr) {
	st := s.endUserMessaging
	st.mu.Lock()
	defer st.mu.Unlock()
	j := st.jobs[slrStr(c.in, "jobId")]
	if j == nil {
		return nil, eumNotFound("Job", slrStr(c.in, "jobId"))
	}
	return j.describe(time.Now()), nil
}

func (s *Server) eumListJobs(c slrCall) (map[string]any, *slrErr) {
	st := s.endUserMessaging
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now()
	brand := slrStr(c.in, "brandProfileId")
	if b := st.brandLocked(brand); b != nil {
		brand = b.id
	}
	var list []*eumJob
	for _, j := range st.jobs {
		d := j.describe(now)
		if (brand == "" || j.brand == brand) && (slrStr(c.in, "operationType") == "" || j.op == slrStr(c.in, "operationType")) &&
			(slrStr(c.in, "status") == "" || d["status"] == slrStr(c.in, "status")) {
			list = append(list, j)
		}
	}
	sort.Slice(list, func(a, b int) bool {
		if !list[a].created.Equal(list[b].created) {
			return list[a].created.After(list[b].created)
		}
		return list[a].id < list[b].id
	})
	limit, _ := slrInt(c.in, "maxResults")
	start, end, next, err := slrPage(len(list), slrStr(c.in, "nextToken"), int(limit), 100)
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, end-start)
	for _, j := range list[start:end] {
		out = append(out, j.describe(now))
	}
	return map[string]any{"jobs": out, "nextToken": next}, nil
}
