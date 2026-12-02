package server

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Greengrass V1 deployments, bulk deployments, group certificate
// authorities and roles, the account service role, core connectivity info,
// thing runtime configuration and software update jobs.

const (
	ggv1Step              = 500 * time.Millisecond // one deployment status step
	ggv1BulkStep          = 2 * time.Second        // one bulk deployment status step
	ggv1MaxDeploys        = 100                    // kept per group, oldest dropped
	ggv1MaxCAs            = 10                     // per group
	ggv1MaxBulks          = 100
	ggv1MaxBulkRecords    = 1000
	ggv1MaxBulkInput      = 1 << 20
	ggv1MaxThings         = 10000
	ggv1MaxConnectivity   = 50
	ggv1MaxUpdateTargets  = 100
	ggv1DefaultCertExpiry = int64(7 * 24 * time.Hour / time.Millisecond)
	ggv1MaxCertExpiry     = int64(30 * 24 * time.Hour / time.Millisecond)
	ggv1CAValidity        = 5 * 365 * 24 * time.Hour
	ggv1CoreVersion       = "1.11.6"
)

type ggv1RoleLink struct {
	arn string
	at  time.Time
}

// ggv1CA keeps only the CA certificate: its key is dropped once the
// certificate is signed, so no API can ever return it.
type ggv1CA struct {
	id, arn, pem string
}

type ggv1Deploy struct {
	id, arn, typ, versionID string
	created                 time.Time
}

type ggv1Conn struct {
	info    []any
	version string
	size    int
}

type ggv1Runtime struct {
	telemetry string
	updated   time.Time
}

type ggv1BulkResult struct {
	groupArn, errMsg string
	deploy           *ggv1Deploy
	created          time.Time
}

type ggv1Bulk struct {
	id, arn          string
	created, stopped time.Time
	results          []ggv1BulkResult
	processed        int
	invalid          int
	failMsg          string
	tags             map[string]string
}

// ---- deployments ----

// status moves Building -> InProgress -> Success one step apart.
func (d *ggv1Deploy) status(now time.Time) (string, time.Time) {
	age := now.Sub(d.created)
	switch {
	case age < ggv1Step:
		return "Building", d.created
	case age < 2*ggv1Step:
		return "InProgress", d.created.Add(ggv1Step)
	}
	return "Success", d.created.Add(2 * ggv1Step)
}

// deployed reports whether the group's latest deployment put it on a core
// (a reset since then undeploys it).
func (r *ggv1Res) deployed() bool {
	n := len(r.deploys)
	return n > 0 && (r.deploys[n-1].typ == "NewDeployment" || r.deploys[n-1].typ == "Redeployment")
}

func (r *ggv1Res) deployment(id string) *ggv1Deploy {
	for _, d := range r.deploys {
		if d.id == id {
			return d
		}
	}
	return nil
}

// deployLocked starts a deployment of group g.
func (st *ggv1Store) deployLocked(g *ggv1Res, typ, versionID, priorID string, now time.Time) (*ggv1Deploy, *ccmpErr) {
	switch typ {
	case "NewDeployment":
		if versionID == "" || g.version(versionID) == nil {
			return nil, ggv1Bad("GroupVersionId must name a version of group %s", g.id)
		}
	case "Redeployment":
		prior := g.deployment(priorID)
		if prior == nil {
			return nil, ggv1Bad("DeploymentId must name an earlier deployment of group %s", g.id)
		}
		versionID = prior.versionID
	case "ResetDeployment", "ForceResetDeployment":
		// set by ResetDeployments
	default:
		return nil, ggv1Bad("DeploymentType must be NewDeployment or Redeployment; use ResetDeployments to reset")
	}
	id := uuid.NewString()
	d := &ggv1Deploy{id: id, arn: g.arn + "/deployments/" + id, typ: typ, versionID: versionID, created: now}
	g.deploys = append(g.deploys, d)
	if len(g.deploys) > ggv1MaxDeploys {
		g.deploys = append([]*ggv1Deploy(nil), g.deploys[len(g.deploys)-ggv1MaxDeploys:]...)
	}
	return d, nil
}

