package server

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// MediaConvert queues, presets and job templates share one record type:
// the conformed request members (camelCase, never mutated once stored;
// updates replace the map) plus bookkeeping callers can't set. The store
// also holds the account policy, associated certificates, tags, jobs and
// jobs queries, all under one lock.

const (
	mcvAccount        = "123456789012"
	mcvRegion         = "us-east-1"
	mcvDefaultQueue   = "Default"
	mcvMaxQueues      = 200
	mcvMaxPresets     = 500
	mcvMaxTemplates   = 500
	mcvMaxJobs        = 1000
	mcvMaxQueries     = 100
	mcvMaxCerts       = 100
	mcvMaxTags        = 50
	mcvMaxStoredBytes = 64 << 20
	mcvMaxReserved    = 100
	// mcvTotalConcurrentJobs is the account's on-demand concurrency; queues
	// with an explicit concurrentJobs allocate from it, the rest share the
	// unallocated remainder.
	mcvTotalConcurrentJobs = 100
	mcvMaxPage             = 20
)

var mcvKinds = map[string]int{"queues": mcvMaxQueues, "presets": mcvMaxPresets, "jobTemplates": mcvMaxTemplates}

type mcvResource struct {
	name, arn, typ   string
	fields           map[string]any
	created, updated time.Time
	size             int
}

type mcvStore struct {
	mu      sync.Mutex
	res     map[string]map[string]*mcvResource
	jobs    map[string]*mcvJob
	order   []string // job ids, oldest first
	tokens  map[string]string
	queries map[string]*mcvQuery
	qorder  []string
	tags    map[string]map[string]string
	certs   map[string]bool
	policy  map[string]any
	bytes   int
}

func newMediaConvertStore() *mcvStore {
	st := &mcvStore{res: map[string]map[string]*mcvResource{}, jobs: map[string]*mcvJob{}, tokens: map[string]string{},
		queries: map[string]*mcvQuery{}, tags: map[string]map[string]string{}, certs: map[string]bool{}}
	for kind := range mcvKinds {
		st.res[kind] = map[string]*mcvResource{}
	}
	epoch := time.Date(2017, 11, 27, 0, 0, 0, 0, time.UTC)
	st.res["queues"][mcvDefaultQueue] = &mcvResource{name: mcvDefaultQueue, arn: mcvARN("queues", mcvDefaultQueue), typ: "SYSTEM",
		fields: map[string]any{"status": "ACTIVE", "pricingPlan": "ON_DEMAND"}, created: epoch, updated: epoch}
	for kind, items := range map[string][]mcvSystemResource{"presets": mcvSystemPresets(), "jobTemplates": mcvSystemTemplates()} {
		for _, it := range items {
			// A JSON round trip gives the catalog the shapes decoded requests have.
			raw, _ := json.Marshal(it.fields)
			fields := map[string]any{}
			_ = json.Unmarshal(raw, &fields)
			st.res[kind][it.name] = &mcvResource{name: it.name, arn: mcvARN(kind, it.name), typ: "SYSTEM", fields: fields, created: epoch, updated: epoch}
		}
	}
	return st
}

func mcvARN(kind, name string) string {
	return "arn:aws:mediaconvert:" + mcvRegion + ":" + mcvAccount + ":" + kind + "/" + name
}

func mcvEpoch(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return float64(t.Unix())
}

// mcvKindOf maps an operation to the resource kind it acts on.
func mcvKindOf(op string) string {
	switch {
	case strings.HasSuffix(op, "Queue"), strings.HasSuffix(op, "Queues"):
		return "queues"
	case strings.HasSuffix(op, "Preset"), strings.HasSuffix(op, "Presets"):
		return "presets"
	}
	return "jobTemplates"
}

// mcvRefName accepts a resource name or its ARN.
func mcvRefName(kind, ref string) string {
	if rest, ok := strings.CutPrefix(ref, "arn:aws:mediaconvert:"); ok {
		if i := strings.Index(rest, ":"+kind+"/"); i >= 0 {
			return rest[i+len(kind)+2:]
		}
	}
	return ref
}

