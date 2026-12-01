package server

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Q App sessions run an app version: input cards take values (form cards
// collect submissions), and query and plugin cards compute a deterministic
// output once every card they depend on is complete, IN_PROGRESS for a
// short while after each change. Files reach file-upload cards through
// ImportDocument or a presigned POST to this server; session data exports to
// a CSV served from this server.

const (
	qappUploadPath  = "/_stackyard/qapps/uploads/"
	qappExportPath  = "/_stackyard/qapps/exports/"
	qappMaxFile     = 512 << 10
	qappMaxExport   = 1 << 20
	qappMaxExports  = 50
	qappMaxOutput   = 4000
	qappURLLifetime = time.Hour
)

type qappSession struct {
	id, appID, name                       string
	appVersion                            int
	sharing, acceptResponses, revealCards bool
	values                                map[string]string
	submissions                           map[string][]qappSubmission
	tags                                  map[string]string
	updated                               time.Time
	size                                  int
}

type qappSubmission struct {
	id, value string
	at        time.Time
}

type qappFile struct {
	id, name, appID, cardID, sessionID string
	size                               int
}

type qappUpload struct {
	file          qappFile
	instance, key string
	sha256        string
	expiry        time.Time
}

type qappExport struct {
	key     string
	csv     []byte
	expiry  time.Time
	created time.Time
}

func (inst *qappInstance) session(id string) (*qappSession, *wsdmErr) {
	if se := inst.sessions[id]; se != nil {
		return se, nil
	}
	return nil, qappNotFound("Session", id)
}

func (se *qappSession) cards(inst *qappInstance) []qappCard {
	if a := inst.apps[se.appID]; a != nil {
		if v := a.version(se.appVersion); v != nil {
			return v.cards
		}
	}
	return nil
}

// qappCardState is one card's computed state and value.
type qappCardState struct{ state, value string }

// evaluate computes every card's state for the session at now.
func (se *qappSession) evaluate(cards []qappCard, delay time.Duration, now time.Time) map[string]qappCardState {
	out := map[string]qappCardState{}
	titles := map[string]string{}
	for _, c := range cards {
		titles[c.id] = c.title
		switch c.kind {
		case "textInput":
			v, ok := se.values[c.id]
			if !ok {
				v = lcoreStr(c.fields, "defaultValue")
			}
			out[c.id] = qappReady(v)
		case "fileUpload":
			v, ok := se.values[c.id]
			if !ok {
				v = lcoreStr(c.fields, "filename")
			}
			out[c.id] = qappReady(v)
		case "formInput":
			subs := se.submissions[c.id]
			if len(subs) == 0 {
				out[c.id] = qappCardState{"WAITING", ""}
			} else {
				out[c.id] = qappCardState{"COMPLETED", subs[len(subs)-1].value}
			}
		}
	}
	// Query and plugin cards settle in dependency order (bounded passes).
	for pass := 0; pass <= len(cards); pass++ {
		changed := false
		for _, c := range cards {
			if c.kind != "qQuery" && c.kind != "qPlugin" {
				continue
			}
			if _, done := out[c.id]; done {
				continue
			}
			ready := true
			for _, d := range c.deps {
				if out[d].state != "COMPLETED" {
					ready = false
				}
			}
			if !ready {
				continue
			}
			changed = true
			if now.Before(se.updated.Add(delay)) {
				out[c.id] = qappCardState{"IN_PROGRESS", ""}
				continue
			}
			out[c.id] = qappCardState{"COMPLETED", qappAnswer(c, titles, out)}
		}
		if !changed {
			break
		}
	}
	for _, c := range cards {
		if _, ok := out[c.id]; !ok {
			out[c.id] = qappCardState{"WAITING", ""}
		}
	}
	return out
}

func qappReady(v string) qappCardState {
	if v == "" {
		return qappCardState{"WAITING", ""}
	}
	return qappCardState{"COMPLETED", v}
}

// qappAnswer is the deterministic output of a query or plugin card: its
// prompt with each @Title reference replaced by that card's value, and a
// short digest of the whole.
func qappAnswer(c qappCard, titles map[string]string, states map[string]qappCardState) string {
	prompt := lcoreStr(c.fields, "prompt")
	pairs := []string{}
	for _, d := range c.deps {
		pairs = append(pairs, "@"+titles[d], states[d].value)
	}
	resolved := strings.NewReplacer(pairs...).Replace(prompt)
	sum := sha256.Sum256([]byte(c.id + "\x00" + resolved))
	source := lcoreStr(c.fields, "outputSource")
	if source == "" {
		source = "approved-sources"
	}
	prefix := "Answer (" + source + ")"
	if c.kind == "qPlugin" {
		prefix = "Plugin " + lcoreStr(c.fields, "pluginId")
		if a := lcoreStr(c.fields, "actionIdentifier"); a != "" {
			prefix += " action " + a
		}
	}
	out := prefix + " [" + hex.EncodeToString(sum[:4]) + "]: " + resolved
	if r := []rune(out); len(r) > qappMaxOutput {
		out = string(r[:qappMaxOutput])
	}
	return out
}

func (se *qappSession) recompute() {
	n := 0
	for _, v := range se.values {
		n += len(v)
	}
	for _, subs := range se.submissions {
		for _, sub := range subs {
			n += len(sub.value)
		}
	}
	se.size = n
}

// applyValues applies card values to a copy of se and returns it.
func (se *qappSession) applyValues(cards []qappCard, values []any, now time.Time) (*qappSession, *wsdmErr) {
	byID := map[string]qappCard{}
	for _, c := range cards {
		byID[c.id] = c
	}
	next := *se
	next.values = make(map[string]string, len(se.values))
	for k, v := range se.values {
		next.values[k] = v
	}
	next.submissions = make(map[string][]qappSubmission, len(se.submissions))
	for k, v := range se.submissions {
		next.submissions[k] = v
	}
	for _, raw := range values {
		cv, _ := raw.(map[string]any)
		id, value := lcoreStr(cv, "cardId"), lcoreStr(cv, "value")
		c, ok := byID[id]
		switch {
		case !ok:
			return nil, wsdmInvalid("card %s is not in app version %d", id, se.appVersion)
		case c.kind == "qQuery" || c.kind == "qPlugin":
			return nil, wsdmInvalid("card %s computes its own output", id)
		case c.kind != "formInput":
			next.values[id] = value
			continue
		}
		subs := append([]qappSubmission{}, next.submissions[id]...)
		mut := lcoreObj(cv, "submissionMutation")
		kind, subID := lcoreStr(mut, "mutationType"), lcoreStr(mut, "submissionId")
		if mut == nil {
			kind = "add"
			if !se.acceptResponses && len(subs) > 0 {
				kind, subID = "edit", subs[len(subs)-1].id
			}
		}
		idx := -1
		for i, sub := range subs {
			if sub.id == subID {
				idx = i
			}
		}
		switch {
		case kind == "add":
			if len(subs) >= qappMaxSubmissions {
				return nil, qappQuota("Session", "a card takes at most %d submissions", qappMaxSubmissions)
			}
			subs = append(subs, qappSubmission{id: uuid.NewString(), value: value, at: now})
		case idx < 0:
			return nil, qappNotFound("Submission", subID)
		case kind == "edit":
			subs[idx] = qappSubmission{id: subID, value: value, at: now}
		default:
			subs = append(subs[:idx:idx], subs[idx+1:]...)
		}
		next.submissions[id] = subs
	}
	next.updated = now
	next.recompute()
	if next.size > qappMaxSessionData {
		return nil, qappQuota("Session", "a session holds at most %d bytes of values", qappMaxSessionData)
	}
	return &next, nil
}

// store puts next in place of the session it replaces, within the byte budget.
func (st *qappStore) storeSession(inst *qappInstance, old, next *qappSession) *wsdmErr {
	oldSize := 0
	if old != nil {
		oldSize = old.size
	}
	if st.bytes-oldSize+next.size > qappMaxBytes {
		return qappQuota("Session", "Stackyard's Q Apps storage is full")
	}
	st.bytes += next.size - oldSize
	inst.sessions[next.id] = next
	return nil
}

func (s *Server) qappStartSession(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappDo(req, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		a, e := inst.app(lcoreStr(req.in, "appId"))
		if e != nil {
			return nil, e
		}
		n, _ := lcoreInt(req.in, "appVersion")
		v := a.version(n)
		if v == nil {
			return nil, qappNotFound("Q App version", a.id)
		}
		if id := lcoreStr(req.in, "sessionId"); id != "" {
			se, e := inst.session(id)
			if e != nil {
				return nil, e
			}
			if se.appID != a.id || !se.sharing {
				return nil, wsdmInvalid("session %s is not a shared session of app %s", id, a.id)
			}
			return map[string]any{"sessionId": se.id, "sessionArn": qappSessionArn(inst.id, a.id, se.id)}, nil
		}
		if len(inst.sessions) >= qappMaxSessions {
			return nil, qappQuota("Session", "at most %d sessions per instance", qappMaxSessions)
		}
		tags, ok := lcoreMergeTags(nil, lcoreObj(req.in, "tags"))
		if !ok {
			return nil, wsdmInvalid("at most %d tags, none starting with aws:", lcoreMaxTags)
		}
		se := &qappSession{id: uuid.NewString(), appID: a.id, appVersion: n, tags: tags, values: map[string]string{}, submissions: map[string][]qappSubmission{}}
		next, e := se.applyValues(v.cards, lcoreList(req.in, "initialValues"), time.Now().UTC())
		if e != nil {
			return nil, e
		}
		if e := st.storeSession(inst, nil, next); e != nil {
			return nil, e
		}
		return map[string]any{"sessionId": se.id, "sessionArn": qappSessionArn(inst.id, a.id, se.id)}, nil
	})
}