func (s *Server) ggv1CreateDeployment(in map[string]any) (map[string]any, *ccmpErr) {
	typ := ccmpStr(in, "DeploymentType")
	if typ != "NewDeployment" && typ != "Redeployment" {
		return nil, ggv1Bad("DeploymentType must be NewDeployment or Redeployment; use ResetDeployments to reset")
	}
	st := s.ggv1
	st.mu.Lock()
	defer st.mu.Unlock()
	g, cerr := st.find(ggv1Group, ccmpStr(in, "GroupId"))
	if cerr != nil {
		return nil, cerr
	}
	d, cerr := st.deployLocked(g, typ, ccmpStr(in, "GroupVersionId"), ccmpStr(in, "DeploymentId"), time.Now().UTC())
	if cerr != nil {
		return nil, cerr
	}
	return map[string]any{"DeploymentArn": d.arn, "DeploymentId": d.id}, nil
}

func (s *Server) ggv1ResetDeployments(in map[string]any) (map[string]any, *ccmpErr) {
	force, _ := in["Force"].(bool)
	st := s.ggv1
	st.mu.Lock()
	defer st.mu.Unlock()
	g, cerr := st.find(ggv1Group, ccmpStr(in, "GroupId"))
	if cerr != nil {
		return nil, cerr
	}
	typ := "ResetDeployment"
	if force {
		typ = "ForceResetDeployment"
	} else if !g.deployed() {
		return nil, ggv1Bad("group %s is not deployed; reset with Force to clean up a core anyway", g.id)
	}
	d, cerr := st.deployLocked(g, typ, "", "", time.Now().UTC())
	if cerr != nil {
		return nil, cerr
	}
	return map[string]any{"DeploymentArn": d.arn, "DeploymentId": d.id}, nil
}

func (s *Server) ggv1GetDeployment(in map[string]any) (map[string]any, *ccmpErr) {
	st := s.ggv1
	st.mu.Lock()
	defer st.mu.Unlock()
	g, cerr := st.find(ggv1Group, ccmpStr(in, "GroupId"))
	if cerr != nil {
		return nil, cerr
	}
	d := g.deployment(ccmpStr(in, "DeploymentId"))
	if d == nil {
		return nil, ggv1NotFound("deployment %s of group %s does not exist", ccmpStr(in, "DeploymentId"), g.id)
	}
	status, at := d.status(time.Now().UTC())
	return map[string]any{"DeploymentStatus": status, "DeploymentType": d.typ, "UpdatedAt": ccmpTime(at)}, nil
}

func (s *Server) ggv1ListDeployments(in map[string]any) (map[string]any, *ccmpErr) {
	st := s.ggv1
	st.mu.Lock()
	defer st.mu.Unlock()
	g, cerr := st.find(ggv1Group, ccmpStr(in, "GroupId"))
	if cerr != nil {
		return nil, cerr
	}
	start, end, next, cerr := ggv1PageOf(in, len(g.deploys))
	if cerr != nil {
		return nil, cerr
	}
	items := []any{} // at most one page
	for i := start; i < end; i++ {
		d := g.deploys[len(g.deploys)-1-i] // newest first
		items = append(items, map[string]any{"CreatedAt": ccmpTime(d.created), "DeploymentArn": d.arn,
			"DeploymentId": d.id, "DeploymentType": d.typ, "GroupArn": g.arn})
	}
	return map[string]any{"Deployments": items, "NextToken": next}, nil
}

// ---- bulk deployments ----