func (st *mcvStore) resourceOp(op string, in map[string]any) (map[string]any, *bdaErr) {
	kind := mcvKindOf(op)
	st.mu.Lock()
	defer st.mu.Unlock()
	switch {
	case strings.HasPrefix(op, "Create"):
		return st.create(kind, in)
	case strings.HasPrefix(op, "Update"):
		return st.update(kind, in)
	case strings.HasPrefix(op, "Get"):
		r := st.res[kind][fcStr(in, "Name")]
		if r == nil {
			return nil, mcvNotFound("%s %s does not exist", strings.TrimSuffix(kind, "s"), fcStr(in, "Name"))
		}
		return map[string]any{mcvSingular(kind): st.render(kind, r)}, nil
	case strings.HasPrefix(op, "Delete"):
		return st.remove(kind, fcStr(in, "Name"))
	}
	return st.list(kind, in)
}

func mcvSingular(kind string) string { return strings.TrimSuffix(kind, "s") }

// mcvFields copies the members a create or update may store.
func mcvFields(base, in map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(in))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range in {
		switch k {
		case "name", "Name", "tags", "reservationPlanSettings", s3CallerKey:
			continue
		}
		out[k] = v
	}
	return out
}

func (st *mcvStore) create(kind string, in map[string]any) (map[string]any, *bdaErr) {
	name := fcStr(in, "name")
	if name == "" || len(name) > 255 || strings.ContainsAny(name, "/\\") {
		return nil, mcvBad("name must be 1-255 characters without slashes")
	}
	if strings.HasPrefix(name, "System-") {
		return nil, mcvBad("names starting with System- are reserved for system %s", kind)
	}
	if st.res[kind][name] != nil {
		return nil, mcvConflict("a %s named %s already exists", mcvSingular(kind), name)
	}
	if len(st.res[kind]) >= mcvKinds[kind] {
		return nil, mcvQuota("Stackyard keeps at most %d %s", mcvKinds[kind], kind)
	}
	tags, terr := mcvTagMap(in["tags"], nil)
	if terr != nil {
		return nil, terr
	}
	now := time.Now().UTC()
	r := &mcvResource{name: name, arn: mcvARN(kind, name), typ: "CUSTOM", created: now, updated: now}
	fields, err := st.checkFields(kind, nil, mcvFields(nil, in), fcObj(in, "reservationPlanSettings"), now)
	if err != nil {
		return nil, err
	}
	if err := st.store(kind, r, fields); err != nil {
		return nil, err
	}
	if len(tags) > 0 {
		st.tags[r.arn] = tags
	}
	return map[string]any{mcvSingular(kind): st.render(kind, r)}, nil
}

func (st *mcvStore) update(kind string, in map[string]any) (map[string]any, *bdaErr) {
	r := st.res[kind][fcStr(in, "Name")]
	if r == nil {
		return nil, mcvNotFound("%s %s does not exist", mcvSingular(kind), fcStr(in, "Name"))
	}
	if r.typ == "SYSTEM" && kind != "queues" {
		return nil, mcvBad("system %s can't be changed", kind)
	}
	fields, err := st.checkFields(kind, r, mcvFields(r.fields, in), fcObj(in, "reservationPlanSettings"), time.Now().UTC())
	if err != nil {
		return nil, err
	}
	next := *r
	next.updated = time.Now().UTC()
	if err := st.store(kind, &next, fields); err != nil {
		return nil, err
	}
	return map[string]any{mcvSingular(kind): st.render(kind, &next)}, nil
}

// store saves r with fields, keeping the store-wide byte budget.
func (st *mcvStore) store(kind string, r *mcvResource, fields map[string]any) *bdaErr {
	raw, _ := json.Marshal(fields)
	old := 0
	if prev := st.res[kind][r.name]; prev != nil {
		old = prev.size
	}
	if st.bytes-old+len(raw) > mcvMaxStoredBytes {
		return mcvQuota("Stackyard keeps at most %d bytes of MediaConvert settings", mcvMaxStoredBytes)
	}
	st.bytes += len(raw) - old
	r.fields, r.size = fields, len(raw)
	st.res[kind][r.name] = r
	return nil
}

