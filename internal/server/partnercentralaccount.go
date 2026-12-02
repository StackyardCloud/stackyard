package server

import (
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// AWS Partner Central Account: awsJson1_0, X-Amz-Target PartnerCentralAccount.*,
// signed partnercentral-account, served through pcbenServe
// (partnercentralbenefits.go). Partner Central Selling's router also matches
// PartnerCentralAccount targets, but only for requests signed
// partnercentral-selling (or unsigned), so this router runs ahead of it and
// claims only its own signing name.
//
// A catalog holds at most one partner (this account). Its profile changes
// through profile update tasks, qualifications are associated with another
// partner through association tasks, and both run asynchronously
// (IN_PROGRESS, then SUCCEEDED, FAILED or CANCELED). Account verifications
// move IN_PROGRESS (business) or PENDING_CUSTOMER_ACTION (registrant) to
// SUCCEEDED. Connections are in partnercentralaccount_connections.go.
//
// Stackyard can't deliver email: SendEmailVerificationCode records that a
// code was sent to the address, and the code it "sends" is always
// pcacctVerificationCode. A code is single-use and expires.

const (
	pcacctVerificationCode = "123456"
	pcacctCodeTTL          = 15 * time.Minute
	pcacctDefaultDelay     = 2 * time.Second // asynchronous tasks and verifications
	pcacctMaxCodes         = 100
	pcacctMaxDomains       = 100
	pcacctMaxTags          = 200
	pcacctPartnersPage     = 50
)

var pcacctAPI = &pcbenJSONAPI{
	prefix: "PartnerCentralAccount.", signing: "partnercentral-account", host: "partnercentral-account.",
	contentType: "application/x-amz-json-1.0", invalidCode: "ValidationException", msgKey: "Message",
	reasonKey: "Reason", invalidReason: "REQUEST_VALIDATION_FAILED", model: awsmodels.PartnerCentralAccountModel,
}

func init() {
	pcacctAPI.handlers = map[string]pcbenHandler{
		"AcceptConnectionInvitation":                      (*Server).pcacctAcceptInvitation,
		"AssociateAwsTrainingCertificationEmailDomain":    (*Server).pcacctAssociateDomain,
		"CancelConnection":                                (*Server).pcacctCancelConnection,
		"CancelConnectionInvitation":                      (*Server).pcacctCancelInvitation,
		"CancelProfileUpdateTask":                         (*Server).pcacctCancelProfileTask,
		"CreateConnectionInvitation":                      (*Server).pcacctCreateInvitation,
		"CreatePartner":                                   (*Server).pcacctCreatePartner,
		"DisassociateAwsTrainingCertificationEmailDomain": (*Server).pcacctDisassociateDomain,
		"GetAllianceLeadContact":                          (*Server).pcacctGetLead,
		"GetConnection":                                   (*Server).pcacctGetConnection,
		"GetConnectionInvitation":                         (*Server).pcacctGetInvitation,
		"GetConnectionPreferences":                        (*Server).pcacctGetPreferences,
		"GetPartner":                                      (*Server).pcacctGetPartner,
		"GetProfileUpdateTask":                            (*Server).pcacctGetProfileTask,
		"GetProfileVisibility":                            (*Server).pcacctGetVisibility,
		"GetQualificationsAssociationDetails":             (*Server).pcacctGetAssociationDetails,
		"GetQualificationsAssociationTask":                (*Server).pcacctGetAssociationTask,
		"GetQualificationsDisassociationTask":             (*Server).pcacctGetDisassociationTask,
		"GetVerification":                                 (*Server).pcacctGetVerification,
		"ListConnectionInvitations":                       (*Server).pcacctListInvitations,
		"ListConnections":                                 (*Server).pcacctListConnections,
		"ListPartners":                                    (*Server).pcacctListPartners,
		"ListTagsForResource":                             (*Server).pcacctListTags,
		"PutAllianceLeadContact":                          (*Server).pcacctPutLead,
		"PutProfileVisibility":                            (*Server).pcacctPutVisibility,
		"RejectConnectionInvitation":                      (*Server).pcacctRejectInvitation,
		"SendEmailVerificationCode":                       (*Server).pcacctSendCode,
		"StartProfileUpdateTask":                          (*Server).pcacctStartProfileTask,
		"StartQualificationsAssociationTask":              (*Server).pcacctStartAssociation,
		"StartQualificationsDisassociationTask":           (*Server).pcacctStartDisassociation,
		"StartVerification":                               (*Server).pcacctStartVerification,
		"TagResource":                                     (*Server).pcacctTagResource,
		"UntagResource":                                   (*Server).pcacctUntagResource,
		"UpdateConnectionPreferences":                     (*Server).pcacctUpdatePreferences,
	}
}

func (s *Server) handlePartnerCentralAccountJSONRouter(w http.ResponseWriter, r *http.Request) bool {
	return s.pcbenServe(w, r, pcacctAPI)
}

// pcacctError is an error whose shape carries a Reason.
func pcacctError(status int, code, reason, format string, args ...any) *pcbenErr {
	e := pcbenErrorf(status, code, format, args...)
	e.extra = map[string]any{"Reason": reason}
	return e
}

func pcacctNotFound(reason, format string, args ...any) *pcbenErr {
	return pcacctError(http.StatusNotFound, "ResourceNotFoundException", reason, format, args...)
}

func pcacctConflict(reason, format string, args ...any) *pcbenErr {
	return pcacctError(http.StatusConflict, "ConflictException", reason, format, args...)
}

func pcacctBusiness(format string, args ...any) *pcbenErr {
	return pcacctError(http.StatusBadRequest, "ValidationException", "BUSINESS_VALIDATION_FAILED", format, args...)
}

func pcacctQuota(reason, format string, args ...any) *pcbenErr {
	return pcacctError(http.StatusPaymentRequired, "ServiceQuotaExceededException", reason, format, args...)
}

// asyncTask is a profile update or qualifications (dis)association task.
type pcacctTask struct {
	id, status     string
	details        map[string]any // profile TaskDetails, or the other partner
	started, ended time.Time
	due            time.Time
	errors         []any
}

type pcacctDomain struct {
	name string
	at   time.Time
}

type pcacctPartner struct {
	id, arn, catalog, legalName, profileID, visibility string
	created                                            time.Time
	profile                                            map[string]any // TaskDetails-shaped
	lead                                               map[string]any
	domains                                            []pcacctDomain
	profileTask, assocTask, disassocTask               *pcacctTask
	primary                                            map[string]any // qualifications primary partner
	assocUpdated                                       time.Time
	tags                                               map[string]string
}

type pcacctVerification struct {
	typ, status, completionURL string
	details                    map[string]any // BusinessVerificationDetails
	started, completed, due    time.Time
}

type pcacctStore struct {
	mu            sync.Mutex
	delay         time.Duration
	partners      map[string]*pcacctPartner // ID
	codes         map[string]time.Time      // catalog|email -> expiry
	codeOrder     []string
	verifications map[string]*pcacctVerification // type
	invitations   map[string]*pcacctInvitation
	connections   map[string]*pcacctConnection
	prefs         map[string]*pcacctPrefs // catalog
	tokens        cborTokens
}

func newPartnerCentralAccountStore() *pcacctStore {
	return &pcacctStore{delay: pcacctDefaultDelay, partners: map[string]*pcacctPartner{}, codes: map[string]time.Time{},
		verifications: map[string]*pcacctVerification{}, invitations: map[string]*pcacctInvitation{},
		connections: map[string]*pcacctConnection{}, prefs: map[string]*pcacctPrefs{}}
}

// lock takes the store lock and settles everything that has come due.
func (st *pcacctStore) lock(now time.Time) {
	st.mu.Lock()
	for _, p := range st.partners {
		if t := p.profileTask; t != nil && t.status == "IN_PROGRESS" && !now.Before(t.due) {
			t.ended = t.due
			if t.errors = pcacctProfileProblems(t.details); len(t.errors) > 0 {
				t.status = "FAILED"
			} else {
				t.status, p.profile = "SUCCEEDED", pcbenCopyJSON(t.details).(map[string]any)
			}
		}
		if t := p.assocTask; t != nil && t.status == "IN_PROGRESS" && !now.Before(t.due) {
			t.status, t.ended = "SUCCEEDED", t.due
			p.primary, p.assocUpdated = pcbenCopyJSON(t.details).(map[string]any), t.due
		}
		if t := p.disassocTask; t != nil && t.status == "IN_PROGRESS" && !now.Before(t.due) {
			t.status, t.ended = "SUCCEEDED", t.due
			p.primary, p.assocUpdated = nil, t.due
		}
	}
	for _, v := range st.verifications {
		if (v.status == "IN_PROGRESS" || v.status == "PENDING_CUSTOMER_ACTION") && !now.Before(v.due) {
			v.status, v.completed = "SUCCEEDED", v.due
		}
	}
	for _, inv := range st.invitations {
		if inv.status == "PENDING" && !now.Before(inv.expires) {
			inv.status, inv.updated = "EXPIRED", inv.expires
		}
	}
}

// pcacctProfileProblems is what a profile review finds wrong with details:
// logos must be image URLs.
func pcacctProfileProblems(details map[string]any) []any {
	var out []any
	check := func(locale, logo string) {
		lower := strings.ToLower(logo)
		for _, ext := range []string{".png", ".jpg", ".jpeg", ".svg", ".gif"} {
			if strings.HasSuffix(lower, ext) {
				return
			}
		}
		out = append(out, map[string]any{"Locale": locale, "Reason": "INVALID_LOGO_URL",
			"Message": "the logo URL must point to a PNG, JPEG, SVG or GIF image"})
	}
	check(pcbenStr(details, "TranslationSourceLocale"), pcbenStr(details, "LogoUrl"))
	for _, c := range pcbenList(details, "LocalizedContents") {
		cm, _ := c.(map[string]any)
		check(pcbenStr(cm, "Locale"), pcbenStr(cm, "LogoUrl"))
	}
	return out
}

func pcacctCatalog(in map[string]any) (string, *pcbenErr) {
	c := pcbenStr(in, "Catalog")
	if c != "AWS" && c != "Sandbox" {
		return "", pcbenInvalid("Catalog must be AWS or Sandbox")
	}
	return c, nil
}

func pcacctTokenConflict() *pcbenErr {
	return pcacctConflict("CONFLICT_CLIENT_TOKEN", "the client token was already used for a different request")
}

// partnerLocked resolves a partner ID or ARN in catalog.
func (st *pcacctStore) partnerLocked(catalog, identifier string) (*pcacctPartner, *pcbenErr) {
	p := st.partners[pcbenIdentifier(identifier)]
	if p == nil || p.catalog != catalog || (strings.HasPrefix(identifier, "arn:") && identifier != p.arn) {
		return nil, pcacctNotFound("PARTNER_NOT_FOUND", "partner %s was not found", identifier)
	}
	return p, nil
}

func (st *pcacctStore) partnerInCatalogLocked(catalog string) *pcacctPartner {
	for _, p := range st.partners {
		if p.catalog == catalog {
			return p
		}
	}
	return nil
}

// partnerOf decodes the call's catalog and partner under the store lock; the
// caller unlocks.
func (s *Server) pcacctPartnerOf(req pcbenRequest) (*pcacctStore, *pcacctPartner, *pcbenErr) {
	st := s.partnerCentralAccount
	catalog, err := pcacctCatalog(req.in)
	if err != nil {
		return nil, nil, err
	}
	st.lock(req.now)
	p, err := st.partnerLocked(catalog, pcbenStr(req.in, "Identifier"))
	if err != nil {
		st.mu.Unlock()
		return nil, nil, err
	}
	return st, p, nil
}

// consumeCodeLocked checks and uses up the code sent to email.
func (st *pcacctStore) consumeCodeLocked(catalog, email, code string, now time.Time) *pcbenErr {
	key := catalog + "|" + strings.ToLower(email)
	expires, ok := st.codes[key]
	if !ok || !now.Before(expires) || code != pcacctVerificationCode {
		return pcacctBusiness("the email verification code for %s is not valid or has expired", email)
	}
	delete(st.codes, key)
	return nil
}

func (p *pcacctPartner) head() map[string]any {
	return map[string]any{"Catalog": p.catalog, "Arn": p.arn, "Id": p.id}
}

func (p *pcacctPartner) payload() map[string]any {
	out := p.head()
	profile := pcbenCopyJSON(p.profile).(map[string]any)
	profile["ProfileId"] = p.profileID
	domains := make([]any, 0, len(p.domains))
	for _, d := range p.domains {
		domains = append(domains, map[string]any{"DomainName": d.name, "RegisteredAt": pcbenEpoch(d.at)})
	}
	out["LegalName"], out["CreatedAt"], out["Profile"], out["AwsTrainingCertificationEmailDomains"] =
		p.legalName, pcbenEpoch(p.created), profile, domains
	return out
}

// ---- partners ----

func (s *Server) pcacctSendCode(req pcbenRequest) (map[string]any, *pcbenErr) {
	catalog, err := pcacctCatalog(req.in)
	if err != nil {
		return nil, err
	}
	st := s.partnerCentralAccount
	st.lock(req.now)
	defer st.mu.Unlock()
	key := catalog + "|" + strings.ToLower(pcbenStr(req.in, "Email"))
	if _, ok := st.codes[key]; !ok {
		st.codeOrder = append(st.codeOrder, key)
	}
	st.codes[key] = req.now.Add(pcacctCodeTTL)
	// ponytail: FIFO of pcacctMaxCodes outstanding codes; older ones are forgotten.
	for len(st.codeOrder) > pcacctMaxCodes {
		delete(st.codes, st.codeOrder[0])
		st.codeOrder = st.codeOrder[1:]
	}
	return map[string]any{}, nil
}

func pcacctTags(list []any, max int) (map[string]string, *pcbenErr) {
	out := map[string]string{}
	for _, t := range list {
		tm, _ := t.(map[string]any)
		k := pcbenStr(tm, "Key")
		if strings.HasPrefix(strings.ToLower(k), "aws:") {
			return nil, pcbenInvalid("tag keys can't start with aws:")
		}
		out[k] = pcbenStr(tm, "Value")
	}
	if len(out) > max {
		return nil, pcbenInvalid("a resource can have at most %d tags", max)
	}
	return out, nil
}

func (s *Server) pcacctCreatePartner(req pcbenRequest) (map[string]any, *pcbenErr) {
	catalog, err := pcacctCatalog(req.in)
	if err != nil {
		return nil, err
	}
	tags, err := pcacctTags(pcbenList(req.in, "Tags"), pcacctMaxTags)
	if err != nil {
		return nil, err
	}
	st := s.partnerCentralAccount
	st.lock(req.now)
	defer st.mu.Unlock()
	token := pcbenStr(req.in, "ClientToken")
	if id, hit, mismatch := st.tokens.lookup("CreatePartner", token, req.in); mismatch {
		return nil, pcacctTokenConflict()
	} else if p := st.partners[id]; hit && p != nil {
		out := p.payload()
		out["AllianceLeadContact"] = pcbenCopyJSON(p.lead)
		return out, nil
	}
	if st.partnerInCatalogLocked(catalog) != nil {
		return nil, pcacctConflict("DUPLICATE_PARTNER", "this account already has a partner in catalog %s", catalog)
	}
	lead := pcbenMap(req.in, "AllianceLeadContact")
	if err := st.consumeCodeLocked(catalog, pcbenStr(lead, "Email"), pcbenStr(req.in, "EmailVerificationCode"), req.now); err != nil {
		return nil, err
	}
	id := pcbenID("partner-", 13)
	name := pcbenStr(req.in, "LegalName")
	site := "https://partners.stackyard.local/" + id
	p := &pcacctPartner{id: id, arn: pcchanArn(catalog, "partner/"+id), catalog: catalog, legalName: name,
		profileID: pcbenID("pprofile-", 13), visibility: "PRIVATE", created: req.now, tags: tags,
		lead: pcbenCopyJSON(lead).(map[string]any),
		profile: map[string]any{"DisplayName": name, "Description": name, "WebsiteUrl": site, "LogoUrl": site + "/logo.png",
			"PrimarySolutionType": pcbenStr(req.in, "PrimarySolutionType"), "IndustrySegments": []any{"OTHER"},
			"TranslationSourceLocale": "en-US"}}
	st.partners[id] = p
	st.tokens.remember("CreatePartner", token, req.in, id)
	out := p.payload()
	out["AllianceLeadContact"] = pcbenCopyJSON(p.lead)
	return out, nil
}

func (s *Server) pcacctGetPartner(req pcbenRequest) (map[string]any, *pcbenErr) {
	st, p, err := s.pcacctPartnerOf(req)
	if err != nil {
		return nil, err
	}
	defer st.mu.Unlock()
	return p.payload(), nil
}

func (s *Server) pcacctListPartners(req pcbenRequest) (map[string]any, *pcbenErr) {
	catalog, err := pcacctCatalog(req.in)
	if err != nil {
		return nil, err
	}
	st := s.partnerCentralAccount
	st.lock(req.now)
	defer st.mu.Unlock()
	var list []*pcacctPartner
	for _, p := range st.partners {
		if p.catalog == catalog {
			list = append(list, p)
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].id < list[j].id })
	start, end, next, err := pcbenPage(pcbenStr(req.in, "NextToken"), len(list), pcacctPartnersPage)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, end-start)
	for _, p := range list[start:end] {
		items = append(items, map[string]any{"Catalog": p.catalog, "Arn": p.arn, "Id": p.id, "LegalName": p.legalName,
			"CreatedAt": pcbenEpoch(p.created)})
	}
	return map[string]any{"PartnerSummaryList": items, "NextToken": next}, nil
}

