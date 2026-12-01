package server

import (
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"sync"
	"time"
)

// Pricing plan subscriptions for CloudFront flat-rate plans. New and
// upgraded subscriptions sync (SYNC_IN_PROGRESS) for a moment and then are
// ACTIVE; paid plans created with MANUAL approval wait in PENDING_APPROVAL.
// Downgrades and cancellations are scheduled for the start of next month and
// applied when that date passes. A resource belongs to one subscription.

const (
	ppmAccount     = "123456789012"
	ppmFamily      = "CloudFront"
	ppmMaxSubs     = 100
	ppmMaxRes      = 10
	ppmMaxTokens   = 1000
	ppmPageSize    = 25
	ppmSyncFor     = time.Second
	ppmTokenPrefix = "subscriptions:"
)

// ppmTiers lists the plan's tiers, cheapest first.
var ppmTiers = []string{"FREE", "PRO", "BUSINESS", "PREMIUM"}

var ppmResourceRe = regexp.MustCompile(`^arn:aws:cloudfront::[0-9]{12}:distribution/[A-Z0-9]{1,64}$`)

func ppmRank(tier string) int {
	for i, t := range ppmTiers {
		if t == tier {
			return i
		}
	}
	return -1
}

type ppmChange struct {
	typ, tier, usage string
	effective        time.Time
}

type ppmSub struct {
	arn, tier, usage, status, reason string
	resources                        []string // never mutated in place
	change                           *ppmChange
	created, updated, syncUntil      time.Time
	version                          int
	token                            string
}

type ppmStore struct {
	mu     sync.Mutex
	subs   map[string]*ppmSub
	tokens map[string]string // client token -> subscription ARN
}

func newPricingPlanManagerStore() *ppmStore {
	return &ppmStore{subs: map[string]*ppmSub{}, tokens: map[string]string{}}
}

func (p *ppmSub) etag() string { return `"` + strconv.Itoa(p.version) + `"` }

// touch records a change and starts a sync; callers hold st.mu.
func (p *ppmSub) touch(now time.Time, sync bool) {
	p.version++
	p.updated = now
	if sync {
		p.status, p.syncUntil = "SYNC_IN_PROGRESS", now.Add(ppmSyncFor)
	}
}

// settle advances time-based state: finished syncs and due scheduled
// changes; callers hold st.mu.
func (st *ppmStore) settle(now time.Time) {
	for arn, p := range st.subs {
		if p.status == "SYNC_IN_PROGRESS" && !now.Before(p.syncUntil) {
			p.status = "ACTIVE"
		}
		if p.change == nil || now.Before(p.change.effective) {
			continue
		}
		if p.change.typ == "CANCELLATION" {
			delete(st.subs, arn)
			if p.token != "" {
				delete(st.tokens, p.token)
			}
			continue
		}
		p.tier, p.usage, p.change = p.change.tier, p.change.usage, nil
		p.touch(now, true)
	}
}

func (p *ppmSub) view() map[string]any {
	out := map[string]any{
		"arn": p.arn, "planFamily": ppmFamily, "planTier": p.tier, "status": p.status,
		"resourceArns": c9AnyStrings(p.resources), "createdAt": ppmTime(p.created), "updatedAt": ppmTime(p.updated),
	}
	if p.usage != "" {
		out["usageLevel"] = p.usage
	}
	if p.reason != "" {
		out["statusReason"] = p.reason
	}
	if c := p.change; c != nil {
		sc := map[string]any{"changeType": c.typ, "effectiveDate": ppmTime(c.effective)}
		if c.tier != "" {
			sc["planTier"] = c.tier
		}
		if c.usage != "" {
			sc["usageLevel"] = c.usage
		}
		out["scheduledChange"] = sc
	}
	return out
}

// ppmTime formats a timestamp the way the API sends them (ISO 8601).
func ppmTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func ppmResult(p *ppmSub) map[string]any {
	return map[string]any{"subscription": p.view(), "eTag": p.etag()}
}

// ppmResources checks resource ARNs and drops duplicates.
func ppmResources(in map[string]any) ([]string, *ppmErr) {
	res := invcDedupe(c9Strings(in, "resourceArns"))
	for _, r := range res {
		if !ppmResourceRe.MatchString(r) {
			return nil, ppmInvalid("%s isn't a CloudFront distribution ARN.", r)
		}
	}
	return res, nil
}

