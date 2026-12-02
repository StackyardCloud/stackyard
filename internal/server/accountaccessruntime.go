package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// AWS Account Access Runtime: REST JSON with bearer-token auth. It shares
// the account-access signing name with the control plane, so it is routed by
// path (GET /access and /access/credentials) ahead of the control plane.
//
// Bearer tokens are issued by the Stackyard sign-in helper
// POST /_stackyard/account-access/tenants/{tenantId}/tokens {"userId": ...},
// standing in for the IAM Identity Center sign-in a portal user goes
// through: random, valid for one hour, bound to the tenant and user, and
// checked on every call. ListRoles returns the roles the user is entitled to
// directly or through Identity Store group membership; GetRoleCredentials
// hands out random, short-lived credentials for one of them.

const (
	aartTokenTTL       = time.Hour
	aartMaxTokens      = 1000
	aartMaxHelperBody  = 4 << 10
	aartMinSession     = 900
	aartDefaultSession = 3600
	aartMaxSession     = 43200
)

var aartAPIDef = (&aaccAPI{
	signing: "account-access", hostPrefix: "account-access-runtime.", bearer: true,
	model: awsmodels.AccountAccessRuntimeModel, routes: aartRoutes, writeError: aaccWriteError,
	handlers: map[string]aaccHandler{
		"GetRoleCredentials": (*Server).aartGetRoleCredentials,
		"ListRoles":          (*Server).aartListRoles,
	},
}).init()

func (s *Server) handleAccountAccessRuntimeRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	return s.aaccServe(w, r, aartAPIDef)
}

type aartToken struct {
	tenantID, userID string
	expires          time.Time
}

func aartHash(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

func aartUnauthorized() *aaccErr {
	return aaccErrorf(http.StatusUnauthorized, "UnauthorizedException", "the bearer token is not valid for this tenant or has expired")
}

// aartTokenUser validates a bearer token for tenantID and returns its user.
func (st *aaccStore) aartTokenUser(tok, tenantID string) (string, *aaccErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	t := st.tokens[aartHash(tok)]
	if t == nil || t.tenantID != tenantID || !time.Now().Before(t.expires) {
		return "", aartUnauthorized()
	}
	if st.app == nil || st.app.tenantID != tenantID {
		return "", aartUnauthorized()
	}
	return t.userID, nil
}

// aartGroupsOf lists the Identity Store groups userID belongs to.
func (s *identityStoreStore) aartGroupsOf(userID string) map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]bool{}
	for _, m := range s.memberships {
		member, _ := m["MemberId"].(map[string]any)
		if uid, _ := member["UserId"].(string); uid == userID {
			if gid, _ := m["GroupId"].(string); gid != "" {
				out[gid] = true
			}
		}
	}
	return out
}

type aartRole struct{ account, accountName, roleArn string }

// aartEntitledRoles returns the roles user may assume in tenantID, sorted.
func (s *Server) aartEntitledRoles(c *aaccCall) ([]aartRole, *aaccErr) {
	tenantID := aaccStr(c.in, "tenantId")
	user, err := s.accountAccess.aartTokenUser(c.bearer, tenantID)
	if err != nil {
		return nil, err
	}
	groups := s.identitystore.aartGroupsOf(user)
	st := s.accountAccess
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.app == nil || st.app.tenantID != tenantID {
		return nil, aartUnauthorized()
	}
	seen := map[string]bool{}
	var roles []aartRole
	for _, e := range st.app.ents {
		if (e.userID != "" && e.userID == user) || (e.groupID != "" && groups[e.groupID]) {
			if !seen[e.roleArn] {
				seen[e.roleArn] = true
				roles = append(roles, aartRole{e.account, e.accountName, e.roleArn})
			}
		}
	}
	sort.Slice(roles, func(i, j int) bool { return roles[i].roleArn < roles[j].roleArn })
	return roles, nil
}

