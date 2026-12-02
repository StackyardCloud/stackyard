package server

import (
	"net/http"
	"strings"
	"time"
)

// Partner Central Channel handshakes and channel contracts.
//
// Handshakes: PROGRAM_MANAGEMENT_ACCOUNT ones are sent by
// CreateProgramManagementAccount; START_SERVICE_PERIOD and
// REVOKE_SERVICE_PERIOD ones are sent for a relationship to its associated
// account. Only the receiver accepts or rejects, only the sender cancels, and
// PENDING ones expire after pcchanHandshakeTTL. Accepting starts the PMA, or
// starts (or ends) the relationship's service period.
//
// Contracts (MANAGED_SERVICES_ATTESTATION) cover a MANAGED_SERVICES_END_CUSTOMER
// relationship: PENDING until the end customer countersigns (pcchanContractDelay),
// then ACCEPTED until endDate, then EXPIRED; CANCELED when canceled.

type pcchanHandshake struct {
	id, arn, catalog, typ, resourceID, sender, receiver, status string
	note, periodType, noticeDays, program                       string
	start, end, created, updated                                time.Time
}

type pcchanContract struct {
	id, arn, catalog, typ, status, cancelReason, relID, pmaID string
	details                                                   map[string]any
	end, created, updated, responded, acceptAt                time.Time
}

func (s *Server) pcchanCreateHandshake(req pcbenRequest) (map[string]any, *pcbenErr) {
	in := req.in
	catalog, err := pcchanCatalog(in)
	if err != nil {
		return nil, err
	}
	tags, err := pcchanTags(in)
	if err != nil {
		return nil, err
	}
	typ := pcbenStr(in, "handshakeType")
	payloadKey := map[string]string{"START_SERVICE_PERIOD": "startServicePeriodPayload", "REVOKE_SERVICE_PERIOD": "revokeServicePeriodPayload"}[typ]
	if payloadKey == "" {
		return nil, pcbenInvalid("PROGRAM_MANAGEMENT_ACCOUNT handshakes are sent by CreateProgramManagementAccount")
	}
	payload := pcbenMap(pcbenMap(in, "payload"), payloadKey)
	if payload == nil {
		return nil, pcbenInvalid("payload.%s is required for %s handshakes", payloadKey, typ)
	}
	h := &pcchanHandshake{catalog: catalog, typ: typ, sender: pcbenAccount, status: "PENDING", note: pcbenStr(payload, "note"),
		created: req.now, updated: req.now}
	if typ == "START_SERVICE_PERIOD" {
		h.periodType, h.noticeDays = pcbenStr(payload, "servicePeriodType"), pcbenStr(payload, "minimumNoticeDays")
		end, _, err := pcbenTime(payload, "endDate")
		if err != nil {
			return nil, err
		}
		h.end = end
		switch {
		case h.periodType == "MINIMUM_NOTICE_PERIOD" && h.noticeDays == "":
			return nil, pcbenInvalid("minimumNoticeDays is required for a MINIMUM_NOTICE_PERIOD service period")
		case h.periodType == "FIXED_COMMITMENT_PERIOD" && !end.After(req.now):
			return nil, pcbenInvalid("endDate must be in the future for a FIXED_COMMITMENT_PERIOD service period")
		}
	}
	st := s.partnerCentralChannel
	st.lock(req.now)
	defer st.mu.Unlock()
	key, prior := st.tokenLocked("handshake", catalog, in)
	if p := st.handshakes[prior]; p != nil {
		return map[string]any{"channelHandshakeDetail": map[string]any{"id": p.id, "arn": p.arn}}, nil
	}
	p, err := st.pmaLocked(catalog, pcbenStr(payload, "programManagementAccountIdentifier"))
	if err != nil {
		return nil, err
	}
	assoc := pcbenStr(in, "associatedResourceIdentifier")
	r := st.rels[pcbenIdentifier(assoc)]
	if r == nil || r.pmaID != p.id || (strings.HasPrefix(assoc, "arn:") && assoc != r.arn) {
		return nil, pcchanNotFound("Relationship", assoc)
	}
	active := !r.start.IsZero() && !r.start.After(req.now) && (r.end.IsZero() || r.end.After(req.now))
	if typ == "START_SERVICE_PERIOD" && active {
		return nil, pcchanBusiness("relationship %s already has an active service period", r.id)
	}
	if typ == "REVOKE_SERVICE_PERIOD" && !active {
		return nil, pcchanBusiness("relationship %s has no active service period to revoke", r.id)
	}
	for _, o := range st.handshakes {
		if o.resourceID == r.id && o.typ == typ && o.status == "PENDING" {
			return nil, pcchanConflictOn("ChannelHandshake", o.id, "handshake %s for relationship %s is already pending", o.id, r.id)
		}
	}
	if len(st.handshakes) >= pcchanMaxHandshakes {
		return nil, pcbenQuota("at most %d handshakes are allowed", pcchanMaxHandshakes)
	}
	h.id = pcbenID("ch-", 13)
	h.arn = pcchanArn(catalog, "channel-handshake/"+h.id)
	h.resourceID = r.id
	h.receiver = r.accountID
	if h.receiver == "" {
		h.receiver = pcbenAccount
	}
	if typ == "REVOKE_SERVICE_PERIOD" {
		h.start, h.end = r.start, r.end
	}
	st.handshakes[h.id] = h
	if key != "" {
		st.tokens[key] = h.id
	}
	if len(tags) > 0 {
		st.tags[h.arn] = tags
	}
	return map[string]any{"channelHandshakeDetail": map[string]any{"id": h.id, "arn": h.arn}}, nil
}

