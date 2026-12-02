package server

import (
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
)

// CloudWatch Omni telemetry: a small SQL dialect over CloudWatch Logs log
// groups (the dataset is the log group, or a view over one), query sessions,
// field discovery, alert evaluation and the context graph (log groups and
// CloudWatch alarms). The logs and CloudWatch stores are only ever called
// with the Omni lock released.
//
//	SELECT * | COUNT(*) | field[, field...] FROM <dataset>
//	  [WHERE field <op> literal [AND ...]] [ORDER BY field [ASC|DESC]] [LIMIT n]
//
// op is =, !=, <>, <, <=, >, >= or LIKE ('%' and '_' wildcards). Rows carry
// @timestamp, @message, @logStream, @log and the top-level members of JSON
// messages.

const (
	cwoDefaultLimit = 1000
	cwoMaxLimit     = 10000
	// ponytail: a query scans at most this many events and keeps at most
	// cwoMaxResultBytes of rows; past either the results are marked partial.
	cwoScanLimit      = 20000
	cwoMaxResultBytes = 1 << 20
	cwoMaxConds       = 20
	cwoMaxFields      = 200
)

type cwoCond struct {
	field, op, value string
	like             *regexp.Regexp
}

type cwoSQL struct {
	dataset   string
	fields    []string // nil means *
	count     bool
	where     []cwoCond
	orderBy   string
	desc      bool
	limit     int
	limitSet  bool
	orderSet  bool
	fieldsSet bool
}

type cwoTok struct {
	kind byte // 'i' identifier, 'q' quoted identifier, 's' string, 'n' number, 'p' punctuation
	text string
}

func cwoLex(q string) ([]cwoTok, error) {
	var out []cwoTok
	rs := []rune(q)
	for i := 0; i < len(rs); {
		c := rs[i]
		switch {
		case unicode.IsSpace(c):
			i++
		case c == '\'' || c == '"' || c == '`':
			j, b := i+1, strings.Builder{}
			for ; j < len(rs); j++ {
				if rs[j] == c {
					if c == '\'' && j+1 < len(rs) && rs[j+1] == '\'' {
						b.WriteRune(c)
						j++
						continue
					}
					break
				}
				b.WriteRune(rs[j])
			}
			if j >= len(rs) {
				return nil, errors.New("unterminated quoted text")
			}
			kind := byte('q')
			if c == '\'' {
				kind = 's'
			}
			out = append(out, cwoTok{kind, b.String()})
			i = j + 1
		case strings.ContainsRune("=<>!,()*", c):
			j := i + 1
			if j < len(rs) && strings.ContainsRune("=>", rs[j]) && strings.ContainsRune("<>!", c) {
				j++
			}
			out = append(out, cwoTok{'p', string(rs[i:j])})
			i = j
		case c == '-' || unicode.IsDigit(c):
			j := i + 1
			for j < len(rs) && (unicode.IsDigit(rs[j]) || rs[j] == '.') {
				j++
			}
			if _, err := strconv.ParseFloat(string(rs[i:j]), 64); err != nil {
				return nil, errors.New("invalid number " + string(rs[i:j]))
			}
			out = append(out, cwoTok{'n', string(rs[i:j])})
			i = j
		case unicode.IsLetter(c) || strings.ContainsRune("_@/", c):
			j := i + 1
			for j < len(rs) && (unicode.IsLetter(rs[j]) || unicode.IsDigit(rs[j]) || strings.ContainsRune("_@/.-:", rs[j])) {
				j++
			}
			out = append(out, cwoTok{'i', string(rs[i:j])})
			i = j
		default:
			return nil, errors.New("unexpected character " + strconv.QuoteRune(c))
		}
	}
	return out, nil
}