func (s *Server) pcacctAssociateDomain(req pcbenRequest) (map[string]any, *pcbenErr) {
	st, p, err := s.pcacctPartnerOf(req)
	if err != nil {
		return nil, err
	}
	defer st.mu.Unlock()
	email := pcbenStr(req.in, "Email")
	_, domain, _ := strings.Cut(email, "@")
	domain = strings.ToLower(domain)
	for _, d := range p.domains {
		if d.name == domain {
			return map[string]any{}, nil
		}
	}
	if len(p.domains) >= pcacctMaxDomains {
		return nil, pcacctQuota("LIMIT_EXCEEDED_NUMBER_OF_DOMAIN", "a partner can register at most %d domains", pcacctMaxDomains)
	}
	if err := st.consumeCodeLocked(p.catalog, email, pcbenStr(req.in, "EmailVerificationCode"), req.now); err != nil {
		return nil, err
	}
	p.domains = append(p.domains, pcacctDomain{name: domain, at: req.now})
	return map[string]any{}, nil
}

func (s *Server) pcacctDisassociateDomain(req pcbenRequest) (map[string]any, *pcbenErr) {
	st, p, err := s.pcacctPartnerOf(req)
	if err != nil {
		return nil, err
	}
	defer st.mu.Unlock()
	name := strings.ToLower(pcbenStr(req.in, "DomainName"))
	for i, d := range p.domains {
		if d.name == name {
			p.domains = append(p.domains[:i:i], p.domains[i+1:]...)
			return map[string]any{}, nil
		}
	}
	return nil, pcacctNotFound("PARTNER_DOMAIN_NOT_FOUND", "domain %s is not registered", name)
}

