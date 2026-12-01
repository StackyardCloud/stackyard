package server

import (
	"sort"
	"strings"
	"sync"
	"time"
)

// Voice ID state: domains (with a default watchlist), watchlists, speakers
// and fraudsters (created by jobs, see voiceid_jobs.go), and session
// evaluations. One lock; every output map is built under it.

const (
	vidMaxDomains    = 20
	vidMaxWatchlists = 5 // per domain, the default one included
	vidMaxSpeakers   = 1000
	vidMaxFraudsters = 1000
	vidMaxJobs       = 200
	vidMaxSessions   = 1000
	vidMaxTags       = 50
	vidMaxTokens     = 1000
	vidDefaultDelay  = 500 * time.Millisecond
	vidRegion        = "us-east-1"
	vidAccount       = "123456789012"
)

type vidStore struct {
	mu      sync.Mutex
	delay   time.Duration // each job phase and encryption key updates take this long
	domains map[string]*vidDomain
	tokens  map[string]string // client token -> created resource ID
}

type vidDomain struct {
	id, name, description, kmsKey string
	created, updated              time.Time
	oldKey, sseMessage            string
	sseDone                       time.Time // zero when no key update ever ran
	defaultWatchlist              string
	watchlists                    map[string]*vidWatchlist
	speakers                      map[string]*vidSpeaker // by generated ID
	byCustomer                    map[string]string      // customer speaker ID -> generated ID
	fraudsters                    map[string]*vidFraudster
	jobs                          map[string]*vidJob
	jobOrder                      []string
	sessions                      map[string]string // session name (contact ID) -> session ID
	tags                          map[string]string
}

type vidWatchlist struct {
	id, name, description string
	created, updated      time.Time
}

type vidSpeaker struct {
	generated, customer, status, audio string
	created, updated, accessed         time.Time
}

type vidFraudster struct {
	id, audio  string
	watchlists []string
	created    time.Time
}

func newVoiceIDStore() *vidStore {
	return &vidStore{delay: vidDefaultDelay, domains: map[string]*vidDomain{}, tokens: map[string]string{}}
}

func vidDomainArn(id string) string {
	return "arn:aws:voiceid:" + vidRegion + ":" + vidAccount + ":domain/" + id
}

// domainLocked returns the domain with its jobs and key update settled.
func (st *vidStore) domainLocked(id string, now time.Time) (*vidDomain, *vidErr) {
	d := st.domains[id]
	if d == nil {
		return nil, vidNotFound("DOMAIN", "domain %s not found", id)
	}
	st.settleJobsLocked(d, now)
	return d, nil
}

// token returns the resource a client token already created, if any.
func (st *vidStore) tokenLocked(op, token string) string {
	if token == "" {
		return ""
	}
	return st.tokens[op+"\x00"+token]
}

func (st *vidStore) rememberTokenLocked(op, token, id string) {
	if token == "" {
		return
	}
	if len(st.tokens) >= vidMaxTokens {
		for k := range st.tokens {
			delete(st.tokens, k)
			break
		}
	}
	st.tokens[op+"\x00"+token] = id
}

func (d *vidDomain) out(now time.Time) map[string]any {
	out := map[string]any{"Arn": vidDomainArn(d.id), "DomainId": d.id, "Name": d.name, "DomainStatus": "ACTIVE",
		"CreatedAt": vidEpoch(d.created), "UpdatedAt": vidEpoch(d.updated),
		"ServerSideEncryptionConfiguration": map[string]any{"KmsKeyId": d.kmsKey},
		"WatchlistDetails":                  map[string]any{"DefaultWatchlistId": d.defaultWatchlist}}
	if d.description != "" {
		out["Description"] = d.description
	}
	if !d.sseDone.IsZero() {
		status := "COMPLETED"
		if now.Before(d.sseDone) {
			status = "IN_PROGRESS"
		}
		out["ServerSideEncryptionUpdateDetails"] = map[string]any{"OldKmsKeyId": d.oldKey, "UpdateStatus": status, "Message": d.sseMessage}
	}
	return out
}