// cwoParseSQL parses the dialect above.
func cwoParseSQL(q string) (*cwoSQL, error) {
	toks, err := cwoLex(q)
	if err != nil {
		return nil, err
	}
	pos := 0
	peek := func() cwoTok {
		if pos < len(toks) {
			return toks[pos]
		}
		return cwoTok{}
	}
	keyword := func(k string) bool {
		if t := peek(); t.kind == 'i' && strings.EqualFold(t.text, k) {
			pos++
			return true
		}
		return false
	}
	punct := func(p string) bool {
		if t := peek(); t.kind == 'p' && t.text == p {
			pos++
			return true
		}
		return false
	}
	name := func() (string, bool) {
		if t := peek(); t.kind == 'i' || t.kind == 'q' {
			pos++
			return t.text, true
		}
		return "", false
	}
	spec := &cwoSQL{limit: cwoDefaultLimit}
	if !keyword("SELECT") {
		return nil, errors.New("a query starts with SELECT")
	}
	switch {
	case punct("*"):
	case keyword("COUNT"):
		if !punct("(") || !punct("*") || !punct(")") {
			return nil, errors.New("only COUNT(*) is supported")
		}
		spec.count = true
	default:
		spec.fieldsSet = true
		for {
			f, ok := name()
			if !ok {
				return nil, errors.New("expected a field name after SELECT")
			}
			spec.fields = append(spec.fields, f)
			if len(spec.fields) > cwoMaxFields {
				return nil, errors.New("too many fields")
			}
			if !punct(",") {
				break
			}
		}
	}
	if !keyword("FROM") {
		return nil, errors.New("expected FROM")
	}
	if spec.dataset, _ = name(); spec.dataset == "" {
		return nil, errors.New("expected a dataset after FROM")
	}
	if keyword("WHERE") {
		for {
			c, err := cwoParseCond(peek, func() { pos++ }, name)
			if err != nil {
				return nil, err
			}
			spec.where = append(spec.where, c)
			if len(spec.where) > cwoMaxConds {
				return nil, errors.New("too many WHERE conditions")
			}
			if !keyword("AND") {
				break
			}
		}
	}
	if keyword("ORDER") {
		if !keyword("BY") {
			return nil, errors.New("expected BY after ORDER")
		}
		if spec.orderBy, _ = name(); spec.orderBy == "" {
			return nil, errors.New("expected a field after ORDER BY")
		}
		spec.orderSet = true
		if keyword("DESC") {
			spec.desc = true
		} else {
			keyword("ASC")
		}
	}
	if keyword("LIMIT") {
		t := peek()
		n, err := strconv.ParseInt(t.text, 10, 32)
		if t.kind != 'n' || err != nil || n < 1 || n > cwoMaxLimit {
			return nil, errors.New("LIMIT must be between 1 and 10000")
		}
		pos++
		spec.limit, spec.limitSet = int(n), true
	}
	if pos != len(toks) {
		return nil, errors.New("unexpected text after the query: " + peek().text)
	}
	return spec, nil
}

func cwoParseCond(peek func() cwoTok, next func(), name func() (string, bool)) (cwoCond, error) {
	field, ok := name()
	if !ok {
		return cwoCond{}, errors.New("expected a field in WHERE")
	}
	op := peek()
	switch {
	case op.kind == 'p' && cwoHas([]string{"=", "!=", "<>", "<", "<=", ">", ">="}, op.text):
	case op.kind == 'i' && strings.EqualFold(op.text, "LIKE"):
		op.text = "LIKE"
	default:
		return cwoCond{}, errors.New("expected a comparison after " + field)
	}
	next()
	lit := peek()
	if lit.kind != 's' && lit.kind != 'n' {
		return cwoCond{}, errors.New("expected a string or number to compare " + field + " with")
	}
	next()
	c := cwoCond{field: field, op: op.text, value: lit.text}
	if c.op == "LIKE" {
		pattern := regexp.QuoteMeta(lit.text)
		pattern = strings.NewReplacer("%", ".*", "_", ".").Replace(pattern)
		c.like = regexp.MustCompile("^(?s:" + pattern + ")$")
	}
	return c, nil
}