// owner returns the subscription holding resource, if any; callers hold st.mu.
func (st *ppmStore) owner(resource string) string {
	for arn, p := range st.subs {
		for _, r := range p.resources {
			if r == resource {
				return arn
			}
		}
	}
	return ""
}

// open returns a subscription whose ETag matches; callers hold st.mu.
func (st *ppmStore) open(in map[string]any) (*ppmSub, *ppmErr) {
	arn := c9Str(in, "arn")
	p := st.subs[arn]
	if p == nil {
		return nil, ppmNotFound("Subscription %s doesn't exist.", arn)
	}
	if c9Str(in, "ifMatch") != p.etag() {
		return nil, ppmConflict("Subscription %s has changed; its ETag is now %s.", arn, p.etag())
	}
	return p, nil
}

func (s *Server) ppmCreate(in map[string]any) (map[string]any, *ppmErr) {
	if f := c9Str(in, "planFamily"); f != ppmFamily {
		return nil, ppmInvalid("Plan family %s doesn't exist; use %s.", f, ppmFamily)
	}
	tier := c9Str(in, "planTier")
	if ppmRank(tier) < 0 {
		return nil, ppmInvalid("Plan tier %s doesn't exist.", tier)
	}
	res, err := ppmResources(in)
	if err != nil {
		return nil, err
	}
	token := c9Str(in, "clientToken")
	st := s.pricingPlanManager
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now().UTC()
	st.settle(now)
	if arn, ok := st.tokens[token]; ok && token != "" && st.subs[arn] != nil {
		return ppmResult(st.subs[arn]), nil
	}
	for _, r := range res {
		if owner := st.owner(r); owner != "" {
			return nil, ppmConflict("Resource %s already belongs to subscription %s.", r, owner)
		}
	}
	if len(st.subs) >= ppmMaxSubs {
		return nil, ppmErrorf(http.StatusPaymentRequired, "ServiceQuotaExceededException", "The account already has %d subscriptions.", ppmMaxSubs)
	}
	if token != "" && len(st.tokens) >= ppmMaxTokens {
		return nil, ppmErrorf(http.StatusPaymentRequired, "ServiceQuotaExceededException", "too many outstanding client tokens")
	}
	p := &ppmSub{
		arn: "arn:aws:pricingplanmanager::" + ppmAccount + ":subscription/" + billNewID(8), tier: tier, usage: c9Str(in, "usageLevel"),
		resources: res, created: now, token: token,
	}
	if ppmRank(tier) > 0 && c9Str(in, "approvalMode") == "MANUAL" {
		p.touch(now, false)
		p.status, p.reason = "PENDING_APPROVAL", "Paid plan waiting for approval"
	} else {
		p.touch(now, true)
	}
	st.subs[p.arn] = p
	if token != "" {
		st.tokens[token] = p.arn
	}
	return ppmResult(p), nil
}

func (s *Server) ppmGet(in map[string]any) (map[string]any, *ppmErr) {
	st := s.pricingPlanManager
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settle(time.Now().UTC())
	p := st.subs[c9Str(in, "arn")]
	if p == nil {
		return nil, ppmNotFound("Subscription %s doesn't exist.", c9Str(in, "arn"))
	}
	return ppmResult(p), nil
}

func (s *Server) ppmList(in map[string]any) (map[string]any, *ppmErr) {
	st := s.pricingPlanManager
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settle(time.Now().UTC())
	arns := billSortedKeys(st.subs)
	start := 0
	if tok := c9Str(in, "nextToken"); tok != "" {
		v, err := strconv.ParseInt(tok[min(len(tok), len(ppmTokenPrefix)):], 10, 32)
		if len(tok) <= len(ppmTokenPrefix) || tok[:len(ppmTokenPrefix)] != ppmTokenPrefix || err != nil || v < 0 || int(v) > len(arns) {
			return nil, ppmInvalid("The pagination token is not valid.")
		}
		start = int(v)
	}
	end := min(start+ppmPageSize, len(arns))
	items := make([]any, 0, end-start)
	for _, arn := range arns[start:end] {
		v := st.subs[arn].view()
		v["eTag"] = st.subs[arn].etag()
		items = append(items, v)
	}
	next := ""
	if end < len(arns) {
		next = ppmTokenPrefix + strconv.Itoa(end)
	}
	return map[string]any{"subscriptionSummaries": items, "nextToken": next}, nil
}