// vidCheckKey confirms a KMS key exists in Stackyard KMS (called unlocked).
func (s *Server) vidCheckKey(cfg map[string]any) (string, *vidErr) {
	key := vidStr(cfg, "KmsKeyId")
	if _, err := s.kms.DescribeKey(key); err != nil {
		return "", vidValidation("KMS key %s is not usable: %v", key, err)
	}
	return key, nil
}

func (s *Server) vidCreateDomain(in map[string]any) (map[string]any, *vidErr) {
	key, e := s.vidCheckKey(vidMap(in, "ServerSideEncryptionConfiguration"))
	if e != nil {
		return nil, e
	}
	tags, e := vidMergeTags(nil, in["Tags"])
	if e != nil {
		return nil, e
	}
	st, now := s.voiceID, time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	if id := st.tokenLocked("CreateDomain", vidStr(in, "ClientToken")); id != "" && st.domains[id] != nil {
		return map[string]any{"Domain": st.domains[id].out(now)}, nil
	}
	if len(st.domains) >= vidMaxDomains {
		return nil, vidQuota("at most %d domains", vidMaxDomains)
	}
	d := &vidDomain{id: vidID(), name: vidStr(in, "Name"), description: vidStr(in, "Description"), kmsKey: key, created: now, updated: now,
		watchlists: map[string]*vidWatchlist{}, speakers: map[string]*vidSpeaker{}, byCustomer: map[string]string{},
		fraudsters: map[string]*vidFraudster{}, jobs: map[string]*vidJob{}, sessions: map[string]string{}, tags: tags}
	wl := &vidWatchlist{id: vidID(), name: "Default", description: "Default watchlist", created: now, updated: now}
	d.watchlists[wl.id], d.defaultWatchlist = wl, wl.id
	st.domains[d.id] = d
	st.rememberTokenLocked("CreateDomain", vidStr(in, "ClientToken"), d.id)
	return map[string]any{"Domain": d.out(now)}, nil
}

func (s *Server) vidDescribeDomain(in map[string]any) (map[string]any, *vidErr) {
	st, now := s.voiceID, time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	d, e := st.domainLocked(vidStr(in, "DomainId"), now)
	if e != nil {
		return nil, e
	}
	return map[string]any{"Domain": d.out(now)}, nil
}

// UpdateDomain replaces name and description; a new KMS key starts an
// encryption update (IN_PROGRESS for the store delay, then COMPLETED), and
// no other key change is accepted while one runs.
func (s *Server) vidUpdateDomain(in map[string]any) (map[string]any, *vidErr) {
	key, e := s.vidCheckKey(vidMap(in, "ServerSideEncryptionConfiguration"))
	if e != nil {
		return nil, e
	}
	st, now := s.voiceID, time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	d, e := st.domainLocked(vidStr(in, "DomainId"), now)
	if e != nil {
		return nil, e
	}
	if key != d.kmsKey {
		if now.Before(d.sseDone) {
			return nil, vidConflict("DOMAIN_LOCKED_FROM_ENCRYPTION_UPDATES", "an encryption key update is still in progress")
		}
		d.oldKey, d.kmsKey, d.sseDone = d.kmsKey, key, now.Add(st.delay)
		d.sseMessage = "Re-encrypting domain data with the new KMS key"
	}
	d.name, d.description, d.updated = vidStr(in, "Name"), vidStr(in, "Description"), now
	return map[string]any{"Domain": d.out(now)}, nil
}

func (s *Server) vidDeleteDomain(in map[string]any) (map[string]any, *vidErr) {
	st := s.voiceID
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.domains[vidStr(in, "DomainId")] == nil {
		return nil, vidNotFound("DOMAIN", "domain %s not found", vidStr(in, "DomainId"))
	}
	delete(st.domains, vidStr(in, "DomainId"))
	return nil, nil
}

