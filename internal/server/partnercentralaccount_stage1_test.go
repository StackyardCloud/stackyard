package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

func newPcacctTestServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	srv, ts := newPcbenTestServer(t)
	srv.partnerCentralAccount.delay = 0
	return srv, ts
}

func pcacctOpNames() []string {
	var out []string
	for _, op := range pcacctOperations {
		out = append(out, op.Name)
	}
	return out
}

func TestPartnerCentralAccountStage1CatalogMatchesModel(t *testing.T) {
	model := awsmodels.PartnerCentralAccountModel()
	if len(pcacctOperations) != 34 || len(model.Operations) != 34 || len(pcacctAPI.handlers) != 34 {
		t.Fatalf("catalog %d, model %d, handlers %d", len(pcacctOperations), len(model.Operations), len(pcacctAPI.handlers))
	}
	for _, op := range pcacctOpNames() {
		if _, ok := model.Operations[op]; !ok || pcacctAPI.handlers[op] == nil {
			t.Errorf("%s is not in the model or has no handler", op)
		}
	}
}

func pcacctFail(t *testing.T, ts *httptest.Server, op, body string, status int, code, reason string) map[string]any {
	t.Helper()
	e := pcbenFail(t, ts, pcacctAPI, op, body, status, code)
	if e["Message"] == nil || (reason != "" && e["Reason"] != reason) {
		t.Fatalf("%s: want reason %s, got %v", op, reason, e)
	}
	return e
}

func pcacctSend(t *testing.T, ts *httptest.Server, email string) {
	t.Helper()
	pcbenOK(t, ts, pcacctAPI, "SendEmailVerificationCode", `{"Catalog":"AWS","Email":"`+email+`"}`)
}

const pcacctCreateBody = `{"Catalog":"AWS","ClientToken":"tok","LegalName":"Example LLC","PrimarySolutionType":"SOFTWARE_PRODUCTS",
"EmailVerificationCode":"123456","AllianceLeadContact":{"FirstName":"Pat","LastName":"Lee","Email":"pat@example.com","BusinessTitle":"Lead"},
"Tags":[{"Key":"team","Value":"a"}]}`

func pcacctNewPartner(t *testing.T, ts *httptest.Server) map[string]any {
	t.Helper()
	pcacctSend(t, ts, "pat@example.com")
	return pcbenOK(t, ts, pcacctAPI, "CreatePartner", pcacctCreateBody)
}

