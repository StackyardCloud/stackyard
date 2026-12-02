package server

import (
	"net/http"
	"time"
)

// Private pricing contracts and their contractual investments. The account
// holds two private pricing addenda; a contract must be associated with its
// contract document before investment outcomes can be attested against it.
// Attestations wait for review (PENDING_REVIEW); cancelling one moves it to
// PENDING_CANCELLATION and, shortly after, CANCELLED. Attested amounts are
// held against the investment summary's disbursement ceiling.

const billCancelAfter = time.Second

type billInvestment struct {
	id, outcome string
	cents       int64 // milestone value
	disbursed   time.Time
}

type billInvSummary struct {
	id, name, typ string
	max           int64
	investments   []billInvestment
}

type billContract struct {
	arn, docID, typ        string
	start, end, updated    time.Time
	payers, investAccounts []string
	entities, restrictions []string
	associated             bool
	summaries              []billInvSummary
}

type billAttestation struct {
	id, contract, summary, investment, token string
	cents                                    int64
	dists                                    []any // conformed investmentDistributions; never mutated
	attested, updated, disbursedAt           time.Time
	status, reason                           string
	cancelAt                                 time.Time
}

func billContractARN(id string) string { return "arn:aws:billing::" + billAccount + ":contract/" + id }

func billSeedContracts() map[string]*billContract {
	start, end := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2028, 12, 31, 0, 0, 0, 0, time.UTC)
	members := []string{billAccount, "210987654321"}
	summaries := func(prefix string) []billInvSummary {
		return []billInvSummary{
			{id: prefix + "-migration", name: "Migration acceleration", typ: "MILESTONE_BASED", max: 50_000_00, investments: []billInvestment{
				{id: prefix + "-m1", cents: 20_000_00, disbursed: start.AddDate(0, 3, 0)},
				{id: prefix + "-m2", cents: 30_000_00, disbursed: start.AddDate(1, 0, 0)},
			}},
			{id: prefix + "-modernize", name: "Modernization outcomes", typ: "OUTCOME_BASED", max: 120_000_00, investments: []billInvestment{
				{id: prefix + "-o1", outcome: "Workloads migrated to managed databases"},
			}},
		}
	}
	out := map[string]*billContract{}
	for _, c := range []*billContract{
		{arn: billContractARN("ppa-0001"), docID: "ppa-0001-doc", typ: "Cross-Service", start: start, end: end, updated: start,
			payers: []string{billAccount}, investAccounts: members, entities: []string{"Stackyard Example Corp"}, summaries: summaries("ppa1")},
		{arn: billContractARN("ppa-0002"), docID: "ppa-0002-doc", typ: "Service-Specific", start: start, end: end, updated: start,
			payers: []string{billAccount}, investAccounts: members, entities: []string{"Stackyard Example Corp"},
			restrictions: []string{"ATTESTATION_SELF_SERVICE_BLOCKED"}, summaries: summaries("ppa2")},
	} {
		out[c.arn] = c
	}
	return out
}

// contract returns the contract at arn; callers hold st.mu.
func (st *billStore) contract(arn string) (*billContract, *c9Err) {
	c := st.contracts[arn]
	if c == nil {
		return nil, billNotFound("Contract %s doesn't exist.", arn)
	}
	return c, nil
}

func (c *billContract) summary(id string) (*billInvSummary, *c9Err) {
	for i := range c.summaries {
		if c.summaries[i].id == id {
			return &c.summaries[i], nil
		}
	}
	return nil, billNotFound("Investment summary %s doesn't exist in contract %s.", id, c.arn)
}

func billTerm(start, end time.Time) map[string]any {
	return map[string]any{"startDateInclusive": c9Epoch(start), "endDateInclusive": c9Epoch(end)}
}

func (s *Server) billAssociateContract(req c9Request) (map[string]any, *c9Err) {
	return s.billAssociate(c9Str(req.in, "contractArn"), c9Str(req.in, "contractDocumentId"), true)
}

func (s *Server) billDisassociateContract(req c9Request) (map[string]any, *c9Err) {
	return s.billAssociate(c9Str(req.in, "contractArn"), "", false)
}

