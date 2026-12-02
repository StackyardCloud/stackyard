package server

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Partner Central Account connections. This account sends invitations
// (ParticipantType SENDER), which stay PENDING until canceled or until they
// expire. An invitation addressed to this account itself (its account ID or
// its partner profile ID) is delivered back to it, so it arrives as a
// RECEIVER invitation that can be accepted or rejected; the connection
// preferences decide whether it may arrive at all. Accepting opens (or adds
// a type to) the connection with the other account; a connection type can
// then be canceled.

const (
	pcacctInvitationTTL      = 15 * 24 * time.Hour
	pcacctMaxOpenInvitations = 100
	pcacctMaxInvitations     = 1000
	pcacctMaxConnections     = 500
	pcacctDefaultPage        = 20
)

var pcacctAccountID = regexp.MustCompile(`^[0-9]{12}$`)

type pcacctInvitation struct {
	id, arn, catalog, connType, participant, other, status string
	message, inviterEmail, inviterName, connectionID       string
	created, updated, expires                              time.Time
}

type pcacctConnType struct {
	status, inviterEmail, inviterName string
	created, canceled                 time.Time
}

type pcacctConnection struct {
	id, arn, catalog, otherAccount string
	types                          map[string]*pcacctConnType
	updated                        time.Time
}

type pcacctPrefs struct {
	access   string
	excluded []string
	revision int64
	updated  time.Time
}

func pcacctConnArn(catalog, path string) string {
	// Connection ARNs carry no account (the model's pattern is region::catalog).
	return fmt.Sprintf("arn:aws:partnercentral:%s::catalog/%s/%s", pcbenRegion, catalog, path)
}

func (inv *pcacctInvitation) summary() map[string]any {
	out := map[string]any{"Catalog": inv.catalog, "Id": inv.id, "Arn": inv.arn, "ConnectionType": inv.connType,
		"CreatedAt": pcbenEpoch(inv.created), "UpdatedAt": pcbenEpoch(inv.updated), "ExpiresAt": pcbenEpoch(inv.expires),
		"OtherParticipantIdentifier": inv.other, "ParticipantType": inv.participant, "Status": inv.status}
	if inv.connectionID != "" {
		out["ConnectionId"] = inv.connectionID
	}
	return out
}

func (inv *pcacctInvitation) payload() map[string]any {
	out := inv.summary()
	out["InvitationMessage"], out["InviterEmail"], out["InviterName"] = inv.message, inv.inviterEmail, inv.inviterName
	return out
}

// participant is the connection's other party: this account's partner
// profile when it has one in the catalog, else the account by name.
func (st *pcacctStore) participantLocked(c *pcacctConnection, t *pcacctConnType) map[string]any {
	if p := st.partnerInCatalogLocked(c.catalog); p != nil && c.otherAccount == pcbenAccount {
		return map[string]any{"PartnerProfile": map[string]any{"Id": p.profileID, "Name": pcbenStr(p.profile, "DisplayName")}}
	}
	return map[string]any{"Account": map[string]any{"Name": t.inviterName}}
}

func (st *pcacctStore) connectionLocked(c *pcacctConnection, detail bool) map[string]any {
	types := map[string]any{}
	for name, t := range c.types {
		entry := map[string]any{"Status": t.status, "OtherParticipant": st.participantLocked(c, t)}
		if detail {
			entry["CreatedAt"], entry["InviterEmail"], entry["InviterName"] = pcbenEpoch(t.created), t.inviterEmail, t.inviterName
			if !t.canceled.IsZero() {
				entry["CanceledAt"], entry["CanceledBy"] = pcbenEpoch(t.canceled), pcbenAccount
			}
		}
		types[name] = entry
	}
	return map[string]any{"Catalog": c.catalog, "Id": c.id, "Arn": c.arn, "OtherParticipantAccountId": c.otherAccount,
		"UpdatedAt": pcbenEpoch(c.updated), "ConnectionTypes": types}
}