func TestPartnerCentralAccountStage1Partner(t *testing.T) {
	_, ts := newPcacctTestServer(t)
	// No code was sent yet.
	pcacctFail(t, ts, "CreatePartner", pcacctCreateBody, http.StatusBadRequest, "ValidationException", "BUSINESS_VALIDATION_FAILED")
	p := pcacctNewPartner(t, ts)
	id := p["Id"].(string)
	if !strings.HasPrefix(id, "partner-") || p["Profile"].(map[string]any)["DisplayName"] != "Example LLC" || p["AllianceLeadContact"] == nil {
		t.Fatalf("create: %v", p)
	}
	// The client token replays; a new request is a duplicate partner.
	if again := pcbenOK(t, ts, pcacctAPI, "CreatePartner", pcacctCreateBody); again["Id"] != id {
		t.Fatalf("replay: %v", again)
	}
	pcacctSend(t, ts, "pat@example.com")
	pcacctFail(t, ts, "CreatePartner", strings.Replace(pcacctCreateBody, `"tok"`, `"tok2"`, 1), http.StatusConflict, "ConflictException", "DUPLICATE_PARTNER")
	pcacctFail(t, ts, "CreatePartner", strings.Replace(pcacctCreateBody, `"Example LLC"`, `"Other"`, 1), http.StatusConflict, "ConflictException", "CONFLICT_CLIENT_TOKEN")
	pcacctFail(t, ts, "GetPartner", `{"Catalog":"Sandbox","Identifier":"`+id+`"}`, http.StatusNotFound, "ResourceNotFoundException", "PARTNER_NOT_FOUND")
	pcacctFail(t, ts, "GetPartner", `{"Catalog":"AWS","Identifier":"`+id+`","Nope":1}`, http.StatusBadRequest, "ValidationException", "REQUEST_VALIDATION_FAILED")
	if got := pcbenOK(t, ts, pcacctAPI, "GetPartner", `{"Catalog":"AWS","Identifier":"`+p["Arn"].(string)+`"}`); got["Id"] != id {
		t.Fatalf("get by ARN: %v", got)
	}
	if list := pcbenOK(t, ts, pcacctAPI, "ListPartners", `{"Catalog":"AWS"}`)["PartnerSummaryList"].([]any); len(list) != 1 {
		t.Fatalf("list: %v", list)
	}

	// Domains need a code sent to an address in them; codes are single use.
	pcacctSend(t, ts, "team@corp.example.com")
	assoc := `{"Catalog":"AWS","Identifier":"` + id + `","Email":"team@corp.example.com","EmailVerificationCode":"123456"}`
	pcbenOK(t, ts, pcacctAPI, "AssociateAwsTrainingCertificationEmailDomain", assoc)
	if d := pcbenOK(t, ts, pcacctAPI, "GetPartner", `{"Catalog":"AWS","Identifier":"`+id+`"}`)["AwsTrainingCertificationEmailDomains"].([]any); len(d) != 1 ||
		d[0].(map[string]any)["DomainName"] != "corp.example.com" {
		t.Fatalf("domains: %v", d)
	}
	pcacctSend(t, ts, "x@other.example.com")
	pcacctFail(t, ts, "AssociateAwsTrainingCertificationEmailDomain", `{"Catalog":"AWS","Identifier":"`+id+`","Email":"x@other.example.com","EmailVerificationCode":"654321"}`,
		http.StatusBadRequest, "ValidationException", "BUSINESS_VALIDATION_FAILED")
	pcbenOK(t, ts, pcacctAPI, "DisassociateAwsTrainingCertificationEmailDomain", `{"Catalog":"AWS","Identifier":"`+id+`","DomainName":"corp.example.com"}`)
	pcacctFail(t, ts, "DisassociateAwsTrainingCertificationEmailDomain", `{"Catalog":"AWS","Identifier":"`+id+`","DomainName":"corp.example.com"}`,
		http.StatusNotFound, "ResourceNotFoundException", "PARTNER_DOMAIN_NOT_FOUND")

	// A new alliance lead email must be verified; the same one need not.
	lead := `{"Catalog":"AWS","Identifier":"` + id + `","AllianceLeadContact":{"FirstName":"Sam","LastName":"Ray","Email":"sam@example.com","BusinessTitle":"Lead"}}`
	pcacctFail(t, ts, "PutAllianceLeadContact", lead, http.StatusBadRequest, "ValidationException", "BUSINESS_VALIDATION_FAILED")
	pcacctSend(t, ts, "sam@example.com")
	pcbenOK(t, ts, pcacctAPI, "PutAllianceLeadContact", strings.Replace(lead, `}}`, `},"EmailVerificationCode":"123456"}`, 1))
	pcbenOK(t, ts, pcacctAPI, "PutAllianceLeadContact", strings.Replace(lead, `"Sam"`, `"Samuel"`, 1))
	if got := pcbenOK(t, ts, pcacctAPI, "GetAllianceLeadContact", `{"Catalog":"AWS","Identifier":"`+id+`"}`)["AllianceLeadContact"].(map[string]any); got["FirstName"] != "Samuel" {
		t.Fatalf("lead: %v", got)
	}

	pcbenOK(t, ts, pcacctAPI, "PutProfileVisibility", `{"Catalog":"AWS","Identifier":"`+id+`","Visibility":"PUBLIC"}`)
	if v := pcbenOK(t, ts, pcacctAPI, "GetProfileVisibility", `{"Catalog":"AWS","Identifier":"`+id+`"}`); v["Visibility"] != "PUBLIC" || v["ProfileId"] == nil {
		t.Fatalf("visibility: %v", v)
	}

	// Tags live on the partner.
	arn := p["Arn"].(string)
	pcbenOK(t, ts, pcacctAPI, "TagResource", `{"ResourceArn":"`+arn+`","Tags":[{"Key":"env","Value":"dev"}]}`)
	pcbenOK(t, ts, pcacctAPI, "UntagResource", `{"ResourceArn":"`+arn+`","TagKeys":["team"]}`)
	if tags := pcbenOK(t, ts, pcacctAPI, "ListTagsForResource", `{"ResourceArn":"`+arn+`"}`)["Tags"].([]any); len(tags) != 1 || tags[0].(map[string]any)["Key"] != "env" {
		t.Fatalf("tags: %v", tags)
	}
	pcacctFail(t, ts, "TagResource", `{"ResourceArn":"`+arn+`","Tags":[{"Key":"aws:x","Value":"y"}]}`, http.StatusBadRequest, "ValidationException", "")
	pcacctFail(t, ts, "ListTagsForResource", `{"ResourceArn":"`+strings.Replace(arn, id, "partner-0000000000000", 1)+`"}`, http.StatusNotFound, "ResourceNotFoundException", "")
}

