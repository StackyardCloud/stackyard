package server

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// AWS Sign-In: REST JSON signed signin; CreateOAuth2Token and the token
// exchange are unauthenticated (noAuth in the model) and claimed unsigned by
// path. Sign-in sessions start from an authorization code issued by the
// Stackyard helper POST /_stackyard/signin/authorize (signin_policy.go),
// which stands in for the browser login and enforces the account's Sign-In
// resource-based policy. Codes are single use, PKCE (S256) bound and expire
// in five minutes; refresh tokens rotate on use and die with their session;
// bearer tokens are random and short-lived. Only SHA-256 hashes of issued
// tokens are kept, and no Get or List call returns one.

const (
	sginCaller         = aaccCaller
	sginIssuer         = "https://signin.aws.amazon.com"
	sginCodeTTL        = 5 * time.Minute
	sginAccessTTL      = 15 * time.Minute
	sginRefreshTTL     = 12 * time.Hour
	sginSessionTTL     = 12 * time.Hour
	sginBearerMaxTTL   = 12 * time.Hour
	sginOAuthMaxTTL    = time.Hour
	sginMaxSessions    = 1000
	sginMaxTokens      = 5000
	sginMaxCodes       = 500
	sginMaxStatements  = 20
	sginMaxConsoleCfgs = 100
)

var sginAPIDef = (&aaccAPI{
	signing: "signin", hostPrefix: "signin.", ownsSigning: true,
	noAuth:     map[string]bool{"CreateOAuth2Token": true, "CreateOAuth2TokenWithTokenExchange": true},
	payloadIn:  map[string]string{"CreateOAuth2Token": "tokenInput"},
	payloadOut: map[string]string{"CreateOAuth2Token": "tokenOutput"},
	model:      awsmodels.SigninModel, routes: sginRoutes, writeError: sginWriteError,
	handlers: map[string]aaccHandler{
		"BatchRevokeSessions":                     (*Server).sginBatchRevokeSessions,
		"CreateBearerToken":                       (*Server).sginCreateBearerToken,
		"CreateOAuth2Token":                       (*Server).sginCreateOAuth2Token,
		"CreateOAuth2TokenWithIAM":                (*Server).sginCreateOAuth2TokenWithIAM,
		"CreateOAuth2TokenWithTokenExchange":      (*Server).sginTokenExchange,
		"DeleteConsoleAuthorizationConfiguration": (*Server).sginDeleteConsoleAuthz,
		"DeleteResourcePermissionStatement":       (*Server).sginDeleteStatement,
		"GetConsoleAuthorizationConfiguration":    (*Server).sginGetConsoleAuthz,
		"GetResourcePolicy":                       (*Server).sginGetResourcePolicy,
		"GetSession":                              (*Server).sginGetSession,
		"IntrospectOAuth2TokenWithIAM":            (*Server).sginIntrospect,
		"ListResourcePermissionStatements":        (*Server).sginListStatements,
		"ListSessions":                            (*Server).sginListSessions,
		"PutConsoleAuthorizationConfiguration":    (*Server).sginPutConsoleAuthz,
		"PutResourcePermissionStatement":          (*Server).sginPutStatement,
		"RevokeOAuth2TokenWithIAM":                (*Server).sginRevoke,
	},
}).init()

func (s *Server) handleSigninRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	return s.aaccServe(w, r, sginAPIDef)
}

// sginWriteError writes Sign-In's error shape: an OAuth error code and a
// message.
func sginWriteError(w http.ResponseWriter, e *aaccErr) {
	oauth := map[string]string{
		"ValidationException": "invalid_request", "AccessDeniedException": "access_denied",
		"InvalidGrantException": "invalid_grant", "InvalidScopeException": "invalid_scope",
		"TooManyRequestsError": "slow_down", "ResourceNotFoundException": "not_found",
		"ConflictException": "conflict", "ServiceQuotaExceededException": "quota_exceeded",
	}[e.code]
	if oauth == "" {
		oauth = "server_error"
	}
	payload := map[string]any{"error": oauth, "message": e.msg}
	for k, v := range e.extra {
		payload[k] = v
	}
	body, _ := json.Marshal(payload)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-ErrorType", e.code)
	w.WriteHeader(e.status)
	_, _ = w.Write(body)
}