// billAssociate links or unlinks a contract and its document. Associating
// an associated contract with its own document again is a no-op.
func (s *Server) billAssociate(arn, doc string, associate bool) (map[string]any, *c9Err) {
	st := s.billing
	st.mu.Lock()
	defer st.mu.Unlock()
	c, err := st.contract(arn)
	if err != nil {
		return nil, err
	}
	if associate && doc != c.docID {
		return nil, billInvalid("Document %s isn't contract %s's document.", doc, arn)
	}
	if !associate && !c.associated {
		return nil, billInvalid("Contract %s isn't associated.", arn)
	}
	if c.associated != associate {
		c.associated, c.updated = associate, time.Now().UTC()
	}
	return map[string]any{}, nil
}

func (s *Server) billGetContract(req c9Request) (map[string]any, *c9Err) {
	st := s.billing
	st.mu.Lock()
	defer st.mu.Unlock()
	c, err := st.contract(c9Str(req.in, "contractArn"))
	if err != nil {
		return nil, err
	}
	entities := make([]any, 0, len(c.entities))
	for _, e := range c.entities {
		entities = append(entities, map[string]any{"legalEntityName": e})
	}
	return map[string]any{"contract": map[string]any{"privatePricingAddendum": map[string]any{
		"contractArn": c.arn, "contractTerm": billTerm(c.start, c.end), "eligiblePayerAccounts": c9AnyStrings(c.payers),
		"investmentAccounts": c9AnyStrings(c.investAccounts), "legalEntities": entities, "contractRestrictions": c9AnyStrings(c.restrictions),
	}}}, nil
}

func (s *Server) billListContracts(req c9Request) (map[string]any, *c9Err) {
	st := s.billing
	st.mu.Lock()
	defer st.mu.Unlock()
	items := []any{}
	for _, arn := range billSortedKeys(st.contracts) {
		c := st.contracts[arn]
		status := "NOT_ASSOCIATED"
		if c.associated {
			status = "ASSOCIATED"
		}
		items = append(items, map[string]any{
			"contractArn": c.arn, "contractTerm": billTerm(c.start, c.end), "contractType": c.typ,
			"associationStatus": status, "lastUpdatedAt": c9Epoch(c.updated),
		})
	}
	start, end, next, err := billPage(req.in, len(items), 100)
	if err != nil {
		return nil, err
	}
	return map[string]any{"items": items[start:end], "nextToken": next}, nil
}

func (s *Server) billListInvestmentSummaries(req c9Request) (map[string]any, *c9Err) {
	st := s.billing
	st.mu.Lock()
	defer st.mu.Unlock()
	c, err := st.contract(c9Str(req.in, "contractArn"))
	if err != nil {
		return nil, err
	}
	items := []any{}
	for _, sum := range c.summaries {
		items = append(items, map[string]any{
			"investmentSummaryId": sum.id, "investmentName": sum.name, "investmentType": sum.typ,
			"maxAllowedInvestmentDisbursementValue": billAmount(sum.max),
		})
	}
	start, end, next, perr := billPage(req.in, len(items), 100)
	if perr != nil {
		return nil, perr
	}
	return map[string]any{"items": items[start:end], "nextToken": next}, nil
}

func (s *Server) billListInvestments(req c9Request) (map[string]any, *c9Err) {
	st := s.billing
	st.mu.Lock()
	defer st.mu.Unlock()
	c, err := st.contract(c9Str(req.in, "contractArn"))
	if err != nil {
		return nil, err
	}
	sum, err := c.summary(c9Str(req.in, "investmentSummaryId"))
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	items := []any{}
	for _, inv := range sum.investments {
		if sum.typ == "MILESTONE_BASED" {
			items = append(items, map[string]any{"milestoneBasedInvestment": map[string]any{
				"investmentId": inv.id, "investmentValue": billAmount(inv.cents), "investmentDisbursedAt": c9Epoch(inv.disbursed),
			}})
			continue
		}
		var disbursed int64
		for _, a := range st.attests {
			if a.investment == inv.id && a.contract == c.arn && a.statusAt(now) == "DISBURSED" {
				disbursed += a.cents
			}
		}
		items = append(items, map[string]any{"outcomeBasedInvestment": map[string]any{
			"investmentId": inv.id, "outcomeDescription": inv.outcome, "attestationWindow": billTerm(c.start, c.end),
			"investmentMultipliers":  []any{map[string]any{"value": "10", "investmentAttestationInputUnit": "Workloads", "multiplierType": "PERCENTAGE"}},
			"investmentRestrictions": []any{map[string]any{"amount": billAmount(sum.max)}},
			"disbursedValue":         billAmount(disbursed),
		}})
	}
	start, end, next, perr := billPage(req.in, len(items), 100)
	if perr != nil {
		return nil, perr
	}
	return map[string]any{"items": items[start:end], "nextToken": next}, nil
}

