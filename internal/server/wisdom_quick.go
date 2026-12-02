package server

import (
	"bytes"
	"encoding/csv"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Quick responses live in QUICK_RESPONSES knowledge bases. They are created
// one by one or imported from an uploaded CSV by an import job, which goes
// START_IN_PROGRESS -> COMPLETE (or FAILED when no row is valid).
// SearchQuickResponses filters, queries, orders and interpolates
// {{$.Attribute}} placeholders from the caller's attributes.

const (
	wsdmPlain      = "application/x.quickresponse;format=plain"
	wsdmMarkdown   = "application/x.quickresponse;format=markdown"
	wsdmMaxCSVRows = 500
)

var wsdmPlaceholder = regexp.MustCompile(`\{\{\s*\$\.([A-Za-z0-9_.]{1,128})\s*\}\}`)

type wsdmQuick struct {
	id, name, contentType, content, description, language, shortcutKey string
	criteria                                                           string
	values, channels                                                   []string
	grouping, isActive                                                 bool
	tags                                                               map[string]string
	created, modified                                                  time.Time
}

type wsdmJob struct {
	id, uploadID, instanceID, uploadURL string
	metadata                            map[string]string
	body                                []byte
	created, readyAt, urlExpiry         time.Time
	done, failed                        bool
	imported, rejected                  int
}

func (q *wsdmQuick) contents() map[string]any {
	plain := q.content
	if q.contentType == wsdmMarkdown {
		plain = strings.NewReplacer("**", "", "__", "", "`", "", "#", "", "*", "", "_", "").Replace(q.content)
	}
	return map[string]any{
		"plainText": map[string]any{"content": plain},
		"markdown":  map[string]any{"content": q.content},
	}
}

func (q *wsdmQuick) data(kb *wsdmKB) map[string]any {
	out := map[string]any{
		"quickResponseArn": wsdmArn("quick-response", kb.id, q.id), "quickResponseId": q.id,
		"knowledgeBaseArn": wsdmArn("knowledge-base", kb.id), "knowledgeBaseId": kb.id,
		"name": q.name, "contentType": q.contentType, "contents": q.contents(), "status": "CREATED",
		"isActive": q.isActive, "createdTime": wsdmEpoch(q.created), "lastModifiedTime": wsdmEpoch(q.modified),
		"lastModifiedBy": "arn:aws:iam::" + wsdmAccount + ":root", "channels": c9AnyStrings(q.channels),
		"tags": wsdmAnyMap(q.tags),
	}
	for k, v := range map[string]string{"description": q.description, "language": q.language, "shortcutKey": q.shortcutKey} {
		if v != "" {
			out[k] = v
		}
	}
	if q.grouping {
		out["groupingConfiguration"] = map[string]any{"criteria": q.criteria, "values": c9AnyStrings(q.values)}
	}
	return out
}

func (st *wsdmStore) quickKB(ref string) (*wsdmKB, *wsdmErr) {
	kb, e := st.kb(ref)
	if e != nil {
		return nil, e
	}
	if kb.typ != "QUICK_RESPONSES" {
		return nil, wsdmInvalid("knowledge base %s is not a QUICK_RESPONSES knowledge base", kb.id)
	}
	return kb, nil
}

func (kb *wsdmKB) quickNamed(name, except string) bool {
	for id, q := range kb.quick {
		if q.name == name && id != except {
			return true
		}
	}
	return false
}

func (s *Server) wsdmCreateQuickResponse(req wsdmReq) (map[string]any, *wsdmErr) {
	tags, ok := lcoreMergeTags(nil, lcoreObj(req.in, "tags"))
	if !ok {
		return nil, wsdmInvalid("at most %d tags, none starting with aws:", lcoreMaxTags)
	}
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	kb, e := st.quickKB(lcoreStr(req.in, "knowledgeBaseId"))
	if e != nil {
		return nil, e
	}
	token := lcoreStr(req.in, "clientToken")
	if q := kb.quick[st.idem("quick", kb.id, token)]; q != nil {
		return map[string]any{"quickResponse": q.data(kb)}, nil
	}
	name := lcoreStr(req.in, "name")
	if kb.quickNamed(name, "") {
		return nil, wsdmConflict("a quick response named %s already exists", name)
	}
	if len(kb.quick) >= wsdmMaxQuick {
		return nil, wsdmQuota("at most %d quick responses per knowledge base", wsdmMaxQuick)
	}
	content := lcoreStr(lcoreObj(req.in, "content"), "content")
	if content == "" {
		return nil, wsdmInvalid("content.content is required")
	}
	now := time.Now().UTC()
	q := &wsdmQuick{
		id: uuid.NewString(), name: name, contentType: wsdmPlain, content: content, isActive: true,
		tags: tags, created: now, modified: now,
	}
	wsdmApplyQuick(q, req.in)
	kb.quick[q.id] = q
	kb.modified = now
	st.remember("quick", kb.id, token, q.id)
	return map[string]any{"quickResponse": q.data(kb)}, nil
}

// wsdmApplyQuick sets the optional quick-response members present in in.
func wsdmApplyQuick(q *wsdmQuick, in map[string]any) {
	if v := lcoreStr(in, "contentType"); v != "" {
		q.contentType = v
	}
	for key, field := range map[string]*string{"description": &q.description, "language": &q.language, "shortcutKey": &q.shortcutKey, "name": &q.name} {
		if v, ok := in[key].(string); ok {
			*field = v
		}
	}
	if v := lcoreStr(lcoreObj(in, "content"), "content"); v != "" {
		q.content = v
	}
	if v, ok := in["isActive"].(bool); ok {
		q.isActive = v
	}
	if _, ok := in["channels"]; ok {
		q.channels = lcoreStrings(lcoreList(in, "channels"))
	}
	if g := lcoreObj(in, "groupingConfiguration"); g != nil {
		q.grouping, q.criteria, q.values = true, lcoreStr(g, "criteria"), lcoreStrings(lcoreList(g, "values"))
	}
}

func (st *wsdmStore) quick(in map[string]any) (*wsdmKB, *wsdmQuick, *wsdmErr) {
	kb, e := st.quickKB(lcoreStr(in, "knowledgeBaseId"))
	if e != nil {
		return nil, nil, e
	}
	ref := lcoreStr(in, "quickResponseId")
	if q := kb.quick[wsdmRef(ref)]; q != nil {
		return kb, q, nil
	}
	return nil, nil, wsdmNotFound("QuickResponse", ref)
}

func (s *Server) wsdmGetQuickResponse(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	kb, q, e := st.quick(req.in)
	if e != nil {
		return nil, e
	}
	return map[string]any{"quickResponse": q.data(kb)}, nil
}

func (s *Server) wsdmUpdateQuickResponse(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	kb, q, e := st.quick(req.in)
	if e != nil {
		return nil, e
	}
	next := *q
	wsdmApplyQuick(&next, req.in)
	if kb.quickNamed(next.name, q.id) {
		return nil, wsdmConflict("a quick response named %s already exists", next.name)
	}
	for key, field := range map[string]*string{"removeDescription": &next.description, "removeShortcutKey": &next.shortcutKey} {
		if b, _ := req.in[key].(bool); b {
			*field = ""
		}
	}
	if b, _ := req.in["removeGroupingConfiguration"].(bool); b {
		next.grouping, next.criteria, next.values = false, "", nil
	}
	next.modified = time.Now().UTC()
	kb.quick[q.id] = &next
	kb.modified = next.modified
	return map[string]any{"quickResponse": next.data(kb)}, nil
}

func (s *Server) wsdmDeleteQuickResponse(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	kb, q, e := st.quick(req.in)
	if e != nil {
		return nil, e
	}
	delete(kb.quick, q.id)
	return map[string]any{}, nil
}

func (q *wsdmQuick) summary(kb *wsdmKB) map[string]any {
	out := q.data(kb)
	delete(out, "contents")
	delete(out, "groupingConfiguration")
	return out
}

func (s *Server) wsdmListQuickResponses(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	kb, e := st.quickKB(lcoreStr(req.in, "knowledgeBaseId"))
	if e != nil {
		return nil, e
	}
	ids := wsdmSortedIDs(kb.quick, func(q *wsdmQuick) string { return q.name })
	start, end, next, e := wsdmPageOf(req.in, len(ids))
	if e != nil {
		return nil, e
	}
	items := []any{}
	for _, id := range ids[start:end] {
		items = append(items, kb.quick[id].summary(kb))
	}
	return map[string]any{"quickResponseSummaries": items, "nextToken": next}, nil
}

// ---- search ----

// field returns the values of a searchable quick-response field.
func (q *wsdmQuick) field(name string) []string {
	switch name {
	case "name":
		return []string{q.name}
	case "content":
		return []string{q.content}
	case "contentType":
		return []string{q.contentType}
	case "description":
		return []string{q.description}
	case "language":
		return []string{q.language}
	case "shortcutKey":
		return []string{q.shortcutKey}
	case "channels":
		return q.channels
	case "isActive":
		if q.isActive {
			return []string{"true"}
		}
		return []string{"false"}
	case "groupingConfiguration.criteria":
		return []string{q.criteria}
	case "groupingConfiguration.values":
		return q.values
	}
	return nil
}

func wsdmNonEmpty(values []string) []string {
	var out []string
	for _, v := range values {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

func (q *wsdmQuick) passes(filter map[string]any) bool {
	have := wsdmNonEmpty(q.field(lcoreStr(filter, "name")))
	if len(have) == 0 {
		b, _ := filter["includeNoExistence"].(bool)
		return b
	}
	prefix := lcoreStr(filter, "operator") == "PREFIX"
	for _, want := range lcoreStrings(lcoreList(filter, "values")) {
		for _, h := range have {
			if h == want || (prefix && strings.HasPrefix(strings.ToLower(h), strings.ToLower(want))) {
				return true
			}
		}
	}
	return false
}

// score sums query priorities (HIGH 3, MEDIUM 2, LOW 1) for the queries q
// matches; matched reports whether any did.
func (q *wsdmQuick) score(queries []any) (int, bool) {
	total, matched := 0, false
	for _, item := range queries {
		qf, _ := item.(map[string]any)
		weight := map[string]int{"HIGH": 3, "MEDIUM": 2, "LOW": 1}[lcoreStr(qf, "priority")]
		if weight == 0 {
			weight = 2
		}
		withPrefix := lcoreStr(qf, "operator") == "CONTAINS_AND_PREFIX"
		hit := false
		for _, v := range lcoreStrings(lcoreList(qf, "values")) {
			v = strings.ToLower(v)
			for _, text := range q.field(lcoreStr(qf, "name")) {
				lt := strings.ToLower(text)
				if v != "" && strings.Contains(lt, v) {
					hit = true
				}
				for _, w := range wsdmWords(lt) {
					if withPrefix && v != "" && strings.HasPrefix(w, v) {
						hit = true
					}
				}
			}
		}
		if hit {
			total += weight
			matched = true
		}
	}
	return total, matched
}

// interpolate fills {{$.Key}} placeholders from attrs.
func wsdmInterpolate(text string, attrs map[string]string) (string, []string, []string) {
	done, missing := map[string]bool{}, map[string]bool{}
	out := wsdmPlaceholder.ReplaceAllStringFunc(text, func(m string) string {
		key := wsdmPlaceholder.FindStringSubmatch(m)[1]
		if v, ok := attrs[key]; ok {
			done[key] = true
			return v
		}
		missing[key] = true
		return m
	})
	return out, wsdmSortedStrings(done), wsdmSortedStrings(missing)
}

func (s *Server) wsdmSearchQuickResponses(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	kb, e := st.quickKB(lcoreStr(req.in, "knowledgeBaseId"))
	if e != nil {
		return nil, e
	}
	expr := lcoreObj(req.in, "searchExpression")
	filters, queries := lcoreList(expr, "filters"), lcoreList(expr, "queries")
	type hit struct {
		q     *wsdmQuick
		score int
	}
	var hits []hit
	for _, id := range wsdmSortedIDs(kb.quick, func(q *wsdmQuick) string { return q.name }) {
		q := kb.quick[id]
		ok := true
		for _, f := range filters {
			fm, _ := f.(map[string]any)
			ok = ok && q.passes(fm)
		}
		score, matched := q.score(queries)
		if ok && (len(queries) == 0 || matched) {
			hits = append(hits, hit{q, score})
		}
	}
	order := lcoreObj(expr, "orderOnField")
	field, desc := lcoreStr(order, "name"), lcoreStr(order, "order") == "DESC"
	sort.SliceStable(hits, func(i, j int) bool {
		if field == "" {
			return hits[i].score > hits[j].score
		}
		a, b := strings.Join(hits[i].q.field(field), ","), strings.Join(hits[j].q.field(field), ",")
		if field == "createdTime" || field == "lastModifiedTime" {
			a, b = hits[i].q.created.Format(time.RFC3339Nano), hits[j].q.created.Format(time.RFC3339Nano)
			if field == "lastModifiedTime" {
				a, b = hits[i].q.modified.Format(time.RFC3339Nano), hits[j].q.modified.Format(time.RFC3339Nano)
			}
		}
		if desc {
			return a > b
		}
		return a < b
	})
	start, end, next, e := wsdmPageOf(req.in, len(hits))
	if e != nil {
		return nil, e
	}
	attrs := wsdmStrMap(req.in["attributes"])
	results := []any{}
	for _, h := range hits[start:end] {
		item := h.q.data(kb)
		text, done, missing := wsdmInterpolate(h.q.content, attrs)
		filled := *h.q
		filled.content = text
		item["contents"] = filled.contents()
		item["attributesInterpolated"] = c9AnyStrings(done)
		item["attributesNotInterpolated"] = c9AnyStrings(missing)
		results = append(results, item)
	}
	return map[string]any{"results": results, "nextToken": next}, nil
}

// ---- import jobs ----

func (j *wsdmJob) status(now time.Time) string {
	switch {
	case now.Before(j.readyAt):
		return "START_IN_PROGRESS"
	case j.failed:
		return "FAILED"
	}
	return "COMPLETE"
}

func (j *wsdmJob) summary(kb *wsdmKB, now time.Time) map[string]any {
	out := map[string]any{
		"importJobId": j.id, "importJobType": "QUICK_RESPONSES", "uploadId": j.uploadID,
		"knowledgeBaseArn": wsdmArn("knowledge-base", kb.id), "knowledgeBaseId": kb.id,
		"status": j.status(now), "createdTime": wsdmEpoch(j.created), "lastModifiedTime": wsdmEpoch(j.created),
		"metadata": wsdmAnyMap(j.metadata),
	}
	if !now.Before(j.readyAt) {
		out["lastModifiedTime"] = wsdmEpoch(j.readyAt)
	}
	if j.instanceID != "" {
		out["externalSourceConfiguration"] = map[string]any{
			"source": "AMAZON_CONNECT", "configuration": map[string]any{"connectConfiguration": map[string]any{"instanceId": j.instanceID}},
		}
	}
	return out
}

func (j *wsdmJob) data(kb *wsdmKB, now time.Time) map[string]any {
	out := j.summary(kb, now)
	out["url"], out["urlExpiry"] = j.uploadURL, wsdmEpoch(j.urlExpiry)
	return out
}

// advance runs the import jobs of kb that are due; callers hold st.mu.
func (kb *wsdmKB) advance(now time.Time) {
	for _, id := range wsdmSortedIDs(kb.jobs, func(j *wsdmJob) string { return j.created.Format(time.RFC3339Nano) }) {
		j := kb.jobs[id]
		if j.done || now.Before(j.readyAt) {
			continue
		}
		j.done = true
		j.imported, j.rejected = kb.importCSV(j.body, now)
		j.failed = j.imported == 0
		j.body = nil
	}
}

// importCSV creates one quick response per valid row (bounded) and returns
// the imported and rejected counts. The header names the columns: name and
// content are required; contentType, description, shortcutKey, language,
// channels (semicolon separated) and isActive are optional.
func (kb *wsdmKB) importCSV(body []byte, now time.Time) (int, int) {
	r := csv.NewReader(bytes.NewReader(body))
	r.FieldsPerRecord = -1
	header, err := r.Read()
	if err != nil {
		return 0, 0
	}
	col := map[string]int{}
	for i, h := range header {
		col[strings.ToLower(strings.ReplaceAll(strings.TrimSpace(h), " ", ""))] = i
	}
	get := func(row []string, name string) string {
		if i, ok := col[strings.ToLower(name)]; ok && i < len(row) {
			return strings.TrimSpace(row[i])
		}
		return ""
	}
	imported, rejected := 0, 0
	for rows := 0; rows < wsdmMaxCSVRows; rows++ {
		row, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			rejected++
			break
		}
		q := &wsdmQuick{
			id: uuid.NewString(), name: get(row, "name"), content: get(row, "content"), contentType: wsdmPlain,
			description: get(row, "description"), shortcutKey: get(row, "shortcutKey"), language: get(row, "language"),
			isActive: !strings.EqualFold(get(row, "isActive"), "false"), tags: map[string]string{}, created: now, modified: now,
		}
		if ct := get(row, "contentType"); ct != "" {
			q.contentType = ct
		}
		if ch := get(row, "channels"); ch != "" {
			q.channels = strings.Split(ch, ";")
		}
		valid := q.name != "" && len([]rune(q.name)) <= 40 && q.content != "" && len([]rune(q.content)) <= 1024 &&
			(q.contentType == wsdmPlain || q.contentType == wsdmMarkdown) && len(q.channels) <= 10 &&
			len(q.shortcutKey) <= 10 && len(q.language) <= 5 && len([]rune(q.description)) <= 255
		if !valid || kb.quickNamed(q.name, "") || len(kb.quick) >= wsdmMaxQuick {
			rejected++
			continue
		}
		kb.quick[q.id] = q
		imported++
	}
	if imported > 0 {
		kb.modified = now
	}
	return imported, rejected
}

func (s *Server) wsdmStartImportJob(req wsdmReq) (map[string]any, *wsdmErr) {
	ext := lcoreObj(req.in, "externalSourceConfiguration")
	instanceID := lcoreStr(lcoreObj(lcoreObj(ext, "configuration"), "connectConfiguration"), "instanceId")
	if ext != nil {
		if instanceID == "" {
			return nil, wsdmInvalid("externalSourceConfiguration needs configuration.connectConfiguration.instanceId")
		}
		// Connect's lock is taken and released before this store's.
		s.connect.mu.Lock()
		known := s.connect.instances[instanceID] != nil
		s.connect.mu.Unlock()
		if !known {
			return nil, wsdmNotFound("Amazon Connect instance", instanceID)
		}
	}
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	kb, e := st.quickKB(lcoreStr(req.in, "knowledgeBaseId"))
	if e != nil {
		return nil, e
	}
	now := time.Now().UTC()
	kb.advance(now)
	token := lcoreStr(req.in, "clientToken")
	if j := kb.jobs[st.idem("job", kb.id, token)]; j != nil {
		return map[string]any{"importJob": j.data(kb, now)}, nil
	}
	if len(kb.jobs) >= wsdmMaxJobs {
		return nil, wsdmQuota("at most %d import jobs per knowledge base", wsdmMaxJobs)
	}
	for _, j := range kb.jobs {
		if !j.done {
			return nil, wsdmConflict("import job %s is still in progress", j.id)
		}
	}
	u, e := st.upload(kb, lcoreStr(req.in, "uploadId"))
	if e != nil {
		return nil, e
	}
	j := &wsdmJob{
		id: uuid.NewString(), uploadID: u.id, instanceID: instanceID, metadata: wsdmStrMap(req.in["metadata"]),
		body: u.body, created: now, readyAt: now.Add(st.delay), uploadURL: wsdmUploadURL(req.base, u), urlExpiry: u.expiry,
	}
	// The job holds the CSV until it runs (one running job per knowledge base).
	st.bytes -= len(u.body)
	delete(st.uploads, u.id)
	kb.jobs[j.id] = j
	st.remember("job", kb.id, token, j.id)
	return map[string]any{"importJob": j.data(kb, now)}, nil
}

func (st *wsdmStore) job(in map[string]any) (*wsdmKB, *wsdmJob, *wsdmErr) {
	kb, e := st.kb(lcoreStr(in, "knowledgeBaseId"))
	if e != nil {
		return nil, nil, e
	}
	kb.advance(time.Now())
	ref := lcoreStr(in, "importJobId")
	if j := kb.jobs[wsdmRef(ref)]; j != nil {
		return kb, j, nil
	}
	return nil, nil, wsdmNotFound("ImportJob", ref)
}

func (s *Server) wsdmGetImportJob(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	kb, j, e := st.job(req.in)
	if e != nil {
		return nil, e
	}
	return map[string]any{"importJob": j.data(kb, time.Now())}, nil
}

func (s *Server) wsdmDeleteImportJob(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	kb, j, e := st.job(req.in)
	if e != nil {
		return nil, e
	}
	if !j.done {
		return nil, wsdmConflict("import job %s is still in progress", j.id)
	}
	delete(kb.jobs, j.id)
	return map[string]any{}, nil
}

func (s *Server) wsdmListImportJobs(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	kb, e := st.kb(lcoreStr(req.in, "knowledgeBaseId"))
	if e != nil {
		return nil, e
	}
	now := time.Now()
	kb.advance(now)
	ids := wsdmSortedIDs(kb.jobs, func(j *wsdmJob) string { return j.created.Format(time.RFC3339Nano) })
	start, end, next, e := wsdmPageOf(req.in, len(ids))
	if e != nil {
		return nil, e
	}
	items := []any{}
	for _, id := range ids[start:end] {
		items = append(items, kb.jobs[id].summary(kb, now))
	}
	return map[string]any{"importJobSummaries": items, "nextToken": next}, nil
}