// ggv1S3Location parses an S3 URI: s3://bucket/key or an https URL in
// virtual-hosted (bucket.s3.region.amazonaws.com/key) or path style
// (s3.region.amazonaws.com/bucket/key).
func ggv1S3Location(uri string) (string, string, bool) {
	if rest, ok := strings.CutPrefix(uri, "s3://"); ok {
		b, k, _ := strings.Cut(rest, "/")
		return b, k, b != "" && k != ""
	}
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "https" || !strings.HasSuffix(u.Hostname(), ".amazonaws.com") {
		return "", "", false
	}
	host, path := u.Hostname(), strings.TrimPrefix(u.Path, "/")
	if b, _, found := strings.Cut(host, ".s3"); found && b != "" {
		return b, path, path != ""
	}
	if strings.HasPrefix(host, "s3.") || strings.HasPrefix(host, "s3-") {
		b, k, _ := strings.Cut(path, "/")
		return b, k, b != "" && k != ""
	}
	return "", "", false
}

type ggv1BulkRecord struct {
	GroupId, GroupVersionId, DeploymentType string
}

// ggv1StartBulk reads the input file from Stackyard S3 (as the caller and
// greengrass.amazonaws.com), starts a deployment per record and writes the
// detailed report next to the input file.
func (s *Server) ggv1StartBulk(in map[string]any) (map[string]any, *ccmpErr) {
	if cerr := s.ggv1CheckRole("ExecutionRoleArn", ccmpStr(in, "ExecutionRoleArn")); cerr != nil {
		return nil, cerr
	}
	tags, cerr := ccmpTagsFrom(ggv1API, ccmpMap(in, "tags"))
	if cerr != nil {
		return nil, cerr
	}
	uri := ccmpStr(in, "InputFileUri")
	bucket, key, ok := ggv1S3Location(uri)
	if !ok {
		return nil, ggv1Bad("InputFileUri must be an S3 object URL")
	}
	caller := s3CallerIn(in)
	// A missing input file and a refused one answer alike.
	unreadable := ggv1Bad("the input file %s does not exist or Greengrass cannot read it", uri)
	if !s.authorizeServiceS3As(caller, ggv1Principal, bucket, key, "s3:GetObject") {
		return nil, unreadable
	}
	obj, err := s.s3.GetObject(bucket, key)
	if err != nil {
		return nil, unreadable
	}
	if len(obj.Body) > ggv1MaxBulkInput {
		return nil, ggv1Bad("the input file can be at most %d bytes", ggv1MaxBulkInput)
	}
	records, invalid, cerr := ggv1ParseBulkInput(obj.Body)
	if cerr != nil {
		return nil, cerr
	}
	id := uuid.NewString()
	reportKey := key + "." + id + ".report.json"
	if !s.authorizeServiceS3As(caller, ggv1Principal, bucket, reportKey, "s3:PutObject") {
		return nil, ggv1Bad("Greengrass cannot write the bulk deployment report to bucket %s", bucket)
	}
	b, report, cerr := s.ggv1.startBulk(id, records, invalid, tags)
	if cerr != nil {
		return nil, cerr
	}
	if _, err := s.s3.PutObject(bucket, reportKey, "application/json", report, nil, "", ""); err != nil {
		s.ggv1.failBulk(id, "the detailed report could not be written to S3")
	}
	return map[string]any{"BulkDeploymentArn": b, "BulkDeploymentId": id}, nil
}

// ggv1ParseBulkInput reads JSON lines of {GroupId, GroupVersionId,
// DeploymentType}; lines that don't decode count as invalid.
func ggv1ParseBulkInput(body []byte) ([]ggv1BulkRecord, int, *ccmpErr) {
	var records []ggv1BulkRecord
	invalid := 0
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if len(records)+invalid >= ggv1MaxBulkRecords {
			return nil, 0, ggv1Bad("the input file can hold at most %d records", ggv1MaxBulkRecords)
		}
		var rec ggv1BulkRecord
		if json.Unmarshal([]byte(line), &rec) != nil || rec.GroupId == "" {
			invalid++
			continue
		}
		if rec.DeploymentType == "" {
			rec.DeploymentType = "NewDeployment"
		}
		records = append(records, rec)
	}
	return records, invalid, nil
}