func (a *billAttestation) statusAt(now time.Time) string {
	if a.status == "PENDING_CANCELLATION" && !now.Before(a.cancelAt) {
		return "CANCELLED"
	}
	return a.status
}

// attested sums the amounts held against a summary; callers hold st.mu.
func (st *billStore) attested(contract, summary string, now time.Time) int64 {
	var n int64
	for _, a := range st.attests {
		if a.contract == contract && a.summary == summary && a.statusAt(now) != "CANCELLED" && a.status != "REJECTED" {
			n += a.cents
		}
	}
	return n
}

// billAttestedValue reads the attestation amount and distributions.
func billAttestedValue(in map[string]any) (int64, []any, *c9Err) {
	details := c9Map(in, "attestationDetails")
	value := c9Map(details, "attestationValue")
	amount := c9Map(value, "attestationAmount")
	if amount == nil && len(c9List(value, "attestationQuantities")) == 0 {
		return 0, nil, billInvalid("attestationValue needs an attestationAmount or attestationQuantities.")
	}
	var cents int64
	if amount != nil {
		var ok bool
		if c9Str(amount, "currencyCode") != "USD" {
			return 0, nil, billInvalid("Attestations are made in USD.")
		}
		if cents, ok = billParseMoney(c9Str(amount, "currencyAmount")); !ok {
			return 0, nil, billInvalid("attestationAmount must be an amount in whole cents.")
		}
	}
	dists := c9List(details, "investmentDistributions")
	if len(dists) > 0 {
		var sum int64
		for _, d := range dists {
			dm, _ := d.(map[string]any)
			c, ok := billParseMoney(c9Str(c9Map(dm, "investmentAmount"), "currencyAmount"))
			if !ok {
				return 0, nil, billInvalid("investmentAmount must be an amount in whole cents.")
			}
			sum += c
		}
		if amount != nil && sum != cents {
			return 0, nil, billInvalid("Investment distributions add up to %s, not the attested %s.", billMoney(sum), billMoney(cents))
		}
	}
	copied, _ := deepCopyAny(dists).([]any)
	return cents, copied, nil
}