func (c cwoCond) match(row map[string]string) bool {
	v, ok := row[c.field]
	if c.op == "LIKE" {
		return ok && c.like.MatchString(v)
	}
	cmp := strings.Compare(v, c.value)
	if a, err1 := strconv.ParseFloat(v, 64); err1 == nil {
		if b, err2 := strconv.ParseFloat(c.value, 64); err2 == nil {
			cmp = 0
			if a < b {
				cmp = -1
			} else if a > b {
				cmp = 1
			}
		}
	}
	switch c.op {
	case "=":
		return ok && cmp == 0
	case "!=", "<>":
		return !ok || cmp != 0
	case "<":
		return ok && cmp < 0
	case "<=":
		return ok && cmp <= 0
	case ">":
		return ok && cmp > 0
	}
	return ok && cmp >= 0
}

// resolveViewLocked replaces a view dataset by the view's query, adding the
// outer query's conditions and keeping its projection, order and limit.
func (st *cwoStore) resolveViewLocked(spec *cwoSQL) (*cwoSQL, *cborErr) {
	if !strings.HasPrefix(spec.dataset, "view.") {
		return spec, nil
	}
	v := st.views[spec.dataset]
	if v == nil {
		return nil, cwoNotFound("View", spec.dataset)
	}
	inner, err := cwoParseSQL(v.definition)
	if err != nil {
		return nil, cwoInvalid("view " + v.name + " no longer parses: " + err.Error())
	}
	out := *inner
	out.where = append(append([]cwoCond{}, inner.where...), spec.where...)
	if spec.fieldsSet || spec.count {
		out.fields, out.count, out.fieldsSet = spec.fields, spec.count, spec.fieldsSet
	}
	if spec.orderSet {
		out.orderBy, out.desc, out.orderSet = spec.orderBy, spec.desc, true
	}
	if spec.limitSet {
		out.limit = spec.limit
	}
	return &out, nil
}

// ---- reading the CloudWatch Logs and CloudWatch stores ----

type cwoLogEvent struct {
	stream, msg string
	ts          int64
}

type cwoLogGroup struct {
	name, arn          string
	created, lastEvent int64
}

func cwoMillis(v any) int64 {
	switch t := v.(type) {
	case int64:
		return t
	case int:
		return int64(t)
	case float64:
		return int64(t)
	case json.Number:
		n, _ := t.Int64()
		return n
	}
	return 0
}

// cwoEvents copies up to limit events of a log group, oldest stream first.
func (l *cloudWatchLogsStore) cwoEvents(group string, limit int) (events []cwoLogEvent, more, found bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.logGroups[group] == nil {
		return nil, false, false
	}
	streams := make([]string, 0, len(l.logEvents[group]))
	for name := range l.logEvents[group] {
		streams = append(streams, name)
	}
	sort.Strings(streams)
	for _, name := range streams {
		for _, e := range l.logEvents[group][name] {
			if len(events) >= limit {
				return events, true, true
			}
			msg, _ := e["message"].(string)
			events = append(events, cwoLogEvent{stream: name, msg: msg, ts: cwoMillis(e["timestamp"])})
		}
	}
	return events, false, true
}

// cwoGroups lists up to limit log groups with their latest event time.
func (l *cloudWatchLogsStore) cwoGroups(limit int) []cwoLogGroup {
	l.mu.Lock()
	defer l.mu.Unlock()
	names := make([]string, 0, len(l.logGroups))
	for name := range l.logGroups {
		names = append(names, name)
	}
	sort.Strings(names)
	out := []cwoLogGroup{}
	for _, name := range names[:min(limit, len(names))] {
		g := l.logGroups[name]
		arn, _ := g["arn"].(string)
		lg := cwoLogGroup{name: name, arn: arn, created: cwoMillis(g["creationTime"])}
		lg.lastEvent = lg.created
		for _, events := range l.logEvents[name] {
			for _, e := range events {
				lg.lastEvent = max(lg.lastEvent, cwoMillis(e["timestamp"]))
			}
		}
		out = append(out, lg)
	}
	return out
}

