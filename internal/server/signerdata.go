package server

import (
	"errors"
	"net/http"
	"strings"

	"github.com/stackyard/stackyard/internal/awsmodels"
	signersvc "github.com/stackyard/stackyard/internal/services/signer"
)

// AWS Signer Data Plane: REST JSON signed signer, served at data-signer.*.
// GetRevocationStatus is the same request as the control plane's
// GetRevocationStatus (same path, same signing name), so this router claims
// only requests sent to the data-signer host and the Signer router keeps
// everything else.
//
// Revocation is read from the Signer store (each call there takes and
// releases the Signer lock; this service keeps no state and takes no lock of
// its own): a signing profile revocation applies to signatures made at or
// after its effective time, a signing job revocation to every signature of
// the job. The response lists the supplied entities that are revoked.

const sgndMaxHashes = 20

var sgndAPIDef = (&aaccAPI{
	signing: "signer", hostPrefix: "data-signer.", hostOnly: true,
	model: awsmodels.SignerDataModel, routes: sgndRoutes, writeError: sgndWriteError,
	handlers: map[string]aaccHandler{
		"GetRevocationStatus": (*Server).sgndGetRevocationStatus,
	},
}).init()

func (s *Server) handleSignerDataRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	return s.aaccServe(w, r, sgndAPIDef)
}

// sgndWriteError writes Signer's error shape (message and code).
func sgndWriteError(w http.ResponseWriter, e *aaccErr) {
	if e.extra == nil {
		e.extra = map[string]any{}
	}
	e.extra["code"] = e.code
	aaccWriteError(w, e)
}

// sgndARN splits a Signer ARN into its account and resource path.
func sgndARN(arn, kind string) (string, []string, bool) {
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) != 6 || parts[0] != "arn" || parts[2] != "signer" {
		return "", nil, false
	}
	path := strings.Split(strings.TrimPrefix(parts[5], "/"), "/")
	if len(path) < 2 || path[0] != kind {
		return "", nil, false
	}
	return parts[4], path[1:], true
}

func (s *Server) sgndGetRevocationStatus(c *aaccCall) (map[string]any, *aaccErr) {
	signedAt, ok := aaccTime(c.in, "signatureTimestamp")
	if !ok {
		return nil, aaccInvalid("signatureTimestamp is required")
	}
	platformID := aaccStr(c.in, "platformId")
	profileArn, jobArn := aaccStr(c.in, "profileVersionArn"), aaccStr(c.in, "jobArn")
	hashes := aaccStrings(c.in, "certificateHashes")
	if len(hashes) == 0 || len(hashes) > sgndMaxHashes {
		return nil, aaccInvalid("certificateHashes takes between 1 and %d values", sgndMaxHashes)
	}
	_, profilePath, ok := sgndARN(profileArn, "signing-profiles")
	if !ok || len(profilePath) != 2 {
		return nil, aaccInvalid("profileVersionArn is not a signing profile version ARN")
	}
	_, jobPath, ok := sgndARN(jobArn, "signing-jobs")
	if !ok || len(jobPath) != 1 {
		return nil, aaccInvalid("jobArn is not a signing job ARN")
	}
	if _, err := s.signer.GetSigningPlatform(platformID); err != nil {
		return nil, aaccInvalid("signing platform %s does not exist", platformID)
	}
	revoked := []any{}
	profile, err := s.signer.GetSigningProfile(profilePath[0], "")
	switch {
	case err == nil:
		if rec := profile.RevocationRecord; rec != nil && !signedAt.Before(rec.RevocationEffectiveFrom) {
			revoked = append(revoked, profileArn)
		}
	case !errors.Is(err, signersvc.ErrNotFound):
		return nil, aaccErrorf(http.StatusInternalServerError, "InternalServiceErrorException", "reading signing profile: %v", err)
	}
	job, err := s.signer.DescribeSigningJob(jobPath[0])
	switch {
	case err == nil:
		if job.PlatformID != "" && job.PlatformID != platformID {
			return nil, aaccInvalid("job %s was not signed for platform %s", jobPath[0], platformID)
		}
		if job.IsRevoked {
			revoked = append(revoked, jobArn)
		}
	case !errors.Is(err, signersvc.ErrNotFound):
		return nil, aaccErrorf(http.StatusInternalServerError, "InternalServiceErrorException", "reading signing job: %v", err)
	}
	return map[string]any{"revokedEntities": revoked}, nil
}
