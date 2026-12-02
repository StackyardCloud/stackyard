package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func wsdmPut(t *testing.T, rawURL, contentType, body string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPut, rawURL, bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", contentType)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func wsdmUploadFor(t *testing.T, ts *httptest.Server, kb, contentType, body string) string {
	t.Helper()
	up := wsdmOK(t, ts, http.MethodPost, "/knowledgeBases/"+kb+"/upload", `{"contentType":"`+contentType+`"}`, http.StatusOK)
	if code := wsdmPut(t, up["url"].(string), contentType, body); code != http.StatusOK {
		t.Fatalf("upload: %d", code)
	}
	return up["uploadId"].(string)
}

func wsdmJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestWisdomStage1ContentQueryAndRecommendations(t *testing.T) {
	_, ts := newWsdmTestServer(t)
	kb := wsdmOK(t, ts, http.MethodPost, "/knowledgeBases", `{"name":"docs","knowledgeBaseType":"CUSTOM"}`, 200)["knowledgeBase"].(map[string]any)["knowledgeBaseId"].(string)
	wsdmOK(t, ts, http.MethodPost, "/knowledgeBases/"+kb+"/templateUri", `{"templateUri":"https://help.example.com/{{Id}}"}`, 200)

	// Upload rules: wrong type, then the real thing; content waits for an upload.
	up := wsdmOK(t, ts, http.MethodPost, "/knowledgeBases/"+kb+"/upload", `{"contentType":"text/html"}`, 200)
	if code := wsdmPut(t, up["url"].(string), "text/plain", "x"); code != http.StatusBadRequest {
		t.Fatalf("wrong content type upload: %d", code)
	}
	if code := wsdmPut(t, up["url"].(string)+"x", "text/html", "x"); code != http.StatusForbidden {
		t.Fatalf("bad key upload: %d", code)
	}
	wsdmFail(t, ts, http.MethodPost, "/knowledgeBases/"+kb+"/contents", wsdmJSON(map[string]any{"name": "early", "uploadId": up["uploadId"]}), http.StatusBadRequest)
	wsdmPut(t, up["url"].(string), "text/html", "<h1>Refund policy</h1><p>Refunds are paid within 30 days.</p><script>alert(1)</script>")
	content := wsdmOK(t, ts, http.MethodPost, "/knowledgeBases/"+kb+"/contents",
		wsdmJSON(map[string]any{"name": "refunds", "title": "Refund policy", "uploadId": up["uploadId"]}), 200)["content"].(map[string]any)
	if content["linkOutUri"] != "https://help.example.com/"+content["contentId"].(string) || content["revisionId"] != "1" {
		t.Fatalf("CreateContent: %v", content)
	}
	wsdmFail(t, ts, http.MethodPost, "/knowledgeBases/"+kb+"/contents", wsdmJSON(map[string]any{"name": "refunds", "uploadId": up["uploadId"]}), http.StatusConflict)

	// The download is served under a non-HTML type.
	resp, err := http.Get(content["url"].(string))
	if err != nil {
		t.Fatal(err)
	}
	body := mustBody(t, resp)
	if resp.Header.Get("Content-Type") != "application/octet-stream" || resp.Header.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(string(body), "Refund") {
		t.Fatalf("download: %v %s", resp.Header, body)
	}

	// A stale revision is refused; an update makes revision 2.
	cid := content["contentId"].(string)
	if code := wsdmFail(t, ts, http.MethodPost, "/knowledgeBases/"+kb+"/contents/"+cid, `{"revisionId":"9","title":"x"}`, http.StatusPreconditionFailed); code != "PreconditionFailedException" {
		t.Fatalf("stale revision: %s", code)
	}
	if got := wsdmOK(t, ts, http.MethodPost, "/knowledgeBases/"+kb+"/contents/"+cid, `{"revisionId":"1","title":"Refund policy"}`, 200)["content"].(map[string]any); got["revisionId"] != "2" {
		t.Fatalf("UpdateContent: %v", got)
	}

	a := wsdmOK(t, ts, http.MethodPost, "/assistants", `{"name":"helper","type":"AGENT"}`, 200)["assistant"].(map[string]any)["assistantId"].(string)
	wsdmOK(t, ts, http.MethodPost, "/assistants/"+a+"/associations", `{"associationType":"KNOWLEDGE_BASE","association":{"knowledgeBaseId":"`+kb+`"}}`, 200)
	wsdmFail(t, ts, http.MethodPost, "/assistants/"+a+"/associations", `{"associationType":"KNOWLEDGE_BASE","association":{"knowledgeBaseId":"`+kb+`"}}`, http.StatusConflict)
	if code := wsdmFail(t, ts, http.MethodDelete, "/knowledgeBases/"+kb, "", http.StatusConflict); code != "ConflictException" {
		t.Fatalf("delete associated kb: %s", code)
	}

	res := wsdmOK(t, ts, http.MethodPost, "/assistants/"+a+"/query", `{"queryText":"refund days"}`, 200)["results"].([]any)
	if len(res) != 1 {
		t.Fatalf("QueryAssistant: %v", res)
	}
	doc := res[0].(map[string]any)["document"].(map[string]any)
	excerpt := doc["excerpt"].(map[string]any)
	if strings.Contains(excerpt["text"].(string), "<p>") || len(excerpt["highlights"].([]any)) == 0 || res[0].(map[string]any)["relevanceScore"].(float64) <= 0 {
		t.Fatalf("query document: %v", res[0])
	}
	if again := wsdmOK(t, ts, http.MethodPost, "/assistants/"+a+"/query", `{"queryText":"refund days"}`, 200)["results"].([]any); again[0].(map[string]any)["resultId"] != res[0].(map[string]any)["resultId"] {
		t.Fatalf("query results are not deterministic")
	}
	if none := wsdmOK(t, ts, http.MethodPost, "/assistants/"+a+"/query", `{"queryText":"zebra"}`, 200)["results"].([]any); len(none) != 0 {
		t.Fatalf("unrelated query matched: %v", none)
	}

	se := wsdmOK(t, ts, http.MethodPost, "/assistants/"+a+"/sessions", `{"name":"refund question"}`, 200)["session"].(map[string]any)["sessionId"].(string)
	recs := wsdmOK(t, ts, http.MethodGet, "/assistants/"+a+"/sessions/"+se+"/recommendations", "", 200)
	list := recs["recommendations"].([]any)
	if len(list) != 1 || len(recs["triggers"].([]any)) != 1 {
		t.Fatalf("GetRecommendations: %v", recs)
	}
	id := list[0].(map[string]any)["recommendationId"].(string)
	n := wsdmOK(t, ts, http.MethodPost, "/assistants/"+a+"/sessions/"+se+"/recommendations/notify",
		`{"recommendationIds":["`+id+`","11111111-2222-4333-8444-555555555555"]}`, 200)
	if len(n["recommendationIds"].([]any)) != 1 || len(n["errors"].([]any)) != 1 {
		t.Fatalf("Notify: %v", n)
	}
	if after := wsdmOK(t, ts, http.MethodGet, "/assistants/"+a+"/sessions/"+se+"/recommendations", "", 200)["recommendations"].([]any); len(after) != 0 {
		t.Fatalf("notified recommendation came back: %v", after)
	}
	found := wsdmOK(t, ts, http.MethodPost, "/knowledgeBases/"+kb+"/search", `{"searchExpression":{"filters":[{"field":"NAME","operator":"EQUALS","value":"refunds"}]}}`, 200)
	if len(found["contentSummaries"].([]any)) != 1 {
		t.Fatalf("SearchContent: %v", found)
	}

	// Tags on the assistant; unknown ARNs are not found.
	arn := "arn:aws:wisdom:us-east-1:123456789012:assistant/" + a
	wsdmOK(t, ts, http.MethodPost, "/tags/"+url.PathEscape(arn), `{"tags":{"team":"care"}}`, 200)
	if tags := wsdmOK(t, ts, http.MethodGet, "/tags/"+url.PathEscape(arn), "", 200)["tags"].(map[string]any); tags["team"] != "care" {
		t.Fatalf("tags: %v", tags)
	}
	wsdmFail(t, ts, http.MethodGet, "/tags/"+url.PathEscape("arn:aws:wisdom:us-east-1:123456789012:assistant/11111111-2222-4333-8444-555555555555"), "", http.StatusNotFound)
	wsdmFail(t, ts, http.MethodGet, "/assistants/not-a-uuid", "", http.StatusBadRequest)
}

