package server

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
)

// Content uploads and contents. StartContentUpload hands out a URL on this
// server that takes one PUT of the declared content type (bounded); the
// upload ID then backs CreateContent or UpdateContent (a new revision) or,
// for a CSV on a quick-responses knowledge base, StartImportJob. Content goes
// CREATE_IN_PROGRESS -> ACTIVE once indexed; GetContent returns a download
// URL on this server.

const (
	wsdmUploadPath   = "/_stackyard/wisdom/uploads/"
	wsdmDownloadPath = "/_stackyard/wisdom/contents/"
	wsdmMaxUpload    = 512 << 10
	wsdmMaxIndexed   = 64 << 10 // text bytes kept per content for search
	wsdmMaxWords     = 5000
	wsdmURLLifetime  = time.Hour
	// The model gives no lifetime for content download URLs; they last
	// a few minutes and each GetContent issues a fresh one.
	wsdmDownloadLifetime = 10 * time.Minute
)

type wsdmUpload struct {
	id, kbID, contentType, key string
	created, expiry            time.Time
	body                       []byte
	done                       bool
}

type wsdmContent struct {
	id, name, title, contentType, linkOut, downloadKey string
	metadata, tags                                     map[string]string
	revision                                           int
	body                                               []byte // shared with its upload, never mutated
	text                                               string // indexed text, bounded
	words                                              map[string]bool
	readyAt, downloadExpiry                            time.Time
}

func wsdmToken() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (st *wsdmStore) dropUpload(id string) {
	if u := st.uploads[id]; u != nil {
		st.bytes -= len(u.body)
		delete(st.uploads, id)
	}
}

// upload returns a finished, unexpired upload for kb.
func (st *wsdmStore) upload(kb *wsdmKB, id string) (*wsdmUpload, *wsdmErr) {
	u := st.uploads[id]
	switch {
	case u == nil || u.kbID != kb.id:
		return nil, wsdmInvalid("upload %s does not exist for knowledge base %s", id, kb.id)
	case !u.done:
		return nil, wsdmInvalid("nothing has been uploaded for upload %s", id)
	}
	return u, nil
}

func (s *Server) wsdmStartContentUpload(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	kb, e := st.kb(lcoreStr(req.in, "knowledgeBaseId"))
	if e != nil {
		return nil, e
	}
	ct := lcoreStr(req.in, "contentType")
	switch {
	case kb.typ == "EXTERNAL":
		return nil, wsdmInvalid("contents of an EXTERNAL knowledge base come from its AppIntegrations source")
	case kb.typ == "QUICK_RESPONSES" && ct != "text/csv":
		return nil, wsdmInvalid("a QUICK_RESPONSES knowledge base takes text/csv uploads for import jobs")
	}
	if !wsdmContentTypeOK(ct) {
		return nil, wsdmInvalid("unsupported contentType %s", ct)
	}
	ttl := 60
	if v, ok := lcoreInt(req.in, "presignedUrlTimeToLive"); ok {
		ttl = min(max(v, 1), 60)
	}
	if len(st.uploads) >= wsdmMaxUploads {
		oldest := ""
		for id, u := range st.uploads {
			if oldest == "" || u.created.Before(st.uploads[oldest].created) {
				oldest = id
			}
		}
		st.dropUpload(oldest)
	}
	now := time.Now().UTC()
	u := &wsdmUpload{id: uuid.NewString(), kbID: kb.id, contentType: ct, key: wsdmToken(), created: now, expiry: now.Add(time.Duration(ttl) * time.Minute)}
	st.uploads[u.id] = u
	return map[string]any{
		"uploadId": u.id, "url": wsdmUploadURL(req.base, u), "urlExpiry": wsdmEpoch(u.expiry),
		"headersToInclude": map[string]any{"Content-Type": ct},
	}, nil
}

func wsdmUploadURL(base string, u *wsdmUpload) string {
	return base + wsdmUploadPath + u.id + "?key=" + url.QueryEscape(u.key)
}

func wsdmContentTypeOK(ct string) bool {
	switch ct {
	case "text/plain", "text/html", "text/csv", "application/pdf",
		"application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		"application/x.wisdom-json;source=salesforce", "application/x.wisdom-json;source=servicenow",
		"application/x.wisdom-json;source=zendesk":
		return true
	}
	return false
}