func (s *Server) qappUpdateSession(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappDo(req, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		se, e := inst.session(lcoreStr(req.in, "sessionId"))
		if e != nil {
			return nil, e
		}
		next, e := se.applyValues(se.cards(inst), lcoreList(req.in, "values"), time.Now().UTC())
		if e != nil {
			return nil, e
		}
		if e := st.storeSession(inst, se, next); e != nil {
			return nil, e
		}
		return map[string]any{"sessionId": se.id, "sessionArn": qappSessionArn(inst.id, se.appID, se.id)}, nil
	})
}

func (s *Server) qappGetSession(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappDo(req, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		se, e := inst.session(lcoreStr(req.in, "sessionId"))
		if e != nil {
			return nil, e
		}
		cards := se.cards(inst)
		states := se.evaluate(cards, st.delay, time.Now())
		status, all := "COMPLETED", map[string]any{}
		for _, c := range cards {
			cs := states[c.id]
			entry := map[string]any{"currentState": cs.state, "currentValue": cs.value}
			if subs := se.submissions[c.id]; len(subs) > 0 {
				list := []any{}
				for _, sub := range subs {
					list = append(list, map[string]any{"value": qappDoc(sub.value), "submissionId": sub.id, "timestamp": qappISO(sub.at)})
				}
				entry["submissions"] = list
			}
			all[c.id] = entry
			switch {
			case cs.state == "IN_PROGRESS":
				status = "IN_PROGRESS"
			case cs.state == "WAITING" && status == "COMPLETED":
				status = "WAITING"
			}
		}
		out := map[string]any{
			"sessionId": se.id, "sessionArn": qappSessionArn(inst.id, se.appID, se.id), "appVersion": float64(se.appVersion),
			"status": status, "cardStatus": all, "userIsHost": true,
		}
		if it := inst.itemFor(se.appID); it != nil {
			out["latestPublishedAppVersion"] = float64(it.appVersion)
		}
		if se.name != "" {
			out["sessionName"] = se.name
		}
		return out, nil
	})
}