func TestWisdomStage1QuickResponsesAndImport(t *testing.T) {
	srv, ts := newWsdmTestServer(t)
	kb := wsdmOK(t, ts, http.MethodPost, "/knowledgeBases", `{"name":"quick","knowledgeBaseType":"QUICK_RESPONSES"}`, 200)["knowledgeBase"].(map[string]any)["knowledgeBaseId"].(string)
	wsdmFail(t, ts, http.MethodPost, "/knowledgeBases/"+kb+"/upload", `{"contentType":"text/plain"}`, http.StatusBadRequest)
	wsdmOK(t, ts, http.MethodPost, "/knowledgeBases/"+kb+"/quickResponses", `{"name":"hello","content":{"content":"Hi {{$.Customer.FirstName}}, {{$.Agent.Name}} here"},"channels":["Chat"]}`, 200)
	wsdmFail(t, ts, http.MethodPost, "/knowledgeBases/"+kb+"/quickResponses", `{"name":"hello","content":{"content":"dup"}}`, http.StatusConflict)

	// Connect instances named by an import job must exist.
	upload := wsdmUploadFor(t, ts, kb, "text/csv", "Name,Content,Shortcut Key\nRefund,Refunds take 5 days,refund\nBad,,x\n")
	ext := `,"externalSourceConfiguration":{"source":"AMAZON_CONNECT","configuration":{"connectConfiguration":{"instanceId":"missing-instance"}}}`
	wsdmFail(t, ts, http.MethodPost, "/knowledgeBases/"+kb+"/importJobs", `{"importJobType":"QUICK_RESPONSES","uploadId":"`+upload+`"`+ext+`}`, http.StatusNotFound)

	srv.wisdom.mu.Lock()
	srv.wisdom.delay = 1 << 40
	srv.wisdom.mu.Unlock()
	job := wsdmOK(t, ts, http.MethodPost, "/knowledgeBases/"+kb+"/importJobs", `{"importJobType":"QUICK_RESPONSES","uploadId":"`+upload+`"}`, 200)["importJob"].(map[string]any)
	if job["status"] != "START_IN_PROGRESS" {
		t.Fatalf("StartImportJob: %v", job)
	}
	jid := job["importJobId"].(string)
	wsdmFail(t, ts, http.MethodDelete, "/knowledgeBases/"+kb+"/importJobs/"+jid, "", http.StatusConflict)
	srv.wisdom.mu.Lock()
	srv.wisdom.kbs[kb].jobs[jid].readyAt = srv.wisdom.kbs[kb].jobs[jid].created
	srv.wisdom.mu.Unlock()
	if got := wsdmOK(t, ts, http.MethodGet, "/knowledgeBases/"+kb+"/importJobs/"+jid, "", 200)["importJob"].(map[string]any); got["status"] != "COMPLETE" {
		t.Fatalf("GetImportJob: %v", got)
	}
	if qs := wsdmOK(t, ts, http.MethodGet, "/knowledgeBases/"+kb+"/quickResponses", "", 200)["quickResponseSummaries"].([]any); len(qs) != 2 {
		t.Fatalf("imported quick responses: %v", qs)
	}

	res := wsdmOK(t, ts, http.MethodPost, "/knowledgeBases/"+kb+"/search/quickResponses",
		`{"attributes":{"Customer.FirstName":"Jane"},"searchExpression":{"filters":[{"name":"channels","operator":"EQUALS","values":["Chat"]}],"queries":[{"name":"content","operator":"CONTAINS","values":["hi"]}]}}`, 200)["results"].([]any)
	if len(res) != 1 {
		t.Fatalf("SearchQuickResponses: %v", res)
	}
	r := res[0].(map[string]any)
	text := r["contents"].(map[string]any)["plainText"].(map[string]any)["content"].(string)
	if !strings.HasPrefix(text, "Hi Jane,") || r["attributesNotInterpolated"].([]any)[0] != "Agent.Name" {
		t.Fatalf("interpolation: %v", r)
	}
}

