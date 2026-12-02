package server

// AWS Compute Optimizer Automation operations sourced from:
// https://docs.aws.amazon.com/compute-optimizer/latest/APIReference/API_Operations_Compute_Optimizer_Automation.html
var coaOperations = []cborOperation{
	{Name: "AssociateAccounts"},
	{Name: "CreateAutomationRule"},
	{Name: "DeleteAutomationRule"},
	{Name: "DeleteOrganizationEnrollmentConfiguration"},
	{Name: "DisassociateAccounts"},
	{Name: "GetAutomationEvent"},
	{Name: "GetAutomationRule"},
	{Name: "GetEnrollmentConfiguration"},
	{Name: "ListAccounts"},
	{Name: "ListAutomationEventSteps"},
	{Name: "ListAutomationEventSummaries"},
	{Name: "ListAutomationEvents"},
	{Name: "ListAutomationRulePreview"},
	{Name: "ListAutomationRulePreviewSummaries"},
	{Name: "ListAutomationRules"},
	{Name: "ListOrganizationEnrollmentConfigurations"},
	{Name: "ListOrganizationalUnits"},
	{Name: "ListRecommendedActionSummaries"},
	{Name: "ListRecommendedActions"},
	{Name: "ListTagsForResource"},
	{Name: "PutOrganizationEnrollmentConfiguration"},
	{Name: "RollbackAutomationEvent"},
	{Name: "StartAutomationEvent"},
	{Name: "TagResource"},
	{Name: "UntagResource"},
	{Name: "UpdateAutomationRule"},
	{Name: "UpdateEnrollmentConfiguration"},
}