func (s *Server) aartListRoles(c *aaccCall) (map[string]any, *aaccErr) {
	roles, err := s.aartEntitledRoles(c)
	if err != nil {
		return nil, err
	}
	limit := aaccInt(c.in, "maxResults", 100)
	if limit < 1 || limit > 100 {
		return nil, aaccInvalid("maxResults must be between 1 and 100")
	}
	start, end, next, err := aaccPage(aaccStr(c.in, "nextToken"), len(roles), limit)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, end-start)
	for _, r := range roles[start:end] {
		item := map[string]any{"accountId": r.account, "roleArn": r.roleArn}
		if r.accountName != "" {
			item["accountName"] = r.accountName
		}
		items = append(items, item)
	}
	return map[string]any{"roles": items, "nextToken": next}, nil
}

func (s *Server) aartGetRoleCredentials(c *aaccCall) (map[string]any, *aaccErr) {
	roles, err := s.aartEntitledRoles(c)
	if err != nil {
		return nil, err
	}
	roleArn := aaccStr(c.in, "roleArn")
	entitled := false
	for _, r := range roles {
		entitled = entitled || r.roleArn == roleArn
	}
	if !entitled {
		return nil, aaccDenied("you are not entitled to assume %s in this tenant", roleArn)
	}
	maxSession := aartMaxSession
	if strings.Contains(roleArn, ":"+aaccAccount+":") {
		n, ok := s.iam.aaccRole(roleArn)
		if !ok {
			return nil, aaccDenied("role %s no longer exists", roleArn)
		}
		maxSession = n
	}
	duration := aaccInt(c.in, "sessionDuration", min(aartDefaultSession, maxSession))
	if duration < aartMinSession || duration > maxSession {
		return nil, aaccInvalid("sessionDuration must be between %d and %d seconds for this role", aartMinSession, maxSession)
	}
	expires := time.Now().UTC().Add(time.Duration(duration) * time.Second)
	return map[string]any{"credentialsDetails": map[string]any{"programmaticAccess": map[string]any{
		"accessKeyId":     "ASIA" + aaccRandomFrom(aaccAlnum, 16),
		"secretAccessKey": aaccRandom(30),
		"sessionToken":    aaccRandom(96),
		"expiresAt":       float64(expires.UnixMilli()) / 1000,
	}}}, nil
}

// handleAccountAccessRuntimeSignIn issues a runtime bearer token for an
// Identity Store user in an active tenant.
func (s *Server) handleAccountAccessRuntimeSignIn(w http.ResponseWriter, r *http.Request) {
	fail := func(e *aaccErr) { aaccWriteError(w, e) }
	if r.ContentLength < 0 || r.ContentLength > aartMaxHelperBody {
		fail(aaccInvalid("request body must declare a Content-Length of at most %d bytes", aartMaxHelperBody))
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, aartMaxHelperBody))
	var body struct {
		UserID string `json:"userId"`
	}
	if err != nil || json.Unmarshal(raw, &body) != nil || body.UserID == "" || len(body.UserID) > 128 {
		fail(aaccInvalid("body must be a JSON object with a userId"))
		return
	}
	tenantID := r.PathValue("tenantId")
	if !s.identitystore.aaccHasPrincipal(body.UserID, "") {
		fail(aaccNotFound("IAM Identity Center user %s does not exist", body.UserID))
		return
	}
	st := s.accountAccess
	st.mu.Lock()
	now := time.Now()
	if st.app == nil || st.app.tenantID != tenantID || st.app.status(now.UTC()) != "ACTIVE" {
		st.mu.Unlock()
		fail(aaccNotFound("tenant %s is not active", tenantID))
		return
	}
	for k, t := range st.tokens {
		if !now.Before(t.expires) {
			delete(st.tokens, k)
		}
	}
	if len(st.tokens) >= aartMaxTokens {
		st.mu.Unlock()
		fail(aaccErrorf(http.StatusTooManyRequests, "ThrottlingException", "too many active sign-in tokens"))
		return
	}
	tok := "aat-" + aaccRandom(32)
	st.tokens[aartHash(tok)] = &aartToken{tenantID: tenantID, userID: body.UserID, expires: now.Add(aartTokenTTL)}
	st.mu.Unlock()
	out, _ := json.Marshal(map[string]any{"accessToken": tok, "tokenType": "Bearer", "expiresIn": int(aartTokenTTL / time.Second)})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
}