// qappDoc decodes a submitted value as a JSON document when it is one.
func qappDoc(v string) any {
	var doc any
	if json.Unmarshal([]byte(v), &doc) == nil {
		return doc
	}
	return v
}

func (s *Server) qappStopSession(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappDo(req, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		se, e := inst.session(lcoreStr(req.in, "sessionId"))
		if e != nil {
			return nil, e
		}
		st.bytes -= se.size
		delete(inst.sessions, se.id)
		return map[string]any{}, nil
	})
}

func (se *qappSession) metadata(inst *qappInstance) map[string]any {
	out := map[string]any{
		"sessionId": se.id, "sessionArn": qappSessionArn(inst.id, se.appID, se.id), "sessionOwner": true,
		"sharingConfiguration": map[string]any{"enabled": se.sharing, "acceptResponses": se.acceptResponses, "revealCards": se.revealCards},
	}
	if se.name != "" {
		out["sessionName"] = se.name
	}
	return out
}

func (s *Server) qappGetSessionMetadata(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappDo(req, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		se, e := inst.session(lcoreStr(req.in, "sessionId"))
		if e != nil {
			return nil, e
		}
		return se.metadata(inst), nil
	})
}

func (s *Server) qappUpdateSessionMetadata(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappDo(req, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		se, e := inst.session(lcoreStr(req.in, "sessionId"))
		if e != nil {
			return nil, e
		}
		sc := lcoreObj(req.in, "sharingConfiguration")
		next := *se
		next.sharing, _ = sc["enabled"].(bool)
		next.acceptResponses, _ = sc["acceptResponses"].(bool)
		next.revealCards, _ = sc["revealCards"].(bool)
		if v, ok := req.in["sessionName"].(string); ok {
			next.name = v
		}
		if !next.sharing && (next.acceptResponses || next.revealCards) {
			return nil, wsdmInvalid("acceptResponses and revealCards need sharing enabled")
		}
		inst.sessions[se.id] = &next
		return next.metadata(inst), nil
	})
}