func (s *Server) pcacctGetLead(req pcbenRequest) (map[string]any, *pcbenErr) {
	st, p, err := s.pcacctPartnerOf(req)
	if err != nil {
		return nil, err
	}
	defer st.mu.Unlock()
	out := p.head()
	out["AllianceLeadContact"] = pcbenCopyJSON(p.lead)
	return out, nil
}

// pcacctPutLead replaces the alliance lead; a new email address must be
// verified with a code sent to it.
func (s *Server) pcacctPutLead(req pcbenRequest) (map[string]any, *pcbenErr) {
	st, p, err := s.pcacctPartnerOf(req)
	if err != nil {
		return nil, err
	}
	defer st.mu.Unlock()
	lead := pcbenMap(req.in, "AllianceLeadContact")
	if email := pcbenStr(lead, "Email"); !strings.EqualFold(email, pcbenStr(p.lead, "Email")) {
		if err := st.consumeCodeLocked(p.catalog, email, pcbenStr(req.in, "EmailVerificationCode"), req.now); err != nil {
			return nil, err
		}
	}
	p.lead = pcbenCopyJSON(lead).(map[string]any)
	out := p.head()
	out["AllianceLeadContact"] = pcbenCopyJSON(p.lead)
	return out, nil
}

func (s *Server) pcacctGetVisibility(req pcbenRequest) (map[string]any, *pcbenErr) {
	st, p, err := s.pcacctPartnerOf(req)
	if err != nil {
		return nil, err
	}
	defer st.mu.Unlock()
	out := p.head()
	out["Visibility"], out["ProfileId"] = p.visibility, p.profileID
	return out, nil
}