func (st *ggv1Store) startBulk(id string, records []ggv1BulkRecord, invalid int, tags map[string]string) (string, []byte, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.bulks) >= ggv1MaxBulks {
		return "", nil, ggv1Bad("at most %d bulk deployments can exist", ggv1MaxBulks)
	}
	if cerr := st.charge(0, ggv1TagSize(tags)); cerr != nil {
		return "", nil, cerr
	}
	now := time.Now().UTC()
	b := &ggv1Bulk{id: id, arn: ggv1ARNPrefix + "bulk/deployments/" + id, created: now, tags: tags,
		processed: len(records) + invalid, invalid: invalid}
	for _, rec := range records {
		res := ggv1BulkResult{created: now}
		g, cerr := st.find(ggv1Group, rec.GroupId)
		if cerr == nil {
			res.groupArn = g.arn
			if rec.DeploymentType != "NewDeployment" && rec.DeploymentType != "Redeployment" {
				cerr = ggv1Bad("DeploymentType must be NewDeployment or Redeployment")
			} else {
				res.deploy, cerr = st.deployLocked(g, rec.DeploymentType, rec.GroupVersionId, "", now)
			}
		}
		if cerr != nil {
			res.errMsg = "the record names no deployable group version"
			b.invalid++
		}
		b.results = append(b.results, res)
	}
	st.bulks[id] = b
	var report []byte
	for _, r := range b.results {
		report = append(append(report, ggv1JSON(r.out(now))...), '\n')
	}
	return b.arn, report, nil
}

func (st *ggv1Store) failBulk(id, msg string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if b := st.bulks[id]; b != nil {
		b.failMsg = msg
	}
}

func (r ggv1BulkResult) out(now time.Time) map[string]any {
	out := map[string]any{"CreatedAt": ccmpTime(r.created), "GroupArn": r.groupArn}
	if r.deploy == nil {
		out["DeploymentStatus"] = "Failure"
		out["ErrorMessage"] = r.errMsg
		return out
	}
	status, _ := r.deploy.status(now)
	out["DeploymentStatus"] = status
	out["DeploymentArn"] = r.deploy.arn
	out["DeploymentId"] = r.deploy.id
	out["DeploymentType"] = r.deploy.typ
	return out
}

// status moves Initializing -> Running -> Completed one step apart; a stop
// goes Stopping -> Stopped.
func (b *ggv1Bulk) status(now time.Time) string {
	switch {
	case b.failMsg != "":
		return "Failed"
	case !b.stopped.IsZero() && now.Sub(b.stopped) < ggv1BulkStep:
		return "Stopping"
	case !b.stopped.IsZero():
		return "Stopped"
	case now.Sub(b.created) < ggv1BulkStep:
		return "Initializing"
	case now.Sub(b.created) < 2*ggv1BulkStep:
		return "Running"
	}
	return "Completed"
}

func (st *ggv1Store) bulk(id string) (*ggv1Bulk, *ccmpErr) {
	b := st.bulks[id]
	if b == nil {
		return nil, ggv1NotFound("bulk deployment %s does not exist", id)
	}
	return b, nil
}

func (s *Server) ggv1GetBulk(in map[string]any) (map[string]any, *ccmpErr) {
	st := s.ggv1
	st.mu.Lock()
	defer st.mu.Unlock()
	b, cerr := st.bulk(ccmpStr(in, "BulkDeploymentId"))
	if cerr != nil {
		return nil, cerr
	}
	out := map[string]any{
		"BulkDeploymentStatus": b.status(time.Now().UTC()), "CreatedAt": ccmpTime(b.created), "tags": ccmpTagsOut(b.tags),
		"BulkDeploymentMetrics": map[string]any{"InvalidInputRecords": b.invalid, "RecordsProcessed": b.processed, "RetryAttempts": 0},
	}
	if b.failMsg != "" {
		out["ErrorMessage"] = b.failMsg
	}
	return out, nil
}