func (se *qappSession) rows() []map[string]any {
	var rows []map[string]any
	for _, card := range lcoreSortedKeys(se.submissions) {
		for _, sub := range se.submissions[card] {
			rows = append(rows, map[string]any{
				"cardId": card, "value": qappDoc(sub.value), "user": map[string]any{"userId": qappUser},
				"submissionId": sub.id, "timestamp": qappISO(sub.at),
			})
		}
	}
	return rows
}

func (s *Server) qappListSessionData(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappDo(req, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		se, e := inst.session(lcoreStr(req.in, "sessionId"))
		if e != nil {
			return nil, e
		}
		data := []any{}
		for _, row := range se.rows() {
			data = append(data, row)
		}
		return map[string]any{"sessionId": se.id, "sessionArn": qappSessionArn(inst.id, se.appID, se.id), "sessionData": data}, nil
	})
}

func (s *Server) qappExportSession(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappDo(req, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		se, e := inst.session(lcoreStr(req.in, "sessionId"))
		if e != nil {
			return nil, e
		}
		var buf bytes.Buffer
		w := csv.NewWriter(&buf)
		_ = w.Write([]string{"cardId", "submissionId", "userId", "timestamp", "value"})
		for _, card := range lcoreSortedKeys(se.submissions) {
			for _, sub := range se.submissions[card] {
				if buf.Len()+len(sub.value) > qappMaxExport {
					return nil, &wsdmErr{status: http.StatusRequestEntityTooLarge, code: "ContentTooLargeException", msg: "the export is larger than 1 MiB", resID: se.id, resType: "Session"}
				}
				_ = w.Write([]string{card, sub.id, qappUser, qappISO(sub.at), sub.value})
				w.Flush()
			}
		}
		w.Flush()
		if len(st.exports) >= qappMaxExports {
			oldest := ""
			for id, x := range st.exports {
				if oldest == "" || x.created.Before(st.exports[oldest].created) {
					oldest = id
				}
			}
			st.bytes -= len(st.exports[oldest].csv)
			delete(st.exports, oldest)
		}
		if st.bytes+buf.Len() > qappMaxBytes {
			return nil, qappQuota("Session", "Stackyard's Q Apps storage is full")
		}
		now := time.Now().UTC()
		id := uuid.NewString()
		x := &qappExport{key: wsdmToken(), csv: buf.Bytes(), expiry: now.Add(qappURLLifetime), created: now}
		st.exports[id] = x
		st.bytes += len(x.csv)
		return map[string]any{
			"csvFileLink": req.base + qappExportPath + id + "?key=" + url.QueryEscape(x.key),
			"expiresAt":   qappISO(x.expiry), "sessionArn": qappSessionArn(inst.id, se.appID, se.id),
		}, nil
	})
}

