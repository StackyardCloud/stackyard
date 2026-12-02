package server

import (
	"net/http"
	"sort"
	"strings"
	"time"
)

// Publishers prove ownership of a domain with a DNS TXT challenge. Stackyard
// has no DNS, so verification settles by itself: a publisher is ACTIVE once
// st.settle has passed, except for domains under the reserved .invalid TLD
// (RFC 2606), which can never resolve and so always end FAILED.
// ValidatePublisher restarts verification with a new challenge.

type agrcPublisher struct {
	agrcState
	arn, domain, challenge string
	created, updated       time.Time
	tags                   map[string]string
}

type agrcAssoc struct {
	recordArn, publisherArn, publicID, status, reason string
}

func agrcPublisherArn(domain string) string {
	return "arn:aws:agent-registry::" + agrcAccount + ":publisher/" + domain
}

// verify starts a verification round with a fresh challenge value.
func (p *agrcPublisher) verify(now time.Time, settle time.Duration) {
	outcome := "ACTIVE"
	if strings.HasSuffix(p.domain, ".invalid") {
		outcome = "FAILED"
	}
	p.challenge = agrcID(43, agrcAlnum)
	p.updated = now
	p.begin("ACTION_REQUIRED", outcome, now.Add(settle))
}

func (p *agrcPublisher) shape() map[string]any {
	out := map[string]any{
		"value": map[string]any{"domain": p.domain}, "identifierType": "DOMAIN", "status": p.status,
		"domainChallenge": map[string]any{"recordName": "_agent-registry-challenge." + p.domain, "recordValue": p.challenge},
		"tags":            agrcTagsOut(p.tags), "createdAt": c9Epoch(p.created), "updatedAt": c9Epoch(p.updated), "publisherArn": p.arn,
	}
	if p.status == "FAILED" {
		out["statusReason"] = "No DNS TXT record with the challenge value was found for " + p.domain
	}
	return out
}

func (st *agrcStore) publisher(arn string) (*agrcPublisher, *agrcErr) {
	p := st.publishers[arn]
	if p == nil {
		return nil, agrcNotFound("publisher %s does not exist", arn)
	}
	return p, nil
}

func (s *Server) agrcCreatePublisher(req agrcRequest) (map[string]any, *agrcErr) {
	domain := strings.ToLower(rjdStr(rjdMap(req.in, "value"), "domain"))
	if domain == "" {
		return nil, agrcInvalid("value.domain is required")
	}
	tags, err := agrcTagsIn(rjdMap(req.in, "tags"))
	if err != nil {
		return nil, err
	}
	st := s.agentRegistry
	defer st.lock()()
	arn := agrcPublisherArn(domain)
	token := rjdStr(req.in, "clientToken")
	if prev := st.agrcToken(req.op, token); prev != "" && st.publishers[prev] != nil {
		return st.publishers[prev].shape(), nil
	}
	if st.publishers[arn] != nil {
		return nil, agrcConflict("a publisher for %s already exists", domain)
	}
	if len(st.publishers) >= agrcMaxPublishers {
		return nil, agrcQuota("an account can have at most %d publishers", agrcMaxPublishers)
	}
	now := time.Now().UTC()
	p := &agrcPublisher{arn: arn, domain: domain, created: now, tags: tags}
	p.verify(now, st.settle)
	st.publishers[arn] = p
	st.remember(req.op, token, arn)
	return p.shape(), nil
}

func (s *Server) agrcGetPublisher(req agrcRequest) (map[string]any, *agrcErr) {
	st := s.agentRegistry
	defer st.lock()()
	p, err := st.publisher(rjdStr(req.in, "publisherArn"))
	if err != nil {
		return nil, err
	}
	return p.shape(), nil
}

