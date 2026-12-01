package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

const (
	qappTestTopic   = "11111111-1111-4111-8111-111111111111"
	qappTestSummary = "22222222-2222-4222-8222-222222222222"
	qappTestForm    = "33333333-3333-4333-8333-333333333333"
	qappTestFile    = "44444444-4444-4444-8444-444444444444"
)

func qappCall(t *testing.T, ts *httptest.Server, inst, method, path, body string) (int, map[string]any) {
	t.Helper()
	status, out, _ := wsdmCall(t, ts, "qapps", method, path, body, map[string]string{"instance-id": inst})
	return status, out
}

func qappOK(t *testing.T, ts *httptest.Server, inst, method, path, body string) map[string]any {
	t.Helper()
	status, out := qappCall(t, ts, inst, method, path, body)
	if status != http.StatusOK {
		t.Fatalf("%s %s: %d %v", method, path, status, out)
	}
	return out
}

func qappFail(t *testing.T, ts *httptest.Server, inst, method, path, body string, want int) map[string]any {
	t.Helper()
	status, out := qappCall(t, ts, inst, method, path, body)
	if status != want || out["message"] == nil {
		t.Fatalf("%s %s: want %d with a message, got %d %v", method, path, want, status, out)
	}
	return out
}

func qappTestApp(t *testing.T, ts *httptest.Server, inst string) string {
	t.Helper()
	def := `{"cards":[
		{"textInput":{"id":"` + qappTestTopic + `","title":"Topic","type":"text-input"}},
		{"qQuery":{"id":"` + qappTestSummary + `","title":"Summary","type":"q-query","prompt":"Summarize @Topic"}},
		{"formInput":{"id":"` + qappTestForm + `","title":"Vote","type":"form-input","metadata":{"schema":{"type":"object"}}}},
		{"fileUpload":{"id":"` + qappTestFile + `","title":"Doc","type":"file-upload"}}]}`
	out := qappOK(t, ts, inst, http.MethodPost, "/apps.create", `{"title":"Summarizer","appDefinition":`+def+`,"tags":{"team":"ops"}}`)
	if out["status"] != "DRAFT" || out["appVersion"].(float64) != 1 {
		t.Fatalf("CreateQApp: %v", out)
	}
	return out["appId"].(string)
}