func (st *pcacctStore) prefsLocked(catalog string, now time.Time) *pcacctPrefs {
	p := st.prefs[catalog]
	if p == nil {
		p = &pcacctPrefs{access: "ALLOW_ALL", revision: 1, updated: now}
		st.prefs[catalog] = p
	}
	return p
}

func (st *pcacctStore) invitationLocked(catalog, id string) (*pcacctInvitation, *pcbenErr) {
	inv := st.invitations[id]
	if inv == nil || inv.catalog != catalog {
		return nil, pcacctNotFound("CONNECTION_INVITATION_NOT_FOUND", "connection invitation %s was not found", id)
	}
	return inv, nil
}

func (st *pcacctStore) connectionWithLocked(catalog, account string) *pcacctConnection {
	for _, c := range st.connections {
		if c.catalog == catalog && c.otherAccount == account {
			return c
		}
	}
	return nil
}

func (s *Server) pcacctCreateInvitation(req pcbenRequest) (map[string]any, *pcbenErr) {
	catalog, err := pcacctCatalog(req.in)
	if err != nil {
		return nil, err
	}
	st := s.partnerCentralAccount
	st.lock(req.now)
	defer st.mu.Unlock()
	token := pcbenStr(req.in, "ClientToken")
	if id, hit, mismatch := st.tokens.lookup("CreateConnectionInvitation", token, req.in); mismatch {
		return nil, pcacctTokenConflict()
	} else if inv := st.invitations[id]; hit && inv != nil {
		return inv.payload(), nil
	}
	receiver, connType := pcbenStr(req.in, "ReceiverIdentifier"), pcbenStr(req.in, "ConnectionType")
	participant, other := "SENDER", receiver
	if own := st.partnerInCatalogLocked(catalog); receiver == pcbenAccount || (own != nil && receiver == own.profileID) {
		participant, other = "RECEIVER", pcbenAccount
		prefs := st.prefsLocked(catalog, req.now)
		if prefs.access == "DENY_ALL" || (prefs.access == "ALLOW_BY_DEFAULT_DENY_SOME" && pcbenContains(prefs.excluded, pcbenAccount)) {
			return nil, pcacctConflict("INCOMPATIBLE_CONNECTION_INVITATION_RECEIVER", "the receiver's connection preferences don't accept this invitation")
		}
	} else if !pcacctAccountID.MatchString(receiver) && !strings.HasPrefix(receiver, "pprofile-") {
		return nil, pcbenInvalid("ReceiverIdentifier must be an AWS account ID or a partner profile ID")
	}
	open := 0
	for _, inv := range st.invitations {
		if inv.status != "PENDING" || inv.catalog != catalog {
			continue
		}
		open++
		if inv.connType == connType && inv.other == other && inv.participant == participant {
			return nil, pcacctConflict("DUPLICATE_CONNECTION_INVITATION", "a pending %s invitation for %s already exists (%s)", connType, receiver, inv.id)
		}
	}
	if c := st.connectionWithLocked(catalog, other); c != nil && c.types[connType] != nil && c.types[connType].status == "ACTIVE" {
		return nil, pcacctConflict("DUPLICATE_CONNECTION", "a %s connection with %s is already active", connType, receiver)
	}
	if open >= pcacctMaxOpenInvitations {
		return nil, pcacctQuota("LIMIT_EXCEEDED_NUMBER_OF_OPEN_CONNECTION_INVITATION", "at most %d invitations can be pending", pcacctMaxOpenInvitations)
	}
	if len(st.invitations) >= pcacctMaxInvitations {
		return nil, pcacctQuota("LIMIT_EXCEEDED_NUMBER_OF_CONNECTION_INVITATION_PER_DAY", "at most %d invitations can be kept", pcacctMaxInvitations)
	}
	id := pcbenID("pacinv-", 13)
	inv := &pcacctInvitation{id: id, arn: pcacctConnArn(catalog, "connection-invitation/"+id), catalog: catalog, connType: connType,
		participant: participant, other: other, status: "PENDING", message: pcbenStr(req.in, "Message"),
		inviterEmail: pcbenStr(req.in, "Email"), inviterName: pcbenStr(req.in, "Name"),
		created: req.now, updated: req.now, expires: req.now.Add(pcacctInvitationTTL)}
	st.invitations[id] = inv
	st.tokens.remember("CreateConnectionInvitation", token, req.in, id)
	return inv.payload(), nil
}

