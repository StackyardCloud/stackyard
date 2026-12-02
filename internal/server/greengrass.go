package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// AWS IoT Greengrass V1: REST JSON signed "greengrass". IoT Greengrass V2
// (iotgreengrass.go) signs the same name and is routed after this, so this
// router claims only routes V2 never uses: V1 operations under /greengrass/
// (V2 lives under /greengrass/v2/) and /tags/ for V1 ARNs, whose resource
// part starts with /greengrass/ (V2 ARNs name components:, coreDevices: or
// deployments:). The service role and connectivity info routes are the same
// in both APIs with the same wire shapes: V2's router keeps them and hands
// them to ggv1Serve, so both APIs see one account-level state.
//
// Requests are decoded by ccmpDecode (connectcampaigns_rest.go) against the
// slim V1 model; state lives in greengrass_store.go and greengrass_deploy.go.

const ggv1Principal = "greengrass.amazonaws.com"

var ggv1API = &ccmpAPI{
	signing: "greengrass", badRequest: "BadRequestException",
	model: awsmodels.GreengrassModel, ops: ggv1Operations,
}

// ggv1SharedOps have the same route in V1 and V2; V2's router serves them
// through ggv1Serve.
var ggv1SharedOps = map[string]bool{
	"AssociateServiceRoleToAccount":      true,
	"DisassociateServiceRoleFromAccount": true,
	"GetServiceRoleForAccount":           true,
	"GetConnectivityInfo":                true,
	"UpdateConnectivityInfo":             true,
}

type ggv1Handler func(s *Server, in map[string]any) (map[string]any, *ccmpErr)

var ggv1Handlers = map[string]ggv1Handler{
	"AssociateRoleToGroup":                (*Server).ggv1AssociateGroupRole,
	"AssociateServiceRoleToAccount":       (*Server).ggv1AssociateServiceRole,
	"CreateDeployment":                    (*Server).ggv1CreateDeployment,
	"CreateGroupCertificateAuthority":     (*Server).ggv1CreateCA,
	"CreateSoftwareUpdateJob":             (*Server).ggv1CreateUpdateJob,
	"DisassociateRoleFromGroup":           (*Server).ggv1DisassociateGroupRole,
	"DisassociateServiceRoleFromAccount":  (*Server).ggv1DisassociateServiceRole,
	"GetAssociatedRole":                   (*Server).ggv1GetGroupRole,
	"GetBulkDeploymentStatus":             (*Server).ggv1GetBulk,
	"GetConnectivityInfo":                 (*Server).ggv1GetConnectivity,
	"GetDeploymentStatus":                 (*Server).ggv1GetDeployment,
	"GetGroupCertificateAuthority":        (*Server).ggv1GetCA,
	"GetGroupCertificateConfiguration":    (*Server).ggv1GetCertConfig,
	"GetServiceRoleForAccount":            (*Server).ggv1GetServiceRole,
	"GetThingRuntimeConfiguration":        (*Server).ggv1GetRuntime,
	"ListBulkDeploymentDetailedReports":   (*Server).ggv1ListBulkReports,
	"ListBulkDeployments":                 (*Server).ggv1ListBulks,
	"ListDeployments":                     (*Server).ggv1ListDeployments,
	"ListGroupCertificateAuthorities":     (*Server).ggv1ListCAs,
	"ListTagsForResource":                 (*Server).ggv1ListTags,
	"ResetDeployments":                    (*Server).ggv1ResetDeployments,
	"StartBulkDeployment":                 (*Server).ggv1StartBulk,
	"StopBulkDeployment":                  (*Server).ggv1StopBulk,
	"TagResource":                         (*Server).ggv1TagResource,
	"UntagResource":                       (*Server).ggv1UntagResource,
	"UpdateConnectivityInfo":              (*Server).ggv1UpdateConnectivity,
	"UpdateGroupCertificateConfiguration": (*Server).ggv1UpdateCertConfig,
	"UpdateThingRuntimeConfiguration":     (*Server).ggv1UpdateRuntime,
}

// The group and the seven definition kinds share one implementation; their
// eight operations each are registered here.
func init() {
	for _, k := range ggv1Kinds {
		ggv1Handlers["Create"+k.Name] = func(s *Server, in map[string]any) (map[string]any, *ccmpErr) { return s.ggv1Create(k, in) }
		ggv1Handlers["Create"+k.Name+"Version"] = func(s *Server, in map[string]any) (map[string]any, *ccmpErr) {
			return s.ggv1CreateVersion(k, in)
		}
		ggv1Handlers["Delete"+k.Name] = func(s *Server, in map[string]any) (map[string]any, *ccmpErr) {
			return s.ggv1.remove(k, ccmpStr(in, k.Name+"Id"))
		}
		ggv1Handlers["Get"+k.Name] = func(s *Server, in map[string]any) (map[string]any, *ccmpErr) {
			return s.ggv1.get(k, ccmpStr(in, k.Name+"Id"))
		}
		ggv1Handlers["Get"+k.Name+"Version"] = func(s *Server, in map[string]any) (map[string]any, *ccmpErr) {
			return s.ggv1.getVersion(k, ccmpStr(in, k.Name+"Id"), ccmpStr(in, k.Name+"VersionId"))
		}
		ggv1Handlers["List"+k.Name+"s"] = func(s *Server, in map[string]any) (map[string]any, *ccmpErr) { return s.ggv1.list(k, in) }
		ggv1Handlers["List"+k.Name+"Versions"] = func(s *Server, in map[string]any) (map[string]any, *ccmpErr) {
			return s.ggv1.listVersions(k, ccmpStr(in, k.Name+"Id"), in)
		}
		ggv1Handlers["Update"+k.Name] = func(s *Server, in map[string]any) (map[string]any, *ccmpErr) {
			name := ccmpStr(in, "Name")
			if len(name) > ggv1MaxName {
				return nil, ggv1Bad("Name must be at most %d characters", ggv1MaxName)
			}
			return s.ggv1.rename(k, ccmpStr(in, k.Name+"Id"), name)
		}
	}
}

