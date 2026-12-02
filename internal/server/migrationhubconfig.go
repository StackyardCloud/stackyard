package server

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// AWS Migration Hub Config: awsJson1_1, X-Amz-Target
// AWSMigrationHubMultiAccountService.*, signed mgh. Migration Hub itself also
// signs as mgh but targets AWSMigrationHub.*, so only this target prefix is
// claimed here. The account has at most one home region control.

const (
	mhcfgTargetPrefix = "AWSMigrationHubMultiAccountService."
	mhcfgMaxBody      = 64 << 10
	mhcfgAccount      = "123456789012"
)

type mhcfgErr struct {
	status    int
	code, msg string
}

func mhcfgInvalid(format string, args ...any) *mhcfgErr {
	return &mhcfgErr{http.StatusBadRequest, "InvalidInputException", fmt.Sprintf(format, args...)}
}

type mhcfgControl struct {
	id, region, targetType, targetID string
	requested                        time.Time
}

type mhcfgStore struct {
	mu      sync.Mutex
	control *mhcfgControl
}

func newMigrationHubConfigStore() *mhcfgStore { return &mhcfgStore{} }

type mhcfgHandler func(s *Server, in map[string]any) (map[string]any, *mhcfgErr)

var mhcfgHandlers = map[string]mhcfgHandler{
	"CreateHomeRegionControl":    (*Server).mhcfgCreate,
	"DeleteHomeRegionControl":    (*Server).mhcfgDelete,
	"DescribeHomeRegionControls": (*Server).mhcfgDescribe,
	"GetHomeRegion":              (*Server).mhcfgGetHomeRegion,
}

func (s *Server) handleMigrationHubConfigJSONRouter(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	op, ok := strings.CutPrefix(strings.TrimSpace(r.Header.Get("X-Amz-Target")), mhcfgTargetPrefix)
	if !ok {
		return false
	}
	if !rjdBodyOK(r, mhcfgMaxBody) {
		respondMhcfgError(w, mhcfgInvalid("request body must declare a Content-Length of at most %d bytes", mhcfgMaxBody))
		return true
	}
	if ok, status, code, msg, _ := s.validateSigV4WithService(r, "mgh"); !ok {
		respondMhcfgError(w, &mhcfgErr{status, code, msg})
		return true
	}
	h := mhcfgHandlers[op]
	if h == nil {
		respondMhcfgError(w, &mhcfgErr{http.StatusBadRequest, "UnknownOperationException", "unknown operation " + op})
		return true
	}
	model := awsmodels.MigrationHubConfigModel()
	in, derr := rjdDecode(r, model, op, nil, mhcfgMaxBody)
	if derr != nil {
		respondMhcfgError(w, mhcfgInvalid("%s", derr.msg))
		return true
	}
	out, merr := h(s, in)
	if merr != nil {
		respondMhcfgError(w, merr)
		return true
	}
	body, _ := json.Marshal(model.Conform(model.Operations[op].Output, out))
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
	return true
}

func respondMhcfgError(w http.ResponseWriter, e *mhcfgErr) {
	body, _ := json.Marshal(map[string]string{"__type": e.code, "Message": e.msg})
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	w.Header().Set("X-Amzn-ErrorType", e.code)
	w.WriteHeader(e.status)
	_, _ = w.Write(body)
}

func (c *mhcfgControl) shape() map[string]any {
	return map[string]any{
		"ControlId": c.id, "HomeRegion": c.region,
		"Target":        map[string]any{"Type": c.targetType, "Id": c.targetID},
		"RequestedTime": c9Epoch(c.requested),
	}
}

// mhcfgKnownRegion checks the region against the EC2 store's region list.
func (s *Server) mhcfgKnownRegion(region string) bool {
	return len(s.ec2.DescribeRegions([]string{region})) == 1
}

func (s *Server) mhcfgCreate(in map[string]any) (map[string]any, *mhcfgErr) {
	region := rjdStr(in, "HomeRegion")
	target := rjdMap(in, "Target")
	targetID := rjdStr(target, "Id")
	if targetID == "" {
		targetID = mhcfgAccount
	}
	if !s.mhcfgKnownRegion(region) {
		return nil, mhcfgInvalid("%s is not a valid home region", region)
	}
	if targetID != mhcfgAccount {
		return nil, &mhcfgErr{http.StatusForbidden, "AccessDeniedException", "a home region can only be set for the calling account " + mhcfgAccount}
	}
	if dry, _ := in["DryRun"].(bool); dry {
		return nil, &mhcfgErr{http.StatusBadRequest, "DryRunOperation", "The request would have succeeded, but the DryRun flag is set."}
	}
	st := s.migrationHubConfig
	st.mu.Lock()
	defer st.mu.Unlock()
	if c := st.control; c != nil {
		if c.region != region {
			return nil, mhcfgInvalid("the home region is already set to %s; delete control %s first", c.region, c.id)
		}
		return map[string]any{"HomeRegionControl": c.shape()}, nil
	}
	c := &mhcfgControl{id: "hrc-" + mhcfgSuffix(), region: region, targetType: rjdStr(target, "Type"), targetID: targetID, requested: time.Now().UTC()}
	st.control = c
	return map[string]any{"HomeRegionControl": c.shape()}, nil
}

func (s *Server) mhcfgDelete(in map[string]any) (map[string]any, *mhcfgErr) {
	st := s.migrationHubConfig
	st.mu.Lock()
	defer st.mu.Unlock()
	id := rjdStr(in, "ControlId")
	if st.control == nil || st.control.id != id {
		return nil, mhcfgInvalid("home region control %s does not exist", id)
	}
	st.control = nil
	return map[string]any{}, nil
}

func (s *Server) mhcfgDescribe(in map[string]any) (map[string]any, *mhcfgErr) {
	target := rjdMap(in, "Target")
	st := s.migrationHubConfig
	st.mu.Lock()
	defer st.mu.Unlock()
	var items []map[string]any
	if c := st.control; c != nil {
		match := (rjdStr(in, "ControlId") == "" || rjdStr(in, "ControlId") == c.id) &&
			(rjdStr(in, "HomeRegion") == "" || rjdStr(in, "HomeRegion") == c.region) &&
			(target == nil || (rjdStr(target, "Type") == c.targetType && (rjdStr(target, "Id") == "" || rjdStr(target, "Id") == c.targetID)))
		if match {
			items = append(items, c.shape())
		}
	}
	sort.Slice(items, func(i, j int) bool { return rjdStr(items[i], "ControlId") < rjdStr(items[j], "ControlId") })
	start, end, next, ok := rjdPage(rjdStr(in, "NextToken"), len(items), rjdInt(in, "MaxResults"), 100)
	if !ok {
		return nil, mhcfgInvalid("invalid NextToken")
	}
	list := make([]any, 0, end-start)
	for _, it := range items[start:end] {
		list = append(list, it)
	}
	out := map[string]any{"HomeRegionControls": list}
	if next != "" {
		out["NextToken"] = next
	}
	return out, nil
}

func (s *Server) mhcfgGetHomeRegion(map[string]any) (map[string]any, *mhcfgErr) {
	st := s.migrationHubConfig
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.control == nil {
		return map[string]any{}, nil
	}
	return map[string]any{"HomeRegion": st.control.region}, nil
}

// mhcfgSuffix is 12 random [a-z0-9] characters.
func mhcfgSuffix() string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}