func (s *Server) ggv1StopBulk(in map[string]any) (map[string]any, *ccmpErr) {
	st := s.ggv1
	st.mu.Lock()
	defer st.mu.Unlock()
	b, cerr := st.bulk(ccmpStr(in, "BulkDeploymentId"))
	if cerr != nil {
		return nil, cerr
	}
	now := time.Now().UTC()
	if status := b.status(now); status != "Initializing" && status != "Running" {
		return nil, ggv1Bad("bulk deployment %s is %s and can't be stopped", b.id, status)
	}
	b.stopped = now
	return map[string]any{}, nil
}

func (s *Server) ggv1ListBulks(in map[string]any) (map[string]any, *ccmpErr) {
	st := s.ggv1
	st.mu.Lock()
	defer st.mu.Unlock()
	all := make([]*ggv1Bulk, 0, len(st.bulks))
	for _, b := range st.bulks {
		all = append(all, b)
	}
	sort.Slice(all, func(i, j int) bool {
		if !all[i].created.Equal(all[j].created) {
			return all[i].created.After(all[j].created)
		}
		return all[i].id < all[j].id
	})
	start, end, next, cerr := ggv1PageOf(in, len(all))
	if cerr != nil {
		return nil, cerr
	}
	items := []any{} // at most one page
	for _, b := range all[start:end] {
		items = append(items, map[string]any{"BulkDeploymentArn": b.arn, "BulkDeploymentId": b.id, "CreatedAt": ccmpTime(b.created)})
	}
	return map[string]any{"BulkDeployments": items, "NextToken": next}, nil
}

func (s *Server) ggv1ListBulkReports(in map[string]any) (map[string]any, *ccmpErr) {
	st := s.ggv1
	st.mu.Lock()
	defer st.mu.Unlock()
	b, cerr := st.bulk(ccmpStr(in, "BulkDeploymentId"))
	if cerr != nil {
		return nil, cerr
	}
	start, end, next, cerr := ggv1PageOf(in, len(b.results))
	if cerr != nil {
		return nil, cerr
	}
	now := time.Now().UTC()
	items := []any{} // at most one page
	for _, r := range b.results[start:end] {
		items = append(items, r.out(now))
	}
	return map[string]any{"Deployments": items, "NextToken": next}, nil
}

// ---- group certificate authorities and configuration ----

// ggv1NewCA signs a self-signed group CA certificate and returns its ID
// (the certificate's SHA-256) and PEM. The private key is discarded.
func ggv1NewCA(groupID string) (string, string, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return "", "", err
	}
	now := time.Now().UTC()
	tmpl := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "Greengrass Group CA " + groupID},
		NotBefore: now, NotAfter: now.Add(ggv1CAValidity), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:]), string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), nil
}

func (s *Server) ggv1CreateCA(in map[string]any) (map[string]any, *ccmpErr) {
	gid := ccmpStr(in, "GroupId")
	if _, cerr := s.ggv1.get(ggv1Group, gid); cerr != nil {
		return nil, cerr
	}
	id, certPEM, err := ggv1NewCA(gid)
	if err != nil {
		return nil, ccmpNewErr(500, "InternalServerErrorException", "unable to create the group certificate authority")
	}
	st := s.ggv1
	st.mu.Lock()
	defer st.mu.Unlock()
	g, cerr := st.find(ggv1Group, gid)
	if cerr != nil {
		return nil, cerr
	}
	if len(g.cas) >= ggv1MaxCAs {
		return nil, ggv1Bad("a group can have at most %d certificate authorities", ggv1MaxCAs)
	}
	ca := &ggv1CA{id: id, arn: g.arn + "/certificateauthorities/" + id, pem: certPEM}
	g.cas = append(g.cas, ca)
	return map[string]any{"GroupCertificateAuthorityArn": ca.arn}, nil
}

func (s *Server) ggv1GetCA(in map[string]any) (map[string]any, *ccmpErr) {
	st := s.ggv1
	st.mu.Lock()
	defer st.mu.Unlock()
	g, cerr := st.find(ggv1Group, ccmpStr(in, "GroupId"))
	if cerr != nil {
		return nil, cerr
	}
	for _, ca := range g.cas {
		if ca.id == ccmpStr(in, "CertificateAuthorityId") {
			return map[string]any{"GroupCertificateAuthorityArn": ca.arn, "GroupCertificateAuthorityId": ca.id, "PemEncodedCertificate": ca.pem}, nil
		}
	}
	return nil, ggv1NotFound("certificate authority %s of group %s does not exist", ccmpStr(in, "CertificateAuthorityId"), g.id)
}

