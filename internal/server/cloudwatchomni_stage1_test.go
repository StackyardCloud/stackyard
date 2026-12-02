package server

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

const cwoTestIDC = "arn:aws:sso:::instance/ssoins-1234567890abcdef"

func TestCloudWatchOmniStage1DomainsSpacesAndGrants(t *testing.T) {
	_, ts := newOmniTestServer(t)
	call := func(op string, in map[string]any) map[string]any { return cborOK(t, ts, cwoAPI, op, in) }
	fail := func(op string, in map[string]any, status int) string {
		name, _ := cborFail(t, ts, cwoAPI, op, in, status)
		return name
	}

	// IDC is listed exactly when an Identity Center instance is configured.
	if n := fail("CreateDomain", map[string]any{"name": "bad", "identityProviders": []any{"IDC"}}, http.StatusBadRequest); n != "ValidationException" {
		t.Fatalf("IDC without instance: %s", n)
	}
	idc := map[string]any{"identityCenterConfiguration": map[string]any{"identityCenterInstanceArn": cwoTestIDC}}
	d := call("CreateDomain", map[string]any{"name": "obs", "identityProviders": []any{"IAM", "IDC"},
		"identityProviderConfiguration": idc, "clientToken": "tok-1"})["domain"].(map[string]any)
	domainID := d["domainId"].(string)
	if !strings.HasPrefix(domainID, "d-") || d["status"] != "ACTIVE" || len(d["identityProviders"].([]any)) != 2 ||
		!strings.Contains(d["identityCenterApplicationArn"].(string), "ssoins-1234567890abcdef") || !strings.HasPrefix(d["domainEndpointUrl"].(string), "https://"+domainID) {
		t.Fatalf("domain: %v", d)
	}
	// Token replay returns the same domain; reuse with other input conflicts.
	if again := call("CreateDomain", map[string]any{"name": "obs", "identityProviders": []any{"IAM", "IDC"},
		"identityProviderConfiguration": idc, "clientToken": "tok-1"})["domain"].(map[string]any); again["domainId"] != domainID {
		t.Fatalf("token replay: %v", again)
	}
	if n := fail("CreateDomain", map[string]any{"name": "obs2", "identityProviders": []any{"IAM"}, "clientToken": "tok-1"}, http.StatusConflict); n != "ConflictException" {
		t.Fatalf("token reuse: %s", n)
	}
	if n := fail("CreateDomain", map[string]any{"name": "obs", "identityProviders": []any{"IAM"}}, http.StatusConflict); n != "ConflictException" {
		t.Fatalf("duplicate name: %s", n)
	}
	// Dropping IDC must drop the instance too.
	if n := fail("UpdateDomain", map[string]any{"domainId": domainID, "identityProviders": []any{"IAM"}}, http.StatusBadRequest); n != "ValidationException" {
		t.Fatalf("update keeps instance without IDC: %s", n)
	}
	if u := call("UpdateDomain", map[string]any{"domainId": domainID, "name": "obs-renamed"})["domain"].(map[string]any); u["name"] != "obs-renamed" {
		t.Fatalf("rename: %v", u)
	}

	// Organization domains are their own kind.
	org := call("CreateDomainForOrganization", map[string]any{"name": "org", "identityProviders": []any{"IAM"},
		"domainAccessRoleArn": "arn:aws:iam::123456789012:role/OrgAccess"})["organizationDomain"].(map[string]any)
	orgID := org["domainId"].(string)
	if org["organizationId"] != cwoOrgID || org["ownerAccountId"] != cwoAccount {
		t.Fatalf("org domain: %v", org)
	}
	if n := fail("GetDomain", map[string]any{"domainId": orgID}, http.StatusNotFound); n != "ResourceNotFoundException" {
		t.Fatalf("org domain via GetDomain: %s", n)
	}
	if items := call("ListDomains", map[string]any{})["items"].([]any); len(items) != 1 {
		t.Fatalf("ListDomains lists account domains only: %v", items)
	}

	// Spaces.
	space := call("CreateSpace", map[string]any{"name": "prod", "domainId": domainID, "dataAccessRoleArn": "arn:aws:iam::123456789012:role/Data"})["space"].(map[string]any)
	spaceID := space["spaceId"].(string)
	if space["domainArn"] != d["domainArn"] || space["encryptionConfiguration"].(map[string]any)["encryptionStrategy"] != "AWS_OWNED" {
		t.Fatalf("space: %v", space)
	}
	if n := fail("CreateSpace", map[string]any{"name": "prod", "domainId": domainID, "dataAccessRoleArn": "arn:aws:iam::123456789012:role/Data"}, http.StatusConflict); n != "ConflictException" {
		t.Fatalf("duplicate space: %s", n)
	}
	if n := fail("CreateSpace", map[string]any{"name": "kms", "domainId": domainID, "dataAccessRoleArn": "arn:aws:iam::123456789012:role/Data",
		"encryptionConfiguration": map[string]any{"encryptionStrategy": "CUSTOMER_MANAGED"}}, http.StatusBadRequest); n != "ValidationException" {
		t.Fatalf("CMK without key: %s", n)
	}
	orgSpace := call("CreateSpace", map[string]any{"name": "shared", "domainId": orgID, "dataAccessRoleArn": "arn:aws:iam::123456789012:role/Data"})["space"].(map[string]any)
	if items := call("ListSpacesForOrganization", map[string]any{})["items"].([]any); len(items) != 1 || items[0].(map[string]any)["spaceId"] != orgSpace["spaceId"] {
		t.Fatalf("org spaces: %v", items)
	}
	if items := call("ListSpaces", map[string]any{"domainId": domainID})["items"].([]any); len(items) != 1 {
		t.Fatalf("spaces: %v", items)
	}
	// A domain with spaces can't be deleted.
	if n := fail("DeleteDomain", map[string]any{"domainId": domainID}, http.StatusConflict); n != "ConflictException" {
		t.Fatalf("delete busy domain: %s", n)
	}

	// Profiles and grants.
	profile := call("CreateAccessProfile", map[string]any{"spaceId": spaceID, "name": "runner"})["accessProfile"].(map[string]any)
	profileID := profile["profileId"].(string)
	grant := func(principal map[string]any, permission string, scoped []any) (int, map[string]any) {
		in := map[string]any{"domainId": domainID, "spaceId": spaceID, "name": fmt.Sprintf("g%d", len(principal)+len(permission)+len(scoped)*7), "principal": principal, "permission": permission}
		if scoped != nil {
			in["scopedActions"] = scoped
		}
		return cborCall(t, ts, cwoAPI, "CreateAccessGrant", in)
	}
	if status, out := grant(map[string]any{"principalType": "ACCESS_PROFILE", "principalId": "ap-missing"}, "READ", nil); status != http.StatusNotFound {
		t.Fatalf("grant to missing profile: %d %v", status, out)
	}
	if status, out := grant(map[string]any{"principalType": "IAM_ROLE", "principalId": "arn:aws:iam::123456789012:role/R"}, "CUSTOM", nil); status != http.StatusBadRequest {
		t.Fatalf("CUSTOM without scoped actions: %d %v", status, out)
	}
	status, out := grant(map[string]any{"principalType": "ACCESS_PROFILE", "principalId": profileID}, "CUSTOM",
		[]any{map[string]any{"actions": []any{"logs:StartQuery"}, "resources": []any{map[string]any{"resourceType": "DataSet"}}}})
	if status != http.StatusOK {
		t.Fatalf("grant to profile: %d %v", status, out)
	}
	grantID := out["accessGrant"].(map[string]any)["grantId"].(string)
	if g := call("GetAccessGrant", map[string]any{"grantId": grantID})["accessGrant"].(map[string]any); g["permission"] != "CUSTOM" || len(g["scopedActions"].([]any)) != 1 || g["createdBy"] != cwoCaller {
		t.Fatalf("grant: %v", g)
	}
	if items := call("ListAccessGrants", map[string]any{"principalType": "ACCESS_PROFILE"})["items"].([]any); len(items) != 1 {
		t.Fatalf("grants by principal type: %v", items)
	}
	// Deleting the profile drops grants made to it.
	call("DeleteAccessProfile", map[string]any{"spaceId": spaceID, "profileId": profileID})
	if n := fail("GetAccessGrant", map[string]any{"grantId": grantID}, http.StatusNotFound); n != "ResourceNotFoundException" {
		t.Fatalf("grant after profile delete: %s", n)
	}

	// Organization grants need an organization domain.
	orgGrant := map[string]any{"domainId": domainID, "name": "admins", "permission": "ADMIN",
		"principal": map[string]any{"principalType": "IAM_ROLE", "principalId": "arn:aws:iam::123456789012:role/Admin"}}
	if n := fail("CreateDomainAccessGrantForOrganization", orgGrant, http.StatusNotFound); n != "ResourceNotFoundException" {
		t.Fatalf("org grant on account domain: %s", n)
	}
	orgGrant["domainId"] = orgID
	og := call("CreateDomainAccessGrantForOrganization", orgGrant)["accessGrant"].(map[string]any)
	if items := call("ListDomainAccessGrantsForOrganization", map[string]any{"domainId": orgID})["items"].([]any); len(items) != 1 {
		t.Fatalf("org grants: %v", items)
	}
	call("DeleteDomainAccessGrantForOrganization", map[string]any{"grantId": og["grantId"]})

	// Identity Center search, deep links and credentials.
	if res := call("SearchPrincipals", map[string]any{"domainId": domainID, "searchQuery": "sre"})["results"].([]any); len(res) != 1 || res[0].(map[string]any)["principalType"] != "GROUP" {
		t.Fatalf("search: %v", res)
	}
	if n := fail("SearchPrincipals", map[string]any{"domainId": orgID, "searchQuery": "a"}, http.StatusBadRequest); n != "ValidationException" {
		t.Fatalf("search without IDC: %s", n)
	}
	link := call("CreateOneTimeDeepLinkCode", map[string]any{"domainId": domainID, "ttlSeconds": 120})
	if !strings.Contains(link["deepLinkUrl"].(string), link["code"].(string)) {
		t.Fatalf("deep link: %v", link)
	}
	creds := call("GetSpaceDataAccess", map[string]any{"spaceId": spaceID, "targetScopes": []any{map[string]any{"actions": []any{"logs:StartQuery", "s3:GetObject"}}}})["credentials"].(map[string]any)
	if !strings.HasPrefix(creds["accessKeyId"].(string), "ASIA") || creds["sessionToken"] == "" {
		t.Fatalf("credentials: %v", creds)
	}
	if n := fail("GetSpaceDataAccess", map[string]any{"spaceId": spaceID, "targetScopes": []any{map[string]any{"actions": []any{"s3:GetObject"}}}}, http.StatusForbidden); n != "AccessDeniedException" {
		t.Fatalf("nothing grantable: %s", n)
	}
	if n := fail("GetSpaceCredentialsForOrganization", map[string]any{"context": map[string]any{"spaceId": spaceID}, "credentialType": "SPACE_OPERATION"}, http.StatusNotFound); n != "ResourceNotFoundException" {
		t.Fatalf("org credentials for account space: %s", n)
	}
	call("GetSpaceCredentialsForOrganization", map[string]any{"context": map[string]any{"spaceId": orgSpace["spaceId"]}, "credentialType": "SPACE_OPERATION"})

	// Deleting a space removes its contents; then the domain can go.
	call("DeleteSpace", map[string]any{"spaceId": spaceID})
	call("DeleteDomain", map[string]any{"domainId": domainID})
	if n := fail("GetSpace", map[string]any{"spaceId": spaceID}, http.StatusNotFound); n != "ResourceNotFoundException" {
		t.Fatalf("deleted space: %s", n)
	}
}