// checkFields validates a queue, preset or template as it will be stored.
func (st *mcvStore) checkFields(kind string, prev *mcvResource, f map[string]any, plan map[string]any, now time.Time) (map[string]any, *bdaErr) {
	switch kind {
	case "queues":
		return st.checkQueue(prev, f, plan, now)
	case "jobTemplates":
		if q := fcStr(f, "queue"); q != "" {
			name := mcvRefName("queues", q)
			if st.res["queues"][name] == nil {
				return nil, mcvBad("queue %s does not exist", q)
			}
			f["queue"] = mcvARN("queues", name)
		}
		if err := st.checkHops(f["hopDestinations"]); err != nil {
			return nil, err
		}
		if _, err := st.checkOutputGroups(fcObj(f, "settings")); err != nil {
			return nil, err
		}
	}
	return f, nil
}

func (st *mcvStore) checkQueue(prev *mcvResource, f map[string]any, plan map[string]any, now time.Time) (map[string]any, *bdaErr) {
	if fcStr(f, "status") == "" {
		f["status"] = "ACTIVE"
	}
	if fcStr(f, "pricingPlan") == "" {
		f["pricingPlan"] = "ON_DEMAND"
	}
	reserved := fcStr(f, "pricingPlan") == "RESERVED"
	if !reserved && plan != nil {
		return nil, mcvBad("reservationPlanSettings applies only to RESERVED queues")
	}
	if reserved {
		if prev == nil && plan == nil {
			return nil, mcvBad("a RESERVED queue needs reservationPlanSettings")
		}
		if _, ok := f["concurrentJobs"]; ok {
			return nil, mcvBad("concurrentJobs applies only to ON_DEMAND queues; reserved queues use reservedSlots")
		}
		if plan != nil {
			slots, _ := fcNum(plan, "reservedSlots")
			old, _ := fcNum(fcObj(f, "reservationPlan"), "reservedSlots")
			if slots < 1 || slots > mcvMaxReserved {
				return nil, mcvBad("reservedSlots must be between 1 and %d", mcvMaxReserved)
			}
			if slots < old {
				return nil, mcvBad("reservedSlots can only be increased (currently %v)", old)
			}
			purchased := now
			if p, ok := fcNum(fcObj(f, "reservationPlan"), "purchasedAt"); ok {
				purchased = time.Unix(int64(p), 0).UTC()
			}
			f["reservationPlan"] = map[string]any{"commitment": fcStr(plan, "commitment"), "renewalType": fcStr(plan, "renewalType"),
				"reservedSlots": slots, "purchasedAt": mcvEpoch(purchased), "expiresAt": mcvEpoch(purchased.AddDate(1, 0, 0)), "status": "ACTIVE"}
		}
		return f, nil
	}
	if n, ok := fcNum(f, "concurrentJobs"); ok {
		if n < 1 {
			return nil, mcvBad("concurrentJobs must be at least 1")
		}
		name := ""
		if prev != nil {
			name = prev.name
		}
		if free := mcvTotalConcurrentJobs - st.allocated(name); n > float64(free) {
			return nil, mcvBad("concurrentJobs %v exceeds the %d unallocated concurrent jobs", n, free)
		}
	}
	return f, nil
}

// allocated sums concurrentJobs set explicitly on queues other than skip.
func (st *mcvStore) allocated(skip string) int {
	total := 0
	for name, q := range st.res["queues"] {
		if n, ok := fcNum(q.fields, "concurrentJobs"); ok && name != skip {
			total += int(n)
		}
	}
	return total
}

// queueLimit is how many jobs q runs at once.
func (st *mcvStore) queueLimit(q *mcvResource) int {
	if fcStr(q.fields, "pricingPlan") == "RESERVED" {
		n, _ := fcNum(fcObj(q.fields, "reservationPlan"), "reservedSlots")
		return int(n)
	}
	if n, ok := fcNum(q.fields, "concurrentJobs"); ok {
		return int(n)
	}
	return max(1, mcvTotalConcurrentJobs-st.allocated(""))
}