func (s *Server) vidListDomains(in map[string]any) (map[string]any, *vidErr) {
	st, now := s.voiceID, time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	var items []any
	for _, id := range lexm1SortedKeys(st.domains) {
		items = append(items, st.domains[id].out(now))
	}
	return vidPaged(in, "DomainSummaries", items)
}

func (w *vidWatchlist) out(d *vidDomain) map[string]any {
	out := map[string]any{"WatchlistId": w.id, "DomainId": d.id, "Name": w.name, "DefaultWatchlist": w.id == d.defaultWatchlist,
		"CreatedAt": vidEpoch(w.created), "UpdatedAt": vidEpoch(w.updated)}
	if w.description != "" {
		out["Description"] = w.description
	}
	return out
}

func (d *vidDomain) watchlistByName(name string) *vidWatchlist {
	for _, w := range d.watchlists {
		if w.name == name {
			return w
		}
	}
	return nil
}

func (s *Server) vidCreateWatchlist(in map[string]any) (map[string]any, *vidErr) {
	st, now := s.voiceID, time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	d, e := st.domainLocked(vidStr(in, "DomainId"), now)
	if e != nil {
		return nil, e
	}
	if id := st.tokenLocked("CreateWatchlist", vidStr(in, "ClientToken")); id != "" && d.watchlists[id] != nil {
		return map[string]any{"Watchlist": d.watchlists[id].out(d)}, nil
	}
	if d.watchlistByName(vidStr(in, "Name")) != nil {
		return nil, vidConflict("CONCURRENT_CHANGES", "a watchlist named %s already exists", vidStr(in, "Name"))
	}
	if len(d.watchlists) >= vidMaxWatchlists {
		return nil, vidQuota("a domain has at most %d watchlists", vidMaxWatchlists)
	}
	w := &vidWatchlist{id: vidID(), name: vidStr(in, "Name"), description: vidStr(in, "Description"), created: now, updated: now}
	d.watchlists[w.id] = w
	st.rememberTokenLocked("CreateWatchlist", vidStr(in, "ClientToken"), w.id)
	return map[string]any{"Watchlist": w.out(d)}, nil
}

func (st *vidStore) watchlistLocked(in map[string]any, now time.Time) (*vidDomain, *vidWatchlist, *vidErr) {
	d, e := st.domainLocked(vidStr(in, "DomainId"), now)
	if e != nil {
		return nil, nil, e
	}
	w := d.watchlists[vidStr(in, "WatchlistId")]
	if w == nil {
		return nil, nil, vidNotFound("WATCHLIST", "watchlist %s not found", vidStr(in, "WatchlistId"))
	}
	return d, w, nil
}

func (s *Server) vidDescribeWatchlist(in map[string]any) (map[string]any, *vidErr) {
	st := s.voiceID
	st.mu.Lock()
	defer st.mu.Unlock()
	d, w, e := st.watchlistLocked(in, time.Now())
	if e != nil {
		return nil, e
	}
	return map[string]any{"Watchlist": w.out(d)}, nil
}

func (s *Server) vidUpdateWatchlist(in map[string]any) (map[string]any, *vidErr) {
	st, now := s.voiceID, time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	d, w, e := st.watchlistLocked(in, now)
	if e != nil {
		return nil, e
	}
	if name := vidStr(in, "Name"); name != "" && name != w.name {
		if w.id == d.defaultWatchlist {
			return nil, vidValidation("the default watchlist cannot be renamed")
		}
		if d.watchlistByName(name) != nil {
			return nil, vidConflict("CONCURRENT_CHANGES", "a watchlist named %s already exists", name)
		}
		w.name = name
	}
	if desc, ok := in["Description"].(string); ok {
		w.description = desc
	}
	w.updated = now
	return map[string]any{"Watchlist": w.out(d)}, nil
}