func sginInvalidGrant(format string, args ...any) *aaccErr {
	return aaccErrorf(http.StatusBadRequest, "InvalidGrantException", format, args...)
}

func sginBusy() *aaccErr {
	return aaccErrorf(http.StatusTooManyRequests, "TooManyRequestsError", "too many active sign-in sessions or tokens")
}

type sginStore struct {
	mu         sync.Mutex
	codes      map[string]*sginCode
	sessions   map[string]*sginSession
	tokens     map[string]*sginToken
	statements map[string]*sginStatement
	stmtOrder  []string
	stmtTokens map[string]string // client token -> statement id
	console    map[string]bool   // target -> console authorization enabled
}

type sginCode struct {
	principal, clientID, redirectURI, challenge string
	expires                                     time.Time
}

type sginSession struct {
	arn, principal, clientID, userAgent string
	issued, expires, lastUsed           time.Time
	revoked                             bool
}

type sginToken struct {
	kind                                   string // access, refresh or id
	session, principal, clientID, resource string
	scope                                  string
	issued, expires                        time.Time
	revoked                                bool
}

func newSigninStore() *sginStore {
	return &sginStore{
		codes: map[string]*sginCode{}, sessions: map[string]*sginSession{}, tokens: map[string]*sginToken{},
		statements: map[string]*sginStatement{}, stmtTokens: map[string]string{}, console: map[string]bool{},
	}
}