func (s *Server) pcacctPutVisibility(req pcbenRequest) (map[string]any, *pcbenErr) {
	st, p, err := s.pcacctPartnerOf(req)
	if err != nil {
		return nil, err
	}
	defer st.mu.Unlock()
	p.visibility = pcbenStr(req.in, "Visibility")
	out := p.head()
	out["Visibility"], out["ProfileId"] = p.visibility, p.profileID
	return out, nil
}

// ---- profile update tasks ----

func (p *pcacctPartner) profileTaskPayload() map[string]any {
	t := p.profileTask
	out := p.head()
	out["TaskId"], out["TaskDetails"], out["StartedAt"], out["Status"] = t.id, pcbenCopyJSON(t.details), pcbenEpoch(t.started), t.status
	if !t.ended.IsZero() {
		out["EndedAt"] = pcbenEpoch(t.ended)
	}
	if len(t.errors) > 0 {
		out["ErrorDetailList"] = pcbenCopyJSON(t.errors)
	}
	return out
}

func (s *Server) pcacctStartProfileTask(req pcbenRequest) (map[string]any, *pcbenErr) {
	st, p, err := s.pcacctPartnerOf(req)
	if err != nil {
		return nil, err
	}
	defer st.mu.Unlock()
	token := pcbenStr(req.in, "ClientToken")
	if id, hit, mismatch := st.tokens.lookup("StartProfileUpdateTask", token, req.in); mismatch {
		return nil, pcacctTokenConflict()
	} else if hit && p.profileTask != nil && p.profileTask.id == id {
		return p.profileTaskPayload(), nil
	}
	if p.profileTask != nil && p.profileTask.status == "IN_PROGRESS" {
		return nil, pcacctConflict("INCOMPATIBLE_PARTNER_PROFILE_TASK_STATE", "profile update task %s is still in progress", p.profileTask.id)
	}
	p.profileTask = &pcacctTask{id: pcbenID("pprofiletask-", 13), status: "IN_PROGRESS",
		details: pcbenCopyJSON(pcbenMap(req.in, "TaskDetails")).(map[string]any), started: req.now, due: req.now.Add(st.delay)}
	st.tokens.remember("StartProfileUpdateTask", token, req.in, p.profileTask.id)
	return p.profileTaskPayload(), nil
}