func (s *Server) vidDeleteWatchlist(in map[string]any) (map[string]any, *vidErr) {
	st := s.voiceID
	st.mu.Lock()
	defer st.mu.Unlock()
	d, w, e := st.watchlistLocked(in, time.Now())
	if e != nil {
		return nil, e
	}
	if w.id == d.defaultWatchlist {
		return nil, vidValidation("the default watchlist cannot be deleted")
	}
	for _, f := range d.fraudsters {
		if containsString(f.watchlists, w.id) {
			return nil, vidConflict("CANNOT_DELETE_NON_EMPTY_WATCHLIST", "watchlist %s still has fraudsters", w.id)
		}
	}
	delete(d.watchlists, w.id)
	return nil, nil
}

func (s *Server) vidListWatchlists(in map[string]any) (map[string]any, *vidErr) {
	st := s.voiceID
	st.mu.Lock()
	defer st.mu.Unlock()
	d, e := st.domainLocked(vidStr(in, "DomainId"), time.Now())
	if e != nil {
		return nil, e
	}
	var items []any
	for _, id := range lexm1SortedKeys(d.watchlists) {
		items = append(items, d.watchlists[id].out(d))
	}
	return vidPaged(in, "WatchlistSummaries", items)
}

func (sp *vidSpeaker) out(d *vidDomain) map[string]any {
	out := map[string]any{"DomainId": d.id, "GeneratedSpeakerId": sp.generated, "CustomerSpeakerId": sp.customer, "Status": sp.status,
		"CreatedAt": vidEpoch(sp.created), "UpdatedAt": vidEpoch(sp.updated)}
	if !sp.accessed.IsZero() {
		out["LastAccessedAt"] = vidEpoch(sp.accessed)
	}
	return out
}

// speaker finds a speaker by generated (id#...) or customer speaker ID.
func (d *vidDomain) speaker(id string) *vidSpeaker {
	if sp := d.speakers[id]; sp != nil {
		return sp
	}
	return d.speakers[d.byCustomer[id]]
}

func (st *vidStore) speakerLocked(in map[string]any, now time.Time) (*vidDomain, *vidSpeaker, *vidErr) {
	d, e := st.domainLocked(vidStr(in, "DomainId"), now)
	if e != nil {
		return nil, nil, e
	}
	sp := d.speaker(vidStr(in, "SpeakerId"))
	if sp == nil {
		return nil, nil, vidNotFound("SPEAKER", "speaker %s not found", vidStr(in, "SpeakerId"))
	}
	return d, sp, nil
}

func (s *Server) vidDescribeSpeaker(in map[string]any) (map[string]any, *vidErr) {
	st := s.voiceID
	st.mu.Lock()
	defer st.mu.Unlock()
	d, sp, e := st.speakerLocked(in, time.Now())
	if e != nil {
		return nil, e
	}
	return map[string]any{"Speaker": sp.out(d)}, nil
}

func (s *Server) vidDeleteSpeaker(in map[string]any) (map[string]any, *vidErr) {
	st := s.voiceID
	st.mu.Lock()
	defer st.mu.Unlock()
	d, sp, e := st.speakerLocked(in, time.Now())
	if e != nil {
		return nil, e
	}
	delete(d.speakers, sp.generated)
	delete(d.byCustomer, sp.customer)
	return nil, nil
}

func (s *Server) vidListSpeakers(in map[string]any) (map[string]any, *vidErr) {
	st := s.voiceID
	st.mu.Lock()
	defer st.mu.Unlock()
	d, e := st.domainLocked(vidStr(in, "DomainId"), time.Now())
	if e != nil {
		return nil, e
	}
	var items []any
	for _, id := range lexm1SortedKeys(d.speakers) {
		items = append(items, d.speakers[id].out(d))
	}
	return vidPaged(in, "SpeakerSummaries", items)
}