func TestCloudWatchOmniStage1Caps(t *testing.T) {
	_, ts := newOmniTestServer(t)
	for i := 0; i < cwoMaxDomains; i++ {
		cborOK(t, ts, cwoAPI, "CreateDomain", map[string]any{"name": fmt.Sprintf("d%03d", i), "identityProviders": []any{"IAM"}})
	}
	if name, _ := cborFail(t, ts, cwoAPI, "CreateDomain", map[string]any{"name": "one-more", "identityProviders": []any{"IAM"}}, http.StatusPaymentRequired); name != "ServiceQuotaExceededException" {
		t.Fatalf("domain cap: %s", name)
	}
	tags := map[string]any{}
	for i := 0; i <= cwoMaxTags; i++ {
		tags[fmt.Sprintf("k%d", i)] = "v"
	}
	if name, _ := cborFail(t, ts, cwoAPI, "CreateDomain", map[string]any{"name": "tagged", "identityProviders": []any{"IAM"}, "tags": tags}, http.StatusBadRequest); name != "ValidationException" {
		t.Fatalf("tag cap: %s", name)
	}
	// Paging tokens are checked.
	if name, _ := cborFail(t, ts, cwoAPI, "ListDomains", map[string]any{"nextToken": "999999"}, http.StatusBadRequest); name != "ValidationException" {
		t.Fatalf("bad token: %s", name)
	}
	page := cborOK(t, ts, cwoAPI, "ListDomains", map[string]any{"maxResults": 15})
	if len(page["items"].([]any)) != 15 || page["nextToken"] != "15" {
		t.Fatalf("page: %v", page["nextToken"])
	}
}