func (st *mcvStore) checkHops(raw any) *bdaErr {
	hops := fcObjList(raw)
	if len(hops) > 3 {
		return mcvBad("a job can hop at most 3 times")
	}
	for _, h := range hops {
		if st.res["queues"][mcvRefName("queues", fcStr(h, "queue"))] == nil {
			return mcvBad("hop destination queue %s does not exist", fcStr(h, "queue"))
		}
		if n, _ := fcNum(h, "waitMinutes"); n < 0 || n > 4320 {
			return mcvBad("waitMinutes must be between 0 and 4320")
		}
	}
	return nil
}

func (st *mcvStore) remove(kind, name string) (map[string]any, *bdaErr) {
	r := st.res[kind][name]
	if r == nil {
		return nil, mcvNotFound("%s %s does not exist", mcvSingular(kind), name)
	}
	if r.typ == "SYSTEM" {
		return nil, mcvBad("system %s can't be deleted", kind)
	}
	if kind == "queues" {
		if fcStr(r.fields, "pricingPlan") == "RESERVED" {
			return nil, mcvBad("reserved queue %s can't be deleted until its reservation plan expires", name)
		}
		if counts := st.queueCounts()[name]; counts[0]+counts[1] > 0 {
			return nil, mcvConflict("queue %s still has %d submitted and %d progressing jobs", name, counts[0], counts[1])
		}
	}
	st.bytes -= r.size
	delete(st.res[kind], name)
	delete(st.tags, r.arn)
	return map[string]any{}, nil
}

// queueCounts returns submitted and progressing job counts per queue name.
func (st *mcvStore) queueCounts() map[string][2]int {
	out := map[string][2]int{}
	for _, j := range st.jobs {
		c := out[j.queue]
		switch j.status {
		case "SUBMITTED":
			c[0]++
		case "PROGRESSING":
			c[1]++
		}
		out[j.queue] = c
	}
	return out
}

func (st *mcvStore) render(kind string, r *mcvResource) map[string]any {
	out := mcvFields(r.fields, nil)
	out["name"], out["arn"], out["type"] = r.name, r.arn, r.typ
	out["createdAt"], out["lastUpdated"] = mcvEpoch(r.created), mcvEpoch(r.updated)
	if kind == "queues" {
		c := st.queueCounts()[r.name]
		out["submittedJobsCount"], out["progressingJobsCount"] = c[0], c[1]
		if _, ok := out["concurrentJobs"]; !ok {
			out["concurrentJobs"] = st.queueLimit(r)
		}
	}
	return out
}

func (st *mcvStore) list(kind string, in map[string]any) (map[string]any, *bdaErr) {
	by, category := fcStr(in, "ListBy"), fcStr(in, "Category")
	items := make([]*mcvResource, 0, len(st.res[kind]))
	for _, r := range st.res[kind] {
		system := r.typ == "SYSTEM"
		if kind != "queues" && system != (by == "SYSTEM") {
			continue
		}
		if category != "" && fcStr(r.fields, "category") != category {
			continue
		}
		items = append(items, r)
	}
	sort.Slice(items, func(i, j int) bool {
		if by == "CREATION_DATE" && !items[i].created.Equal(items[j].created) {
			return items[i].created.Before(items[j].created)
		}
		return items[i].name < items[j].name
	})
	if fcStr(in, "Order") == "DESCENDING" {
		for i, j := 0, len(items)-1; i < j; i, j = i+1, j-1 {
			items[i], items[j] = items[j], items[i]
		}
	}
	maxResults, _ := fcNum(in, "MaxResults")
	start, end, next, err := mcvPage(len(items), fcStr(in, "NextToken"), maxResults)
	if err != nil {
		return nil, err
	}
	page := make([]any, 0, min(end-start, mcvMaxPage))
	for _, r := range items[start:end] {
		page = append(page, st.render(kind, r))
	}
	out := map[string]any{kind: page}
	if next != "" {
		out["nextToken"] = next
	}
	if kind == "queues" {
		out["totalConcurrentJobs"] = mcvTotalConcurrentJobs
		out["unallocatedConcurrentJobs"] = mcvTotalConcurrentJobs - st.allocated("")
	}
	return out, nil
}