// newSpeakerLocked registers a speaker by customer ID (PENDING until enrolled).
func (d *vidDomain) newSpeakerLocked(customer string, now time.Time) (*vidSpeaker, *vidErr) {
	if len(d.speakers) >= vidMaxSpeakers {
		return nil, vidQuota("a domain holds at most %d speakers", vidMaxSpeakers)
	}
	sp := &vidSpeaker{generated: "id#" + vidID(), customer: customer, status: "PENDING", created: now, updated: now}
	d.speakers[sp.generated], d.byCustomer[customer] = sp, sp.generated
	return sp, nil
}

// OptOutSpeaker marks the speaker OPTED_OUT and drops its voiceprint,
// registering the speaker first when Voice ID has not seen it.
func (s *Server) vidOptOutSpeaker(in map[string]any) (map[string]any, *vidErr) {
	st, now := s.voiceID, time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	d, e := st.domainLocked(vidStr(in, "DomainId"), now)
	if e != nil {
		return nil, e
	}
	id := vidStr(in, "SpeakerId")
	sp := d.speaker(id)
	if sp == nil {
		if strings.HasPrefix(id, "id#") {
			return nil, vidNotFound("SPEAKER", "speaker %s not found", id)
		}
		if sp, e = d.newSpeakerLocked(id, now); e != nil {
			return nil, e
		}
	}
	sp.status, sp.audio, sp.updated = "OPTED_OUT", "", now
	return map[string]any{"Speaker": sp.out(d)}, nil
}

func (f *vidFraudster) out(d *vidDomain) map[string]any {
	return map[string]any{"DomainId": d.id, "GeneratedFraudsterId": f.id, "CreatedAt": vidEpoch(f.created), "WatchlistIds": lexm1StringsAny(f.watchlists)}
}

func (st *vidStore) fraudsterLocked(in map[string]any, now time.Time) (*vidDomain, *vidFraudster, *vidErr) {
	d, e := st.domainLocked(vidStr(in, "DomainId"), now)
	if e != nil {
		return nil, nil, e
	}
	f := d.fraudsters[vidStr(in, "FraudsterId")]
	if f == nil {
		return nil, nil, vidNotFound("FRAUDSTER", "fraudster %s not found", vidStr(in, "FraudsterId"))
	}
	return d, f, nil
}

func (s *Server) vidDescribeFraudster(in map[string]any) (map[string]any, *vidErr) {
	st := s.voiceID
	st.mu.Lock()
	defer st.mu.Unlock()
	d, f, e := st.fraudsterLocked(in, time.Now())
	if e != nil {
		return nil, e
	}
	return map[string]any{"Fraudster": f.out(d)}, nil
}

func (s *Server) vidDeleteFraudster(in map[string]any) (map[string]any, *vidErr) {
	st := s.voiceID
	st.mu.Lock()
	defer st.mu.Unlock()
	d, f, e := st.fraudsterLocked(in, time.Now())
	if e != nil {
		return nil, e
	}
	delete(d.fraudsters, f.id)
	return nil, nil
}

func (s *Server) vidListFraudsters(in map[string]any) (map[string]any, *vidErr) {
	st := s.voiceID
	st.mu.Lock()
	defer st.mu.Unlock()
	d, e := st.domainLocked(vidStr(in, "DomainId"), time.Now())
	if e != nil {
		return nil, e
	}
	wl := vidStr(in, "WatchlistId")
	if wl != "" && d.watchlists[wl] == nil {
		return nil, vidNotFound("WATCHLIST", "watchlist %s not found", wl)
	}
	var items []any
	for _, id := range lexm1SortedKeys(d.fraudsters) {
		if f := d.fraudsters[id]; wl == "" || containsString(f.watchlists, wl) {
			items = append(items, f.out(d))
		}
	}
	return vidPaged(in, "FraudsterSummaries", items)
}

func (s *Server) vidAssociateFraudster(in map[string]any) (map[string]any, *vidErr) {
	st, now := s.voiceID, time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	d, f, e := st.fraudsterLocked(in, now)
	if e != nil {
		return nil, e
	}
	wl := vidStr(in, "WatchlistId")
	if d.watchlists[wl] == nil {
		return nil, vidNotFound("WATCHLIST", "watchlist %s not found", wl)
	}
	if !containsString(f.watchlists, wl) {
		f.watchlists = append(append([]string{}, f.watchlists...), wl)
		sort.Strings(f.watchlists)
	}
	return map[string]any{"Fraudster": f.out(d)}, nil
}