func TestQAppsStage1AppsLibraryAndSessions(t *testing.T) {
	_, ts := newWsdmTestServer(t)
	// The instance must be a Q Business application.
	if out := qappFail(t, ts, "missing-app", http.MethodGet, "/apps.list", "", http.StatusNotFound); out["resourceType"] == nil {
		t.Fatalf("missing instance: %v", out)
	}
	qappFail(t, ts, "app-000001", http.MethodPost, "/apps.create", `{"title":"Bad","appDefinition":{"cards":[{"textInput":{"id":"`+qappTestTopic+`","title":"T","type":"q-query"}}]}}`, http.StatusBadRequest)
	inst := "app-000001"
	app := qappTestApp(t, ts, inst)
	qappFail(t, ts, inst, http.MethodPost, "/apps.create", `{"title":"Summarizer","appDefinition":{"cards":[{"textInput":{"id":"`+qappTestTopic+`","title":"T","type":"text-input"}}]}}`, http.StatusConflict)

	got := qappOK(t, ts, inst, http.MethodGet, "/apps.get?appId="+app, "")
	cards := got["appDefinition"].(map[string]any)["cards"].([]any)
	deps := cards[1].(map[string]any)["qQuery"].(map[string]any)["dependencies"].([]any)
	if len(deps) != 1 || deps[0] != qappTestTopic || len(got["requiredCapabilities"].([]any)) != 2 {
		t.Fatalf("GetQApp: %v", got)
	}
	if up := qappOK(t, ts, inst, http.MethodPost, "/apps.update", `{"appId":"`+app+`","appDefinition":{"cards":[{"textInput":{"id":"`+qappTestTopic+`","title":"Topic","type":"text-input"}},{"qQuery":{"id":"`+qappTestSummary+`","title":"Summary","type":"q-query","prompt":"Summarize @Topic"}},{"formInput":{"id":"`+qappTestForm+`","title":"Vote","type":"form-input","metadata":{"schema":{}}}},{"fileUpload":{"id":"`+qappTestFile+`","title":"Doc","type":"file-upload"}}]}}`); up["appVersion"].(float64) != 2 {
		t.Fatalf("UpdateQApp: %v", up)
	}

	// Library: categories, publishing, ratings.
	qappOK(t, ts, inst, http.MethodPost, "/catalog.createCategories", `{"categories":[{"title":"Support","color":"#336699"}]}`)
	qappFail(t, ts, inst, http.MethodPost, "/catalog.createCategories", `{"categories":[{"title":"Support"}]}`, http.StatusConflict)
	cat := qappOK(t, ts, inst, http.MethodGet, "/catalog.listCategories", "")["categories"].([]any)[0].(map[string]any)["id"].(string)
	item := qappOK(t, ts, inst, http.MethodPost, "/catalog.createItem", `{"appId":"`+app+`","appVersion":2,"categories":["`+cat+`"]}`)["libraryItemId"].(string)
	if st := qappOK(t, ts, inst, http.MethodGet, "/apps.get?appId="+app, "")["status"]; st != "PUBLISHED" {
		t.Fatalf("published app status: %v", st)
	}
	qappOK(t, ts, inst, http.MethodPost, "/catalog.associateItemRating", `{"libraryItemId":"`+item+`"}`)
	qappFail(t, ts, inst, http.MethodPost, "/catalog.associateItemRating", `{"libraryItemId":"`+item+`"}`, http.StatusConflict)
	li := qappOK(t, ts, inst, http.MethodGet, "/catalog.getItem?libraryItemId="+item, "")
	if li["ratingCount"].(float64) != 1 || li["categories"].([]any)[0].(map[string]any)["appCount"].(float64) != 1 {
		t.Fatalf("GetLibraryItem: %v", li)
	}
	qappFail(t, ts, inst, http.MethodPost, "/catalog.deleteCategories", `{"categories":["`+cat+`"]}`, http.StatusConflict)

	// Sessions: the query card waits for its input, then answers deterministically.
	se := qappOK(t, ts, inst, http.MethodPost, "/runtime.startQAppSession", `{"appId":"`+app+`","appVersion":2}`)["sessionId"].(string)
	s1 := qappOK(t, ts, inst, http.MethodGet, "/runtime.getQAppSession?sessionId="+se, "")
	if s1["status"] != "WAITING" || s1["cardStatus"].(map[string]any)[qappTestSummary].(map[string]any)["currentState"] != "WAITING" {
		t.Fatalf("fresh session: %v", s1)
	}
	qappOK(t, ts, inst, http.MethodPost, "/runtime.updateQAppSessionMetadata", `{"sessionId":"`+se+`","sessionName":"Team","sharingConfiguration":{"enabled":true,"acceptResponses":true}}`)
	qappOK(t, ts, inst, http.MethodPost, "/runtime.updateQAppSession", `{"sessionId":"`+se+`","values":[{"cardId":"`+qappTestTopic+`","value":"refunds"},{"cardId":"`+qappTestForm+`","value":"{\"choice\":\"yes\"}"},{"cardId":"`+qappTestForm+`","value":"{\"choice\":\"no\"}"}]}`)
	qappFail(t, ts, inst, http.MethodPost, "/runtime.updateQAppSession", `{"sessionId":"`+se+`","values":[{"cardId":"`+qappTestSummary+`","value":"x"}]}`, http.StatusBadRequest)
	data := qappOK(t, ts, inst, http.MethodPost, "/apps.importDocument", `{"appId":"`+app+`","cardId":"`+qappTestFile+`","fileContentsBase64":"`+base64.StdEncoding.EncodeToString([]byte("notes"))+`","fileName":"notes.txt","scope":"SESSION","sessionId":"`+se+`"}`)
	if data["fileId"] == nil {
		t.Fatalf("ImportDocument: %v", data)
	}
	s2 := qappOK(t, ts, inst, http.MethodGet, "/runtime.getQAppSession?sessionId="+se, "")
	summary := s2["cardStatus"].(map[string]any)[qappTestSummary].(map[string]any)
	if s2["status"] != "COMPLETED" || !strings.Contains(summary["currentValue"].(string), "Summarize refunds") {
		t.Fatalf("completed session: %v", s2)
	}
	rows := qappOK(t, ts, inst, http.MethodGet, "/runtime.listQAppSessionData?sessionId="+se, "")["sessionData"].([]any)
	if len(rows) != 2 || rows[0].(map[string]any)["value"].(map[string]any)["choice"] != "yes" {
		t.Fatalf("ListQAppSessionData: %v", rows)
	}
	link := qappOK(t, ts, inst, http.MethodPost, "/runtime.exportQAppSessionData", `{"sessionId":"`+se+`"}`)["csvFileLink"].(string)
	resp, err := http.Get(link)
	if err != nil {
		t.Fatal(err)
	}
	csvBody := string(mustBody(t, resp))
	if resp.Header.Get("Content-Type") != "text/csv; charset=utf-8" || !strings.Contains(csvBody, `""choice"":""no""`) {
		t.Fatalf("export: %v %s", resp.Header, csvBody)
	}

	// Presigned upload: the checksum must match.
	sum := sha256.Sum256([]byte("hello"))
	pre := qappOK(t, ts, inst, http.MethodPost, "/apps.createPresignedUrl", `{"appId":"`+app+`","cardId":"`+qappTestFile+`","fileContentsSha256":"`+base64.StdEncoding.EncodeToString(sum[:])+`","fileName":"a.txt","scope":"APPLICATION"}`)
	post := func(content string) int {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		for k, v := range pre["presignedUrlFields"].(map[string]any) {
			_ = mw.WriteField(k, v.(string))
		}
		fw, _ := mw.CreateFormFile("file", "a.txt")
		_, _ = fw.Write([]byte(content))
		_ = mw.Close()
		r, err := http.Post(pre["presignedUrl"].(string), mw.FormDataContentType(), &buf)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		return r.StatusCode
	}
	if code := post("tampered"); code != http.StatusBadRequest {
		t.Fatalf("bad checksum upload: %d", code)
	}
	if code := post("hello"); code != http.StatusNoContent {
		t.Fatalf("presigned upload: %d", code)
	}

	// Permissions, tags, install, predict, delete.
	perms := qappOK(t, ts, inst, http.MethodPost, "/apps.updateQAppPermissions", `{"appId":"`+app+`","grantPermissions":[{"action":"write","principal":"ana"}]}`)
	if len(perms["permissions"].([]any)) != 2 {
		t.Fatalf("UpdateQAppPermissions: %v", perms)
	}
	arn := "arn:aws:qapps:us-east-1:123456789012:application/" + inst + "/qapp/" + app
	if tags := qappOK(t, ts, inst, http.MethodGet, "/tags/"+url.PathEscape(arn), "")["tags"].(map[string]any); tags["team"] != "ops" {
		t.Fatalf("tags: %v", tags)
	}
	qappOK(t, ts, inst, http.MethodPost, "/apps.install", `{"appId":"`+app+`"}`)
	qappOK(t, ts, inst, http.MethodPost, "/apps.uninstall", `{"appId":"`+app+`"}`)
	qappFail(t, ts, inst, http.MethodPost, "/apps.uninstall", `{"appId":"`+app+`"}`, http.StatusNotFound)
	p1 := qappOK(t, ts, inst, http.MethodPost, "/apps.predictQApp", `{"options":{"problemStatement":"Draft replies to refund emails"}}`)
	p2 := qappOK(t, ts, inst, http.MethodPost, "/apps.predictQApp", `{"options":{"problemStatement":"Draft replies to refund emails"}}`)
	if wsdmJSON(p1) != wsdmJSON(p2) || p1["app"].(map[string]any)["title"] != "Draft replies to refund emails" {
		t.Fatalf("PredictQApp: %v", p1)
	}
	qappOK(t, ts, inst, http.MethodPost, "/apps.delete", `{"appId":"`+app+`"}`)
	qappFail(t, ts, inst, http.MethodGet, "/catalog.getItem?libraryItemId="+item, "", http.StatusNotFound)
	qappFail(t, ts, inst, http.MethodGet, "/runtime.getQAppSession?sessionId="+se, "", http.StatusNotFound)
}