func (s *Server) handleGreengrassRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	if !ggv1Claims(r) {
		return false
	}
	s.ggv1Serve(w, r)
	return true
}

// ggv1Claims reports whether r is a V1 request on a route V2 never uses.
func ggv1Claims(r *http.Request) bool {
	hint := sigV4ServiceHint(r)
	if hint != "greengrass" && !(hint == "" && strings.HasPrefix(strings.ToLower(r.Host), "greengrass.")) {
		return false
	}
	path := rawRequestPath(r)
	if rest, ok := strings.CutPrefix(path, "/tags/"); ok {
		arn, err := url.PathUnescape(rest)
		return err == nil && ggv1IsV1ARN(arn)
	}
	if strings.HasPrefix(path, "/greengrass/v2/") {
		return false
	}
	op, _, ok := ccmpRoute(ggv1Operations, r.Method, path)
	return ok && !ggv1SharedOps[op.Name]
}

// ggv1IsV1ARN reports whether arn names a V1 resource
// (arn:aws:greengrass:region:account:/greengrass/...).
func ggv1IsV1ARN(arn string) bool {
	parts := strings.SplitN(arn, ":", 6)
	return len(parts) == 6 && parts[2] == "greengrass" && strings.HasPrefix(parts[5], "/greengrass/")
}

// ggv1Serve decodes, runs and answers one V1 operation.
func (s *Server) ggv1Serve(w http.ResponseWriter, r *http.Request) {
	op, in, cerr := s.ccmpDecode(r, ggv1API)
	var out map[string]any
	if cerr == nil {
		if op.Name == "StartBulkDeployment" {
			in = s.withS3Caller(in, r)
		}
		out, cerr = ggv1Handlers[op.Name](s, in)
	}
	if cerr != nil {
		respondGgv1Error(w, cerr)
		return
	}
	status := http.StatusOK
	if op.Status != 0 {
		status = op.Status
	}
	model := ggv1API.model()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if status != http.StatusNoContent {
		body, _ := json.Marshal(model.Conform(model.Operations[op.Name].Output, out))
		_, _ = w.Write(body)
	}
}

func respondGgv1Error(w http.ResponseWriter, e *ccmpErr) {
	body, _ := json.Marshal(map[string]string{"Message": e.msg})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-ErrorType", e.code)
	w.WriteHeader(e.status)
	_, _ = w.Write(body)
}

func ggv1Bad(format string, args ...any) *ccmpErr {
	return ccmpNewErr(http.StatusBadRequest, "BadRequestException", format, args...)
}

func ggv1NotFound(format string, args ...any) *ccmpErr {
	return ccmpNewErr(http.StatusNotFound, "IdNotFoundException", format, args...)
}

// ggv1PageOf slices n items by the request's NextToken and MaxResults (a
// string in this API).
func ggv1PageOf(in map[string]any, n int) (int, int, string, *ccmpErr) {
	limit := ggv1MaxPage
	if raw := ccmpStr(in, "MaxResults"); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 32)
		if err != nil || v < 1 {
			return 0, 0, "", ggv1Bad("MaxResults must be a positive integer")
		}
		limit = int(min(v, ggv1MaxPage))
	}
	return ccmpPage(ggv1API, ccmpStr(in, "NextToken"), limit, n)
}

var (
	ggv1ThingARN      = regexp.MustCompile(`^arn:aws[a-z-]*:iot:[a-z0-9-]+:\d{12}:thing/[a-zA-Z0-9:_-]{1,128}$`)
	ggv1ThingGroupARN = regexp.MustCompile(`^arn:aws[a-z-]*:iot:[a-z0-9-]+:\d{12}:thinggroup/[a-zA-Z0-9:_-]{1,128}$`)
	ggv1CertARN       = regexp.MustCompile(`^arn:aws[a-z-]*:iot:[a-z0-9-]+:\d{12}:cert/[a-zA-Z0-9]{1,64}$`)
	ggv1ConnectorARN  = regexp.MustCompile(`^arn:aws[a-z-]*:greengrass:[a-z0-9-]+::/connectors/[a-zA-Z0-9]{1,128}/versions/[0-9]{1,8}$`)
)

// ggv1CheckRole checks an IAM role ARN against the IAM store.
func (s *Server) ggv1CheckRole(member, arn string) *ccmpErr {
	if !strings.Contains(arn, ":role/") || !s.iam.sginPrincipalExists(arn) {
		return ggv1Bad("%s is not an existing IAM role", member)
	}
	return nil
}

// ggv1CheckLambda checks a Greengrass function ARN against the Lambda store:
// Greengrass runs a published version or alias, never $LATEST.
// AWS-managed system functions (arn:aws:lambda:::function:GG...) such as
// GGIPDetector are accepted as they are.
func (s *Server) ggv1CheckLambda(arn string) *ccmpErr {
	if strings.HasPrefix(arn, "arn:aws:lambda:::function:GG") {
		return nil
	}
	parts := strings.Split(arn, ":")
	if len(parts) != 8 || parts[2] != "lambda" || parts[5] != "function" || parts[7] == "" || parts[7] == "$LATEST" {
		return ggv1Bad("FunctionArn must be a Lambda function ARN qualified by a version or alias")
	}
	if _, _, err := s.lambda.GetFunction(parts[6], parts[7]); err != nil {
		return ggv1Bad("Lambda function %s does not exist", arn)
	}
	return nil
}