// pcchanRespond moves a PENDING handshake to status on behalf of who
// ("receiver" or "sender") and applies its effect.
func (s *Server) pcchanRespond(req pcbenRequest, status, who string) (map[string]any, *pcbenErr) {
	catalog, err := pcchanCatalog(req.in)
	if err != nil {
		return nil, err
	}
	identifier := pcbenStr(req.in, "identifier")
	st := s.partnerCentralChannel
	st.lock(req.now)
	defer st.mu.Unlock()
	h := st.handshakes[pcbenIdentifier(identifier)]
	if h == nil || h.catalog != catalog || (strings.HasPrefix(identifier, "arn:") && identifier != h.arn) {
		return nil, pcchanNotFound("ChannelHandshake", identifier)
	}
	party := h.receiver
	if who == "sender" {
		party = h.sender
	}
	if party != pcbenAccount {
		return nil, pcbenErrorf(http.StatusForbidden, "AccessDeniedException", "only the handshake %s can %s it", who, strings.ToLower(status[:len(status)-2]))
	}
	if h.status != "PENDING" {
		return nil, pcchanBusiness("handshake %s is %s, not PENDING", h.id, h.status)
	}
	h.status, h.updated = status, req.now
	switch {
	case h.typ == "PROGRAM_MANAGEMENT_ACCOUNT":
		if p := st.pmas[h.resourceID]; p != nil {
			if status == "ACCEPTED" {
				p.status, p.start = "ACTIVE", req.now
			} else {
				p.status = "INACTIVE"
			}
			p.updated = req.now
		}
	case status == "ACCEPTED" && h.typ == "START_SERVICE_PERIOD":
		if r := st.rels[h.resourceID]; r != nil {
			r.start, r.end, r.updated = req.now, h.end, req.now
			h.start = req.now
		}
	case status == "ACCEPTED" && h.typ == "REVOKE_SERVICE_PERIOD":
		if r := st.rels[h.resourceID]; r != nil {
			r.end, r.updated = req.now, req.now
		}
	}
	return map[string]any{"channelHandshakeDetail": map[string]any{"id": h.id, "arn": h.arn, "status": h.status}}, nil
}

func (s *Server) pcchanAcceptHandshake(req pcbenRequest) (map[string]any, *pcbenErr) {
	return s.pcchanRespond(req, "ACCEPTED", "receiver")
}

func (s *Server) pcchanRejectHandshake(req pcbenRequest) (map[string]any, *pcbenErr) {
	return s.pcchanRespond(req, "REJECTED", "receiver")
}

func (s *Server) pcchanCancelHandshake(req pcbenRequest) (map[string]any, *pcbenErr) {
	return s.pcchanRespond(req, "CANCELED", "sender")
}

func pcchanHandshakeOut(h *pcchanHandshake) map[string]any {
	var detail map[string]any
	switch h.typ {
	case "PROGRAM_MANAGEMENT_ACCOUNT":
		detail = map[string]any{"programManagementAccountHandshakeDetail": map[string]any{"program": h.program}}
	default:
		d := map[string]any{"startDate": pcbenEpochOrNil(h.start), "endDate": pcbenEpochOrNil(h.end)}
		for k, v := range map[string]string{"note": h.note, "servicePeriodType": h.periodType, "minimumNoticeDays": h.noticeDays} {
			if v != "" {
				d[k] = v
			}
		}
		key := "startServicePeriodHandshakeDetail"
		if h.typ == "REVOKE_SERVICE_PERIOD" {
			key = "revokeServicePeriodHandshakeDetail"
		}
		detail = map[string]any{key: d}
	}
	return map[string]any{"id": h.id, "arn": h.arn, "catalog": h.catalog, "handshakeType": h.typ,
		"ownerAccountId": pcbenAccount, "senderAccountId": h.sender, "senderDisplayName": "Stackyard Partner",
		"receiverAccountId": h.receiver, "associatedResourceId": h.resourceID, "detail": detail,
		"createdAt": pcbenEpoch(h.created), "updatedAt": pcbenEpoch(h.updated), "status": h.status}
}