func (s *Server) agrcListPublishers(req agrcRequest) (map[string]any, *agrcErr) {
	st := s.agentRegistry
	defer st.lock()()
	pubs := make([]*agrcPublisher, 0, len(st.publishers))
	for _, p := range st.publishers {
		pubs = append(pubs, p)
	}
	sort.Slice(pubs, func(i, j int) bool { return pubs[i].domain < pubs[j].domain })
	items := make([]any, 0, len(pubs))
	for _, p := range pubs {
		count, pending := 0, 0
		for _, a := range st.assocs {
			if a.publisherArn == p.arn {
				count++
				if a.status == "PENDING_APPROVAL" {
					pending++
				}
			}
		}
		items = append(items, map[string]any{
			"value": map[string]any{"domain": p.domain}, "identifierType": "DOMAIN", "status": p.status,
			"createdAt": c9Epoch(p.created), "publisherArn": p.arn, "associationCount": count, "pendingAssociationApprovalCount": pending,
		})
	}
	return agrcPageOut(items, "items", req.in, 100)
}

func (s *Server) agrcDeletePublisher(req agrcRequest) (map[string]any, *agrcErr) {
	st := s.agentRegistry
	defer st.lock()()
	p, err := st.publisher(rjdStr(req.in, "publisherArn"))
	if err != nil {
		return nil, err
	}
	for _, a := range st.assocs {
		if a.publisherArn == p.arn {
			return nil, agrcConflict("publisher %s still has registry record associations", p.domain)
		}
	}
	delete(st.publishers, p.arn)
	return map[string]any{}, nil
}

func (s *Server) agrcValidatePublisher(req agrcRequest) (map[string]any, *agrcErr) {
	st := s.agentRegistry
	defer st.lock()()
	p, err := st.publisher(rjdStr(req.in, "publisherArn"))
	if err != nil {
		return nil, err
	}
	if p.status != "FAILED" && p.status != "SUSPENDED" {
		return nil, agrcConflict("publisher %s is %s; only FAILED or SUSPENDED publishers can restart verification", p.domain, p.status)
	}
	p.verify(time.Now().UTC(), st.settle)
	return p.shape(), nil
}

func (a *agrcAssoc) shape() map[string]any {
	out := map[string]any{"recordArn": a.recordArn, "publicIdentifier": a.publicID, "publisher": a.publisherArn, "status": a.status}
	if a.reason != "" {
		out["statusReason"] = a.reason
	}
	return out
}

func (s *Server) agrcAssociate(req agrcRequest) (map[string]any, *agrcErr) {
	recordArn, publisherArn := rjdStr(req.in, "recordArn"), rjdStr(req.in, "publisherArn")
	st := s.agentRegistry
	defer st.lock()()
	token := rjdStr(req.in, "clientToken")
	if prev := st.agrcToken(req.op, token); prev != "" && st.assocs[prev] != nil {
		return st.assocs[prev].shape(), nil
	}
	regID, _ := agrcRecordRef(recordArn)
	_, rec, err := st.record(regID, recordArn)
	if err != nil {
		return nil, err
	}
	p := st.publishers[publisherArn]
	if p == nil {
		return nil, agrcInvalid("publisher %s does not exist", publisherArn)
	}
	if p.status != "ACTIVE" {
		return nil, agrcConflict("publisher %s is %s, not ACTIVE", p.domain, p.status)
	}
	if rec.approved == nil {
		return nil, agrcConflict("record %s is %s and has no approved revision to associate", rec.id, rec.status)
	}
	if st.assocs[rec.arn] != nil {
		return nil, agrcConflict("record %s already has a publisher association", rec.id)
	}
	host := p.domain
	if sub := rjdStr(req.in, "subdomain"); sub != "" {
		host = strings.ToLower(sub) + "." + host
	}
	id := "urn:air:" + host
	for _, c := range rjdStrings(req.in, "categories") {
		id += ":" + c
	}
	id += ":" + rjdStr(rec.doc, "name")
	count := 0
	for _, a := range st.assocs {
		if a.publicID == id {
			return nil, agrcConflict("public identifier %s is already held by another record", id)
		}
		if a.publisherArn == p.arn {
			count++
		}
	}
	if count >= agrcMaxAssocs {
		return nil, agrcQuota("publisher %s has reached its %d-association quota", p.domain, agrcMaxAssocs)
	}
	a := &agrcAssoc{recordArn: rec.arn, publisherArn: p.arn, publicID: id, status: "PENDING_APPROVAL"}
	st.assocs[rec.arn] = a
	st.remember(req.op, token, rec.arn)
	return a.shape(), nil
}

