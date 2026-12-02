package server

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
)

// The account's Sign-In resource-based policy, console authorization
// configuration and the authorize helper that starts a sign-in session.
//
// Each permission statement is a data-perimeter Deny: it denies sign-in
// unless the request meets every condition it was given (source IP or VPC,
// VPC endpoint, requested Region), and never applies to its excluded
// principal. The authorize helper evaluates the policy against the request
// (aws:SourceIp is the caller's address); a denial is recorded with IAM
// Toolbox and its authorization ID returned.

const (
	sginPolicyURI      = "arn:aws:signin:" + aaccRegion + ":" + aaccAccount + ":resource-policy"
	sginMaxHelperBody  = 8 << 10
	sginStatementCount = 64
)

var sginCodeChallenge = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

type sginStatement struct {
	sid       string
	condition map[string]map[string][]string // operator -> key -> values
	created   time.Time
}

// sginConditionFields maps PutResourcePermissionStatement members to the
// negated condition each adds to the Deny.
var sginConditionFields = []struct{ member, operator, key string }{
	{"sourceIp", "NotIpAddress", "aws:SourceIp"},
	{"vpcSourceIp", "NotIpAddress", "aws:VpcSourceIp"},
	{"sourceVpc", "StringNotEquals", "aws:SourceVpc"},
	{"signinSourceVpce", "StringNotEquals", "aws:SourceVpce"},
	{"consoleSourceVpce", "StringNotEquals", "signin:ConsoleSourceVpce"},
	{"requestedRegion", "StringNotEquals", "aws:RequestedRegion"},
	{"excludedPrincipal", "ArnNotEquals", "aws:PrincipalArn"},
}

func sginStatementID() string {
	b := make([]byte, 48)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.StdEncoding.EncodeToString(b)
}

func (stmt *sginStatement) conditionOut() map[string]any {
	out := map[string]any{}
	for op, keys := range stmt.condition {
		inner := map[string]any{}
		for k, vals := range keys {
			inner[k] = c9AnyStrings(vals)
		}
		out[op] = inner
	}
	return out
}

func (stmt *sginStatement) document() map[string]any {
	return map[string]any{
		"Sid": stmt.sid, "Effect": "Deny", "Principal": map[string]any{"AWS": "*"},
		"Action": []any{"signin:*"}, "Resource": "*", "Condition": stmt.conditionOut(),
	}
}

// sginIPMatches reports whether ip is v or inside CIDR v.
func sginIPMatches(ip, v string) bool {
	addr := net.ParseIP(ip)
	if addr == nil {
		return false
	}
	if _, cidr, err := net.ParseCIDR(v); err == nil {
		return cidr.Contains(addr)
	}
	other := net.ParseIP(v)
	return other != nil && other.Equal(addr)
}

// denies reports whether the statement denies a request with ctx: every
// negated condition holds (a missing key satisfies a negated operator).
func (stmt *sginStatement) denies(ctx map[string]string) bool {
	for op, keys := range stmt.condition {
		for k, vals := range keys {
			v, present := ctx[k]
			matched := false
			for _, want := range vals {
				if !present {
					break
				}
				if op == "NotIpAddress" {
					matched = matched || sginIPMatches(v, want)
				} else {
					matched = matched || v == want
				}
			}
			if matched {
				return false
			}
		}
	}
	return true
}

func (s *Server) sginPutStatement(c *aaccCall) (map[string]any, *aaccErr) {
	cond := map[string]map[string][]string{}
	for _, f := range sginConditionFields {
		v := aaccStr(c.in, f.member)
		if v == "" {
			continue
		}
		if f.operator == "NotIpAddress" && net.ParseIP(v) == nil {
			if _, _, err := net.ParseCIDR(v); err != nil {
				return nil, aaccInvalid("%s must be an IP address or CIDR block", f.member)
			}
		}
		if cond[f.operator] == nil {
			cond[f.operator] = map[string][]string{}
		}
		cond[f.operator][f.key] = []string{v}
	}
	if len(cond) == 0 {
		return nil, aaccInvalid("a permission statement needs at least one condition")
	}
	token := aaccStr(c.in, "clientToken")
	st := s.signin
	st.mu.Lock()
	defer st.mu.Unlock()
	if sid, ok := st.stmtTokens[token]; ok && token != "" {
		if st.statements[sid] != nil {
			return map[string]any{"statementId": sid}, nil
		}
	}
	want, _ := json.Marshal(cond)
	for _, sid := range st.stmtOrder {
		if got, _ := json.Marshal(st.statements[sid].condition); string(got) == string(want) {
			return nil, aaccConflict("an identical permission statement already exists: %s", sid)
		}
	}
	if len(st.statements) >= sginMaxStatements {
		return nil, aaccQuota("the Sign-In resource-based policy can hold at most %d statements", sginMaxStatements)
	}
	stmt := &sginStatement{sid: sginStatementID(), condition: cond, created: time.Now().UTC()}
	st.statements[stmt.sid] = stmt
	st.stmtOrder = append(st.stmtOrder, stmt.sid)
	if token != "" {
		if len(st.stmtTokens) >= sginStatementCount {
			clear(st.stmtTokens)
		}
		st.stmtTokens[token] = stmt.sid
	}
	return map[string]any{"statementId": stmt.sid}, nil
}

