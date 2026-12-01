package server

import (
	"net/http"
	"strings"

	"github.com/stackyard/stackyard/internal/services/s3"
)

// s3Caller is who a service is acting for when it touches S3 on a caller's
// behalf. It is captured from the request so async jobs can be authorized
// later, after the request is gone. The zero value is an unsigned anonymous
// caller, which only public ACLs admit.
type s3Caller struct {
	requester string
	signed    bool
}

// s3CallerKey carries an s3Caller through a service's input map for handlers
// that don't see the *http.Request. It is set after the input is conformed to
// the model, and JSON can't produce an s3Caller value, so callers can't forge it.
const s3CallerKey = "\x00stackyard.s3caller"

func (s *Server) s3CallerOf(r *http.Request) s3Caller {
	if r == nil {
		return s3Caller{requester: "anonymous"}
	}
	return s3Caller{requester: authRequester(r, s.accessKey), signed: hasAuthRequest(r)}
}

// withS3Caller returns a copy of in that also carries the request's caller.
func (s *Server) withS3Caller(in map[string]any, r *http.Request) map[string]any {
	out := make(map[string]any, len(in)+1)
	for k, v := range in {
		out[k] = v
	}
	out[s3CallerKey] = s.s3CallerOf(r)
	return out
}

// s3CallerIn reads the caller withS3Caller stored; missing means anonymous.
func s3CallerIn(in map[string]any) s3Caller {
	c, _ := in[s3CallerKey].(s3Caller)
	return c
}

// authorizeServiceS3 decides whether servicePrincipal (e.g.
// "textract.amazonaws.com") may perform action on bucket/key for the caller
// of r.
func (s *Server) authorizeServiceS3(r *http.Request, servicePrincipal, bucket, key, action string) bool {
	return s.authorizeServiceS3As(s.s3CallerOf(r), servicePrincipal, bucket, key, action)
}

// authorizeServiceS3As closes the confused-deputy gap: the bucket policy is
// evaluated for both the caller and the service principal. An explicit Deny
// for either refuses; otherwise an explicit Allow for either admits; otherwise
// the caller gets what a direct S3 call would (signed → allowed, unsigned →
// public ACLs), so buckets without a policy behave as before.
func (s *Server) authorizeServiceS3As(c s3Caller, servicePrincipal, bucket, key, action string) bool {
	return authorizeServiceS3On(s.s3, c, servicePrincipal, bucket, key, action)
}

// authorizeServiceS3On is authorizeServiceS3As for stores that hold the S3
// service rather than the Server.
func authorizeServiceS3On(svc *s3.Service, c s3Caller, servicePrincipal, bucket, key, action string) bool {
	return authorizeServiceS3Version(svc, c, servicePrincipal, bucket, key, "", action)
}

// authorizeServiceS3Version authorizes access to one object version: an
// unsigned caller's ACL fallback uses that version's ACL, not the current one.
func authorizeServiceS3Version(svc *s3.Service, c s3Caller, servicePrincipal, bucket, key, version, action string) bool {
	if policy, err := svc.GetBucketPolicy(bucket); err == nil && strings.TrimSpace(policy) != "" {
		requester := c.requester
		if requester == "" {
			requester = "anonymous"
		}
		userAllow, userDeny := evaluatePolicy(policy, requester, action, bucket, key)
		svcAllow, svcDeny := evaluatePolicyFor(policy, func(p any) bool {
			return servicePrincipalMatches(p, servicePrincipal)
		}, action, bucket, key)
		if userDeny || svcDeny {
			return false
		}
		if userAllow || svcAllow {
			return true
		}
	}
	if c.signed {
		return true
	}
	acl := ""
	if b, err := svc.GetBucket(bucket); err == nil {
		acl = b.ACL
	}
	if strings.EqualFold(action, "s3:GetObject") {
		o, err := svc.GetObject(bucket, key)
		if version != "" {
			o, err = svc.GetObjectVersion(bucket, key, version)
		}
		if err == nil {
			acl = o.ACL
		}
	}
	switch strings.ToLower(action) {
	case "s3:getobject":
		return strings.EqualFold(acl, "public-read")
	case "s3:listbucket":
		return bucketIsPublic(acl)
	case "s3:putobject", "s3:deleteobject":
		return strings.EqualFold(acl, "public-read-write")
	default:
		return false
	}
}

// servicePrincipalMatches reports whether a policy Principal names service.
// Only a bare "*" or a {"Service": ...} entry can match; user principals
// ({"AWS": ...}) never do, and principalMatches never matches "Service", so
// a user can't pose as a service or the reverse.
func servicePrincipalMatches(principal any, service string) bool {
	switch val := principal.(type) {
	case string:
		return val == "*"
	case map[string]any:
		for _, name := range parsePolicyStringList(val["Service"]) {
			if strings.EqualFold(strings.TrimSpace(name), service) {
				return true
			}
		}
	case []any:
		for _, entry := range val {
			if servicePrincipalMatches(entry, service) {
				return true
			}
		}
	}
	return false
}