func TestPartnerCentralAccountStage1Tasks(t *testing.T) {
	srv, ts := newPcacctTestServer(t)
	id := pcacctNewPartner(t, ts)["Id"].(string)
	ident := `"Catalog":"AWS","Identifier":"` + id + `"`
	pcacctFail(t, ts, "GetProfileUpdateTask", "{"+ident+"}", http.StatusNotFound, "ResourceNotFoundException", "PARTNER_PROFILE_TASK_NOT_FOUND")
	details := `{"DisplayName":"Example","Description":"New","WebsiteUrl":"https://example.com","LogoUrl":"https://example.com/logo.png",
"PrimarySolutionType":"CONSULTING_SERVICES","IndustrySegments":["RETAIL"],"TranslationSourceLocale":"en-US"}`
	srv.partnerCentralAccount.delay = time.Minute
	task := pcbenOK(t, ts, pcacctAPI, "StartProfileUpdateTask", "{"+ident+`,"TaskDetails":`+details+"}")
	if task["Status"] != "IN_PROGRESS" {
		t.Fatalf("start: %v", task)
	}
	pcacctFail(t, ts, "StartProfileUpdateTask", "{"+ident+`,"TaskDetails":`+details+"}", http.StatusConflict, "ConflictException", "INCOMPATIBLE_PARTNER_PROFILE_TASK_STATE")
	pcbenOK(t, ts, pcacctAPI, "CancelProfileUpdateTask", "{"+ident+`,"TaskId":"`+task["TaskId"].(string)+`"}`)
	pcacctFail(t, ts, "CancelProfileUpdateTask", "{"+ident+`,"TaskId":"`+task["TaskId"].(string)+`"}`, http.StatusConflict, "ConflictException", "INCOMPATIBLE_PARTNER_PROFILE_TASK_STATE")

	srv.partnerCentralAccount.delay = 0
	pcbenOK(t, ts, pcacctAPI, "StartProfileUpdateTask", "{"+ident+`,"TaskDetails":`+details+"}")
	if got := pcbenOK(t, ts, pcacctAPI, "GetProfileUpdateTask", "{"+ident+"}"); got["Status"] != "SUCCEEDED" || got["EndedAt"] == nil {
		t.Fatalf("succeeded: %v", got)
	}
	if prof := pcbenOK(t, ts, pcacctAPI, "GetPartner", "{"+ident+"}")["Profile"].(map[string]any); prof["Description"] != "New" || prof["PrimarySolutionType"] != "CONSULTING_SERVICES" {
		t.Fatalf("profile applied: %v", prof)
	}
	// A logo that isn't an image fails review and leaves the profile alone.
	pcbenOK(t, ts, pcacctAPI, "StartProfileUpdateTask", "{"+ident+`,"TaskDetails":`+strings.Replace(strings.Replace(details, "logo.png", "logo.txt", 1), `"New"`, `"Bad"`, 1)+"}")
	failed := pcbenOK(t, ts, pcacctAPI, "GetProfileUpdateTask", "{"+ident+"}")
	if failed["Status"] != "FAILED" || failed["ErrorDetailList"].([]any)[0].(map[string]any)["Reason"] != "INVALID_LOGO_URL" {
		t.Fatalf("failed: %v", failed)
	}
	if prof := pcbenOK(t, ts, pcacctAPI, "GetPartner", "{"+ident+"}")["Profile"].(map[string]any); prof["Description"] != "New" {
		t.Fatalf("failed task changed the profile: %v", prof)
	}

	// Qualifications: associate, then disassociate.
	pcacctFail(t, ts, "StartQualificationsAssociationTask", "{"+ident+`,"PrimaryPartner":{"AccountId":"123456789012"}}`, http.StatusBadRequest, "ValidationException", "BUSINESS_VALIDATION_FAILED")
	pcacctFail(t, ts, "StartQualificationsAssociationTask", "{"+ident+`,"PrimaryPartner":{}}`, http.StatusBadRequest, "ValidationException", "")
	pcacctFail(t, ts, "StartQualificationsDisassociationTask", "{"+ident+`,"AssociatedPartner":{"AccountId":"210987654321"}}`, http.StatusBadRequest, "ValidationException", "BUSINESS_VALIDATION_FAILED")
	pcbenOK(t, ts, pcacctAPI, "StartQualificationsAssociationTask", "{"+ident+`,"PrimaryPartner":{"AccountId":"210987654321"}}`)
	if d := pcbenOK(t, ts, pcacctAPI, "GetQualificationsAssociationDetails", "{"+ident+"}"); d["Status"] != "ASSOCIATED" {
		t.Fatalf("details: %v", d)
	}
	if got := pcbenOK(t, ts, pcacctAPI, "GetQualificationsAssociationTask", "{"+ident+"}"); got["Status"] != "SUCCEEDED" {
		t.Fatalf("assoc task: %v", got)
	}
	pcacctFail(t, ts, "GetQualificationsDisassociationTask", "{"+ident+"}", http.StatusNotFound, "ResourceNotFoundException", "QUALIFICATIONS_DISASSOCIATION_TASK_NOT_FOUND")
	pcbenOK(t, ts, pcacctAPI, "StartQualificationsDisassociationTask", "{"+ident+`,"AssociatedPartner":{"AccountId":"210987654321"}}`)
	if d := pcbenOK(t, ts, pcacctAPI, "GetQualificationsAssociationDetails", "{"+ident+"}"); d["Status"] != "NOT_ASSOCIATED" {
		t.Fatalf("after disassociation: %v", d)
	}

	// Verification.
	pcacctFail(t, ts, "GetVerification", `{"VerificationType":"BUSINESS_VERIFICATION"}`, http.StatusNotFound, "ResourceNotFoundException", "VERIFICATION_NOT_FOUND")
	reg := pcbenOK(t, ts, pcacctAPI, "StartVerification", `{"VerificationDetails":{"RegistrantVerificationDetails":{}}}`)
	if reg["VerificationStatus"] != "PENDING_CUSTOMER_ACTION" {
		t.Fatalf("registrant: %v", reg)
	}
	biz := `{"ClientToken":"v1","VerificationDetails":{"BusinessVerificationDetails":{"LegalName":"Example","RegistrationId":"R1","CountryCode":"US"}}}`
	pcbenOK(t, ts, pcacctAPI, "StartVerification", biz)
	if got := pcbenOK(t, ts, pcacctAPI, "GetVerification", `{"VerificationType":"BUSINESS_VERIFICATION"}`); got["VerificationStatus"] != "SUCCEEDED" {
		t.Fatalf("business: %v", got)
	}
	pcbenOK(t, ts, pcacctAPI, "StartVerification", biz) // replay
	pcacctFail(t, ts, "StartVerification", strings.Replace(biz, `"v1"`, `"v2"`, 1), http.StatusConflict, "ConflictException", "ACCOUNT_ALREADY_VERIFIED")
	pcacctFail(t, ts, "StartVerification", `{"VerificationDetails":{}}`, http.StatusBadRequest, "ValidationException", "")
}