// cwoAlarmNames lists up to limit CloudWatch alarm names.
func (c *cloudWatchStore) cwoAlarmNames(limit int) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	names := cloudWatchSortedKeys(c.alarms)
	return names[:min(limit, len(names))]
}

func cwoRow(group string, e cwoLogEvent) map[string]string {
	row := map[string]string{
		"@timestamp": time.UnixMilli(e.ts).UTC().Format("2006-01-02T15:04:05.000Z"),
		"@message":   e.msg, "@logStream": e.stream, "@log": group,
	}
	var obj map[string]any
	if json.Unmarshal([]byte(e.msg), &obj) == nil {
		for k, v := range obj {
			if strings.HasPrefix(k, "@") {
				continue
			}
			switch t := v.(type) {
			case string:
				row[k] = t
			case nil:
			default:
				raw, _ := json.Marshal(t)
				row[k] = string(raw)
			}
		}
	}
	return row
}

type cwoResult struct {
	found            bool
	rows             []map[string]string
	scanned, matched int64
	bytes            float64
	partial          bool
}

// cwoRun runs a resolved query against CloudWatch Logs. Call it with the
// Omni lock released.
func (s *Server) cwoRun(spec *cwoSQL) cwoResult {
	events, more, found := s.cloudwatchlogs.cwoEvents(spec.dataset, cwoScanLimit)
	res := cwoResult{found: found, partial: more}
	matched := []map[string]string{}
	for _, e := range events {
		res.scanned++
		res.bytes += float64(len(e.msg))
		row := cwoRow(spec.dataset, e)
		keep := true
		for _, c := range spec.where {
			keep = keep && c.match(row)
		}
		if keep {
			matched = append(matched, row)
		}
	}
	res.matched = int64(len(matched))
	if spec.count {
		res.rows = []map[string]string{{"count": strconv.Itoa(len(matched))}}
		return res
	}
	if spec.orderBy != "" {
		key := spec.orderBy
		sort.SliceStable(matched, func(i, j int) bool {
			less := cwoCond{field: key, op: "<", value: matched[j][key]}.match(matched[i])
			if spec.desc {
				return cwoCond{field: key, op: ">", value: matched[j][key]}.match(matched[i])
			}
			return less
		})
	}
	size := 0
	for _, row := range matched[:min(spec.limit, len(matched))] {
		if spec.fields != nil {
			picked := map[string]string{}
			for _, f := range spec.fields {
				if v, ok := row[f]; ok {
					picked[f] = v
				}
			}
			row = picked
		}
		for k, v := range row {
			size += len(k) + len(v)
		}
		if size > cwoMaxResultBytes {
			res.partial = true
			break
		}
		res.rows = append(res.rows, row)
	}
	return res
}

func cwoRowsOut(rows []map[string]string) []any {
	out := make([]any, len(rows))
	for i, row := range rows {
		m := make(map[string]any, len(row))
		for k, v := range row {
			m[k] = v
		}
		out[i] = m
	}
	return out
}

// ---- query sessions and queries ----

type cwoSession struct {
	id, name          string
	created, lastUsed time.Time
}

type cwoQuery struct {
	id, session string
	status      string // Running until done, then Complete; or Failed / Cancelled
	done        time.Time
	result      cwoResult
}

func (q *cwoQuery) settle(now time.Time) {
	if q.status == "Running" && !now.Before(q.done) {
		q.status = "Complete"
	}
}

func (s *Server) cwoStartSession(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.sessions) >= cwoMaxSessions {
		return nil, cwoQuota("an account can have at most %d open query sessions", cwoMaxSessions)
	}
	now := st.now()
	sess := &cwoSession{id: uuid.NewString(), name: cborStr(req.in, "sessionName"), created: now, lastUsed: now}
	st.sessions[sess.id] = sess
	return map[string]any{"sessionId": sess.id}, nil
}