func (s *Server) pcacctGetProfileTask(req pcbenRequest) (map[string]any, *pcbenErr) {
	st, p, err := s.pcacctPartnerOf(req)
	if err != nil {
		return nil, err
	}
	defer st.mu.Unlock()
	if p.profileTask == nil {
		return nil, pcacctNotFound("PARTNER_PROFILE_TASK_NOT_FOUND", "partner %s has no profile update task", p.id)
	}
	return p.profileTaskPayload(), nil
}

func (s *Server) pcacctCancelProfileTask(req pcbenRequest) (map[string]any, *pcbenErr) {
	st, p, err := s.pcacctPartnerOf(req)
	if err != nil {
		return nil, err
	}
	defer st.mu.Unlock()
	t := p.profileTask
	if t == nil || t.id != pcbenStr(req.in, "TaskId") {
		return nil, pcacctNotFound("PARTNER_PROFILE_TASK_NOT_FOUND", "profile update task %s was not found", pcbenStr(req.in, "TaskId"))
	}
	if t.status != "IN_PROGRESS" {
		return nil, pcacctConflict("INCOMPATIBLE_PARTNER_PROFILE_TASK_STATE", "profile update task %s is %s", t.id, t.status)
	}
	t.status, t.ended = "CANCELED", req.now
	return p.profileTaskPayload(), nil
}

