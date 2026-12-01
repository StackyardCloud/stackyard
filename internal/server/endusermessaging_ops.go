package server

// AWS End User Messaging operations, from the AWS CLI 2.42.1 model
// (botocore/data/endusermessaging/2026-09-21/service-2.json).
var eumOperations = []slrOp{
	{Name: "CreateBrandProfile", Method: "POST", URI: "/v1/brand-profiles"},
	{Name: "CreateBrandProfileAttributes", Method: "POST", URI: "/v1/brand-profiles/{brandProfileId}/attributes"},
	{Name: "CreateBrandProfileFromRegistration", Method: "POST", URI: "/v1/brand-profiles/create-from-registration"},
	{Name: "CreateNotifyCodeConfiguration", Method: "POST", URI: "/v1/notify-code-configurations"},
	{Name: "CreateRegistrationsFromBrandProfile", Method: "POST", URI: "/v1/brand-profiles/{brandProfileId}/create-registrations"},
	{Name: "DeleteBrandProfile", Method: "DELETE", URI: "/v1/brand-profiles/{brandProfileId+}"},
	{Name: "DeleteBrandProfileAttribute", Method: "DELETE", URI: "/v1/brand-profiles/{brandProfileId}/attributes/{attributeName}"},
	{Name: "DeleteNotifyCodeConfiguration", Method: "DELETE", URI: "/v1/notify-code-configurations/{notifyCodeConfigurationId+}"},
	{Name: "GetBrandProfile", Method: "GET", URI: "/v1/brand-profiles/{brandProfileId+}"},
	{Name: "GetBrandProfileAttribute", Method: "GET", URI: "/v1/brand-profiles/{brandProfileId}/attributes/{attributeName}"},
	{Name: "GetJob", Method: "GET", URI: "/v1/jobs/{jobId}"},
	{Name: "GetNotifyCodeConfiguration", Method: "GET", URI: "/v1/notify-code-configurations/{notifyCodeConfigurationId+}"},
	{Name: "ListBrandProfileAttributes", Method: "GET", URI: "/v1/brand-profiles/{brandProfileId}/attributes"},
	{Name: "ListBrandProfiles", Method: "GET", URI: "/v1/brand-profiles"},
	{Name: "ListJobs", Method: "GET", URI: "/v1/jobs"},
	{Name: "ListNotifyCodeConfigurations", Method: "GET", URI: "/v1/notify-code-configurations"},
	{Name: "ListRegistrationsFromBrandProfile", Method: "GET", URI: "/v1/brand-profiles/{brandProfileId}/registrations"},
	{Name: "ListTagsForResource", Method: "GET", URI: "/v1/tags/{resourceArn}"},
	{Name: "SendNotifyCodeVerification", Method: "POST", URI: "/v1/notify-code-verifications/send"},
	{Name: "TagResource", Method: "POST", URI: "/v1/tags/{resourceArn}"},
	{Name: "UntagResource", Method: "DELETE", URI: "/v1/tags/{resourceArn}"},
	{Name: "UpdateBrandProfile", Method: "PUT", URI: "/v1/brand-profiles/{brandProfileId+}"},
	{Name: "UpdateBrandProfileAttribute", Method: "PUT", URI: "/v1/brand-profiles/{brandProfileId}/attributes/{attributeName}"},
	{Name: "UpdateBrandProfileFromRegistration", Method: "POST", URI: "/v1/brand-profiles/{brandProfileId}/update-from-registration"},
	{Name: "UpdateNotifyCodeConfiguration", Method: "PUT", URI: "/v1/notify-code-configurations/{notifyCodeConfigurationId+}"},
	{Name: "UpdateRegistrationsFromBrandProfile", Method: "POST", URI: "/v1/brand-profiles/{brandProfileId}/update-registrations"},
	{Name: "ValidateNotifyCodeVerification", Method: "POST", URI: "/v1/notify-code-verifications/validate"},
}