func (s *Server) ggv1ListCAs(in map[string]any) (map[string]any, *ccmpErr) {
	st := s.ggv1
	st.mu.Lock()
	defer st.mu.Unlock()
	g, cerr := st.find(ggv1Group, ccmpStr(in, "GroupId"))
	if cerr != nil {
		return nil, cerr
	}
	items := make([]any, 0, len(g.cas))
	for _, ca := range g.cas {
		items = append(items, map[string]any{"GroupCertificateAuthorityArn": ca.arn, "GroupCertificateAuthorityId": ca.id})
	}
	return map[string]any{"GroupCertificateAuthorities": items}, nil
}

func ggv1CertConfig(g *ggv1Res) map[string]any {
	return map[string]any{
		"CertificateAuthorityExpiryInMilliseconds": strconv.FormatInt(int64(ggv1CAValidity/time.Millisecond), 10),
		"CertificateExpiryInMilliseconds":          strconv.FormatInt(g.certExpiry, 10),
		"GroupId":                                  g.id,
	}
}

func (s *Server) ggv1GetCertConfig(in map[string]any) (map[string]any, *ccmpErr) {
	st := s.ggv1
	st.mu.Lock()
	defer st.mu.Unlock()
	g, cerr := st.find(ggv1Group, ccmpStr(in, "GroupId"))
	if cerr != nil {
		return nil, cerr
	}
	return ggv1CertConfig(g), nil
}

func (s *Server) ggv1UpdateCertConfig(in map[string]any) (map[string]any, *ccmpErr) {
	ms, err := strconv.ParseInt(ccmpStr(in, "CertificateExpiryInMilliseconds"), 10, 64)
	if err != nil || ms < ggv1DefaultCertExpiry || ms > ggv1MaxCertExpiry {
		return nil, ggv1Bad("CertificateExpiryInMilliseconds must be between %d (7 days) and %d (30 days)", ggv1DefaultCertExpiry, ggv1MaxCertExpiry)
	}
	st := s.ggv1
	st.mu.Lock()
	defer st.mu.Unlock()
	g, cerr := st.find(ggv1Group, ccmpStr(in, "GroupId"))
	if cerr != nil {
		return nil, cerr
	}
	g.certExpiry = ms
	return ggv1CertConfig(g), nil
}

// ---- group role and account service role ----

func (s *Server) ggv1AssociateGroupRole(in map[string]any) (map[string]any, *ccmpErr) {
	if cerr := s.ggv1CheckRole("RoleArn", ccmpStr(in, "RoleArn")); cerr != nil {
		return nil, cerr
	}
	st := s.ggv1
	st.mu.Lock()
	defer st.mu.Unlock()
	g, cerr := st.find(ggv1Group, ccmpStr(in, "GroupId"))
	if cerr != nil {
		return nil, cerr
	}
	g.role = &ggv1RoleLink{arn: ccmpStr(in, "RoleArn"), at: time.Now().UTC()}
	return map[string]any{"AssociatedAt": ccmpTime(g.role.at)}, nil
}

func (s *Server) ggv1GetGroupRole(in map[string]any) (map[string]any, *ccmpErr) {
	st := s.ggv1
	st.mu.Lock()
	defer st.mu.Unlock()
	g, cerr := st.find(ggv1Group, ccmpStr(in, "GroupId"))
	if cerr != nil {
		return nil, cerr
	}
	if g.role == nil {
		return nil, ggv1NotFound("no role is associated with group %s", g.id)
	}
	return map[string]any{"AssociatedAt": ccmpTime(g.role.at), "RoleArn": g.role.arn}, nil
}