// pendingFor checks inv is PENDING and that this account is on the side
// (SENDER or RECEIVER) the operation needs.
func (inv *pcacctInvitation) pendingFor(participant string) *pcbenErr {
	if inv.participant != participant {
		return pcacctConflict("INCOMPATIBLE_CONNECTION_INVITATION_RECEIVER", "only the %s of invitation %s can do that", strings.ToLower(participant), inv.id)
	}
	if inv.status != "PENDING" {
		return pcacctConflict("INCOMPATIBLE_CONNECTION_INVITATION_STATE", "invitation %s is %s", inv.id, inv.status)
	}
	return nil
}

func (s *Server) pcacctInvitationOf(req pcbenRequest) (*pcacctStore, *pcacctInvitation, *pcbenErr) {
	catalog, err := pcacctCatalog(req.in)
	if err != nil {
		return nil, nil, err
	}
	st := s.partnerCentralAccount
	st.lock(req.now)
	inv, err := st.invitationLocked(catalog, pcbenStr(req.in, "Identifier"))
	if err != nil {
		st.mu.Unlock()
		return nil, nil, err
	}
	return st, inv, nil
}

func (s *Server) pcacctAcceptInvitation(req pcbenRequest) (map[string]any, *pcbenErr) {
	st, inv, err := s.pcacctInvitationOf(req)
	if err != nil {
		return nil, err
	}
	defer st.mu.Unlock()
	token := pcbenStr(req.in, "ClientToken")
	if id, hit, mismatch := st.tokens.lookup("AcceptConnectionInvitation", token, req.in); mismatch {
		return nil, pcacctTokenConflict()
	} else if c := st.connections[id]; hit && c != nil {
		return map[string]any{"Connection": st.connectionLocked(c, true)}, nil
	}
	if err := inv.pendingFor("RECEIVER"); err != nil {
		return nil, err
	}
	c := st.connectionWithLocked(inv.catalog, inv.other)
	if c == nil {
		if len(st.connections) >= pcacctMaxConnections {
			return nil, pcacctQuota("LIMIT_EXCEEDED_NUMBER_OF_ACTIVE_CONNECTION", "at most %d connections are allowed", pcacctMaxConnections)
		}
		id := pcbenID("pac-", 13)
		c = &pcacctConnection{id: id, arn: pcacctConnArn(inv.catalog, "connection/"+id), catalog: inv.catalog, otherAccount: inv.other,
			types: map[string]*pcacctConnType{}}
		st.connections[id] = c
	} else if t := c.types[inv.connType]; t != nil && t.status == "ACTIVE" {
		return nil, pcacctConflict("DUPLICATE_CONNECTION", "the %s connection %s is already active", inv.connType, c.id)
	}
	c.types[inv.connType] = &pcacctConnType{status: "ACTIVE", inviterEmail: inv.inviterEmail, inviterName: inv.inviterName, created: req.now}
	c.updated = req.now
	inv.status, inv.updated, inv.connectionID = "ACCEPTED", req.now, c.id
	st.tokens.remember("AcceptConnectionInvitation", token, req.in, c.id)
	return map[string]any{"Connection": st.connectionLocked(c, true)}, nil
}