// Lower-casing İ and the Kelvin sign changes their byte length; excerpts and
// highlights must still be cut from the original text without panicking.
func TestWisdomStage1ExcerptFoldsWithoutPanic(t *testing.T) {
	for _, text := range []string{
		strings.Repeat("İ", 200) + " Refund policy " + strings.Repeat("K", 200),
		strings.Repeat("K", 300) + " REFUND",
		"İ",
		"",
	} {
		out := wsdmDocText(text, []string{"refund", "k"})
		excerpt := out["text"].(string)
		if !strings.Contains(text, excerpt) || !utf8.ValidString(excerpt) {
			t.Fatalf("excerpt %q is not a valid slice of the text", excerpt)
		}
		for _, h := range out["highlights"].([]any) {
			hm := h.(map[string]any)
			b, e := int(hm["beginOffsetInclusive"].(float64)), int(hm["endOffsetExclusive"].(float64))
			if b < 0 || e > len(excerpt) || b > e {
				t.Fatalf("highlight %v outside %q", hm, excerpt)
			}
		}
	}
	out := wsdmDocText(strings.Repeat("İ", 200)+" Refund", []string{"refund"})
	h := out["highlights"].([]any)[0].(map[string]any)
	ex := out["text"].(string)
	if got := ex[int(h["beginOffsetInclusive"].(float64)):int(h["endOffsetExclusive"].(float64))]; got != "Refund" {
		t.Fatalf("highlight covers %q", got)
	}
	if i, j := wsdmIndexFold("Kelvin", "kelvin"); i != 0 || j != len("Kelvin") {
		t.Fatalf("Kelvin sign fold: %d %d", i, j)
	}
}