func (s *Server) ggv1DisassociateGroupRole(in map[string]any) (map[string]any, *ccmpErr) {
	st := s.ggv1
	st.mu.Lock()
	defer st.mu.Unlock()
	g, cerr := st.find(ggv1Group, ccmpStr(in, "GroupId"))
	if cerr != nil {
		return nil, cerr
	}
	if g.role == nil {
		return nil, ggv1NotFound("no role is associated with group %s", g.id)
	}
	g.role = nil
	return map[string]any{"DisassociatedAt": ccmpTime(time.Now().UTC())}, nil
}

func (s *Server) ggv1AssociateServiceRole(in map[string]any) (map[string]any, *ccmpErr) {
	if cerr := s.ggv1CheckRole("RoleArn", ccmpStr(in, "RoleArn")); cerr != nil {
		return nil, cerr
	}
	st := s.ggv1
	st.mu.Lock()
	defer st.mu.Unlock()
	st.serviceRole = &ggv1RoleLink{arn: ccmpStr(in, "RoleArn"), at: time.Now().UTC()}
	return map[string]any{"AssociatedAt": ccmpTime(st.serviceRole.at)}, nil
}

func (s *Server) ggv1GetServiceRole(map[string]any) (map[string]any, *ccmpErr) {
	st := s.ggv1
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.serviceRole == nil {
		return map[string]any{}, nil
	}
	return map[string]any{"AssociatedAt": ccmpTime(st.serviceRole.at), "RoleArn": st.serviceRole.arn}, nil
}

func (s *Server) ggv1DisassociateServiceRole(map[string]any) (map[string]any, *ccmpErr) {
	st := s.ggv1
	st.mu.Lock()
	defer st.mu.Unlock()
	st.serviceRole = nil
	return map[string]any{"DisassociatedAt": ccmpTime(time.Now().UTC())}, nil
}

// ---- core connectivity info and thing runtime configuration ----

func ggv1ThingName(in map[string]any) (string, *ccmpErr) {
	name := ccmpStr(in, "ThingName")
	if name == "" || len(name) > 128 {
		return "", ggv1Bad("ThingName must be 1 to 128 characters")
	}
	return name, nil
}

func (s *Server) ggv1GetConnectivity(in map[string]any) (map[string]any, *ccmpErr) {
	thing, cerr := ggv1ThingName(in)
	if cerr != nil {
		return nil, cerr
	}
	st := s.ggv1
	st.mu.Lock()
	defer st.mu.Unlock()
	info := []any{}
	if c := st.conn[thing]; c != nil {
		info, _ = ccmpCopy(c.info).([]any)
	}
	return map[string]any{"ConnectivityInfo": info}, nil
}

func (s *Server) ggv1UpdateConnectivity(in map[string]any) (map[string]any, *ccmpErr) {
	thing, cerr := ggv1ThingName(in)
	if cerr != nil {
		return nil, cerr
	}
	info := ccmpList(in, "ConnectivityInfo")
	if len(info) > ggv1MaxConnectivity {
		return nil, ggv1Bad("a core can have at most %d connectivity entries", ggv1MaxConnectivity)
	}
	for _, raw := range info {
		e, ok := raw.(map[string]any)
		if !ok {
			return nil, ggv1Bad("ConnectivityInfo entries must be objects")
		}
		if p, ok := e["PortNumber"].(float64); ok && (p < 1 || p > 65535) {
			return nil, ggv1Bad("PortNumber must be between 1 and 65535")
		}
	}
	stored, _ := ccmpCopy(info).([]any)
	if stored == nil {
		stored = []any{}
	}
	size := ccmpJSONSize(stored)
	st := s.ggv1
	st.mu.Lock()
	defer st.mu.Unlock()
	old := st.conn[thing]
	oldSize := 0
	if old != nil {
		oldSize = old.size
	} else if len(st.conn) >= ggv1MaxThings {
		return nil, ggv1Bad("connectivity info is kept for at most %d things", ggv1MaxThings)
	}
	if cerr := st.charge(oldSize, size); cerr != nil {
		return nil, cerr
	}
	c := &ggv1Conn{info: stored, version: uuid.NewString(), size: size}
	st.conn[thing] = c
	return map[string]any{"Version": c.version, "message": "Connectivity info updated"}, nil
}