func (s *Server) sginDeleteStatement(c *aaccCall) (map[string]any, *aaccErr) {
	sid := aaccStr(c.in, "statementId")
	st := s.signin
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.statements[sid] == nil {
		return nil, aaccNotFound("permission statement %s was not found", sid)
	}
	delete(st.statements, sid)
	order := make([]string, 0, len(st.stmtOrder))
	for _, v := range st.stmtOrder {
		if v != sid {
			order = append(order, v)
		}
	}
	st.stmtOrder = order
	return map[string]any{}, nil
}

func (s *Server) sginListStatements(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.signin
	st.mu.Lock()
	defer st.mu.Unlock()
	start, end, next, err := aaccPage(aaccStr(c.in, "nextToken"), len(st.stmtOrder), aaccInt(c.in, "maxResults", 100))
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, end-start)
	for _, sid := range st.stmtOrder[start:end] {
		items = append(items, map[string]any{"sid": sid, "condition": st.statements[sid].conditionOut()})
	}
	return map[string]any{"permissionStatements": items, "nextToken": next}, nil
}

func (st *sginStore) policyDocLocked() []any {
	stmts := make([]any, 0, len(st.stmtOrder))
	for _, sid := range st.stmtOrder {
		stmts = append(stmts, st.statements[sid].document())
	}
	return stmts
}

func (s *Server) sginGetResourcePolicy(*aaccCall) (map[string]any, *aaccErr) {
	st := s.signin
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.stmtOrder) == 0 {
		return nil, aaccNotFound("the account has no Sign-In resource-based policy")
	}
	stmts := make([]any, 0, len(st.stmtOrder))
	for _, sid := range st.stmtOrder {
		stmt := st.statements[sid]
		stmts = append(stmts, map[string]any{
			"Effect": "Deny", "Principal": map[string]any{"AWS": "*"}, "Action": []any{"signin:*"},
			"Resource": "*", "Condition": stmt.conditionOut(),
		})
	}
	return map[string]any{"signinResourceBasedPolicy": map[string]any{"Version": "2012-10-17", "Statement": stmts}}, nil
}

// ---- console authorization configuration ----

// sginTarget resolves a targetId to its scope, checked against
// Organizations.
func (s *Server) sginTarget(in map[string]any) (string, string, *aaccErr) {
	target := aaccStr(in, "targetId")
	if target == "" {
		target = aaccAccount
	}
	// ponytail: Stackyard's organization (o-stackyard, root r-root) has IDs
	// too short for the model's targetId, so only account targets resolve.
	if strings.HasPrefix(target, "o-") || strings.HasPrefix(target, "r-") {
		return "", "", aaccNotFound("organization or root %s was not found", target)
	}
	if _, ok := s.organizations.account(target); !ok && target != aaccAccount {
		return "", "", aaccNotFound("account %s was not found", target)
	}
	return target, "ACCOUNT", nil
}

func (s *Server) sginConsoleAuthz(c *aaccCall, set *bool) (map[string]any, *aaccErr) {
	target, scope, err := s.sginTarget(c.in)
	if err != nil {
		return nil, err
	}
	st := s.signin
	st.mu.Lock()
	defer st.mu.Unlock()
	if set != nil {
		if *set && !st.console[target] && len(st.console) >= sginMaxConsoleCfgs {
			return nil, aaccQuota("too many console authorization configurations")
		}
		if *set {
			st.console[target] = true
		} else {
			delete(st.console, target)
		}
	}
	return map[string]any{"targetId": target, "scope": scope, "consoleAuthorizationEnabled": st.console[target]}, nil
}

func (s *Server) sginPutConsoleAuthz(c *aaccCall) (map[string]any, *aaccErr) {
	on := true
	return s.sginConsoleAuthz(c, &on)
}

func (s *Server) sginGetConsoleAuthz(c *aaccCall) (map[string]any, *aaccErr) {
	return s.sginConsoleAuthz(c, nil)
}

func (s *Server) sginDeleteConsoleAuthz(c *aaccCall) (map[string]any, *aaccErr) {
	off := false
	return s.sginConsoleAuthz(c, &off)
}

// ---- authorize helper ----

// sginPrincipalExists checks a user or role ARN against the Stackyard IAM
// account.
func (s *iamStore) sginPrincipalExists(arn string) bool {
	prefix := "arn:aws:iam::" + aaccAccount + ":"
	rest, ok := strings.CutPrefix(arn, prefix)
	if !ok {
		return false
	}
	kind, path, _ := strings.Cut(rest, "/")
	name := path[strings.LastIndexByte(path, '/')+1:]
	s.mu.Lock()
	defer s.mu.Unlock()
	switch kind {
	case "user":
		return s.users[name] != nil
	case "role":
		return s.roles[name] != nil
	}
	return false
}

