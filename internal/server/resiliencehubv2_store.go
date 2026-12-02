package server

import (
	"strings"
	"time"
)

// Resilience Hub V2 systems, user journeys and resilience policies.

type rh2System struct {
	arn, id, name, desc, kmsKeyId string
	sharing                       bool
	tags                          map[string]string
	created, updated              time.Time
	journeys                      map[string]*rh2Journey
	events                        []rh2Event
}

type rh2Journey struct {
	id, name, desc, policyArn string
	created, updated          time.Time
}

type rh2Policy struct {
	arn, name, desc, kmsKeyId string
	slo, multiAz, multiRegion map[string]any // conformed AvailabilitySlo / MultiAzTargets / MultiRegionTargets
	dataRecovery              map[string]any
	sharing                   bool
	tags                      map[string]string
	created, updated          time.Time
	events                    []rh2Event
}

func (sys *rh2System) out() map[string]any {
	out := map[string]any{
		"systemArn": sys.arn, "systemId": sys.id, "name": sys.name, "sharingEnabled": sys.sharing,
		"tags": aaccTagsOut(sys.tags), "createdAt": c9Epoch(sys.created), "updatedAt": c9Epoch(sys.updated),
	}
	rh2Put(out, "description", sys.desc)
	rh2Put(out, "kmsKeyId", sys.kmsKeyId)
	return out
}

func (j *rh2Journey) out() map[string]any {
	out := map[string]any{"userJourneyId": j.id, "name": j.name, "createdAt": c9Epoch(j.created), "updatedAt": c9Epoch(j.updated)}
	rh2Put(out, "description", j.desc)
	rh2Put(out, "policyArn", j.policyArn)
	return out
}

func (st *rh2Store) systemLocked(arn string) (*rh2System, *aaccErr) {
	if sys := st.systems[arn]; sys != nil {
		return sys, nil
	}
	return nil, rh2NotFound("System", arn)
}

func (st *rh2Store) policyLocked(arn string) (*rh2Policy, *aaccErr) {
	if p := st.policies[arn]; p != nil {
		return p, nil
	}
	return nil, rh2NotFound("Policy", arn)
}

// servicesOfSystemLocked lists the services associated with a system, by name.
func (st *rh2Store) servicesOfSystemLocked(systemArn string) []*rh2Service {
	var out []*rh2Service
	for _, arn := range rh2SortedKeys(st.services) {
		svc := st.services[arn]
		for _, a := range svc.systems {
			if a.systemArn == systemArn {
				out = append(out, svc)
				break
			}
		}
	}
	return out
}

func (s *Server) rh2CreateSystem(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	if arn, ok := st.idempotent("CreateSystem", c.in); ok && st.systems[arn] != nil {
		return map[string]any{"system": st.systems[arn].out()}, nil
	}
	name := aaccStr(c.in, "name")
	for _, sys := range st.systems {
		if sys.name == name {
			return nil, aaccConflict("a system named %s already exists", name)
		}
	}
	if len(st.systems) >= rh2MaxSystems {
		return nil, aaccQuota("an account can have at most %d systems", rh2MaxSystems)
	}
	tags, err := rh2CreateTags(c.in)
	if err != nil {
		return nil, err
	}
	sharing, _ := rh2Bool(c.in, "sharingEnabled")
	now := time.Now().UTC()
	id := rh2NewID()
	sys := &rh2System{
		arn: rh2ArnPrefix + "system/" + id, id: id, name: name, desc: aaccStr(c.in, "description"),
		kmsKeyId: aaccStr(c.in, "kmsKeyId"), sharing: sharing, tags: tags, created: now, updated: now,
		journeys: map[string]*rh2Journey{},
	}
	sys.events = rh2AddEvent(nil, rh2Event{typ: "SYSTEM_CREATED", title: "System created", desc: "System " + name + " was created",
		meta: map[string]any{"systemCreated": map[string]any{}}})
	st.systems[sys.arn] = sys
	st.remember("CreateSystem", c.in, sys.arn)
	return map[string]any{"system": sys.out()}, nil
}