func TestPartnerCentralAccountStage1Connections(t *testing.T) {
	_, ts := newPcacctTestServer(t)
	invite := func(receiver, typ string) map[string]any {
		return pcbenOK(t, ts, pcacctAPI, "CreateConnectionInvitation", `{"Catalog":"AWS","ClientToken":"c-`+receiver+typ+`","ConnectionType":"`+typ+
			`","Email":"pat@example.com","Message":"hi","Name":"Pat","ReceiverIdentifier":"`+receiver+`"}`)
	}
	sent := invite("210987654321", "OPPORTUNITY_COLLABORATION")
	if sent["ParticipantType"] != "SENDER" || sent["Status"] != "PENDING" || sent["ExpiresAt"] == nil {
		t.Fatalf("sent: %v", sent)
	}
	pcacctFail(t, ts, "CreateConnectionInvitation", `{"Catalog":"AWS","ClientToken":"other","ConnectionType":"OPPORTUNITY_COLLABORATION","Email":"pat@example.com","Message":"hi","Name":"Pat","ReceiverIdentifier":"210987654321"}`,
		http.StatusConflict, "ConflictException", "DUPLICATE_CONNECTION_INVITATION")
	sentID := sent["Id"].(string)
	pcacctFail(t, ts, "AcceptConnectionInvitation", `{"Catalog":"AWS","ClientToken":"a0","Identifier":"`+sentID+`"}`, http.StatusConflict, "ConflictException", "INCOMPATIBLE_CONNECTION_INVITATION_RECEIVER")
	pcbenOK(t, ts, pcacctAPI, "CancelConnectionInvitation", `{"Catalog":"AWS","ClientToken":"x","Identifier":"`+sentID+`"}`)

	// An invitation to this account arrives as received and can be accepted.
	recv := invite(pcbenAccount, "SUBSIDIARY")
	if recv["ParticipantType"] != "RECEIVER" {
		t.Fatalf("received: %v", recv)
	}
	conn := pcbenOK(t, ts, pcacctAPI, "AcceptConnectionInvitation", `{"Catalog":"AWS","ClientToken":"a1","Identifier":"`+recv["Id"].(string)+`"}`)["Connection"].(map[string]any)
	connID := conn["Id"].(string)
	if conn["ConnectionTypes"].(map[string]any)["SUBSIDIARY"].(map[string]any)["Status"] != "ACTIVE" || !strings.Contains(conn["Arn"].(string), "::catalog/AWS/connection/") {
		t.Fatalf("connection: %v", conn)
	}
	if got := pcbenOK(t, ts, pcacctAPI, "GetConnectionInvitation", `{"Catalog":"AWS","Identifier":"`+recv["Id"].(string)+`"}`); got["Status"] != "ACCEPTED" || got["ConnectionId"] != connID {
		t.Fatalf("accepted invitation: %v", got)
	}
	pcacctFail(t, ts, "CreateConnectionInvitation", `{"Catalog":"AWS","ClientToken":"dup","ConnectionType":"SUBSIDIARY","Email":"pat@example.com","Message":"hi","Name":"Pat","ReceiverIdentifier":"`+pcbenAccount+`"}`,
		http.StatusConflict, "ConflictException", "DUPLICATE_CONNECTION")
	if list := pcbenOK(t, ts, pcacctAPI, "ListConnections", `{"Catalog":"AWS","ConnectionType":"SUBSIDIARY:ACTIVE"}`)["ConnectionSummaries"].([]any); len(list) != 1 {
		t.Fatalf("list connections: %v", list)
	}
	cancel := `{"Catalog":"AWS","ClientToken":"cc","Identifier":"` + connID + `","ConnectionType":"SUBSIDIARY","Reason":"done"}`
	got := pcbenOK(t, ts, pcacctAPI, "CancelConnection", cancel)
	if typ := got["ConnectionTypes"].(map[string]any)["SUBSIDIARY"].(map[string]any); typ["Status"] != "CANCELED" || typ["CanceledBy"] != pcbenAccount {
		t.Fatalf("cancel: %v", got)
	}
	pcacctFail(t, ts, "CancelConnection", cancel, http.StatusConflict, "ConflictException", "INCOMPATIBLE_CONNECTION_STATE")
	pcacctFail(t, ts, "GetConnection", `{"Catalog":"AWS","Identifier":"pac-0000000000000"}`, http.StatusNotFound, "ResourceNotFoundException", "CONNECTION_NOT_FOUND")

	rej := invite(pcbenAccount, "OPPORTUNITY_COLLABORATION")
	pcbenOK(t, ts, pcacctAPI, "RejectConnectionInvitation", `{"Catalog":"AWS","ClientToken":"r","Identifier":"`+rej["Id"].(string)+`"}`)
	pcacctFail(t, ts, "AcceptConnectionInvitation", `{"Catalog":"AWS","ClientToken":"a2","Identifier":"`+rej["Id"].(string)+`"}`, http.StatusConflict, "ConflictException", "INCOMPATIBLE_CONNECTION_INVITATION_STATE")
	if list := pcbenOK(t, ts, pcacctAPI, "ListConnectionInvitations", `{"Catalog":"AWS","ParticipantType":"RECEIVER"}`)["ConnectionInvitationSummaries"].([]any); len(list) != 2 {
		t.Fatalf("received invitations: %v", list)
	}

	// Preferences are revisioned and gate invitations to this account.
	prefs := pcbenOK(t, ts, pcacctAPI, "GetConnectionPreferences", `{"Catalog":"AWS"}`)
	if prefs["AccessType"] != "ALLOW_ALL" || prefs["Revision"] != float64(1) {
		t.Fatalf("prefs: %v", prefs)
	}
	pcacctFail(t, ts, "UpdateConnectionPreferences", `{"Catalog":"AWS","Revision":5,"AccessType":"DENY_ALL"}`, http.StatusConflict, "ConflictException", "INCOMPATIBLE_CONNECTION_PREFERENCES_REVISION")
	pcacctFail(t, ts, "UpdateConnectionPreferences", `{"Catalog":"AWS","Revision":1,"AccessType":"DENY_ALL","ExcludedParticipantIdentifiers":["x"]}`, http.StatusBadRequest, "ValidationException", "BUSINESS_VALIDATION_FAILED")
	if up := pcbenOK(t, ts, pcacctAPI, "UpdateConnectionPreferences", `{"Catalog":"AWS","Revision":1,"AccessType":"DENY_ALL"}`); up["Revision"] != float64(2) {
		t.Fatalf("update prefs: %v", up)
	}
	pcacctFail(t, ts, "CreateConnectionInvitation", `{"Catalog":"AWS","ClientToken":"deny","ConnectionType":"SUBSIDIARY","Email":"pat@example.com","Message":"hi","Name":"Pat","ReceiverIdentifier":"`+pcbenAccount+`"}`,
		http.StatusConflict, "ConflictException", "INCOMPATIBLE_CONNECTION_INVITATION_RECEIVER")
	pcacctFail(t, ts, "CreateConnectionInvitation", `{"Catalog":"AWS","ClientToken":"bad","ConnectionType":"SUBSIDIARY","Email":"pat@example.com","Message":"hi","Name":"Pat","ReceiverIdentifier":"abc"}`,
		http.StatusBadRequest, "ValidationException", "")
}