// ---- qualifications association ----

// pcacctOtherPartner checks a QualificationsAssociationPartner names another
// partner.
func (p *pcacctPartner) otherPartner(in map[string]any) *pcbenErr {
	profile, account := pcbenStr(in, "ProfileId"), pcbenStr(in, "AccountId")
	if profile == "" && account == "" {
		return pcbenInvalid("the partner must have a ProfileId or an AccountId")
	}
	if profile == p.profileID || account == pcbenAccount {
		return pcacctBusiness("a partner can't associate qualifications with itself")
	}
	return nil
}

func (p *pcacctPartner) qualTaskPayload(t *pcacctTask, partnerKey string) map[string]any {
	out := p.head()
	out["TaskId"], out["Status"], out[partnerKey], out["StartedAt"] = t.id, t.status, pcbenCopyJSON(t.details), pcbenEpoch(t.started)
	if !t.ended.IsZero() {
		out["EndedAt"] = pcbenEpoch(t.ended)
	}
	return out
}

func pcacctTaskBusy(p *pcacctPartner) *pcbenErr {
	for _, t := range []*pcacctTask{p.assocTask, p.disassocTask} {
		if t != nil && t.status == "IN_PROGRESS" {
			return pcacctConflict("INCOMPATIBLE_QUALIFICATIONS_ASSOCIATION_TASK_STATE", "qualifications task %s is still in progress", t.id)
		}
	}
	return nil
}

func (s *Server) pcacctStartAssociation(req pcbenRequest) (map[string]any, *pcbenErr) {
	st, p, err := s.pcacctPartnerOf(req)
	if err != nil {
		return nil, err
	}
	defer st.mu.Unlock()
	token := pcbenStr(req.in, "ClientToken")
	if id, hit, mismatch := st.tokens.lookup("StartQualificationsAssociationTask", token, req.in); mismatch {
		return nil, pcacctTokenConflict()
	} else if hit && p.assocTask != nil && p.assocTask.id == id {
		return p.qualTaskPayload(p.assocTask, "PrimaryPartner"), nil
	}
	other := pcbenMap(req.in, "PrimaryPartner")
	if err := p.otherPartner(other); err != nil {
		return nil, err
	}
	if err := pcacctTaskBusy(p); err != nil {
		return nil, err
	}
	p.assocTask = &pcacctTask{id: pcbenID("pqatask-", 13), status: "IN_PROGRESS", details: pcbenCopyJSON(other).(map[string]any),
		started: req.now, due: req.now.Add(st.delay)}
	st.tokens.remember("StartQualificationsAssociationTask", token, req.in, p.assocTask.id)
	return p.qualTaskPayload(p.assocTask, "PrimaryPartner"), nil
}