func (s *Server) agrcDisassociate(req agrcRequest) (map[string]any, *agrcErr) {
	st := s.agentRegistry
	defer st.lock()()
	delete(st.assocs, rjdStr(req.in, "recordArn"))
	return map[string]any{}, nil
}

func (s *Server) agrcListAssociations(req agrcRequest) (map[string]any, *agrcErr) {
	publisher := rjdStr(req.in, "publisherArn")
	st := s.agentRegistry
	defer st.lock()()
	assocs := make([]*agrcAssoc, 0, len(st.assocs))
	for _, a := range st.assocs {
		if publisher == "" || a.publisherArn == publisher {
			assocs = append(assocs, a)
		}
	}
	sort.Slice(assocs, func(i, j int) bool { return assocs[i].publicID < assocs[j].publicID })
	items := make([]any, 0, len(assocs))
	for _, a := range assocs {
		items = append(items, a.shape())
	}
	return agrcPageOut(items, "items", req.in, 100)
}

func (s *Server) agrcDecideAssociation(req agrcRequest) (map[string]any, *agrcErr) {
	st := s.agentRegistry
	defer st.lock()()
	a := st.assocs[rjdStr(req.in, "recordArn")]
	if a == nil {
		return nil, agrcErrorf(http.StatusForbidden, "AccessDeniedException", "you have no publisher association for record %s", rjdStr(req.in, "recordArn"))
	}
	switch a.status {
	case "PENDING_APPROVAL", "APPROVED", "REJECTED":
	default:
		return nil, agrcConflict("the association is %s and can't take a decision", a.status)
	}
	a.status, a.reason = rjdStr(req.in, "approvalStatus"), rjdStr(req.in, "approvalStatusReason")
	return map[string]any{}, nil
}

// agrcTagged finds the tag map of a registry, record or publisher ARN.
func (st *agrcStore) agrcTagged(arn string) (*map[string]string, *agrcErr) {
	if p := st.publishers[arn]; p != nil {
		return &p.tags, nil
	}
	reg, rec := agrcRecordRef(arn)
	if reg == "" {
		reg = agrcRegistryID(arn)
		if r := st.registries[reg]; r != nil && r.arn == arn {
			return &r.tags, nil
		}
	} else if r := st.registries[reg]; r != nil && r.records[rec] != nil && r.records[rec].arn == arn {
		return &r.records[rec].tags, nil
	}
	return nil, agrcNotFound("resource %s does not exist", arn)
}

func (s *Server) agrcTagResource(req agrcRequest) (map[string]any, *agrcErr) {
	add, err := agrcTagsIn(rjdMap(req.in, "tags"))
	if err != nil {
		return nil, err
	}
	st := s.agentRegistry
	defer st.lock()()
	tags, err := st.agrcTagged(rjdStr(req.in, "resourceArn"))
	if err != nil {
		return nil, err
	}
	next := map[string]string{}
	for k, v := range *tags {
		next[k] = v
	}
	for k, v := range add {
		next[k] = v
	}
	if len(next) > agrcMaxTags {
		return nil, agrcQuota("a resource can have at most %d tags", agrcMaxTags)
	}
	*tags = next
	return map[string]any{}, nil
}

func (s *Server) agrcUntagResource(req agrcRequest) (map[string]any, *agrcErr) {
	st := s.agentRegistry
	defer st.lock()()
	tags, err := st.agrcTagged(rjdStr(req.in, "resourceArn"))
	if err != nil {
		return nil, err
	}
	next := map[string]string{}
	for k, v := range *tags {
		next[k] = v
	}
	for _, k := range rjdStrings(req.in, "tagKeys") {
		delete(next, k)
	}
	*tags = next
	return map[string]any{}, nil
}

func (s *Server) agrcListTags(req agrcRequest) (map[string]any, *agrcErr) {
	st := s.agentRegistry
	defer st.lock()()
	tags, err := st.agrcTagged(rjdStr(req.in, "resourceArn"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"tags": agrcTagsOut(*tags)}, nil
}