func (s *Server) billCreateAttestation(req c9Request) (map[string]any, *c9Err) {
	in := req.in
	cents, dists, err := billAttestedValue(in)
	if err != nil {
		return nil, err
	}
	disbursedAt, _, err := c9Time(in, "investmentDisbursedAt")
	if err != nil {
		return nil, err
	}
	token := c9Str(in, "clientToken")
	st := s.billing
	st.mu.Lock()
	defer st.mu.Unlock()
	if prev, ok := st.tokens["CreateAttestation#"+token]; ok && token != "" {
		return prev, nil
	}
	c, err := st.contract(c9Str(in, "contractArn"))
	if err != nil {
		return nil, err
	}
	for _, r := range c.restrictions {
		if r == "ATTESTATION_SELF_SERVICE_BLOCKED" {
			return nil, c9Errorf(http.StatusForbidden, "AccessDeniedException", "Attestations for contract %s are made through your AWS account team.", c.arn)
		}
	}
	if c9Str(in, "contractDocumentId") != c.docID {
		return nil, billInvalid("Document %s isn't contract %s's document.", c9Str(in, "contractDocumentId"), c.arn)
	}
	if !c.associated {
		return nil, billConflict("Contract %s must be associated before attesting.", c.arn)
	}
	sum, err := c.summary(c9Str(in, "investmentSummaryId"))
	if err != nil {
		return nil, err
	}
	invID := c9Str(in, "investmentId")
	found := false
	for _, inv := range sum.investments {
		found = found || inv.id == invID
	}
	if !found {
		return nil, billNotFound("Investment %s doesn't exist in summary %s.", invID, sum.id)
	}
	allowed := invcSet(c.investAccounts)
	for _, d := range dists {
		dm, _ := d.(map[string]any)
		if a := c9Str(dm, "accountId"); !allowed[a] {
			return nil, billInvalid("Account %s isn't an investment account of contract %s.", a, c.arn)
		}
	}
	now := time.Now().UTC()
	if left := sum.max - st.attested(c.arn, sum.id, now); cents > left {
		return nil, billInvalid("Only %s of investment summary %s is left to attest.", billMoney(left), sum.id)
	}
	if len(st.attests) >= billMaxAttest {
		return nil, billQuota("The account already has %d attestations.", billMaxAttest)
	}
	a := &billAttestation{
		id: "att-" + billNewID(8), contract: c.arn, summary: sum.id, investment: invID, token: token, cents: cents, dists: dists,
		attested: now, updated: now, disbursedAt: disbursedAt, status: "PENDING_REVIEW",
	}
	st.attests[a.id] = a
	out := map[string]any{"attestationId": a.id}
	if token != "" {
		st.remember("CreateAttestation#"+token, out)
	}
	return out, nil
}

func (s *Server) billCancelAttestation(req c9Request) (map[string]any, *c9Err) {
	in := req.in
	st := s.billing
	st.mu.Lock()
	defer st.mu.Unlock()
	a := st.attests[c9Str(in, "attestationId")]
	if a == nil || a.contract != c9Str(in, "contractArn") {
		return nil, billNotFound("Attestation %s doesn't exist in contract %s.", c9Str(in, "attestationId"), c9Str(in, "contractArn"))
	}
	now := time.Now().UTC()
	if cur := a.statusAt(now); cur != "PENDING_REVIEW" && cur != "PENDING_C_LEVEL_APPROVAL" {
		return nil, billConflict("Attestation %s is %s and can't be cancelled.", a.id, cur)
	}
	a.status, a.reason, a.updated, a.cancelAt = "PENDING_CANCELLATION", c9Str(in, "reason"), now, now.Add(billCancelAfter)
	return map[string]any{}, nil
}

func (s *Server) billListAttestations(req c9Request) (map[string]any, *c9Err) {
	in := req.in
	st := s.billing
	st.mu.Lock()
	defer st.mu.Unlock()
	c, err := st.contract(c9Str(in, "contractArn"))
	if err != nil {
		return nil, err
	}
	want := c9Str(in, "investmentSummaryId")
	now := time.Now().UTC()
	items := []any{}
	for _, id := range billSortedKeys(st.attests) {
		a := st.attests[id]
		if a.contract != c.arn || (want != "" && a.summary != want) {
			continue
		}
		sum, serr := c.summary(a.summary)
		if serr != nil {
			continue
		}
		outcome := "Milestone " + a.investment
		for _, inv := range sum.investments {
			if inv.id == a.investment && inv.outcome != "" {
				outcome = inv.outcome
			}
		}
		status := a.statusAt(now)
		item := map[string]any{
			"attestationId": a.id, "investmentName": sum.name, "outcomeDescription": outcome, "investmentSummaryId": a.summary,
			"investmentId": a.investment, "attestedAt": c9Epoch(a.attested), "updatedAt": c9Epoch(a.updated),
			"attestationStatus": status, "attestedValue": billAmount(a.cents), "investmentDistributions": deepCopyAny(a.dists),
			"rejectionReasons": []any{}, "isCancellable": status == "PENDING_REVIEW" || status == "PENDING_C_LEVEL_APPROVAL",
		}
		if !a.disbursedAt.IsZero() {
			item["investmentDisbursedAt"] = c9Epoch(a.disbursedAt)
		}
		items = append(items, item)
	}
	start, end, next, perr := billPage(in, len(items), 100)
	if perr != nil {
		return nil, perr
	}
	return map[string]any{"items": items[start:end], "nextToken": next}, nil
}
