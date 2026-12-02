package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func newRjdTestServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	srv := New(Config{Addr: "127.0.0.1:0", AccessKey: testAccessKey, SecretKey: testSecretKey, LogLevel: "error"})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts
}

// rjdCall sends a signed REST JSON request and decodes a JSON reply.
func rjdCall(t *testing.T, ts *httptest.Server, service, method, path, body string) (int, map[string]any) {
	t.Helper()
	var raw []byte
	if body != "" {
		raw = []byte(body)
	}
	resp := signedRequestWithService(t, method, ts.URL+path, raw, map[string]string{"Content-Type": "application/json"}, service)
	data := mustBody(t, resp)
	out := map[string]any{}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &out); err != nil && resp.StatusCode < 400 {
			t.Fatalf("%s %s: decode %q: %v", method, path, data, err)
		}
	}
	if resp.StatusCode >= 400 {
		out["__code"] = resp.Header.Get("X-Amzn-ErrorType")
	}
	return resp.StatusCode, out
}

func TestRjdRouteGreedyLabel(t *testing.T) {
	ops := []rjdOp{{Name: "Tags", Method: "GET", URI: "/tags/{arn+}"}, {Name: "Get", Method: "GET", URI: "/things/{id}"}}
	op, params := rjdRoute(ops, "GET", "/tags/arn%3Aaws%3Ax/registry/abc/record/def")
	if op != "Tags" || params["arn"] != "arn:aws:x/registry/abc/record/def" {
		t.Fatalf("greedy: %s %v", op, params)
	}
	if op, _ := rjdRoute(ops, "GET", "/things/a/b"); op != "" {
		t.Fatalf("non-greedy label matched two segments: %s", op)
	}
	if _, _, _, ok := rjdPage("99", 3, 10, 10); ok {
		t.Fatal("an out-of-range token was accepted")
	}
	if s, e, next, ok := rjdPage("1", 5, 2, 10); !ok || s != 1 || e != 3 || next != "3" {
		t.Fatalf("page: %d %d %q", s, e, next)
	}
	if http.StatusOK != 200 {
		t.Fatal()
	}
}