func (s *Server) pcchanListHandshakes(req pcbenRequest) (map[string]any, *pcbenErr) {
	in := req.in
	catalog, err := pcchanCatalog(in)
	if err != nil {
		return nil, err
	}
	typ, participant := pcbenStr(in, "handshakeType"), pcbenStr(in, "participantType")
	var resources []string
	for _, r := range pcbenStrings(in, "associatedResourceIdentifiers") {
		resources = append(resources, pcbenIdentifier(r))
	}
	keys := map[string][2]string{
		"START_SERVICE_PERIOD":       {"startServicePeriodTypeFilters", "startServicePeriodTypeSort"},
		"REVOKE_SERVICE_PERIOD":      {"revokeServicePeriodTypeFilters", "revokeServicePeriodTypeSort"},
		"PROGRAM_MANAGEMENT_ACCOUNT": {"programManagementAccountTypeFilters", "programManagementAccountTypeSort"},
	}[typ]
	filters := pcbenMap(pcbenMap(in, "handshakeTypeFilters"), keys[0])
	st := s.partnerCentralChannel
	st.lock(req.now)
	defer st.mu.Unlock()
	var rows []pcchanRow
	for _, h := range st.handshakes {
		mine := h.sender
		if participant == "RECEIVER" {
			mine = h.receiver
		}
		if h.catalog != catalog || h.typ != typ || mine != pcbenAccount || !pcchanIn(in, "statuses", h.status) ||
			(len(resources) > 0 && !pcbenContains(resources, h.resourceID)) ||
			!pcchanIn(filters, "servicePeriodTypes", h.periodType) || !pcchanIn(filters, "programs", h.program) {
			continue
		}
		rows = append(rows, pcchanRow{h.id, h.updated, pcchanHandshakeOut(h)})
	}
	return pcchanPageOut(in, rows, pcbenMap(pcbenMap(in, "handshakeTypeSort"), keys[1]))
}

// ---- channel contracts ----

func (s *Server) pcchanCreateContract(req pcbenRequest) (map[string]any, *pcbenErr) {
	in := req.in
	catalog, err := pcchanCatalog(in)
	if err != nil {
		return nil, err
	}
	tags, err := pcchanTags(in)
	if err != nil {
		return nil, err
	}
	payload := pcbenMap(pcbenMap(in, "payload"), "managedServicesAttestationPayload")
	if payload == nil {
		return nil, pcbenInvalid("payload.managedServicesAttestationPayload is required for MANAGED_SERVICES_ATTESTATION contracts")
	}
	end, _, err := pcbenTime(payload, "endDate")
	if err != nil {
		return nil, err
	}
	if !end.After(req.now) {
		return nil, pcbenInvalid("endDate must be in the future")
	}
	if len(pcbenList(payload, "supportedServices")) == 0 {
		return nil, pcbenInvalid("supportedServices must name at least one service")
	}
	st := s.partnerCentralChannel
	st.lock(req.now)
	defer st.mu.Unlock()
	key, prior := st.tokenLocked("contract", catalog, in)
	if c := st.contracts[prior]; c != nil {
		return map[string]any{"channelContractDetail": map[string]any{"id": c.id, "arn": c.arn}}, nil
	}
	r, err := st.relLocked(catalog, pcbenStr(payload, "programManagementAccountIdentifier"), pcbenStr(payload, "relationshipIdentifier"))
	if err != nil {
		return nil, err
	}
	if r.assocType != "MANAGED_SERVICES_END_CUSTOMER" {
		return nil, pcchanBusiness("relationship %s is %s; attestations cover MANAGED_SERVICES_END_CUSTOMER relationships", r.id, r.assocType)
	}
	for _, c := range st.contracts {
		if c.relID == r.id && (c.status == "PENDING" || c.status == "ACCEPTED") {
			return nil, pcchanConflictOn("ChannelContract", c.id, "relationship %s already has %s channel contract %s", r.id, c.status, c.id)
		}
	}
	if len(st.contracts) >= pcchanMaxContracts {
		return nil, pcbenQuota("at most %d channel contracts are allowed", pcchanMaxContracts)
	}
	id := pcbenID("cc-", 13)
	details, _ := pcbenCopyJSON(payload).(map[string]any)
	details["relationshipIdentifier"], details["programManagementAccountIdentifier"], details["endDate"] = r.id, r.pmaID, pcbenEpoch(end)
	c := &pcchanContract{id: id, arn: pcchanArn(catalog, "channel-contract/"+id), catalog: catalog, typ: pcbenStr(in, "contractType"),
		status: "PENDING", relID: r.id, pmaID: r.pmaID, details: details, end: end, created: req.now, updated: req.now,
		acceptAt: req.now.Add(pcchanContractDelay)}
	st.contracts[id] = c
	if key != "" {
		st.tokens[key] = id
	}
	if len(tags) > 0 {
		st.tags[c.arn] = tags
	}
	return map[string]any{"channelContractDetail": map[string]any{"id": id, "arn": c.arn}}, nil
}