func (s *Server) pcacctRejectInvitation(req pcbenRequest) (map[string]any, *pcbenErr) {
	st, inv, err := s.pcacctInvitationOf(req)
	if err != nil {
		return nil, err
	}
	defer st.mu.Unlock()
	if inv.status == "REJECTED" {
		return inv.payload(), nil // a retried reject
	}
	if err := inv.pendingFor("RECEIVER"); err != nil {
		return nil, err
	}
	inv.status, inv.updated = "REJECTED", req.now
	return inv.payload(), nil
}

func (s *Server) pcacctCancelInvitation(req pcbenRequest) (map[string]any, *pcbenErr) {
	st, inv, err := s.pcacctInvitationOf(req)
	if err != nil {
		return nil, err
	}
	defer st.mu.Unlock()
	if inv.status == "CANCELED" {
		return inv.payload(), nil // a retried cancel
	}
	if err := inv.pendingFor("SENDER"); err != nil {
		return nil, err
	}
	inv.status, inv.updated = "CANCELED", req.now
	return inv.payload(), nil
}

func (s *Server) pcacctGetInvitation(req pcbenRequest) (map[string]any, *pcbenErr) {
	st, inv, err := s.pcacctInvitationOf(req)
	if err != nil {
		return nil, err
	}
	defer st.mu.Unlock()
	return inv.payload(), nil
}

func (s *Server) pcacctListInvitations(req pcbenRequest) (map[string]any, *pcbenErr) {
	catalog, err := pcacctCatalog(req.in)
	if err != nil {
		return nil, err
	}
	others := pcbenStrings(req.in, "OtherParticipantIdentifiers")
	st := s.partnerCentralAccount
	st.lock(req.now)
	defer st.mu.Unlock()
	var list []*pcacctInvitation
	for _, inv := range st.invitations {
		if inv.catalog != catalog ||
			(pcbenStr(req.in, "ConnectionType") != "" && inv.connType != pcbenStr(req.in, "ConnectionType")) ||
			(pcbenStr(req.in, "ParticipantType") != "" && inv.participant != pcbenStr(req.in, "ParticipantType")) ||
			(pcbenStr(req.in, "Status") != "" && inv.status != pcbenStr(req.in, "Status")) ||
			(len(others) > 0 && !pcbenContains(others, inv.other)) {
			continue
		}
		list = append(list, inv)
	}
	sort.Slice(list, func(i, j int) bool {
		if !list[i].created.Equal(list[j].created) {
			return list[i].created.After(list[j].created)
		}
		return list[i].id < list[j].id
	})
	start, end, next, err := pcbenPage(pcbenStr(req.in, "NextToken"), len(list), pcbenInt(req.in, "MaxResults", pcacctDefaultPage))
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, end-start)
	for _, inv := range list[start:end] {
		items = append(items, inv.summary())
	}
	return map[string]any{"ConnectionInvitationSummaries": items, "NextToken": next}, nil
}

func (s *Server) pcacctConnectionOf(req pcbenRequest) (*pcacctStore, *pcacctConnection, *pcbenErr) {
	catalog, err := pcacctCatalog(req.in)
	if err != nil {
		return nil, nil, err
	}
	st := s.partnerCentralAccount
	st.lock(req.now)
	c := st.connections[pcbenStr(req.in, "Identifier")]
	if c == nil || c.catalog != catalog {
		st.mu.Unlock()
		return nil, nil, pcacctNotFound("CONNECTION_NOT_FOUND", "connection %s was not found", pcbenStr(req.in, "Identifier"))
	}
	return st, c, nil
}

func (s *Server) pcacctGetConnection(req pcbenRequest) (map[string]any, *pcbenErr) {
	st, c, err := s.pcacctConnectionOf(req)
	if err != nil {
		return nil, err
	}
	defer st.mu.Unlock()
	return st.connectionLocked(c, true), nil
}