func (s *Server) vidDisassociateFraudster(in map[string]any) (map[string]any, *vidErr) {
	st, now := s.voiceID, time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	d, f, e := st.fraudsterLocked(in, now)
	if e != nil {
		return nil, e
	}
	wl := vidStr(in, "WatchlistId")
	if !containsString(f.watchlists, wl) {
		return nil, vidNotFound("WATCHLIST", "fraudster %s is not in watchlist %s", f.id, wl)
	}
	if len(f.watchlists) == 1 {
		return nil, vidConflict("FRAUDSTER_MUST_BELONG_TO_AT_LEAST_ONE_WATCHLIST", "a fraudster must stay in at least one watchlist")
	}
	kept := []string{}
	for _, id := range f.watchlists {
		if id != wl {
			kept = append(kept, id)
		}
	}
	f.watchlists = kept
	return map[string]any{"Fraudster": f.out(d)}, nil
}

func vidMergeTags(current map[string]string, add any) (map[string]string, *vidErr) {
	out := make(map[string]string, len(current))
	for k, v := range current {
		out[k] = v
	}
	items, _ := add.([]any)
	for _, item := range items {
		tag, _ := item.(map[string]any)
		key := vidStr(tag, "Key")
		if strings.HasPrefix(strings.ToLower(key), "aws:") {
			return nil, vidValidation("tag keys may not start with aws:")
		}
		out[key] = vidStr(tag, "Value")
	}
	if len(out) > vidMaxTags {
		return nil, vidValidation("a domain takes at most %d tags", vidMaxTags)
	}
	return out, nil
}

// domainByArnLocked resolves a domain ARN (domains are the taggable resource).
func (st *vidStore) domainByArnLocked(arn string) (*vidDomain, *vidErr) {
	id, ok := strings.CutPrefix(arn, "arn:aws:voiceid:"+vidRegion+":"+vidAccount+":domain/")
	if d := st.domains[id]; ok && d != nil {
		return d, nil
	}
	return nil, vidNotFound("DOMAIN", "resource %s not found", arn)
}

func (s *Server) vidTagResource(in map[string]any) (map[string]any, *vidErr) {
	st := s.voiceID
	st.mu.Lock()
	defer st.mu.Unlock()
	d, e := st.domainByArnLocked(vidStr(in, "ResourceArn"))
	if e != nil {
		return nil, e
	}
	tags, e := vidMergeTags(d.tags, in["Tags"])
	if e != nil {
		return nil, e
	}
	d.tags = tags
	return nil, nil
}

func (s *Server) vidUntagResource(in map[string]any) (map[string]any, *vidErr) {
	st := s.voiceID
	st.mu.Lock()
	defer st.mu.Unlock()
	d, e := st.domainByArnLocked(vidStr(in, "ResourceArn"))
	if e != nil {
		return nil, e
	}
	drop := lcoreStrings(lexm1List(in, "TagKeys"))
	kept := map[string]string{}
	for k, v := range d.tags {
		if !containsString(drop, k) {
			kept[k] = v
		}
	}
	d.tags = kept
	return nil, nil
}

func (s *Server) vidListTags(in map[string]any) (map[string]any, *vidErr) {
	st := s.voiceID
	st.mu.Lock()
	defer st.mu.Unlock()
	d, e := st.domainByArnLocked(vidStr(in, "ResourceArn"))
	if e != nil {
		return nil, e
	}
	tags := []any{}
	for _, k := range lexm1SortedKeys(d.tags) {
		tags = append(tags, map[string]any{"Key": k, "Value": d.tags[k]})
	}
	return map[string]any{"Tags": tags}, nil
}