func (s *Server) pcacctStartDisassociation(req pcbenRequest) (map[string]any, *pcbenErr) {
	st, p, err := s.pcacctPartnerOf(req)
	if err != nil {
		return nil, err
	}
	defer st.mu.Unlock()
	token := pcbenStr(req.in, "ClientToken")
	if id, hit, mismatch := st.tokens.lookup("StartQualificationsDisassociationTask", token, req.in); mismatch {
		return nil, pcacctTokenConflict()
	} else if hit && p.disassocTask != nil && p.disassocTask.id == id {
		return p.qualTaskPayload(p.disassocTask, "AssociatedPartner"), nil
	}
	other := pcbenMap(req.in, "AssociatedPartner")
	if err := p.otherPartner(other); err != nil {
		return nil, err
	}
	if err := pcacctTaskBusy(p); err != nil {
		return nil, err
	}
	matches := func(key string) bool { v := pcbenStr(other, key); return v != "" && v == pcbenStr(p.primary, key) }
	if p.primary == nil || !(matches("ProfileId") || matches("AccountId")) {
		return nil, pcacctBusiness("the partner's qualifications aren't associated with that partner")
	}
	p.disassocTask = &pcacctTask{id: pcbenID("pqdtask-", 13), status: "IN_PROGRESS", details: pcbenCopyJSON(p.primary).(map[string]any),
		started: req.now, due: req.now.Add(st.delay)}
	st.tokens.remember("StartQualificationsDisassociationTask", token, req.in, p.disassocTask.id)
	return p.qualTaskPayload(p.disassocTask, "AssociatedPartner"), nil
}

func (s *Server) pcacctGetAssociationTask(req pcbenRequest) (map[string]any, *pcbenErr) {
	st, p, err := s.pcacctPartnerOf(req)
	if err != nil {
		return nil, err
	}
	defer st.mu.Unlock()
	if p.assocTask == nil {
		return nil, pcacctNotFound("QUALIFICATIONS_ASSOCIATION_TASK_NOT_FOUND", "partner %s has no qualifications association task", p.id)
	}
	return p.qualTaskPayload(p.assocTask, "PrimaryPartner"), nil
}

func (s *Server) pcacctGetDisassociationTask(req pcbenRequest) (map[string]any, *pcbenErr) {
	st, p, err := s.pcacctPartnerOf(req)
	if err != nil {
		return nil, err
	}
	defer st.mu.Unlock()
	if p.disassocTask == nil {
		return nil, pcacctNotFound("QUALIFICATIONS_DISASSOCIATION_TASK_NOT_FOUND", "partner %s has no qualifications disassociation task", p.id)
	}
	return p.qualTaskPayload(p.disassocTask, "AssociatedPartner"), nil
}

func (s *Server) pcacctGetAssociationDetails(req pcbenRequest) (map[string]any, *pcbenErr) {
	st, p, err := s.pcacctPartnerOf(req)
	if err != nil {
		return nil, err
	}
	defer st.mu.Unlock()
	out := p.head()
	out["Status"], out["AssociatedPartners"] = "NOT_ASSOCIATED", []any{}
	if p.primary != nil {
		out["Status"], out["PrimaryPartner"] = "ASSOCIATED", pcbenCopyJSON(p.primary)
	}
	if !p.assocUpdated.IsZero() {
		out["UpdatedAt"] = pcbenEpoch(p.assocUpdated)
	}
	return out, nil
}

// ---- verification ----

func (v *pcacctVerification) payload() map[string]any {
	var details map[string]any
	if v.typ == "BUSINESS_VERIFICATION" {
		details = map[string]any{"BusinessVerificationResponse": map[string]any{"BusinessVerificationDetails": pcbenCopyJSON(v.details)}}
	} else {
		details = map[string]any{"RegistrantVerificationResponse": map[string]any{"CompletionUrl": v.completionURL,
			"CompletionUrlExpiresAt": pcbenEpoch(v.started.Add(24 * time.Hour))}}
	}
	out := map[string]any{"VerificationType": v.typ, "VerificationStatus": v.status, "VerificationResponseDetails": details,
		"StartedAt": pcbenEpoch(v.started)}
	if !v.completed.IsZero() {
		out["CompletedAt"] = pcbenEpoch(v.completed)
	}
	return out
}