func (s *Server) ppmApprove(in map[string]any) (map[string]any, *ppmErr) {
	return s.ppmMutate(in, func(p *ppmSub, now time.Time) *ppmErr {
		if p.status != "PENDING_APPROVAL" {
			return ppmConflict("Subscription %s isn't waiting for approval.", p.arn)
		}
		p.reason = ""
		p.touch(now, true)
		return nil
	})
}

func (s *Server) ppmUpdate(in map[string]any) (map[string]any, *ppmErr) {
	tier, usage := c9Str(in, "planTier"), c9Str(in, "usageLevel")
	if ppmRank(tier) < 0 {
		return nil, ppmInvalid("Plan tier %s doesn't exist.", tier)
	}
	return s.ppmMutate(in, func(p *ppmSub, now time.Time) *ppmErr {
		if p.status != "ACTIVE" {
			return ppmConflict("Subscription %s is %s; it can change plans once ACTIVE.", p.arn, p.status)
		}
		switch r, cur := ppmRank(tier), ppmRank(p.tier); {
		case r == cur && usage == p.usage:
			return ppmInvalid("Subscription %s is already on %s.", p.arn, tier)
		case r < cur:
			p.change = &ppmChange{typ: "DOWNGRADE", tier: tier, usage: usage, effective: billMonthStart(now).AddDate(0, 1, 0)}
			p.touch(now, false)
		default:
			p.tier, p.usage, p.change = tier, usage, nil
			p.touch(now, true)
		}
		return nil
	})
}

func (s *Server) ppmCancel(in map[string]any) (map[string]any, *ppmErr) {
	return s.ppmMutate(in, func(p *ppmSub, now time.Time) *ppmErr {
		if p.change != nil && p.change.typ == "CANCELLATION" {
			return ppmConflict("Subscription %s is already scheduled for cancellation.", p.arn)
		}
		p.change = &ppmChange{typ: "CANCELLATION", effective: billMonthStart(now).AddDate(0, 1, 0)}
		p.touch(now, false)
		return nil
	})
}

func (s *Server) ppmCancelChange(in map[string]any) (map[string]any, *ppmErr) {
	return s.ppmMutate(in, func(p *ppmSub, now time.Time) *ppmErr {
		if p.change == nil {
			return ppmConflict("Subscription %s has no scheduled change.", p.arn)
		}
		p.change = nil
		p.touch(now, false)
		return nil
	})
}

func (s *Server) ppmAssociate(in map[string]any) (map[string]any, *ppmErr) {
	res, err := ppmResources(in)
	if err != nil {
		return nil, err
	}
	st := s.pricingPlanManager
	return s.ppmMutate(in, func(p *ppmSub, now time.Time) *ppmErr {
		next := append([]string(nil), p.resources...)
		for _, r := range res {
			switch owner := st.owner(r); owner {
			case p.arn:
			case "":
				next = append(next, r)
			default:
				return ppmConflict("Resource %s already belongs to subscription %s.", r, owner)
			}
		}
		if len(next) > ppmMaxRes {
			return ppmInvalid("A subscription can cover at most %d resources.", ppmMaxRes)
		}
		sort.Strings(next)
		p.resources = next
		p.touch(now, p.status != "PENDING_APPROVAL")
		return nil
	})
}

func (s *Server) ppmDisassociate(in map[string]any) (map[string]any, *ppmErr) {
	res, err := ppmResources(in)
	if err != nil {
		return nil, err
	}
	drop := invcSet(res)
	return s.ppmMutate(in, func(p *ppmSub, now time.Time) *ppmErr {
		have := invcSet(p.resources)
		var next []string
		for _, r := range res {
			if !have[r] {
				return ppmInvalid("Resource %s isn't in subscription %s.", r, p.arn)
			}
		}
		for _, r := range p.resources {
			if !drop[r] {
				next = append(next, r)
			}
		}
		if len(next) == 0 {
			return ppmInvalid("A subscription must keep at least one resource.")
		}
		p.resources = next
		p.touch(now, p.status != "PENDING_APPROVAL")
		return nil
	})
}

// ppmMutate runs fn on an ETag-checked subscription under the lock.
func (s *Server) ppmMutate(in map[string]any, fn func(p *ppmSub, now time.Time) *ppmErr) (map[string]any, *ppmErr) {
	st := s.pricingPlanManager
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now().UTC()
	st.settle(now)
	p, err := st.open(in)
	if err != nil {
		return nil, err
	}
	if err := fn(p, now); err != nil {
		return nil, err
	}
	return ppmResult(p), nil
}