// serviceS3DeniesUnder reports whether the bucket policy has a Deny, for the
// caller or servicePrincipal, of any of actions on some object at or under
// prefix. It is for services that serve a whole prefix (S3 Files): a Deny on
// bucket/data/secret/* must refuse serving data/, which a check of the single
// resource bucket/data/* can't see. See s3PatternOverlaps for the matching,
// which errs towards refusing.
func serviceS3DeniesUnder(svc *s3.Service, c s3Caller, servicePrincipal, bucket, prefix string, actions []string) bool {
	target := "arn:aws:s3:::" + bucket + "/" + prefix
	for _, stmt := range servicePrefixStatements(svc, c, servicePrincipal, bucket, "Deny", actions) {
		for _, res := range stmt.Resources {
			if s3PatternOverlaps(strings.TrimSpace(res), target) {
				return true
			}
		}
	}
	return false
}

// serviceS3AllowsPrefix authorizes action on every object under prefix. A
// bucket policy Allow (for the caller or servicePrincipal) grants it only
// when one resource covers the whole prefix (see s3PatternCoversPrefix), so a
// partial grant such as bucket/data/a* never stands in for data/. Without
// such an Allow it falls back exactly as authorizeServiceS3Version does when
// a policy neither allows nor denies: a signed caller is allowed, an unsigned
// one only by the bucket ACL. Deny statements are checked separately with
// serviceS3DeniesUnder.
func serviceS3AllowsPrefix(svc *s3.Service, c s3Caller, servicePrincipal, bucket, prefix, action string) bool {
	target := "arn:aws:s3:::" + bucket + "/" + prefix
	for _, stmt := range servicePrefixStatements(svc, c, servicePrincipal, bucket, "Allow", []string{action}) {
		for _, res := range stmt.Resources {
			if s3PatternCoversPrefix(strings.TrimSpace(res), target) {
				return true
			}
		}
	}
	if c.signed {
		return true
	}
	acl := ""
	if b, err := svc.GetBucket(bucket); err == nil {
		acl = b.ACL
	}
	// Same ACL fallback as authorizeServiceS3Version's per-object check.
	switch strings.ToLower(action) {
	case "s3:getobject":
		return strings.EqualFold(acl, "public-read")
	case "s3:putobject":
		return strings.EqualFold(acl, "public-read-write")
	}
	return false
}

// servicePrefixStatements returns the bucket policy statements with effect
// whose principal is the caller or servicePrincipal and that name one of actions.
func servicePrefixStatements(svc *s3.Service, c s3Caller, servicePrincipal, bucket, effect string, actions []string) []policyStatement {
	policy, err := svc.GetBucketPolicy(bucket)
	if err != nil || strings.TrimSpace(policy) == "" {
		return nil
	}
	requester := c.requester
	if requester == "" {
		requester = "anonymous"
	}
	var out []policyStatement
	for _, stmt := range parsePolicyStatements(policy) {
		if !strings.EqualFold(stmt.Effect, effect) ||
			!(principalMatches(stmt.Principal, requester) || servicePrincipalMatches(stmt.Principal, servicePrincipal)) {
			continue
		}
		for _, a := range actions {
			if actionMatches(stmt.Actions, a) {
				out = append(out, stmt)
				break
			}
		}
	}
	return out
}

// s3PatternOverlaps reports whether policy resource res may name an object
// at or under target (arn:aws:s3:::bucket/prefix). The whole ARN is compared,
// so wildcards in the bucket segment (arn:aws:s3:::my-b*, *data*) are covered:
// a wildcard pattern overlaps when its literal head (up to the first * or ?)
// and target are one a prefix of the other; a literal resource overlaps when
// it is target or an object under it. This fails closed: a pattern that
// might match no object under target can still count as overlapping.
func s3PatternOverlaps(res, target string) bool {
	if i := strings.IndexAny(res, "*?"); i >= 0 {
		head := res[:i]
		return strings.HasPrefix(target, head) || strings.HasPrefix(head, target)
	}
	return strings.HasPrefix(res, target)
}

// s3PatternCoversPrefix reports whether policy resource res names every
// object under target: a bare *, or a literal head that target starts with
// followed by a single trailing *. Anything else (a ?, a second wildcard,
// text after the *) is treated as not covering.
func s3PatternCoversPrefix(res, target string) bool {
	if res == "*" {
		return true
	}
	head, ok := strings.CutSuffix(res, "*")
	return ok && !strings.ContainsAny(head, "*?") && strings.HasPrefix(target, head)
}