func (s *Server) pcacctStartVerification(req pcbenRequest) (map[string]any, *pcbenErr) {
	details := pcbenMap(req.in, "VerificationDetails")
	if len(details) != 1 {
		return nil, pcbenInvalid("VerificationDetails must set exactly one member")
	}
	typ, status := "REGISTRANT_VERIFICATION", "PENDING_CUSTOMER_ACTION"
	business := pcbenMap(details, "BusinessVerificationDetails")
	if business != nil {
		typ, status = "BUSINESS_VERIFICATION", "IN_PROGRESS"
	}
	st := s.partnerCentralAccount
	st.lock(req.now)
	defer st.mu.Unlock()
	token := pcbenStr(req.in, "ClientToken")
	if id, hit, mismatch := st.tokens.lookup("StartVerification", token, req.in); mismatch {
		return nil, pcacctTokenConflict()
	} else if v := st.verifications[id]; hit && v != nil {
		return v.payload(), nil
	}
	if prev := st.verifications[typ]; prev != nil {
		switch prev.status {
		case "IN_PROGRESS", "PENDING_CUSTOMER_ACTION":
			return nil, pcacctConflict("VERIFICATION_ALREADY_IN_PROGRESS", "a %s is already in progress", typ)
		case "SUCCEEDED":
			return nil, pcacctConflict("ACCOUNT_ALREADY_VERIFIED", "the account has already passed %s", typ)
		}
	}
	v := &pcacctVerification{typ: typ, status: status, started: req.now, due: req.now.Add(st.delay)}
	if business != nil {
		v.details = pcbenCopyJSON(business).(map[string]any)
	} else {
		v.completionURL = "https://partnercentral.stackyard.local/verify/" + pcbenID("", 16)
	}
	st.verifications[typ] = v
	st.tokens.remember("StartVerification", token, req.in, typ)
	return v.payload(), nil
}

func (s *Server) pcacctGetVerification(req pcbenRequest) (map[string]any, *pcbenErr) {
	st := s.partnerCentralAccount
	st.lock(req.now)
	defer st.mu.Unlock()
	v := st.verifications[pcbenStr(req.in, "VerificationType")]
	if v == nil {
		return nil, pcacctNotFound("VERIFICATION_NOT_FOUND", "no %s has been started", pcbenStr(req.in, "VerificationType"))
	}
	return v.payload(), nil
}

// ---- tags (partners carry tags) ----

func (st *pcacctStore) partnerByArnLocked(arn string) (*pcacctPartner, *pcbenErr) {
	for _, p := range st.partners {
		if p.arn == arn {
			return p, nil
		}
	}
	return nil, pcacctNotFound("PARTNER_NOT_FOUND", "resource %s was not found", arn)
}

func (s *Server) pcacctTagResource(req pcbenRequest) (map[string]any, *pcbenErr) {
	add, err := pcacctTags(pcbenList(req.in, "Tags"), pcacctMaxTags)
	if err != nil {
		return nil, err
	}
	st := s.partnerCentralAccount
	st.lock(req.now)
	defer st.mu.Unlock()
	p, err := st.partnerByArnLocked(pcbenStr(req.in, "ResourceArn"))
	if err != nil {
		return nil, err
	}
	merged := make(map[string]string, len(p.tags)+len(add))
	for k, v := range p.tags {
		merged[k] = v
	}
	for k, v := range add {
		merged[k] = v
	}
	if len(merged) > pcacctMaxTags {
		return nil, pcbenInvalid("a resource can have at most %d tags", pcacctMaxTags)
	}
	p.tags = merged
	return map[string]any{}, nil
}

func (s *Server) pcacctUntagResource(req pcbenRequest) (map[string]any, *pcbenErr) {
	st := s.partnerCentralAccount
	st.lock(req.now)
	defer st.mu.Unlock()
	p, err := st.partnerByArnLocked(pcbenStr(req.in, "ResourceArn"))
	if err != nil {
		return nil, err
	}
	kept := make(map[string]string, len(p.tags))
	for k, v := range p.tags {
		if !pcbenContains(pcbenStrings(req.in, "TagKeys"), k) {
			kept[k] = v
		}
	}
	p.tags = kept
	return map[string]any{}, nil
}

func (s *Server) pcacctListTags(req pcbenRequest) (map[string]any, *pcbenErr) {
	st := s.partnerCentralAccount
	st.lock(req.now)
	defer st.mu.Unlock()
	p, err := st.partnerByArnLocked(pcbenStr(req.in, "ResourceArn"))
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(p.tags))
	for k := range p.tags {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	tags := make([]any, 0, len(keys))
	for _, k := range keys {
		tags = append(tags, map[string]any{"Key": k, "Value": p.tags[k]})
	}
	return map[string]any{"ResourceArn": p.arn, "Tags": tags}, nil
}
