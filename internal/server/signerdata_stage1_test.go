package server

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	signersvc "github.com/stackyard/stackyard/internal/services/signer"
)

func TestSignerDataStage1RevocationStatus(t *testing.T) {
	srv, ts := newAaccTestServer(t)
	const platform = "AWSLambda-SHA384-ECDSA"
	profile, err := srv.signer.PutSigningProfile("release", platform, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	src := &signersvc.Source{S3: &signersvc.S3Source{BucketName: "code", Key: "app.zip", Version: "1"}}
	dst := &signersvc.Destination{S3: &signersvc.S3Destination{BucketName: "signed"}}
	jobID, _, err := srv.signer.StartSigningJob(src, dst, "release", "tok-1", "")
	if err != nil {
		t.Fatal(err)
	}
	jobArn := "arn:aws:signer:us-east-1:123456789012:/signing-jobs/" + jobID
	data := aaccReqOpts{service: "signer", host: "data-signer.us-east-1.amazonaws.com"}
	status := func(signedAt time.Time, platformID string) (int, map[string]any) {
		q := url.Values{
			"signatureTimestamp": {signedAt.UTC().Format(time.RFC3339)}, "platformId": {platformID},
			"profileVersionArn": {profile.ProfileVersionARN}, "jobArn": {jobArn}, "certificateHashes": {"a1b2", "c3d4"},
		}
		return aaccDo(t, ts, http.MethodGet, "/revocations?"+q.Encode(), "", data)
	}
	revoked := func(signedAt time.Time) []any {
		code, out := status(signedAt, platform)
		if code != http.StatusOK {
			t.Fatalf("revocation status: %d %v", code, out)
		}
		return out["revokedEntities"].([]any)
	}

	now := time.Now()
	if r := revoked(now); len(r) != 0 {
		t.Fatalf("nothing revoked yet: %v", r)
	}
	// A profile revocation covers signatures from its effective time on.
	if err := srv.signer.RevokeSigningProfile("release", profile.ProfileVersion, "key compromise", now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if r := revoked(now.Add(-2 * time.Hour)); len(r) != 0 {
		t.Fatalf("signature before the effective time: %v", r)
	}
	if r := revoked(now); len(r) != 1 || r[0] != profile.ProfileVersionARN {
		t.Fatalf("signature after the effective time: %v", r)
	}
	// A job revocation covers every signature of the job.
	if err := srv.signer.RevokeSignature(jobID, "", "bad build"); err != nil {
		t.Fatal(err)
	}
	if r := revoked(now.Add(-2 * time.Hour)); len(r) != 1 || r[0] != jobArn {
		t.Fatalf("revoked job: %v", r)
	}

	// Unknown platforms, mismatched platforms and malformed ARNs are refused.
	if code, out := status(now, "NoSuchPlatform"); code != http.StatusBadRequest || out["code"] != "ValidationException" || !strings.Contains(out["message"].(string), "NoSuchPlatform") {
		t.Fatalf("unknown platform: %d %v", code, out)
	}
	if code, _ := status(now, "AmazonFreeRTOS-Default"); code != http.StatusBadRequest {
		t.Fatalf("platform mismatch: %d", code)
	}
	bad := url.Values{"signatureTimestamp": {"2026-01-01T00:00:00Z"}, "platformId": {platform}, "profileVersionArn": {"arn:aws:s3:::not-a-profile"},
		"jobArn": {jobArn}, "certificateHashes": {"a1"}}
	aaccFail(t, ts, http.MethodGet, "/revocations?"+bad.Encode(), "", data, http.StatusBadRequest)
	bad.Del("certificateHashes")
	aaccFail(t, ts, http.MethodGet, "/revocations?"+bad.Encode(), "", data, http.StatusBadRequest)
}