// handleSigninAuthorize stands in for the browser sign-in: it checks the
// principal and the resource-based policy and returns an authorization code
// for CreateOAuth2Token.
func (s *Server) handleSigninAuthorize(w http.ResponseWriter, r *http.Request) {
	fail := func(e *aaccErr) { sginWriteError(w, e) }
	if r.ContentLength < 0 || r.ContentLength > sginMaxHelperBody {
		fail(aaccInvalid("request body must declare a Content-Length of at most %d bytes", sginMaxHelperBody))
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, sginMaxHelperBody))
	var body struct {
		PrincipalArn  string `json:"principalArn"`
		ClientID      string `json:"clientId"`
		RedirectURI   string `json:"redirectUri"`
		CodeChallenge string `json:"codeChallenge"`
		Method        string `json:"codeChallengeMethod"`
		Region        string `json:"region"`
	}
	if err != nil || json.Unmarshal(raw, &body) != nil {
		fail(aaccInvalid("body must be a JSON object"))
		return
	}
	if body.PrincipalArn == "" {
		body.PrincipalArn = sginCaller
	}
	if body.Region == "" {
		body.Region = aaccRegion
	}
	switch {
	case body.ClientID != "arn:aws:signin:::devtools/same-device" && body.ClientID != "arn:aws:signin:::devtools/cross-device":
		fail(aaccInvalid("clientId must be a Sign-In devtools client"))
		return
	case body.RedirectURI == "" || len(body.RedirectURI) > 2048:
		fail(aaccInvalid("redirectUri is required"))
		return
	case body.Method != "S256" || !sginCodeChallenge.MatchString(body.CodeChallenge):
		fail(aaccInvalid("codeChallenge must be an S256 PKCE challenge"))
		return
	case len(body.PrincipalArn) > 2048 || len(body.Region) > 32:
		fail(aaccInvalid("principalArn or region is too long"))
		return
	}
	if !s.iam.sginPrincipalExists(body.PrincipalArn) {
		fail(aaccNotFound("IAM principal %s does not exist", body.PrincipalArn))
		return
	}
	ctx := map[string]string{"aws:SourceIp": aaccRemoteIP(r), "aws:RequestedRegion": body.Region,
		"aws:PrincipalArn": body.PrincipalArn, "aws:PrincipalAccount": aaccAccount}
	st := s.signin
	st.mu.Lock()
	var matched []string
	for _, sid := range st.stmtOrder {
		stmt := st.statements[sid]
		if stmt.denies(ctx) {
			matched = append(matched, sid)
		}
	}
	if len(matched) > 0 {
		doc := map[string]any{"Version": "2012-10-17", "Statement": st.policyDocLocked()}
		st.mu.Unlock()
		id := s.sginRecordDenial(ctx, matched, doc)
		e := aaccDenied("sign-in for %s is denied by an explicit deny in the Sign-In resource-based policy (authorization ID: %s)", body.PrincipalArn, id)
		e.extra = map[string]any{"authorizationId": id}
		fail(e)
		return
	}
	now := time.Now().UTC()
	st.sweepLocked(now)
	if len(st.codes) >= sginMaxCodes {
		st.mu.Unlock()
		fail(sginBusy())
		return
	}
	code := aaccRandom(32)
	st.codes[sginHash(code)] = &sginCode{principal: body.PrincipalArn, clientID: body.ClientID, redirectURI: body.RedirectURI,
		challenge: body.CodeChallenge, expires: now.Add(sginCodeTTL)}
	st.mu.Unlock()
	out, _ := json.Marshal(map[string]any{"code": code, "expiresIn": int(sginCodeTTL / time.Second)})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
}

// sginRecordDenial records the denied sign-in with IAM Toolbox (after the
// Sign-In lock is released) and returns the authorization ID.
func (s *Server) sginRecordDenial(ctx map[string]string, sids []string, doc map[string]any) string {
	sort.Strings(sids)
	return s.iamToolbox.record(&iamtbRecord{
		context: ctx,
		evaluations: []iamtbEvaluation{{
			action: "signin:AuthorizeOAuth2Access", resource: sginPolicyURI, effect: "EXPLICIT_DENY", checkType: "RESOURCE",
			matched: map[string][]string{sginPolicyURI: sids},
		}},
		policies: []iamtbPolicy{{
			typ: "RESOURCE_BASED_POLICY", uri: sginPolicyURI, attachedTo: "arn:aws:signin:" + aaccRegion + ":" + aaccAccount + ":account",
			source: map[string]string{"service": "signin"}, document: doc,
		}},
	})
}