// handleWisdomUpload takes the bytes of one content upload.
func (s *Server) handleWisdomUpload(w http.ResponseWriter, r *http.Request) {
	st := s.wisdom
	id, key := r.PathValue("id"), r.URL.Query().Get("key")
	st.mu.Lock()
	u := st.uploads[id]
	ok := u != nil && subtle.ConstantTimeCompare([]byte(u.key), []byte(key)) == 1 && time.Now().Before(u.expiry)
	st.mu.Unlock()
	if !ok {
		wsdmPlainError(w, http.StatusForbidden, "the upload URL is not valid or has expired")
		return
	}
	if r.ContentLength <= 0 || r.ContentLength > wsdmMaxUpload {
		wsdmPlainError(w, http.StatusBadRequest, fmt.Sprintf("the body must declare a Content-Length from 1 to %d bytes", wsdmMaxUpload))
		return
	}
	if strings.ReplaceAll(strings.ToLower(r.Header.Get("Content-Type")), " ", "") != u.contentType {
		wsdmPlainError(w, http.StatusBadRequest, "Content-Type must be "+u.contentType)
		return
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, r.ContentLength))
	if err != nil || int64(len(data)) != r.ContentLength {
		wsdmPlainError(w, http.StatusBadRequest, "the body ended early")
		return
	}
	st.mu.Lock()
	stored := st.uploads[id] == u
	full := st.bytes-len(u.body)+len(data) > wsdmMaxBytes
	if stored && !full {
		st.bytes += len(data) - len(u.body)
		u.body, u.done = data, true
	}
	st.mu.Unlock()
	switch {
	case !stored:
		wsdmPlainError(w, http.StatusConflict, "the upload was removed")
	case full:
		wsdmPlainError(w, http.StatusInsufficientStorage, "Stackyard's Wisdom upload storage is full")
	default:
		w.WriteHeader(http.StatusOK)
	}
}