// handleQAppsExport serves an exported session CSV.
func (s *Server) handleQAppsExport(w http.ResponseWriter, r *http.Request) {
	st := s.qapps
	id, key := r.PathValue("id"), r.URL.Query().Get("key")
	st.mu.Lock()
	x := st.exports[id]
	ok := x != nil && subtle.ConstantTimeCompare([]byte(x.key), []byte(key)) == 1 && time.Now().Before(x.expiry)
	var body []byte
	if ok {
		body = x.csv
	}
	st.mu.Unlock()
	if !ok {
		wsdmPlainError(w, http.StatusForbidden, "the export link is not valid or has expired")
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// ---- files ----

// fileCard checks that cardID is a file-upload card of the app's latest
// version and, for SESSION scope, that the session belongs to the app.
func (inst *qappInstance) fileCard(in map[string]any) (*qappApp, *qappSession, *wsdmErr) {
	a, e := inst.app(lcoreStr(in, "appId"))
	if e != nil {
		return nil, nil, e
	}
	cardID := lcoreStr(in, "cardId")
	found := false
	for _, c := range a.latest().cards {
		found = found || (c.id == cardID && c.kind == "fileUpload")
	}
	if !found {
		return nil, nil, wsdmInvalid("card %s is not a file-upload card of app %s", cardID, a.id)
	}
	if lcoreStr(in, "scope") != "SESSION" {
		return a, nil, nil
	}
	se, e := inst.session(lcoreStr(in, "sessionId"))
	if e != nil {
		return nil, nil, e
	}
	if se.appID != a.id {
		return nil, nil, wsdmInvalid("session %s does not run app %s", se.id, a.id)
	}
	return a, se, nil
}

// attach records a file (its name and size; the bytes aren't kept) and, for a session, makes it the card's value.
func (st *qappStore) attach(inst *qappInstance, f qappFile) *wsdmErr {
	if len(inst.files) >= qappMaxFiles {
		return qappQuota("File", "at most %d files per instance", qappMaxFiles)
	}
	if f.sessionID != "" {
		se := inst.sessions[f.sessionID]
		if se == nil {
			return qappNotFound("Session", f.sessionID)
		}
		next := *se
		next.values = map[string]string{f.cardID: f.name}
		for k, v := range se.values {
			if k != f.cardID {
				next.values[k] = v
			}
		}
		next.updated = time.Now().UTC()
		next.recompute()
		if e := st.storeSession(inst, se, &next); e != nil {
			return e
		}
	}
	inst.files[f.id] = &f
	return nil
}

func (s *Server) qappImportDocument(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappDo(req, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		a, se, e := inst.fileCard(req.in)
		if e != nil {
			return nil, e
		}
		data, err := base64.StdEncoding.DecodeString(lcoreStr(req.in, "fileContentsBase64"))
		if err != nil {
			return nil, wsdmInvalid("fileContentsBase64 is not valid base64")
		}
		if len(data) == 0 || len(data) > qappMaxFile {
			return nil, &wsdmErr{status: http.StatusRequestEntityTooLarge, code: "ContentTooLargeException", msg: fmt.Sprintf("a document must hold 1 to %d bytes", qappMaxFile), resID: a.id, resType: "File"}
		}
		f := qappFile{id: uuid.NewString(), name: lcoreStr(req.in, "fileName"), appID: a.id, cardID: lcoreStr(req.in, "cardId"), size: len(data)}
		if se != nil {
			f.sessionID = se.id
		}
		if e := st.attach(inst, f); e != nil {
			return nil, e
		}
		return map[string]any{"fileId": f.id}, nil
	})
}

func (s *Server) qappCreatePresignedURL(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappDo(req, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		a, se, e := inst.fileCard(req.in)
		if e != nil {
			return nil, e
		}
		if len(st.uploads) >= qappMaxFiles {
			oldest := ""
			for id, u := range st.uploads {
				if oldest == "" || u.expiry.Before(st.uploads[oldest].expiry) {
					oldest = id
				}
			}
			delete(st.uploads, oldest)
		}
		u := &qappUpload{
			file:     qappFile{id: uuid.NewString(), name: lcoreStr(req.in, "fileName"), appID: a.id, cardID: lcoreStr(req.in, "cardId")},
			instance: inst.id, key: wsdmToken(), sha256: lcoreStr(req.in, "fileContentsSha256"), expiry: time.Now().UTC().Add(qappURLLifetime),
		}
		if se != nil {
			u.file.sessionID = se.id
		}
		st.uploads[u.file.id] = u
		return map[string]any{
			"fileId": u.file.id, "presignedUrl": req.base + qappUploadPath + u.file.id,
			"presignedUrlFields":     map[string]any{"key": u.key, "x-amz-checksum-sha256": u.sha256},
			"presignedUrlExpiration": qappISO(u.expiry),
		}, nil
	})
}