// cwoStopSession closes a session and cancels its running queries.
func (s *Server) cwoStopSession(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	id := cborStr(req.in, "sessionId")
	if st.sessions[id] == nil {
		return nil, cwoNotFound("Session", id)
	}
	now := st.now()
	for _, q := range st.queries {
		q.settle(now)
		if q.session == id && q.status == "Running" {
			q.status, q.result.rows = "Cancelled", nil
		}
	}
	delete(st.sessions, id)
	return map[string]any{}, nil
}

func (s *Server) cwoListSessions(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	matched := make([]*cwoSession, 0, len(st.sessions))
	for _, sess := range st.sessions {
		matched = append(matched, sess)
	}
	sort.Slice(matched, func(i, j int) bool {
		return matched[i].created.Before(matched[j].created) || (matched[i].created.Equal(matched[j].created) && matched[i].id < matched[j].id)
	})
	page, next, err := cwoPageOf(req.in, matched, 100)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, len(page))
	for _, sess := range page {
		item := map[string]any{"sessionId": sess.id, "createdAt": cborEpoch(sess.created), "lastActivityAt": cborEpoch(sess.lastUsed)}
		if sess.name != "" {
			item["sessionName"] = sess.name
		}
		items = append(items, item)
	}
	return map[string]any{"sessions": items, "nextToken": next}, nil
}

func (s *Server) cwoStartQuery(req cborRequest) (map[string]any, *cborErr) {
	spec, perr := cwoParseSQL(cborStr(req.in, "queryString"))
	if perr != nil {
		return nil, cwoInvalid("queryString: " + perr.Error())
	}
	sessionID := cborStr(req.in, "sessionId")
	st := s.cloudWatchOmni
	st.mu.Lock()
	if st.sessions[sessionID] == nil {
		st.mu.Unlock()
		return nil, cwoNotFound("Session", sessionID)
	}
	spec, err := st.resolveViewLocked(spec)
	st.mu.Unlock()
	if err != nil {
		return nil, err
	}

	res := s.cwoRun(spec)

	st.mu.Lock()
	defer st.mu.Unlock()
	sess := st.sessions[sessionID]
	if sess == nil {
		return nil, cwoNotFound("Session", sessionID)
	}
	now := st.now()
	updated := *sess
	updated.lastUsed = now
	st.sessions[sessionID] = &updated
	q := &cwoQuery{id: uuid.NewString(), session: sessionID, status: "Running", done: now.Add(st.step), result: res}
	if !res.found {
		q.status, q.result.rows = "Failed", nil
	}
	st.queries[q.id] = q
	st.queryOrder = append(st.queryOrder, q.id)
	for len(st.queryOrder) > cwoMaxQueries {
		delete(st.queries, st.queryOrder[0])
		st.queryOrder = st.queryOrder[1:]
	}
	return map[string]any{"queryId": q.id, "sessionId": sessionID}, nil
}

func (s *Server) cwoStopQuery(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	id := cborStr(req.in, "queryId")
	q := st.queries[id]
	if q == nil {
		return nil, cwoNotFound("Query", id)
	}
	q.settle(st.now())
	if q.status != "Running" {
		return nil, cwoConflict("Query", id, "query %s is %s and can't be stopped", id, q.status)
	}
	q.status, q.result.rows = "Cancelled", nil
	return map[string]any{}, nil
}

func (s *Server) cwoGetQueryResults(req cborRequest) (map[string]any, *cborErr) {
	st := s.cloudWatchOmni
	st.mu.Lock()
	defer st.mu.Unlock()
	id := cborStr(req.in, "queryId")
	q := st.queries[id]
	if q == nil {
		return nil, cwoNotFound("Query", id)
	}
	q.settle(st.now())
	stats := map[string]any{"partialResults": map[string]any{"partialResultsDetected": q.result.partial}}
	out := map[string]any{"status": q.status, "statistics": stats}
	if q.status != "Complete" {
		stats["percentComplete"] = 0.0
		return out, nil
	}
	stats["percentComplete"], stats["bytesScanned"] = 100.0, q.result.bytes
	stats["recordsScanned"], stats["recordsMatched"] = float64(q.result.scanned), float64(q.result.matched)
	page, next, err := cwoPageOf(req.in, q.result.rows, cwoDefaultLimit)
	if err != nil {
		return nil, err
	}
	out["rows"], out["nextToken"] = cwoRowsOut(page), next
	return out, nil
}