// telemetry status: an update stays OutOfSync for one step, until the core
// has picked it up.
func (rt *ggv1Runtime) out(now time.Time) map[string]any {
	sync := "InSync"
	if now.Sub(rt.updated) < ggv1Step {
		sync = "OutOfSync"
	}
	return map[string]any{"TelemetryConfiguration": map[string]any{"Telemetry": rt.telemetry, "ConfigurationSyncStatus": sync}}
}

func (s *Server) ggv1GetRuntime(in map[string]any) (map[string]any, *ccmpErr) {
	thing, cerr := ggv1ThingName(in)
	if cerr != nil {
		return nil, cerr
	}
	st := s.ggv1
	st.mu.Lock()
	defer st.mu.Unlock()
	rt := st.runtime[thing]
	if rt == nil {
		rt = &ggv1Runtime{telemetry: "On"} // the default for a core
	}
	return map[string]any{"RuntimeConfiguration": rt.out(time.Now().UTC())}, nil
}

func (s *Server) ggv1UpdateRuntime(in map[string]any) (map[string]any, *ccmpErr) {
	thing, cerr := ggv1ThingName(in)
	if cerr != nil {
		return nil, cerr
	}
	telemetry := ccmpStr(ccmpMap(in, "TelemetryConfiguration"), "Telemetry")
	if telemetry == "" {
		return nil, ggv1Bad("TelemetryConfiguration.Telemetry is required")
	}
	st := s.ggv1
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.runtime[thing] == nil && len(st.runtime) >= ggv1MaxThings {
		return nil, ggv1Bad("runtime configuration is kept for at most %d things", ggv1MaxThings)
	}
	st.runtime[thing] = &ggv1Runtime{telemetry: telemetry, updated: time.Now().UTC()}
	return map[string]any{}, nil
}

// ---- software update jobs ----

// ggv1CreateUpdateJob records an IoT job for the targets in the IoT store
// (so the IoT Jobs data plane can run it), with this store's lock not held.
func (s *Server) ggv1CreateUpdateJob(in map[string]any) (map[string]any, *ccmpErr) {
	if cerr := s.ggv1CheckRole("S3UrlSignerRole", ccmpStr(in, "S3UrlSignerRole")); cerr != nil {
		return nil, cerr
	}
	raw := ccmpList(in, "UpdateTargets")
	if len(raw) == 0 || len(raw) > ggv1MaxUpdateTargets {
		return nil, ggv1Bad("UpdateTargets must name 1 to %d things or thing groups", ggv1MaxUpdateTargets)
	}
	targets := []any{}
	for _, t := range raw {
		arn, _ := t.(string)
		if !ggv1ThingARN.MatchString(arn) && !ggv1ThingGroupARN.MatchString(arn) {
			return nil, ggv1Bad("UpdateTargets must be IoT thing or thing group ARNs")
		}
		targets = append(targets, arn)
	}
	id := uuid.NewString()
	doc := ggv1JSON(map[string]any{
		"softwareToUpdate": ccmpStr(in, "SoftwareToUpdate"), "architecture": ccmpStr(in, "UpdateTargetsArchitecture"),
		"operatingSystem": ccmpStr(in, "UpdateTargetsOperatingSystem"), "logLevel": ccmpStr(in, "UpdateAgentLogLevel"),
		"version": ggv1CoreVersion,
	})
	if code, msg := s.iot.record("CreateJob", map[string]any{"targets": targets, "document": string(doc)}, map[string]string{"jobId": id}, nil); code != "" {
		return nil, ggv1Bad("%s", msg)
	}
	return map[string]any{
		"IotJobArn": "arn:aws:iot:" + ccmpRegion + ":" + ccmpAccount + ":job/" + id, "IotJobId": id,
		"PlatformSoftwareVersion": ggv1CoreVersion,
	}, nil
}