// mcvPage returns the [start, end) window of n items for an offset token
// and page size (default and cap mcvMaxPage), and the next token.
func mcvPage(n int, token string, size float64) (int, int, string, *bdaErr) {
	start := 0
	if token != "" {
		v, err := strconv.ParseInt(token, 10, 32)
		if err != nil || v < 0 || int(v) > n {
			return 0, 0, "", mcvBad("invalid nextToken")
		}
		start = int(v)
	}
	limit := mcvMaxPage
	if size >= 1 && size < mcvMaxPage {
		limit = int(size)
	}
	end := min(n, start+limit)
	next := ""
	if end < n {
		next = strconv.Itoa(end)
	}
	return start, end, next, nil
}

// mcvTagMap merges a tags object into base (a copy), within the bounds.
func mcvTagMap(raw any, base map[string]string) (map[string]string, *bdaErr) {
	out := make(map[string]string, len(base))
	for k, v := range base {
		out[k] = v
	}
	add, _ := raw.(map[string]any)
	for k, v := range add {
		s, ok := v.(string)
		if !ok || k == "" || len(k) > 128 || len(s) > 256 {
			return nil, mcvBad("tag keys must be 1-128 characters and values at most 256")
		}
		out[k] = s
	}
	if len(out) > mcvMaxTags {
		return nil, mcvBad("a resource can have at most %d tags", mcvMaxTags)
	}
	return out, nil
}

// taggable finds the resource an ARN names.
func (st *mcvStore) taggable(arn string) (bool, *bdaErr) {
	for kind := range mcvKinds {
		if r := st.res[kind][mcvRefName(kind, arn)]; r != nil && r.arn == arn {
			if r.typ == "SYSTEM" {
				return false, mcvBad("system resources can't be tagged")
			}
			return true, nil
		}
	}
	if j := st.jobs[mcvRefName("jobs", arn)]; j != nil && j.arn == arn {
		return true, nil
	}
	return false, mcvNotFound("resource %s does not exist", arn)
}

func (st *mcvStore) tagResource(arn string, add any, remove []string) (map[string]any, *bdaErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, err := st.taggable(arn); err != nil {
		return nil, err
	}
	next, err := mcvTagMap(add, st.tags[arn])
	if err != nil {
		return nil, err
	}
	for _, k := range remove {
		delete(next, k)
	}
	st.tags[arn] = next
	return map[string]any{}, nil
}

func (st *mcvStore) listTags(arn string) (map[string]any, *bdaErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, err := st.taggable(arn); err != nil {
		return nil, err
	}
	tags := map[string]any{}
	for k, v := range st.tags[arn] {
		tags[k] = v
	}
	return map[string]any{"resourceTags": map[string]any{"arn": arn, "tags": tags}}, nil
}

func (st *mcvStore) associateCertificate(arn string) (map[string]any, *bdaErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.certs[arn] && len(st.certs) >= mcvMaxCerts {
		return nil, mcvQuota("Stackyard associates at most %d certificates", mcvMaxCerts)
	}
	st.certs[arn] = true
	return map[string]any{}, nil
}

func (st *mcvStore) disassociateCertificate(arn string) (map[string]any, *bdaErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.certs[arn] {
		return nil, mcvNotFound("certificate %s is not associated", arn)
	}
	delete(st.certs, arn)
	return map[string]any{}, nil
}

var mcvDefaultPolicy = map[string]any{"httpInputs": "ALLOWED", "httpsInputs": "ALLOWED", "s3Inputs": "ALLOWED"}

// policyOp reads, replaces or deletes the account's input policy; without
// one, every input kind is allowed.
func (st *mcvStore) policyOp(op string, policy map[string]any) (map[string]any, *bdaErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	switch op {
	case "PutPolicy":
		next := mcvFields(mcvDefaultPolicy, policy)
		st.policy = next
		return map[string]any{"policy": next}, nil
	case "DeletePolicy":
		st.policy = nil
		return map[string]any{}, nil
	}
	return map[string]any{"policy": st.currentPolicy()}, nil
}

func (st *mcvStore) currentPolicy() map[string]any {
	if st.policy == nil {
		return mcvDefaultPolicy
	}
	return st.policy
}