// ---- fields ----

type cwoField struct {
	name     string
	children map[string]*cwoField
}

func (f *cwoField) add(obj map[string]any, depth int, budget *int) {
	for k, v := range obj {
		child := f.children[k]
		if child == nil {
			if *budget <= 0 {
				continue
			}
			*budget--
			child = &cwoField{name: k, children: map[string]*cwoField{}}
			f.children[k] = child
		}
		if nested, ok := v.(map[string]any); ok && depth < 3 {
			child.add(nested, depth+1, budget)
		}
	}
}

func (f *cwoField) out() []any {
	names := make([]string, 0, len(f.children))
	for k := range f.children {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([]any, 0, len(names))
	for _, k := range names {
		item := map[string]any{"name": k}
		if c := f.children[k]; len(c.children) > 0 {
			item["children"] = c.out()
		}
		out = append(out, item)
	}
	return out
}

func cwoTime(in map[string]any, key string) (time.Time, bool) {
	switch t := in[key].(type) {
	case float64:
		if math.IsNaN(t) || math.Abs(t) > 1e11 {
			return time.Time{}, false
		}
		return time.UnixMilli(int64(t * 1000)).UTC(), true
	case string:
		ts, err := time.Parse(time.RFC3339Nano, t)
		return ts, err == nil
	}
	return time.Time{}, false
}

func (s *Server) cwoListTelemetryFields(req cborRequest) (map[string]any, *cborErr) {
	dataset := cborStr(req.in, "dataSetName")
	st := s.cloudWatchOmni
	st.mu.Lock()
	spec, err := st.resolveViewLocked(&cwoSQL{dataset: dataset})
	st.mu.Unlock()
	if err != nil {
		return nil, err
	}
	root := &cwoField{children: map[string]*cwoField{}}
	// Only logs are stored; a TRACES dataset has no fields.
	if cborStr(req.in, "telemetryType") != "TRACES" {
		events, _, found := s.cloudwatchlogs.cwoEvents(spec.dataset, cwoScanLimit)
		if !found {
			return nil, cwoNotFound("DataSet", dataset)
		}
		from, hasFrom := cwoTime(req.in, "startTime")
		to, hasTo := cwoTime(req.in, "endTime")
		budget := cwoMaxFields
		for _, k := range []string{"@timestamp", "@message", "@logStream", "@log"} {
			root.children[k] = &cwoField{name: k, children: map[string]*cwoField{}}
		}
		for _, e := range events {
			at := time.UnixMilli(e.ts)
			if (hasFrom && at.Before(from)) || (hasTo && at.After(to)) {
				continue
			}
			var obj map[string]any
			if json.Unmarshal([]byte(e.msg), &obj) == nil {
				root.add(obj, 1, &budget)
			}
		}
	}
	fields := root.out()
	page, next, perr := cwoPageOf(req.in, fields, 1000)
	if perr != nil {
		return nil, perr
	}
	return map[string]any{"fields": page, "nextToken": next}, nil
}

// ---- alert evaluation ----

const cwoMaxEvaluations = 25

// cwoEvaluateAlerts re-evaluates the listed alerts whose interval has passed:
// rules are read under the Omni lock, queries run with it released, and the
// outcome is applied only if the rule hasn't changed meanwhile.
func (s *Server) cwoEvaluateAlerts(ids []string) {
	type job struct {
		id      string
		version time.Time
		rule    map[string]any
		spec    *cwoSQL
	}
	st := s.cloudWatchOmni
	st.mu.Lock()
	now := st.now()
	jobs := []job{}
	for _, id := range ids {
		a := st.alerts[id]
		if a == nil || len(jobs) >= cwoMaxEvaluations {
			continue
		}
		tr := cborObj(a.rule, "telemetryRule")
		interval := time.Duration(cborNum(cborObj(tr, "evaluation"), "intervalSeconds", 60)) * time.Second
		if !a.evaluated.IsZero() && now.Sub(a.evaluated) < interval {
			continue
		}
		j := job{id: id, version: a.updated, rule: a.rule}
		if q := cborObj(tr, "query"); cborStr(q, "language") == "SQL" {
			if spec, err := cwoParseSQL(cborStr(q, "expression")); err == nil {
				j.spec, _ = st.resolveViewLocked(spec)
			}
		}
		jobs = append(jobs, j)
	}
	st.mu.Unlock()

	type outcome struct {
		state      string
		breached   *float64
		warn, crit int
	}
	outcomes := make([]outcome, len(jobs))
	for i, j := range jobs {
		var res *cwoResult
		if j.spec != nil {
			r := s.cwoRun(j.spec)
			if r.found {
				res = &r
			}
		}
		o := &outcomes[i]
		o.state, o.breached, o.warn, o.crit = cwoAlertOutcome(cborObj(j.rule, "telemetryRule"), j.spec, res)
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	now = st.now()
	for i, j := range jobs {
		a := st.alerts[j.id]
		if a == nil || !a.updated.Equal(j.version) {
			continue
		}
		o := outcomes[i]
		updated := *a
		if updated.state != o.state {
			updated.transitioned = now
		}
		updated.state, updated.breached, updated.warnCount, updated.critCount, updated.evaluated = o.state, o.breached, o.warn, o.crit, now
		st.alerts[j.id] = &updated
	}
}

// cwoAlertOutcome turns query results into an alert state. PromQL rules have
// no metric samples to read here, so they report their no-data treatment.
func cwoAlertOutcome(tr map[string]any, spec *cwoSQL, res *cwoResult) (string, *float64, int, int) {
	cond := cborObj(tr, "condition")
	noData := cborStr(cborObj(tr, "noData"), "treatAs")
	if noData == "" {
		noData = "NODATA"
	}
	if res == nil {
		return noData, nil, 0, 0
	}
	var values []float64
	if cborStr(cond, "thresholdMode") == "FIELD_VALUE" {
		field := cborStr(cond, "thresholdField")
		for _, row := range res.rows {
			if v, err := strconv.ParseFloat(row[field], 64); err == nil {
				values = append(values, v)
			}
		}
	} else {
		n := float64(len(res.rows))
		if spec != nil && spec.count && len(res.rows) == 1 {
			n, _ = strconv.ParseFloat(res.rows[0]["count"], 64)
		}
		values = []float64{n}
	}
	if len(values) == 0 {
		return noData, nil, 0, 0
	}
	comparator := cborStr(cond, "comparator")
	breaches := func(key string) (int, *float64) {
		limit, ok := cond[key].(float64)
		if !ok {
			return 0, nil
		}
		n := 0
		var worst *float64
		for _, v := range values {
			hit := false
			switch comparator {
			case "LT":
				hit = v < limit
			case "LTE":
				hit = v <= limit
			case "GTE":
				hit = v >= limit
			default:
				hit = v > limit
			}
			if hit {
				n++
				if worst == nil || (strings.HasPrefix(comparator, "LT") && v < *worst) || (!strings.HasPrefix(comparator, "LT") && v > *worst) {
					v := v
					worst = &v
				}
			}
		}
		return n, worst
	}
	crit, critWorst := breaches("criticalThreshold")
	warn, warnWorst := breaches("warningThreshold")
	switch {
	case crit > 0:
		return "CRITICAL", critWorst, warn, crit
	case warn > 0:
		return "WARNING", warnWorst, warn, crit
	}
	return "OK", nil, 0, 0
}

// ---- context graph ----

func (s *Server) cwoGetContextGraph(req cborRequest) (map[string]any, *cborErr) {
	from, ok1 := cwoTime(req.in, "startTime")
	to, ok2 := cwoTime(req.in, "endTime")
	if !ok1 || !ok2 || !from.Before(to) {
		return nil, cwoInvalid("startTime must be before endTime")
	}
	withMeta, _ := cborBool(req.in, "includeMetadata")
	groups := s.cloudwatchlogs.cwoGroups(500)
	alarms := s.cloudwatch.cwoAlarmNames(500)

	nodes := []map[string]any{}
	for _, g := range groups {
		first, last := time.UnixMilli(g.created), time.UnixMilli(g.lastEvent)
		if first.After(to) || last.Before(from) {
			continue
		}
		n := map[string]any{
			"nodeId": "logs:" + g.name, "nodeType": "RESOURCE", "name": g.name, "alternateNames": []any{g.arn},
			"nodeProperties": map[string]any{"region": cwoRegion, "cloudProvider": "aws", "sourceAccountId": cwoAccount, "namespace": "AWS/Logs", "category": "STORAGE"},
			"signalTypes":    []any{"LOGS"}, "sources": []any{"TELEMETRY"},
			"firstObservedAt": cborEpoch(first), "lastObservedAt": cborEpoch(last), "edges": []any{},
		}
		if withMeta {
			n["metadata"] = map[string]any{"logs": []any{map[string]any{"attributes": map[string]any{"@log": g.name}}}}
		}
		nodes = append(nodes, n)
	}
	for _, name := range alarms {
		n := map[string]any{
			"nodeId": "alarm:" + name, "nodeType": "RESOURCE", "name": name,
			"nodeProperties": map[string]any{"region": cwoRegion, "cloudProvider": "aws", "sourceAccountId": cwoAccount, "namespace": "AWS/CloudWatch"},
			"signalTypes":    []any{"METRICS"}, "sources": []any{"TELEMETRY"}, "edges": []any{},
		}
		if withMeta {
			n["metadata"] = map[string]any{"metrics": []any{map[string]any{"name": name, "attributes": map[string]any{"AlarmName": name}}}}
		}
		nodes = append(nodes, n)
	}
	f := cborObj(req.in, "nodeFilters")
	kept := []map[string]any{}
	for _, n := range nodes {
		if cwoNodeMatches(n, f) {
			kept = append(kept, n)
		}
	}
	page, next, err := cwoPageOf(req.in, kept, 100)
	if err != nil {
		return nil, err
	}
	items := make([]any, len(page))
	for i, n := range page {
		items[i] = n
	}
	return map[string]any{"nodes": items, "nextToken": next}, nil
}

func cwoNodeMatches(n, f map[string]any) bool {
	props := cborObj(n, "nodeProperties")
	if id := cborStr(f, "nodeId"); id != "" && id != cborStr(n, "nodeId") {
		return false
	}
	if t := cborStr(f, "nodeType"); t != "" && t != cborStr(n, "nodeType") {
		return false
	}
	if name := cborStr(f, "name"); name != "" && !strings.Contains(cborStr(n, "name"), name) {
		return false
	}
	for key, prop := range map[string]string{"region": "region", "cloudProvider": "cloudProvider", "sourceAccountId": "sourceAccountId", "namespace": "namespace", "category": "category"} {
		if want := cborStrings(f, key); len(want) > 0 && !cwoHas(want, cborStr(props, prop)) {
			return false
		}
	}
	if want := cborStrings(f, "sources"); len(want) > 0 && !cwoHas(want, "TELEMETRY") {
		return false
	}
	// Nodes here carry no tags or telemetry attributes.
	return len(cborList(f, "tags")) == 0 && len(cborList(f, "telemetryAttributes")) == 0 && len(cborList(f, "stage")) == 0
}