// handleQAppsUpload takes a presigned multipart POST: the form's key field
// must match, and the file part's SHA-256 must match the declared checksum.
func (s *Server) handleQAppsUpload(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength <= 0 || r.ContentLength > qappMaxFile+64<<10 {
		wsdmPlainError(w, http.StatusBadRequest, fmt.Sprintf("the body must declare a Content-Length of at most %d bytes", qappMaxFile+64<<10))
		return
	}
	mt, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/form-data" || params["boundary"] == "" {
		wsdmPlainError(w, http.StatusBadRequest, "the body must be multipart/form-data")
		return
	}
	mr := multipart.NewReader(io.LimitReader(r.Body, r.ContentLength), params["boundary"])
	key := ""
	var data []byte
	found := false
	for parts := 0; parts < 16; parts++ {
		p, err := mr.NextPart()
		if err != nil {
			break
		}
		val, err := io.ReadAll(io.LimitReader(p, qappMaxFile+1))
		if err != nil || len(val) > qappMaxFile {
			wsdmPlainError(w, http.StatusBadRequest, "a form part is too large")
			return
		}
		switch p.FormName() {
		case "key":
			key = string(val)
		case "file":
			data, found = val, true
		}
	}
	st := s.qapps
	id := r.PathValue("id")
	st.mu.Lock()
	defer st.mu.Unlock()
	u := st.uploads[id]
	if u == nil || subtle.ConstantTimeCompare([]byte(u.key), []byte(key)) != 1 || time.Now().After(u.expiry) {
		wsdmPlainError(w, http.StatusForbidden, "the presigned URL is not valid or has expired")
		return
	}
	sum := sha256.Sum256(data)
	if !found || len(data) == 0 || (base64.StdEncoding.EncodeToString(sum[:]) != u.sha256 && hex.EncodeToString(sum[:]) != strings.ToLower(u.sha256)) {
		wsdmPlainError(w, http.StatusBadRequest, "the file part is missing or does not match fileContentsSha256")
		return
	}
	inst := st.instances[u.instance]
	if inst == nil {
		wsdmPlainError(w, http.StatusConflict, "the Q Apps instance was removed")
		return
	}
	f := u.file
	f.size = len(data)
	if e := st.attach(inst, f); e != nil {
		wsdmPlainError(w, e.status, e.msg)
		return
	}
	delete(st.uploads, id)
	w.WriteHeader(http.StatusNoContent)
}