func TestWisdomStage1LinkOutAndTemplateChecks(t *testing.T) {
	for tmpl, ok := range map[string]bool{
		"https://help.example.com/{{Id}}":     true,
		"https://help.example.com/a?x={{Id}}": true,
		"https://help.example.com":            true,
		"https://{{Id}}.example.com/x":        false,
		"{{Id}}":                              false,
		"https://help.example.com{{Id}}":      false,
		"javascript:alert(1)//{{Id}}":         false,
		"ftp://help.example.com/{{Id}}":       false,
	} {
		if got := wsdmTemplateURI(tmpl) == nil; got != ok {
			t.Errorf("wsdmTemplateURI(%q) ok=%v, want %v", tmpl, got, ok)
		}
	}
	_, ts := newWsdmTestServer(t)
	kb := wsdmOK(t, ts, http.MethodPost, "/knowledgeBases", `{"name":"links","knowledgeBaseType":"CUSTOM"}`, 200)["knowledgeBase"].(map[string]any)["knowledgeBaseId"].(string)
	wsdmFail(t, ts, http.MethodPost, "/knowledgeBases/"+kb+"/templateUri", `{"templateUri":"https://{{Id}}/x"}`, http.StatusBadRequest)
	up := wsdmUploadFor(t, ts, kb, "text/plain", "hello")
	wsdmFail(t, ts, http.MethodPost, "/knowledgeBases/"+kb+"/contents", `{"name":"bad","uploadId":"`+up+`","overrideLinkOutUri":"javascript:alert(1)"}`, http.StatusBadRequest)
	c := wsdmOK(t, ts, http.MethodPost, "/knowledgeBases/"+kb+"/contents", `{"name":"good","uploadId":"`+up+`","overrideLinkOutUri":"https://docs.example.com/good"}`, 200)["content"].(map[string]any)
	cid := c["contentId"].(string)
	wsdmFail(t, ts, http.MethodPost, "/knowledgeBases/"+kb+"/contents/"+cid, `{"overrideLinkOutUri":"data:text/html,hi"}`, http.StatusBadRequest)

	// A substituted template that stops being an http(s) URL is dropped.
	kbRec := &wsdmKB{templateURI: "https://help.example.com/{{Id}}"}
	if got := (&wsdmContent{id: "x y"}).linkOutURI(kbRec); got != "https://help.example.com/x y" && got != "" {
		t.Fatalf("linkOutURI: %q", got)
	}
	if got := (&wsdmContent{id: "1"}).linkOutURI(&wsdmKB{templateURI: "{{Id}}"}); got != "" {
		t.Fatalf("linkOutURI kept a non-http result: %q", got)
	}
}

func TestWisdomStage1DownloadURLsExpire(t *testing.T) {
	srv, ts := newWsdmTestServer(t)
	kb := wsdmOK(t, ts, http.MethodPost, "/knowledgeBases", `{"name":"exp","knowledgeBaseType":"CUSTOM"}`, 200)["knowledgeBase"].(map[string]any)["knowledgeBaseId"].(string)
	up := wsdmUploadFor(t, ts, kb, "text/plain", "hello")
	c := wsdmOK(t, ts, http.MethodPost, "/knowledgeBases/"+kb+"/contents", `{"name":"doc","uploadId":"`+up+`"}`, 200)["content"].(map[string]any)
	cid := c["contentId"].(string)
	get := func(u string) int {
		resp, err := http.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if exp := c["urlExpiry"].(float64); exp > float64(time.Now().Add(wsdmDownloadLifetime+time.Minute).Unix()) {
		t.Fatalf("urlExpiry too far out: %v", exp)
	}
	srv.wisdom.mu.Lock()
	srv.wisdom.kbs[kb].contents[cid].downloadExpiry = time.Now().Add(-time.Second)
	srv.wisdom.mu.Unlock()
	if code := get(c["url"].(string)); code != http.StatusForbidden {
		t.Fatalf("expired download: %d", code)
	}
	fresh := wsdmOK(t, ts, http.MethodGet, "/knowledgeBases/"+kb+"/contents/"+cid, "", 200)["content"].(map[string]any)["url"].(string)
	if fresh == c["url"] || get(fresh) != http.StatusOK || get(c["url"].(string)) != http.StatusForbidden {
		t.Fatalf("GetContent did not issue a fresh, working URL")
	}
}
