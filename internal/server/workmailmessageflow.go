package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/stackyard/stackyard/internal/awsmodels"
)

// Amazon WorkMail Message Flow: REST JSON, signed workmailmessageflow. It
// reads and rewrites email messages that are in transit through a WorkMail
// organization. Stackyard has no SMTP front end, so messages arrive through
// POST /_stackyard/workmailmessageflow/organizations/{organizationId}/messages
// (raw MIME body): the organization must exist in the WorkMail store and a
// recipient must be on one of its mail domains. PutRawMessageContent replaces
// a message with a MIME object read from the Stackyard S3 store.

const (
	wmmfMaxBody      = 64 << 10
	wmmfMaxMessage   = 4 << 20
	wmmfMaxMessages  = 1000
	wmmfMaxBytes     = 64 << 20
	wmmfS3Principal  = "workmail.amazonaws.com"
	wmmfEchoMimeType = "application/octet-stream"
)

type wmmfMessage struct {
	org    string
	raw    []byte
	frozen bool
}

type wmmfStore struct {
	mu       sync.Mutex
	messages map[string]*wmmfMessage
	bytes    int
}

func newWorkMailMessageFlowStore() *wmmfStore { return &wmmfStore{messages: map[string]*wmmfMessage{}} }

func (s *Server) handleWorkMailMessageFlowRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	hint := sigV4ServiceHint(r)
	if hint != "workmailmessageflow" && !(hint == "" && strings.HasPrefix(strings.ToLower(r.Host), "workmailmessageflow.")) {
		return false
	}
	if !rjdBodyOK(r, wmmfMaxBody) {
		respondWmmfError(w, &rjdErr{http.StatusBadRequest, "ValidationException", fmt.Sprintf("request body must declare a Content-Length of at most %d bytes", wmmfMaxBody)})
		return true
	}
	if ok, status, code, msg, _ := s.validateSigV4WithService(r, "workmailmessageflow"); !ok {
		respondWmmfError(w, &rjdErr{status, code, msg})
		return true
	}
	op, params := rjdRoute(wmmfOperations, r.Method, rawRequestPath(r))
	if op == "" {
		respondWmmfError(w, &rjdErr{http.StatusNotFound, "UnknownOperationException", "unknown operation " + r.Method + " " + r.URL.Path})
		return true
	}
	in, derr := rjdDecode(r, awsmodels.WorkMailMessageFlowModel(), op, params, wmmfMaxBody)
	if derr != nil {
		respondWmmfError(w, derr)
		return true
	}
	id := rjdStr(in, "messageId")
	if op == "GetRawMessageContent" {
		raw, gerr := s.workMailMessageFlow.content(id)
		if gerr != nil {
			respondWmmfError(w, gerr)
			return true
		}
		// The message bytes are caller supplied: a constant, non-HTML type.
		w.Header().Set("Content-Type", wmmfEchoMimeType)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
		return true
	}
	if perr := s.wmmfPut(id, rjdMap(rjdMap(in, "content"), "s3Reference"), s.s3CallerOf(r)); perr != nil {
		respondWmmfError(w, perr)
		return true
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("{}"))
	return true
}

func respondWmmfError(w http.ResponseWriter, e *rjdErr) {
	body, _ := json.Marshal(map[string]string{"message": e.msg})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-ErrorType", e.code)
	w.WriteHeader(e.status)
	_, _ = w.Write(body)
}

func wmmfNotFound(id string) *rjdErr {
	return &rjdErr{http.StatusNotFound, "ResourceNotFoundException", "message " + id + " does not exist"}
}

func wmmfRejected(format string, args ...any) *rjdErr {
	return &rjdErr{http.StatusBadRequest, "MessageRejected", fmt.Sprintf(format, args...)}
}

func (st *wmmfStore) content(id string) ([]byte, *rjdErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	m := st.messages[id]
	if m == nil {
		return nil, wmmfNotFound(id)
	}
	return bytes.Clone(m.raw), nil
}

// wmmfParse checks raw is a MIME message with a From header and returns it.
func wmmfParse(raw []byte) (*mail.Message, *rjdErr) {
	if len(raw) == 0 || len(raw) > wmmfMaxMessage {
		return nil, wmmfRejected("messages must be 1 to %d bytes", wmmfMaxMessage)
	}
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return nil, wmmfRejected("the message is not valid MIME: %v", err)
	}
	if _, err := mail.ParseAddress(msg.Header.Get("From")); err != nil {
		return nil, wmmfRejected("the message needs a valid From header")
	}
	return msg, nil
}