func (s *Server) rh2GetSystem(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	sys, err := st.systemLocked(aaccStr(c.in, "systemArn"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"system": sys.out()}, nil
}

func (s *Server) rh2UpdateSystem(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	sys, err := st.systemLocked(aaccStr(c.in, "systemArn"))
	if err != nil {
		return nil, err
	}
	if _, ok := c.in["description"]; ok {
		sys.desc = aaccStr(c.in, "description")
	}
	if b, ok := rh2Bool(c.in, "sharingEnabled"); ok {
		sys.sharing = b
	}
	sys.updated = time.Now().UTC()
	return map[string]any{"system": sys.out()}, nil
}

func (s *Server) rh2DeleteSystem(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	arn := aaccStr(c.in, "systemArn")
	if _, err := st.systemLocked(arn); err != nil {
		return nil, err
	}
	if svcs := st.servicesOfSystemLocked(arn); len(svcs) > 0 {
		return nil, aaccConflict("system %s still has %d associated services; disassociate them first", arn, len(svcs))
	}
	delete(st.systems, arn)
	return map[string]any{"systemArn": arn}, nil
}

func (s *Server) rh2ListSystems(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	items := []any{}
	// Stackyard has no organizational units, so an OU filter matches nothing.
	if aaccStr(c.in, "ouId") == "" {
		for _, arn := range rh2SortedKeys(st.systems) {
			sys := st.systems[arn]
			items = append(items, map[string]any{
				"systemId": sys.id, "name": sys.name, "systemArn": sys.arn, "userJourneysCount": len(sys.journeys),
				"servicesCount": len(st.servicesOfSystemLocked(arn)), "createdAt": c9Epoch(sys.created), "updatedAt": c9Epoch(sys.updated),
			})
		}
	}
	start, end, next, err := rh2Page(c.in, len(items))
	if err != nil {
		return nil, err
	}
	return map[string]any{"systemSummaries": rh2Slice(items, start, end), "nextToken": next}, nil
}

func (s *Server) rh2ListSystemEvents(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	sys, err := st.systemLocked(aaccStr(c.in, "systemArn"))
	if err != nil {
		return nil, err
	}
	return rh2ListEvents(c.in, sys.events, "systemArn", sys.arn)
}

// ---- user journeys ----

func (st *rh2Store) journeyLocked(in map[string]any) (*rh2System, *rh2Journey, *aaccErr) {
	sys, err := st.systemLocked(aaccStr(in, "systemArn"))
	if err != nil {
		return nil, nil, err
	}
	id := aaccStr(in, "userJourneyId")
	if j := sys.journeys[id]; j != nil {
		return sys, j, nil
	}
	return nil, nil, rh2NotFound("UserJourney", id)
}

func (st *rh2Store) checkPolicyRefLocked(in map[string]any) *aaccErr {
	if arn := aaccStr(in, "policyArn"); arn != "" {
		if _, err := st.policyLocked(arn); err != nil {
			return err
		}
	}
	return nil
}

func (st *rh2Store) journeyServiceRefsLocked(sys *rh2System, journeyID string) []any {
	refs := []any{}
	for _, svc := range st.servicesOfSystemLocked(sys.arn) {
		for _, a := range svc.systems {
			if a.systemArn == sys.arn && rh2Contains(a.journeys, journeyID) {
				refs = append(refs, map[string]any{"serviceId": svc.id, "serviceName": svc.name})
			}
		}
	}
	return refs
}

func rh2Contains(list []string, v string) bool {
	for _, item := range list {
		if item == v {
			return true
		}
	}
	return false
}

func (s *Server) rh2CreateUserJourney(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	sys, err := st.systemLocked(aaccStr(c.in, "systemArn"))
	if err != nil {
		return nil, err
	}
	if id, ok := st.idempotent("CreateUserJourney", c.in); ok && sys.journeys[id] != nil {
		return map[string]any{"userJourney": sys.journeys[id].out()}, nil
	}
	name := aaccStr(c.in, "name")
	for _, j := range sys.journeys {
		if j.name == name {
			return nil, aaccConflict("system %s already has a user journey named %s", sys.name, name)
		}
	}
	if len(sys.journeys) >= rh2MaxJourneys {
		return nil, aaccQuota("a system can have at most %d user journeys", rh2MaxJourneys)
	}
	if err := st.checkPolicyRefLocked(c.in); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	j := &rh2Journey{id: rh2NewID(), name: name, desc: aaccStr(c.in, "description"), policyArn: aaccStr(c.in, "policyArn"), created: now, updated: now}
	sys.journeys[j.id] = j
	sys.events = rh2AddEvent(sys.events, rh2Event{typ: "SYSTEM_USER_JOURNEY_CREATED", title: "User journey created",
		desc: "User journey " + name + " was created",
		meta: map[string]any{"systemUserJourneyCreated": map[string]any{"userJourneyName": name, "associatedServices": []any{}}}})
	if j.policyArn != "" {
		sys.events = rh2AddEvent(sys.events, st.systemPolicyEvent(true, j.policyArn))
	}
	st.remember("CreateUserJourney", c.in, j.id)
	return map[string]any{"userJourney": j.out()}, nil
}

func (st *rh2Store) systemPolicyEvent(associated bool, policyArn string) rh2Event {
	name := ""
	if p := st.policies[policyArn]; p != nil {
		name = p.name
	}
	meta := map[string]any{"policyName": name, "policyArn": policyArn}
	if associated {
		return rh2Event{typ: "SYSTEM_POLICY_ASSOCIATED", title: "Policy associated", desc: "Policy " + name + " was associated",
			meta: map[string]any{"systemPolicyAssociated": meta}}
	}
	return rh2Event{typ: "SYSTEM_POLICY_DISASSOCIATED", title: "Policy disassociated", desc: "Policy " + name + " was disassociated",
		meta: map[string]any{"systemPolicyDisassociated": meta}}
}

func (s *Server) rh2GetUserJourney(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	_, j, err := st.journeyLocked(c.in)
	if err != nil {
		return nil, err
	}
	return map[string]any{"userJourney": j.out()}, nil
}

func (s *Server) rh2UpdateUserJourney(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	sys, j, err := st.journeyLocked(c.in)
	if err != nil {
		return nil, err
	}
	if err := st.checkPolicyRefLocked(c.in); err != nil {
		return nil, err
	}
	if name := aaccStr(c.in, "name"); name != "" && name != j.name {
		for _, other := range sys.journeys {
			if other.name == name {
				return nil, aaccConflict("system %s already has a user journey named %s", sys.name, name)
			}
		}
		j.name = name
	}
	if _, ok := c.in["description"]; ok {
		old := j.desc
		j.desc = aaccStr(c.in, "description")
		sys.events = rh2AddEvent(sys.events, rh2Event{typ: "SYSTEM_USER_JOURNEY_UPDATED", title: "User journey updated",
			desc: "User journey " + j.name + " was updated",
			meta: map[string]any{"systemUserJourneyUpdated": map[string]any{"userJourneyName": j.name,
				"changes": map[string]any{"journeyDescription": map[string]any{"oldValue": old, "newValue": j.desc}}}}})
	}
	if p := aaccStr(c.in, "policyArn"); p != "" && p != j.policyArn {
		if j.policyArn != "" {
			sys.events = rh2AddEvent(sys.events, st.systemPolicyEvent(false, j.policyArn))
		}
		j.policyArn = p
		sys.events = rh2AddEvent(sys.events, st.systemPolicyEvent(true, p))
	}
	j.updated = time.Now().UTC()
	return map[string]any{"userJourney": j.out()}, nil
}

func (s *Server) rh2DeleteUserJourney(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	sys, j, err := st.journeyLocked(c.in)
	if err != nil {
		return nil, err
	}
	refs := st.journeyServiceRefsLocked(sys, j.id)
	// Services stay associated with the system, without this journey.
	for _, svc := range st.servicesOfSystemLocked(sys.arn) {
		assoc := make([]rh2Assoc, 0, len(svc.systems))
		for _, a := range svc.systems {
			if a.systemArn == sys.arn {
				kept := make([]string, 0, len(a.journeys))
				for _, id := range a.journeys {
					if id != j.id {
						kept = append(kept, id)
					}
				}
				a.journeys = kept
			}
			assoc = append(assoc, a)
		}
		svc.systems = assoc
	}
	delete(sys.journeys, j.id)
	sys.events = rh2AddEvent(sys.events, rh2Event{typ: "SYSTEM_USER_JOURNEY_DELETED", title: "User journey deleted",
		desc: "User journey " + j.name + " was deleted",
		meta: map[string]any{"systemUserJourneyDeleted": map[string]any{"userJourneyName": j.name, "associatedServicesAtDeletion": refs}}})
	return map[string]any{"userJourneyId": j.id}, nil
}

func (s *Server) rh2ListUserJourneys(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	sys, err := st.systemLocked(aaccStr(c.in, "systemArn"))
	if err != nil {
		return nil, err
	}
	items := []any{}
	for _, id := range rh2SortedKeys(sys.journeys) {
		j := sys.journeys[id]
		items = append(items, map[string]any{"userJourneyId": j.id, "name": j.name, "createdAt": c9Epoch(j.created), "updatedAt": c9Epoch(j.updated)})
	}
	start, end, next, perr := rh2Page(c.in, len(items))
	if perr != nil {
		return nil, perr
	}
	return map[string]any{"userJourneySummaries": rh2Slice(items, start, end), "nextToken": next}, nil
}

// ---- policies ----

func (st *rh2Store) policyServiceCountLocked(arn string) int {
	n := 0
	for _, svc := range st.services {
		if svc.policyArn == arn {
			n++
		}
	}
	return n
}

func (st *rh2Store) policyOutLocked(p *rh2Policy, summary bool) map[string]any {
	out := map[string]any{
		"policyArn": p.arn, "name": p.name, "sharingEnabled": p.sharing, "associatedServiceCount": st.policyServiceCountLocked(p.arn),
		"createdAt": c9Epoch(p.created), "updatedAt": c9Epoch(p.updated),
	}
	rh2Put(out, "availabilitySlo", p.slo)
	rh2Put(out, "multiAz", p.multiAz)
	rh2Put(out, "multiRegion", p.multiRegion)
	rh2Put(out, "dataRecovery", p.dataRecovery)
	if !summary {
		rh2Put(out, "description", p.desc)
		rh2Put(out, "kmsKeyId", p.kmsKeyId)
		out["tags"] = aaccTagsOut(p.tags)
	}
	return out
}

func rh2PolicyTargets(p *rh2Policy, in map[string]any) {
	if v := rh2CloneMap(in, "availabilitySlo"); v != nil {
		p.slo = v
	}
	if v := rh2CloneMap(in, "multiAz"); v != nil {
		p.multiAz = v
	}
	if v := rh2CloneMap(in, "multiRegion"); v != nil {
		p.multiRegion = v
	}
	if v := rh2CloneMap(in, "dataRecovery"); v != nil {
		p.dataRecovery = v
	}
}

// addPolicyLocked stores a new policy after the name and quota checks.
func (st *rh2Store) addPolicyLocked(p *rh2Policy) *aaccErr {
	for _, other := range st.policies {
		if other.name == p.name {
			return aaccConflict("a policy named %s already exists", p.name)
		}
	}
	if len(st.policies) >= rh2MaxPolicies {
		return aaccQuota("an account can have at most %d policies", rh2MaxPolicies)
	}
	now := time.Now().UTC()
	p.arn, p.created, p.updated = rh2ArnPrefix+"policy/"+rh2NewID(), now, now
	st.policies[p.arn] = p
	return nil
}

func (s *Server) rh2CreatePolicy(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	if arn, ok := st.idempotent("CreatePolicy", c.in); ok && st.policies[arn] != nil {
		return map[string]any{"policy": st.policyOutLocked(st.policies[arn], false)}, nil
	}
	tags, err := rh2CreateTags(c.in)
	if err != nil {
		return nil, err
	}
	sharing, _ := rh2Bool(c.in, "sharingEnabled")
	p := &rh2Policy{name: aaccStr(c.in, "name"), desc: aaccStr(c.in, "description"), kmsKeyId: aaccStr(c.in, "kmsKeyId"), sharing: sharing, tags: tags}
	rh2PolicyTargets(p, c.in)
	if err := st.addPolicyLocked(p); err != nil {
		return nil, err
	}
	st.remember("CreatePolicy", c.in, p.arn)
	return map[string]any{"policy": st.policyOutLocked(p, false)}, nil
}

func (s *Server) rh2GetPolicy(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	p, err := st.policyLocked(aaccStr(c.in, "policyArn"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"policy": st.policyOutLocked(p, false)}, nil
}

func (s *Server) rh2UpdatePolicy(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	p, err := st.policyLocked(aaccStr(c.in, "policyArn"))
	if err != nil {
		return nil, err
	}
	if _, ok := c.in["description"]; ok {
		p.desc = aaccStr(c.in, "description")
	}
	rh2PolicyTargets(p, c.in)
	if b, ok := rh2Bool(c.in, "sharingEnabled"); ok {
		if p.sharing && !b {
			p.events = rh2AddEvent(p.events, rh2Event{typ: "POLICY_SHARING_REVOKED", title: "Policy sharing revoked",
				desc: "Sharing was turned off for policy " + p.name,
				meta: map[string]any{"policySharingRevoked": map[string]any{"affectedServiceCount": st.policyServiceCountLocked(p.arn)}}})
		}
		p.sharing = b
	}
	p.updated = time.Now().UTC()
	return map[string]any{"policy": st.policyOutLocked(p, false)}, nil
}

// DeletePolicy detaches the policy from every service and user journey that
// uses it; the services record the disassociation.
func (s *Server) rh2DeletePolicy(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	arn := aaccStr(c.in, "policyArn")
	p, err := st.policyLocked(arn)
	if err != nil {
		return nil, err
	}
	affected := 0
	for _, svcArn := range rh2SortedKeys(st.services) {
		svc := st.services[svcArn]
		if svc.policyArn == arn {
			svc.events = rh2AddEvent(svc.events, st.servicePolicyEvent(false, arn, "POLICY_DELETED"))
			svc.policyArn = ""
			affected++
		}
	}
	for _, sys := range st.systems {
		for _, j := range sys.journeys {
			if j.policyArn == arn {
				sys.events = rh2AddEvent(sys.events, st.systemPolicyEvent(false, arn))
				j.policyArn = ""
			}
		}
	}
	p.events = rh2AddEvent(p.events, rh2Event{typ: "POLICY_DELETED", title: "Policy deleted", desc: "Policy " + p.name + " was deleted",
		meta: map[string]any{"policyDeleted": map[string]any{"affectedServiceCount": affected}}})
	delete(st.policies, arn)
	return map[string]any{"policyArn": arn}, nil
}

func (s *Server) rh2ListPolicies(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	items := []any{}
	if acct := aaccStr(c.in, "accountId"); acct == "" || acct == aaccAccount {
		for _, arn := range rh2SortedKeys(st.policies) {
			items = append(items, st.policyOutLocked(st.policies[arn], true))
		}
	}
	start, end, next, err := rh2Page(c.in, len(items))
	if err != nil {
		return nil, err
	}
	return map[string]any{"policySummaries": rh2Slice(items, start, end), "nextToken": next}, nil
}

func (s *Server) rh2ListPolicyEvents(c *aaccCall) (map[string]any, *aaccErr) {
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	p, err := st.policyLocked(aaccStr(c.in, "policyArn"))
	if err != nil {
		return nil, err
	}
	return rh2ListEvents(c.in, p.events, "policyArn", p.arn)
}

// ImportPolicy copies a Resilience Hub (v1) resiliency policy: its name,
// description and AZ / Region RTO and RPO targets (seconds become minutes),
// plus the availability SLO and DR approaches given here.
func (s *Server) rh2ImportPolicy(c *aaccCall) (map[string]any, *aaccErr) {
	v1Arn := aaccStr(c.in, "v1PolicyArn")
	name, desc, az, region, ok := s.rh2ReadV1Policy(v1Arn)
	if !ok {
		return nil, rh2NotFound("ResiliencyPolicy", v1Arn)
	}
	st := s.resilienceHubV2
	st.mu.Lock()
	defer st.mu.Unlock()
	if arn, ok := st.idempotent("ImportPolicy", c.in); ok && st.policies[arn] != nil {
		return map[string]any{"policy": st.policyOutLocked(st.policies[arn], false)}, nil
	}
	tags, err := rh2CreateTags(c.in)
	if err != nil {
		return nil, err
	}
	p := &rh2Policy{name: name, desc: desc, kmsKeyId: aaccStr(c.in, "kmsKeyId"), tags: tags, slo: rh2CloneMap(c.in, "availabilitySlo")}
	if az != nil {
		if a := aaccStr(c.in, "multiAzDisasterRecoveryApproach"); a != "" {
			az["disasterRecoveryApproach"] = a
		}
		p.multiAz = az
	}
	if region != nil {
		if a := aaccStr(c.in, "multiRegionDisasterRecoveryApproach"); a != "" {
			region["disasterRecoveryApproach"] = a
		}
		p.multiRegion = region
	}
	if err := st.addPolicyLocked(p); err != nil {
		return nil, err
	}
	st.remember("ImportPolicy", c.in, p.arn)
	return map[string]any{"policy": st.policyOutLocked(p, false)}, nil
}

// rh2ReadV1Policy reads a policy from the Resilience Hub (v1) store, under
// that store's lock only.
func (s *Server) rh2ReadV1Policy(arn string) (name, desc string, az, region map[string]any, ok bool) {
	v1 := s.resiliencehub
	if v1 == nil {
		return "", "", nil, nil, false
	}
	v1.mu.Lock()
	defer v1.mu.Unlock()
	if rhString(v1.policy["policyArn"], "") != arn {
		return "", "", nil, nil, false
	}
	name = rh2EntityName(rhString(v1.policy["policyName"], "imported-policy"))
	desc = rh2ClipTo(rhString(v1.policy["policyDescription"], ""), 615)
	targets, _ := v1.policy["policy"].(map[string]any)
	return name, desc, rh2V1Targets(targets["AZ"]), rh2V1Targets(targets["Region"]), true
}

// rh2V1Targets converts a v1 FailurePolicy ({rtoInSecs, rpoInSecs}) to v2
// minutes; nil when absent.
func rh2V1Targets(v any) map[string]any {
	fp, _ := v.(map[string]any)
	if fp == nil {
		return nil
	}
	out := map[string]any{}
	for v1Key, v2Key := range map[string]string{"rtoInSecs": "rtoInMinutes", "rpoInSecs": "rpoInMinutes"} {
		if secs, ok := rh2Number(fp[v1Key]); ok && secs >= 0 && secs < 1e9 {
			out[v2Key] = float64(int64(secs) / 60)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// rh2Number reads a number the v1 store decoded (json.Number or float64).
func rh2Number(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, true
	case interface{ Float64() (float64, error) }:
		f, err := t.Float64()
		return f, err == nil
	}
	return 0, false
}

// rh2EntityName fits a v1 name to the v2 EntityName pattern.
func rh2EntityName(v string) string {
	var b strings.Builder
	for _, r := range v {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
		if b.Len() >= 60 {
			break
		}
	}
	out := strings.TrimLeft(b.String(), "_-")
	if len(out) > 60 {
		out = out[:60]
	}
	for len(out) < 2 {
		out += "0"
	}
	return out
}

func rh2ClipTo(v string, n int) string {
	if len(v) > n {
		return v[:n]
	}
	return v
}
