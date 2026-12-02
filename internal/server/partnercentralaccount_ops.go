package server

type pcacctOperation struct{ Name string }

// Operations sourced from:
// https://docs.aws.amazon.com/partner-central/latest/APIReference/API_Operations.html (API_account_*)
var pcacctOperations = []pcacctOperation{
	{Name: "AcceptConnectionInvitation"},
	{Name: "AssociateAwsTrainingCertificationEmailDomain"},
	{Name: "CancelConnection"},
	{Name: "CancelConnectionInvitation"},
	{Name: "CancelProfileUpdateTask"},
	{Name: "CreateConnectionInvitation"},
	{Name: "CreatePartner"},
	{Name: "DisassociateAwsTrainingCertificationEmailDomain"},
	{Name: "GetAllianceLeadContact"},
	{Name: "GetConnection"},
	{Name: "GetConnectionInvitation"},
	{Name: "GetConnectionPreferences"},
	{Name: "GetPartner"},
	{Name: "GetProfileUpdateTask"},
	{Name: "GetProfileVisibility"},
	{Name: "GetQualificationsAssociationDetails"},
	{Name: "GetQualificationsAssociationTask"},
	{Name: "GetQualificationsDisassociationTask"},
	{Name: "GetVerification"},
	{Name: "ListConnectionInvitations"},
	{Name: "ListConnections"},
	{Name: "ListPartners"},
	{Name: "ListTagsForResource"},
	{Name: "PutAllianceLeadContact"},
	{Name: "PutProfileVisibility"},
	{Name: "RejectConnectionInvitation"},
	{Name: "SendEmailVerificationCode"},
	{Name: "StartProfileUpdateTask"},
	{Name: "StartQualificationsAssociationTask"},
	{Name: "StartQualificationsDisassociationTask"},
	{Name: "StartVerification"},
	{Name: "TagResource"},
	{Name: "UntagResource"},
	{Name: "UpdateConnectionPreferences"},
}