func TestPartnerCentralAccountStage1Routing(t *testing.T) {
	_, ts := newPcacctTestServer(t)
	pcbenOK(t, ts, pcacctAPI, "ListPartners", `{"Catalog":"AWS"}`)
	// Partner Central Selling keeps its traffic, including PartnerCentralAccount
	// targets signed for it.
	resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte(`{"Catalog":"AWS"}`), map[string]string{
		"Content-Type": "application/x-amz-json-1.0", "X-Amz-Target": "AWSPartnerCentralSelling.ListOpportunities"}, "partnercentral-selling")
	if body := mustBody(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "OpportunitySummaries") {
		t.Fatalf("selling: %d %s", resp.StatusCode, body)
	}
	resp = signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte(`{"Catalog":"AWS"}`), map[string]string{
		"Content-Type": "application/x-amz-json-1.0", "X-Amz-Target": pcacctAPI.prefix + "ListPartners"}, "partnercentral-selling")
	if body := mustBody(t, resp); strings.Contains(string(body), "PartnerSummaryList") {
		t.Fatalf("selling-signed request was served as Account: %s", body)
	}
	// Benefits and Channel keep theirs.
	if out := pcbenOK(t, ts, pcbenAPI, "ListBenefits", `{"Catalog":"AWS"}`); out["BenefitSummaries"] == nil {
		t.Fatalf("benefits: %v", out)
	}
	if out := pcbenOK(t, ts, pcchanAPI, "ListProgramManagementAccounts", `{"catalog":"AWS"}`); out["items"] == nil {
		t.Fatalf("channel: %v", out)
	}
	big := `{"Catalog":"AWS","NextToken":"` + strings.Repeat("x", pcbenMaxBody) + `"}`
	pcbenFail(t, ts, pcacctAPI, "ListPartners", big, http.StatusBadRequest, "ValidationException")
}