func sginHash(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

func sginMillis(t time.Time) int64 { return t.UnixMilli() }

// sweepLocked drops expired codes and tokens and returns whether there is
// room for one more token.
func (st *sginStore) sweepLocked(now time.Time) bool {
	for k, c := range st.codes {
		if !now.Before(c.expires) {
			delete(st.codes, k)
		}
	}
	for k, t := range st.tokens {
		if !now.Before(t.expires) {
			delete(st.tokens, k)
		}
	}
	return len(st.tokens) < sginMaxTokens
}

// issueLocked stores a new token of kind and returns it. Access and refresh
// tokens carry the ASOA/ASOR prefixes introspection expects.
func (st *sginStore) issueLocked(t *sginToken) string {
	prefix := map[string]string{"access": "ASOA", "refresh": "ASOR", "id": "idt-"}[t.kind]
	tok := prefix + aaccRandom(48)
	st.tokens[sginHash(tok)] = t
	return tok
}

// validLocked returns the live token tok names.
func (st *sginStore) validLocked(tok, kind string, now time.Time) *sginToken {
	t := st.tokens[sginHash(tok)]
	if t == nil || t.kind != kind || t.revoked || !now.Before(t.expires) {
		return nil
	}
	if t.session != "" {
		if sess := st.sessions[t.session]; sess == nil || sess.revoked || !now.Before(sess.expires) {
			return nil
		}
	}
	return t
}

func (st *sginStore) revokeSessionLocked(sess *sginSession) {
	sess.revoked = true
	for _, t := range st.tokens {
		if t.session == sess.arn {
			t.revoked = true
		}
	}
}

func sginCredentials() map[string]any {
	return map[string]any{
		"accessKeyId":     "ASIA" + aaccRandomFrom(aaccAlnum, 16),
		"secretAccessKey": aaccRandom(30),
		"sessionToken":    aaccRandom(96),
	}
}

// ---- OAuth 2.0 tokens ----

func (s *Server) sginCreateOAuth2Token(c *aaccCall) (map[string]any, *aaccErr) {
	in := aaccMap(c.in, "tokenInput")
	clientID, grant := aaccStr(in, "clientId"), aaccStr(in, "grantType")
	st := s.signin
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now().UTC()
	if !st.sweepLocked(now) {
		return nil, sginBusy()
	}
	var sess *sginSession
	switch grant {
	case "authorization_code":
		code, redirect, verifier := aaccStr(in, "code"), aaccStr(in, "redirectUri"), aaccStr(in, "codeVerifier")
		if code == "" || redirect == "" || verifier == "" {
			return nil, aaccInvalid("code, redirectUri and codeVerifier are required for the authorization_code grant")
		}
		key := sginHash(code)
		pending := st.codes[key]
		delete(st.codes, key) // codes are single use, even when the exchange fails
		sum := sha256.Sum256([]byte(verifier))
		challenge := base64.RawURLEncoding.EncodeToString(sum[:])
		if pending == nil || !now.Before(pending.expires) || pending.clientID != clientID || pending.redirectURI != redirect ||
			subtle.ConstantTimeCompare([]byte(challenge), []byte(pending.challenge)) != 1 {
			return nil, aaccDenied("the authorization code is invalid, expired, or does not match the client, redirect URI or code verifier")
		}
		if len(st.sessions) >= sginMaxSessions && !st.dropOldSessionLocked(now) {
			return nil, sginBusy()
		}
		sess = &sginSession{
			arn:       "arn:aws:signin:" + aaccRegion + ":" + aaccAccount + ":session/" + strings.ToLower(aaccRandomFrom(aaccAlnum, 24)),
			principal: pending.principal, clientID: clientID, userAgent: c.userAgent,
			issued: now, expires: now.Add(sginSessionTTL), lastUsed: now,
		}
		st.sessions[sess.arn] = sess
	case "refresh_token":
		refresh := aaccStr(in, "refreshToken")
		t := st.validLocked(refresh, "refresh", now)
		if t == nil || t.clientID != clientID {
			return nil, aaccDenied("the refresh token is invalid, expired or revoked")
		}
		t.revoked = true // refresh tokens rotate on use
		sess = st.sessions[t.session]
		sess.lastUsed = now
	default:
		return nil, aaccInvalid("unsupported grantType %s", grant)
	}
	refresh := st.issueLocked(&sginToken{kind: "refresh", session: sess.arn, principal: sess.principal, clientID: clientID,
		issued: now, expires: sginEarlier(now.Add(sginRefreshTTL), sess.expires)})
	idTok := st.issueLocked(&sginToken{kind: "id", session: sess.arn, principal: sess.principal, clientID: clientID,
		issued: now, expires: now.Add(sginAccessTTL)})
	return map[string]any{"tokenOutput": map[string]any{
		"accessToken": sginCredentials(), "tokenType": "aws_sigv4", "expiresIn": int(sginAccessTTL / time.Second),
		"refreshToken": refresh, "idToken": idTok,
	}}, nil
}

func sginEarlier(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// dropOldSessionLocked frees a slot by dropping the oldest revoked or
// expired session.
func (st *sginStore) dropOldSessionLocked(now time.Time) bool {
	var victim *sginSession
	for _, sess := range st.sessions {
		if (sess.revoked || !now.Before(sess.expires)) && (victim == nil || sess.issued.Before(victim.issued)) {
			victim = sess
		}
	}
	if victim == nil {
		return false
	}
	delete(st.sessions, victim.arn)
	return true
}

// sginBearer issues an access token for the caller scoped to resource.
func (s *Server) sginBearer(caller, resource, scope, session string, ttl time.Duration) (string, *aaccErr) {
	st := s.signin
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now().UTC()
	if !st.sweepLocked(now) {
		return "", sginBusy()
	}
	return st.issueLocked(&sginToken{kind: "access", session: session, principal: caller, clientID: "iam",
		resource: resource, scope: scope, issued: now, expires: now.Add(ttl)}), nil
}

func (s *Server) sginCreateBearerToken(c *aaccCall) (map[string]any, *aaccErr) {
	ttl := time.Duration(aaccInt(c.in, "duration", int(sginBearerMaxTTL/time.Second))) * time.Second
	if ttl > sginBearerMaxTTL {
		return nil, aaccInvalid("duration must be at most %d", int(sginBearerMaxTTL/time.Second))
	}
	tok, err := s.sginBearer(c.caller, aaccStr(c.in, "resource"), "", "", ttl)
	if err != nil {
		return nil, err
	}
	return map[string]any{"access_token": tok, "token_type": "Bearer", "expires_in": int(ttl / time.Second)}, nil
}

func (s *Server) sginCreateOAuth2TokenWithIAM(c *aaccCall) (map[string]any, *aaccErr) {
	tok, err := s.sginBearer(c.caller, aaccStr(c.in, "resource"), "", "", sginOAuthMaxTTL)
	if err != nil {
		return nil, err
	}
	return map[string]any{"access_token": tok, "token_type": "Bearer", "expires_in": int(sginOAuthMaxTTL / time.Second)}, nil
}

func (s *Server) sginTokenExchange(c *aaccCall) (map[string]any, *aaccErr) {
	grant := aaccStr(c.in, "grant_type")
	st := s.signin
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now().UTC()
	if !st.sweepLocked(now) {
		return nil, sginBusy()
	}
	var subject *sginToken
	switch grant {
	case "urn:ietf:params:oauth:grant-type:token-exchange":
		if aaccStr(c.in, "subject_token_type") != "urn:ietf:params:oauth:token-type:access_token" {
			return nil, aaccInvalid("subjectTokenType must be urn:ietf:params:oauth:token-type:access_token")
		}
		subject = st.validLocked(aaccStr(c.in, "subject_token"), "access", now)
	case "urn:ietf:params:oauth:grant-type:jwt-bearer":
		subject = st.validLocked(aaccStr(c.in, "assertion"), "id", now)
	default:
		return nil, aaccInvalid("unsupported grantType %s", grant)
	}
	if subject == nil {
		return nil, sginInvalidGrant("the subject token or assertion is invalid, expired or revoked")
	}
	if id := aaccStr(c.in, "client_id"); id != "" && subject.kind == "id" && id != subject.clientID {
		return nil, sginInvalidGrant("the assertion was not issued to %s", id)
	}
	resource := aaccStr(c.in, "resource")
	if resource == "" {
		resource = subject.resource
	}
	scope := aaccStr(c.in, "scope")
	if subject.scope != "" && scope != "" && !sginScopeWithin(scope, subject.scope) {
		return nil, aaccErrorf(http.StatusBadRequest, "InvalidScopeException", "scope %q exceeds the subject token's scope", scope)
	}
	if scope == "" {
		scope = subject.scope
	}
	expires := sginEarlier(now.Add(sginOAuthMaxTTL), subject.expires)
	tok := st.issueLocked(&sginToken{kind: "access", session: subject.session, principal: subject.principal, clientID: subject.clientID,
		resource: resource, scope: scope, issued: now, expires: expires})
	out := map[string]any{"access_token": tok, "issued_token_type": "urn:ietf:params:oauth:token-type:access_token",
		"token_type": "Bearer", "expires_in": max(1, int(expires.Sub(now)/time.Second))}
	if resource != "" {
		out["resource"] = resource
	}
	if scope != "" {
		out["scope"] = scope
	}
	return out, nil
}

// sginScopeWithin reports whether every space-separated scope in want is in have.
func sginScopeWithin(want, have string) bool {
	held := map[string]bool{}
	for _, v := range strings.Fields(have) {
		held[v] = true
	}
	for _, v := range strings.Fields(want) {
		if !held[v] {
			return false
		}
	}
	return true
}

func (s *Server) sginIntrospect(c *aaccCall) (map[string]any, *aaccErr) {
	tok := aaccStr(c.in, "token")
	kind := "access"
	if strings.HasPrefix(tok, "ASOR") {
		kind = "refresh"
	}
	if hint := aaccStr(c.in, "token_type_hint"); hint != "" && hint != kind+"_token" {
		return map[string]any{"active": false}, nil
	}
	st := s.signin
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now().UTC()
	t := st.validLocked(tok, kind, now)
	if t == nil {
		return map[string]any{"active": false}, nil
	}
	out := map[string]any{
		"active": true, "client_id": t.clientID, "user_id": t.principal, "token_type": kind + "_token",
		"exp": t.expires.Unix(), "iat": t.issued.Unix(), "nbf": t.issued.Unix(), "sub": t.principal,
		"iss": sginIssuer, "jti": sginHash(tok)[:32], "account_id": aaccAccount,
	}
	if t.resource != "" {
		out["aud"], out["resource"] = t.resource, t.resource
	}
	if t.session != "" {
		out["signin_session"] = t.session
	}
	return out, nil
}

func (s *Server) sginRevoke(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.signin
	st.mu.Lock()
	defer st.mu.Unlock()
	t := st.tokens[sginHash(aaccStr(c.in, "token"))]
	// Unknown tokens revoke successfully (RFC 7009).
	if t == nil || t.kind != "refresh" {
		return map[string]any{}, nil
	}
	t.revoked = true
	for _, other := range st.tokens {
		if other.session == t.session {
			other.revoked = true
		}
	}
	return map[string]any{}, nil
}

// ---- sessions ----

// sginOwner returns the identity whose sessions a call may see: the
// authenticated caller. principalArn only filters, so naming anyone else
// (or a wildcard) is denied rather than trusted.
func sginOwner(c *aaccCall) (string, *aaccErr) {
	if c.caller == "" {
		return "", aaccDenied("the request must be signed")
	}
	if p := aaccStr(c.in, "principalArn"); p != "" && p != c.caller {
		return "", aaccDenied("%s is not authorized to access sessions of %s", c.caller, p)
	}
	return c.caller, nil
}

func (sess *sginSession) status(now time.Time) string {
	if sess.revoked || !now.Before(sess.expires) {
		return "REVOKED"
	}
	return "ACTIVE"
}

func (sess *sginSession) out(now time.Time) map[string]any {
	out := map[string]any{
		"sessionArn": sess.arn, "principalArn": sess.principal, "status": sess.status(now),
		"clientId": sess.clientID, "clientType": "CLI", "issuedAt": sginMillis(sess.issued), "expiresAt": sginMillis(sess.expires),
	}
	if strings.Contains(sess.principal, ":role/") {
		out["role"] = sess.principal
	}
	return out
}

func (s *Server) sginGetSession(c *aaccCall) (map[string]any, *aaccErr) {
	owner, oerr := sginOwner(c)
	if oerr != nil {
		return nil, oerr
	}
	st := s.signin
	st.mu.Lock()
	defer st.mu.Unlock()
	sess := st.sessions[aaccStr(c.in, "sessionArn")]
	if sess == nil || sess.principal != owner {
		return nil, aaccNotFound("session %s was not found", aaccStr(c.in, "sessionArn"))
	}
	now := time.Now().UTC()
	out := sess.out(now)
	out["lastUsedAt"], out["issuedInRegion"], out["userAgent"] = sginMillis(sess.lastUsed), aaccRegion, sess.userAgent
	return out, nil
}

func (s *Server) sginListSessions(c *aaccCall) (map[string]any, *aaccErr) {
	owner, oerr := sginOwner(c)
	if oerr != nil {
		return nil, oerr
	}
	status, clientID := aaccStr(c.in, "status"), aaccStr(c.in, "clientId")
	after, hasAfter := c.in["issuedAfter"].(float64)
	before, hasBefore := c.in["issuedBefore"].(float64)
	st := s.signin
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now().UTC()
	matches := make([]*sginSession, 0, len(st.sessions))
	for _, sess := range st.sessions {
		issued := float64(sginMillis(sess.issued))
		if sess.principal != owner || (status != "" && sess.status(now) != status) ||
			(clientID != "" && sess.clientID != clientID) || (hasAfter && issued < after) || (hasBefore && issued > before) {
			continue
		}
		matches = append(matches, sess)
	}
	sort.Slice(matches, func(i, j int) bool {
		if !matches[i].issued.Equal(matches[j].issued) {
			return matches[i].issued.After(matches[j].issued)
		}
		return matches[i].arn < matches[j].arn
	})
	start, end, next, err := aaccPage(aaccStr(c.in, "nextToken"), len(matches), aaccInt(c.in, "maxResults", 100))
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, end-start)
	for _, sess := range matches[start:end] {
		items = append(items, sess.out(now))
	}
	return map[string]any{"items": items, "nextToken": next}, nil
}

func (s *Server) sginBatchRevokeSessions(c *aaccCall) (map[string]any, *aaccErr) {
	owner, oerr := sginOwner(c)
	if oerr != nil {
		return nil, oerr
	}
	st := s.signin
	st.mu.Lock()
	defer st.mu.Unlock()
	revoked, failed := []any{}, []any{}
	for _, arn := range aaccStrings(c.in, "sessionArns") {
		sess := st.sessions[arn]
		if sess == nil || sess.principal != owner {
			failed = append(failed, map[string]any{"sessionArn": arn, "code": "ResourceNotFoundException", "message": "session was not found"})
			continue
		}
		st.revokeSessionLocked(sess)
		revoked = append(revoked, map[string]any{"sessionArn": arn})
	}
	return map[string]any{"revokedSessions": revoked, "errors": failed}, nil
}