// handleWisdomDownload serves a content's bytes under a constant,
// non-HTML content type.
func (s *Server) handleWisdomDownload(w http.ResponseWriter, r *http.Request) {
	st := s.wisdom
	kbID, id, key := r.PathValue("kb"), r.PathValue("id"), r.URL.Query().Get("key")
	st.mu.Lock()
	var body []byte
	var ct string
	ok := false
	if kb := st.kbs[kbID]; kb != nil {
		if c := kb.contents[id]; c != nil && c.downloadKey != "" && time.Now().Before(c.downloadExpiry) &&
			subtle.ConstantTimeCompare([]byte(c.downloadKey), []byte(key)) == 1 {
			body, ct, ok = c.body, c.contentType, true
		}
	}
	st.mu.Unlock()
	if !ok {
		wsdmPlainError(w, http.StatusForbidden, "the download URL is not valid or has expired")
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	switch ct {
	case "text/plain":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	case "text/csv":
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	case "application/pdf":
		w.Header().Set("Content-Type", "application/pdf")
	default:
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func wsdmPlainError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, msg+"\n")
}

// ---- indexing ----

// wsdmExtractText returns the searchable text of an upload, bounded.
func wsdmExtractText(ct string, body []byte) string {
	if len(body) > wsdmMaxIndexed {
		body = body[:wsdmMaxIndexed]
	}
	switch {
	case ct == "text/plain" || ct == "text/csv":
		return string(body)
	case ct == "text/html":
		var b strings.Builder
		inTag := false
		for _, r := range string(body) {
			switch {
			case r == '<':
				inTag = true
			case r == '>':
				inTag = false
				b.WriteByte(' ')
			case !inTag:
				b.WriteRune(r)
			}
		}
		return strings.Join(strings.Fields(b.String()), " ")
	case strings.HasPrefix(ct, "application/x.wisdom-json"):
		var doc any
		if json.Unmarshal(body, &doc) != nil {
			return ""
		}
		var parts []string
		wsdmJSONStrings(doc, &parts, 0)
		return strings.Join(parts, " ")
	}
	return "" // PDF and Word documents are searched by title and metadata only
}

func wsdmJSONStrings(v any, out *[]string, depth int) {
	if depth > 16 || len(*out) > 2000 {
		return
	}
	switch t := v.(type) {
	case string:
		*out = append(*out, t)
	case map[string]any:
		for _, k := range lcoreSortedKeys(t) {
			wsdmJSONStrings(t[k], out, depth+1)
		}
	case []any:
		for _, item := range t {
			wsdmJSONStrings(item, out, depth+1)
		}
	}
}

// wsdmWords splits text into lower-case words.
func wsdmWords(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

func (c *wsdmContent) index() {
	c.text = wsdmExtractText(c.contentType, c.body)
	c.words = map[string]bool{}
	for _, part := range []string{c.title, c.name, c.text} {
		for _, w := range wsdmWords(part) {
			if len(c.words) >= wsdmMaxWords {
				return
			}
			c.words[w] = true
		}
	}
	for _, k := range lcoreSortedKeys(c.metadata) {
		for _, w := range wsdmWords(c.metadata[k]) {
			if len(c.words) < wsdmMaxWords {
				c.words[w] = true
			}
		}
	}
}

// ---- contents ----

func (c *wsdmContent) status(now time.Time) string {
	if now.Before(c.readyAt) {
		return "CREATE_IN_PROGRESS"
	}
	return "ACTIVE"
}

func (c *wsdmContent) summary(kb *wsdmKB, now time.Time) map[string]any {
	return map[string]any{
		"contentArn": wsdmArn("content", kb.id, c.id), "contentId": c.id, "contentType": c.contentType,
		"knowledgeBaseArn": wsdmArn("knowledge-base", kb.id), "knowledgeBaseId": kb.id,
		"metadata": wsdmAnyMap(c.metadata), "name": c.name, "title": c.title,
		"revisionId": fmt.Sprintf("%d", c.revision), "status": c.status(now), "tags": wsdmAnyMap(c.tags),
	}
}

// data is the full record with a fresh download URL (a new key and expiry
// on every call; callers hold st.mu).
func (c *wsdmContent) data(kb *wsdmKB, base string, now time.Time) map[string]any {
	out := c.summary(kb, now)
	c.downloadKey, c.downloadExpiry = wsdmToken(), now.Add(wsdmDownloadLifetime)
	out["url"] = base + wsdmDownloadPath + kb.id + "/" + c.id + "?key=" + url.QueryEscape(c.downloadKey)
	out["urlExpiry"] = wsdmEpoch(c.downloadExpiry)
	if link := c.linkOutURI(kb); link != "" {
		out["linkOutUri"] = link
	}
	return out
}

// linkOutURI is the override, else the knowledge base's template with
// {{Id}} and metadata keys filled in; a result that isn't an http(s) URL
// with a host is dropped.
func (c *wsdmContent) linkOutURI(kb *wsdmKB) string {
	if c.linkOut != "" || kb.templateURI == "" {
		return c.linkOut
	}
	pairs := []string{"{{Id}}", c.id, "{{Name}}", url.PathEscape(c.name)}
	for _, k := range lcoreSortedKeys(c.metadata) {
		pairs = append(pairs, "{{"+k+"}}", url.PathEscape(c.metadata[k]))
	}
	if link := strings.NewReplacer(pairs...).Replace(kb.templateURI); wsdmHTTPURL(link) {
		return link
	}
	return ""
}

func (st *wsdmStore) content(in map[string]any) (*wsdmKB, *wsdmContent, *wsdmErr) {
	kb, e := st.kb(lcoreStr(in, "knowledgeBaseId"))
	if e != nil {
		return nil, nil, e
	}
	ref := lcoreStr(in, "contentId")
	if c := kb.contents[wsdmRef(ref)]; c != nil {
		return kb, c, nil
	}
	return nil, nil, wsdmNotFound("Content", ref)
}

func (s *Server) wsdmCreateContent(req wsdmReq) (map[string]any, *wsdmErr) {
	tags, ok := lcoreMergeTags(nil, lcoreObj(req.in, "tags"))
	if !ok {
		return nil, wsdmInvalid("at most %d tags, none starting with aws:", lcoreMaxTags)
	}
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	kb, e := st.kb(lcoreStr(req.in, "knowledgeBaseId"))
	if e != nil {
		return nil, e
	}
	now := time.Now().UTC()
	token := lcoreStr(req.in, "clientToken")
	if c := kb.contents[st.idem("content", kb.id, token)]; c != nil {
		return map[string]any{"content": c.data(kb, req.base, now)}, nil
	}
	if kb.typ != "CUSTOM" {
		return nil, wsdmInvalid("contents can be created only in a CUSTOM knowledge base")
	}
	name := lcoreStr(req.in, "name")
	for _, c := range kb.contents {
		if c.name == name {
			return nil, wsdmConflict("a content named %s already exists", name)
		}
	}
	if len(kb.contents) >= wsdmMaxContents {
		return nil, wsdmQuota("at most %d contents per knowledge base", wsdmMaxContents)
	}
	u, e := st.upload(kb, lcoreStr(req.in, "uploadId"))
	if e != nil {
		return nil, e
	}
	if e := wsdmLinkOut(lcoreStr(req.in, "overrideLinkOutUri")); e != nil {
		return nil, e
	}
	title := lcoreStr(req.in, "title")
	if title == "" {
		title = name
	}
	c := &wsdmContent{
		id: uuid.NewString(), name: name, title: title, contentType: u.contentType,
		linkOut: lcoreStr(req.in, "overrideLinkOutUri"), metadata: wsdmStrMap(req.in["metadata"]), tags: tags,
		revision: 1, body: u.body, readyAt: now.Add(st.delay),
	}
	c.index()
	// The upload's bytes now belong to the content.
	delete(st.uploads, u.id)
	kb.contents[c.id] = c
	kb.modified = now
	st.remember("content", kb.id, token, c.id)
	return map[string]any{"content": c.data(kb, req.base, now)}, nil
}

func (s *Server) wsdmGetContent(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	kb, c, e := st.content(req.in)
	if e != nil {
		return nil, e
	}
	return map[string]any{"content": c.data(kb, req.base, time.Now())}, nil
}

func (s *Server) wsdmGetContentSummary(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	kb, c, e := st.content(req.in)
	if e != nil {
		return nil, e
	}
	return map[string]any{"contentSummary": c.summary(kb, time.Now())}, nil
}

func (s *Server) wsdmUpdateContent(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	kb, c, e := st.content(req.in)
	if e != nil {
		return nil, e
	}
	if rev := lcoreStr(req.in, "revisionId"); rev != "" && rev != fmt.Sprintf("%d", c.revision) {
		return nil, &wsdmErr{status: http.StatusPreconditionFailed, code: "PreconditionFailedException", msg: "revisionId " + rev + " is not the latest revision"}
	}
	now := time.Now().UTC()
	next := *c
	if v, ok := req.in["title"].(string); ok {
		next.title = v
	}
	if _, ok := req.in["metadata"]; ok {
		next.metadata = wsdmStrMap(req.in["metadata"])
	}
	if v := lcoreStr(req.in, "overrideLinkOutUri"); v != "" {
		if e := wsdmLinkOut(v); e != nil {
			return nil, e
		}
		next.linkOut = v
	}
	if b, _ := req.in["removeOverrideLinkOutUri"].(bool); b {
		next.linkOut = ""
	}
	var used *wsdmUpload
	if id := lcoreStr(req.in, "uploadId"); id != "" {
		u, e := st.upload(kb, id)
		if e != nil {
			return nil, e
		}
		used = u
		next.body, next.contentType, next.readyAt = u.body, u.contentType, now.Add(st.delay)
	}
	next.revision++
	next.downloadKey = ""
	next.index()
	if used != nil {
		st.bytes -= len(c.body)
		delete(st.uploads, used.id)
	}
	kb.contents[c.id] = &next
	kb.modified = now
	return map[string]any{"content": next.data(kb, req.base, now)}, nil
}

func (s *Server) wsdmDeleteContent(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	kb, c, e := st.content(req.in)
	if e != nil {
		return nil, e
	}
	st.bytes -= len(c.body)
	delete(kb.contents, c.id)
	kb.modified = time.Now().UTC()
	return map[string]any{}, nil
}

func (s *Server) wsdmListContents(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.wsdmContentPage(req, func(string) bool { return true })
}

func (s *Server) wsdmSearchContent(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.wsdmContentPage(req, wsdmNameFilter(req.in))
}

func (s *Server) wsdmContentPage(req wsdmReq, match func(string) bool) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	kb, e := st.kb(lcoreStr(req.in, "knowledgeBaseId"))
	if e != nil {
		return nil, e
	}
	var ids []string
	for _, id := range wsdmSortedIDs(kb.contents, func(c *wsdmContent) string { return c.name }) {
		if match(kb.contents[id].name) {
			ids = append(ids, id)
		}
	}
	start, end, next, e := wsdmPageOf(req.in, len(ids))
	if e != nil {
		return nil, e
	}
	now := time.Now()
	items := []any{}
	for _, id := range ids[start:end] {
		items = append(items, kb.contents[id].summary(kb, now))
	}
	return map[string]any{"contentSummaries": items, "nextToken": next}, nil
}

// wsdmSortedStrings returns the keys of a set, sorted.
func wsdmSortedStrings(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