func (s *Server) pcacctCancelConnection(req pcbenRequest) (map[string]any, *pcbenErr) {
	st, c, err := s.pcacctConnectionOf(req)
	if err != nil {
		return nil, err
	}
	defer st.mu.Unlock()
	typ := pcbenStr(req.in, "ConnectionType")
	t := c.types[typ]
	if t == nil || t.status != "ACTIVE" {
		return nil, pcacctConflict("INCOMPATIBLE_CONNECTION_STATE", "connection %s has no active %s type", c.id, typ)
	}
	t.status, t.canceled, c.updated = "CANCELED", req.now, req.now
	return st.connectionLocked(c, true), nil
}

func (s *Server) pcacctListConnections(req pcbenRequest) (map[string]any, *pcbenErr) {
	catalog, err := pcacctCatalog(req.in)
	if err != nil {
		return nil, err
	}
	// ConnectionType filters by type, optionally as TYPE:STATUS.
	wantType, wantStatus, _ := strings.Cut(pcbenStr(req.in, "ConnectionType"), ":")
	others := pcbenStrings(req.in, "OtherParticipantIdentifiers")
	st := s.partnerCentralAccount
	st.lock(req.now)
	defer st.mu.Unlock()
	var list []*pcacctConnection
	for _, c := range st.connections {
		if c.catalog != catalog || (len(others) > 0 && !pcbenContains(others, c.otherAccount)) {
			continue
		}
		if wantType != "" {
			t := c.types[strings.ToUpper(wantType)]
			if t == nil || (wantStatus != "" && !strings.EqualFold(t.status, wantStatus)) {
				continue
			}
		}
		list = append(list, c)
	}
	sort.Slice(list, func(i, j int) bool {
		if !list[i].updated.Equal(list[j].updated) {
			return list[i].updated.After(list[j].updated)
		}
		return list[i].id < list[j].id
	})
	start, end, next, err := pcbenPage(pcbenStr(req.in, "NextToken"), len(list), pcbenInt(req.in, "MaxResults", pcacctDefaultPage))
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, end-start)
	for _, c := range list[start:end] {
		items = append(items, st.connectionLocked(c, false))
	}
	return map[string]any{"ConnectionSummaries": items, "NextToken": next}, nil
}

func (p *pcacctPrefs) payload(catalog string) map[string]any {
	return map[string]any{"Catalog": catalog, "Arn": pcchanArn(catalog, "connection-preferences"), "AccessType": p.access,
		"ExcludedParticipantIds": pcbenAnyStrings(p.excluded), "UpdatedAt": pcbenEpoch(p.updated), "Revision": float64(p.revision)}
}

func (s *Server) pcacctGetPreferences(req pcbenRequest) (map[string]any, *pcbenErr) {
	catalog, err := pcacctCatalog(req.in)
	if err != nil {
		return nil, err
	}
	st := s.partnerCentralAccount
	st.lock(req.now)
	defer st.mu.Unlock()
	return st.prefsLocked(catalog, req.now).payload(catalog), nil
}

func (s *Server) pcacctUpdatePreferences(req pcbenRequest) (map[string]any, *pcbenErr) {
	catalog, err := pcacctCatalog(req.in)
	if err != nil {
		return nil, err
	}
	access, excluded := pcbenStr(req.in, "AccessType"), pcbenStrings(req.in, "ExcludedParticipantIdentifiers")
	if len(excluded) > 0 && access != "ALLOW_BY_DEFAULT_DENY_SOME" {
		return nil, pcacctBusiness("ExcludedParticipantIdentifiers can only be set with ALLOW_BY_DEFAULT_DENY_SOME")
	}
	revision, _ := req.in["Revision"].(float64)
	st := s.partnerCentralAccount
	st.lock(req.now)
	defer st.mu.Unlock()
	p := st.prefsLocked(catalog, req.now)
	if revision != float64(p.revision) {
		return nil, pcacctConflict("INCOMPATIBLE_CONNECTION_PREFERENCES_REVISION", "the current revision is %d", p.revision)
	}
	st.prefs[catalog] = &pcacctPrefs{access: access, excluded: excluded, revision: p.revision + 1, updated: req.now}
	return st.prefs[catalog].payload(catalog), nil
}