func (st *pcchanStore) contractLocked(catalog, identifier string) (*pcchanContract, *pcbenErr) {
	c := st.contracts[pcbenIdentifier(identifier)]
	if c == nil || c.catalog != catalog || (strings.HasPrefix(identifier, "arn:") && identifier != c.arn) {
		return nil, pcchanNotFound("ChannelContract", identifier)
	}
	return c, nil
}

func pcchanContractOut(c *pcchanContract) map[string]any {
	out := map[string]any{"id": c.id, "arn": c.arn, "catalog": c.catalog, "contractType": c.typ, "status": c.status,
		"createdAt": pcbenEpoch(c.created), "updatedAt": pcbenEpoch(c.updated), "respondedAt": pcbenEpochOrNil(c.responded),
		"details": map[string]any{"managedServicesAttestationDetails": pcbenCopyJSON(c.details)}}
	if c.cancelReason != "" {
		out["cancellationReason"] = c.cancelReason
	}
	return out
}

func (s *Server) pcchanGetContract(req pcbenRequest) (map[string]any, *pcbenErr) {
	catalog, err := pcchanCatalog(req.in)
	if err != nil {
		return nil, err
	}
	st := s.partnerCentralChannel
	st.lock(req.now)
	defer st.mu.Unlock()
	c, err := st.contractLocked(catalog, pcbenStr(req.in, "identifier"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"channelContractDetail": pcchanContractOut(c)}, nil
}

func (s *Server) pcchanCancelContract(req pcbenRequest) (map[string]any, *pcbenErr) {
	catalog, err := pcchanCatalog(req.in)
	if err != nil {
		return nil, err
	}
	st := s.partnerCentralChannel
	st.lock(req.now)
	defer st.mu.Unlock()
	c, err := st.contractLocked(catalog, pcbenStr(req.in, "identifier"))
	if err != nil {
		return nil, err
	}
	if c.status != "PENDING" && c.status != "ACCEPTED" {
		return nil, pcchanConflictOn("ChannelContract", c.id, "channel contract %s is %s", c.id, c.status)
	}
	c.status, c.updated, c.cancelReason = "CANCELED", req.now, pcbenStr(req.in, "reason")
	if r := st.rels[c.relID]; r != nil && r.contractID == c.id {
		r.contractID, r.updated = "", req.now
	}
	detail := map[string]any{"id": c.id, "arn": c.arn, "status": c.status}
	if c.cancelReason != "" {
		detail["cancellationReason"] = c.cancelReason
	}
	return map[string]any{"channelContractDetail": detail}, nil
}

func (s *Server) pcchanListContracts(req pcbenRequest) (map[string]any, *pcbenErr) {
	in := req.in
	catalog, err := pcchanCatalog(in)
	if err != nil {
		return nil, err
	}
	filters := pcbenMap(pcbenMap(in, "contractTypeFilters"), "managedServicesAttestationTypeFilters")
	var rels []string
	for _, r := range pcbenStrings(filters, "relationshipIdentifiers") {
		rels = append(rels, pcbenIdentifier(r))
	}
	st := s.partnerCentralChannel
	st.lock(req.now)
	defer st.mu.Unlock()
	var rows []pcchanRow
	for _, c := range st.contracts {
		if c.catalog != catalog || c.typ != pcbenStr(in, "contractType") || !pcchanIn(in, "statuses", c.status) ||
			(len(rels) > 0 && !pcbenContains(rels, c.relID)) || !pcchanIn(filters, "legalEntityNames", pcbenStr(c.details, "legalEntityName")) {
			continue
		}
		out := pcchanContractOut(c)
		delete(out, "cancellationReason")
		rows = append(rows, pcchanRow{c.id, c.updated, out})
	}
	return pcchanPageOut(in, rows, pcbenMap(pcbenMap(in, "contractTypeSort"), "managedServicesAttestationTypeSort"))
}