func (s *Server) wmmfPut(id string, ref map[string]any, caller s3Caller) *rjdErr {
	st := s.workMailMessageFlow
	st.mu.Lock()
	m := st.messages[id]
	frozen := m != nil && m.frozen
	st.mu.Unlock()
	if m == nil {
		return wmmfNotFound(id)
	}
	if frozen {
		return &rjdErr{http.StatusBadRequest, "MessageFrozen", "message " + id + " was redirected and can't be updated"}
	}
	bucket, key, version := rjdStr(ref, "bucket"), rjdStr(ref, "key"), rjdStr(ref, "objectVersion")
	if !authorizeServiceS3Version(s.s3, caller, wmmfS3Principal, bucket, key, version, "s3:GetObject") {
		return &rjdErr{http.StatusBadRequest, "InvalidContentLocation", fmt.Sprintf("WorkMail can't read s3://%s/%s", bucket, key)}
	}
	obj, err := s.s3.GetObject(bucket, key)
	if version != "" {
		obj, err = s.s3.GetObjectVersion(bucket, key, version)
	}
	if err != nil {
		return &rjdErr{http.StatusBadRequest, "InvalidContentLocation", fmt.Sprintf("s3://%s/%s does not exist", bucket, key)}
	}
	if _, perr := wmmfParse(obj.Body); perr != nil {
		return perr
	}
	raw := bytes.Clone(obj.Body)
	st.mu.Lock()
	defer st.mu.Unlock()
	cur := st.messages[id]
	if cur == nil {
		return wmmfNotFound(id)
	}
	if st.bytes-len(cur.raw)+len(raw) > wmmfMaxBytes {
		return wmmfRejected("message storage is full")
	}
	st.bytes += len(raw) - len(cur.raw)
	st.messages[id] = &wmmfMessage{org: cur.org, raw: raw, frozen: cur.frozen}
	return nil
}

// wmmfOrgDomains returns an active WorkMail organization's mail domains.
func (s *workmailStore) wmmfOrgDomains(orgID string) (map[string]bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	org := s.organizations[orgID]
	if org == nil || org.State != "Active" {
		return nil, false
	}
	out := map[string]bool{}
	for name := range s.mailDomainsByOrg[orgID] {
		out[strings.ToLower(name)] = true
	}
	return out, true
}

// handleWorkMailMessageFlowInject delivers a raw MIME message into an
// organization's mail flow and returns its message ID. ?frozen=true marks it
// as a redirected message, which PutRawMessageContent can't change.
func (s *Server) handleWorkMailMessageFlowInject(w http.ResponseWriter, r *http.Request) {
	fail := func(status int, code, msg string) { respondWmmfError(w, &rjdErr{status, code, msg}) }
	if r.ContentLength < 0 || r.ContentLength > wmmfMaxMessage {
		fail(http.StatusBadRequest, "MessageRejected", fmt.Sprintf("request body must declare a Content-Length of at most %d bytes", wmmfMaxMessage))
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, wmmfMaxMessage))
	if err != nil {
		fail(http.StatusBadRequest, "MessageRejected", "unable to read the message")
		return
	}
	msg, perr := wmmfParse(raw)
	if perr != nil {
		respondWmmfError(w, perr)
		return
	}
	org := r.PathValue("organizationId")
	domains, ok := s.workmail.wmmfOrgDomains(org)
	if !ok {
		fail(http.StatusNotFound, "OrganizationNotFoundException", "WorkMail organization "+org+" does not exist")
		return
	}
	if !wmmfAddressedTo(msg, domains) {
		fail(http.StatusBadRequest, "MessageRejected", "no recipient is on a mail domain of organization "+org)
		return
	}
	id := uuid.NewString()
	st := s.workMailMessageFlow
	st.mu.Lock()
	if len(st.messages) >= wmmfMaxMessages || st.bytes+len(raw) > wmmfMaxBytes {
		st.mu.Unlock()
		fail(http.StatusTooManyRequests, "LimitExceededException", "too many in-flight messages")
		return
	}
	st.messages[id] = &wmmfMessage{org: org, raw: raw, frozen: r.URL.Query().Get("frozen") == "true"}
	st.bytes += len(raw)
	st.mu.Unlock()
	body, _ := json.Marshal(map[string]string{"messageId": id, "organizationId": org})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func wmmfAddressedTo(msg *mail.Message, domains map[string]bool) bool {
	for _, header := range []string{"To", "Cc"} {
		list, err := msg.Header.AddressList(header)
		if err != nil && !errors.Is(err, mail.ErrHeaderNotPresent) {
			continue
		}
		for _, a := range list {
			if at := strings.LastIndex(a.Address, "@"); at >= 0 && domains[strings.ToLower(a.Address[at+1:])] {
				return true
			}
		}
	}
	return false
}
