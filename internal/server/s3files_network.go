package server

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"net"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

// S3 Files mount targets (one per Availability Zone, in an EC2 subnet with
// EC2 security groups of that subnet's VPC) and access points.

type s3fMount struct {
	id, fs, subnet, vpc, az, ipv4, ipv6, eni string
	groups                                   []string
	created                                  time.Time
}

type s3fAccessPoint struct {
	id, arn, fs, token string
	posix, root        map[string]any
	tags               []s3fTag
}

func (m *s3fMount) describe() map[string]any {
	out := map[string]any{
		"availabilityZoneId": s3fAZID(m.az), "ownerId": s3fAccount, "mountTargetId": m.id, "fileSystemId": m.fs, "subnetId": m.subnet,
		"networkInterfaceId": m.eni, "vpcId": m.vpc, "securityGroups": slrClone(s3fAnyStrings(m.groups)), "status": s3fStatus(m.created),
	}
	if m.ipv4 != "" {
		out["ipv4Address"] = m.ipv4
	}
	if m.ipv6 != "" {
		out["ipv6Address"] = m.ipv6
	}
	return out
}

func s3fAnyStrings(items []string) []any {
	out := make([]any, len(items))
	for i, v := range items {
		out[i] = v
	}
	return out
}

// s3fAZID maps an AZ name to its ID, e.g. us-east-1a -> use1-az1.
func s3fAZID(az string) string {
	parts := strings.Split(az, "-")
	if len(parts) != 3 || len(parts[1]) == 0 || len(parts[2]) < 2 {
		return az
	}
	n := parts[2][:len(parts[2])-1]
	letter := parts[2][len(parts[2])-1]
	return fmt.Sprintf("%s%c%s-az%d", parts[0], parts[1][0], n, int(letter-'a')+1)
}

// s3fNetwork is a subnet and the security groups a mount target uses, read
// from the EC2 store.
type s3fNetwork struct {
	subnet, vpc, az, cidr string
	groups                []string
}

// s3fLookupNetwork reads the subnet and groups from EC2 (no lock held). With
// no groups, the VPC's default group is used.
func (s *Server) s3fLookupNetwork(subnetID string, groups []string) (*s3fNetwork, *slrErr) {
	if len(groups) > s3fMaxGroups {
		return nil, s3fInvalid("a mount target can have at most %d security groups", s3fMaxGroups)
	}
	subnets := s.ec2.DescribeSubnets([]string{subnetID}, nil)
	if len(subnets) != 1 {
		return nil, s3fInvalid("subnet %s does not exist", subnetID)
	}
	sn := subnets[0]
	nw := &s3fNetwork{subnet: sn.ID, vpc: sn.VpcID, az: sn.AvailabilityZone, cidr: sn.CidrBlock}
	if len(groups) == 0 {
		for _, g := range s.ec2.DescribeSecurityGroups(nil, []string{"default"}, sn.VpcID) {
			nw.groups = append(nw.groups, g.ID)
		}
		return nw, nil
	}
	found := map[string]string{}
	for _, g := range s.ec2.DescribeSecurityGroups(groups, nil, "") {
		found[g.ID] = g.VpcID
	}
	for _, id := range groups {
		vpc, ok := found[id]
		if !ok {
			return nil, s3fInvalid("security group %s does not exist", id)
		}
		if vpc != sn.VpcID {
			return nil, s3fInvalid("security group %s is not in VPC %s of subnet %s", id, sn.VpcID, sn.ID)
		}
		if !containsString(nw.groups, id) {
			nw.groups = append(nw.groups, id)
		}
	}
	return nw, nil
}

// s3fAssignIPv4 picks a free address in cidr, derived from the mount target ID.
func s3fAssignIPv4(cidr, id string, used map[string]bool) string {
	_, block, err := net.ParseCIDR(cidr)
	if err != nil || block.IP.To4() == nil {
		return ""
	}
	ones, bits := block.Mask.Size()
	size := uint32(1) << uint(bits-ones)
	if size < 8 {
		return ""
	}
	base := binary.BigEndian.Uint32(block.IP.To4())
	sum := sha256.Sum256([]byte(id))
	start := binary.BigEndian.Uint32(sum[:4]) % (size - 5)
	for i := uint32(0); i < size-5; i++ {
		ip := make(net.IP, 4)
		binary.BigEndian.PutUint32(ip, base+4+(start+i)%(size-5))
		if !used[ip.String()] {
			return ip.String()
		}
	}
	return ""
}

func (st *s3fStore) mount(id string) (*s3fMount, *slrErr) {
	m := st.mountTargets[id]
	if m == nil {
		return nil, s3fNotFound("Mount target", id)
	}
	return m, nil
}

func (s *Server) s3fCreateMountTarget(c slrCall) (map[string]any, *slrErr) {
	in := c.in
	network, err := s.s3fLookupNetwork(slrStr(in, "subnetId"), slrStrings(slrList(in, "securityGroups")))
	if err != nil {
		return nil, err
	}
	addrType := slrStr(in, "ipAddressType")
	if addrType == "" {
		addrType = "IPV4_ONLY"
	}
	ipv4, ipv6 := slrStr(in, "ipv4Address"), slrStr(in, "ipv6Address")
	if addrType == "IPV6_ONLY" && ipv4 != "" || addrType == "IPV4_ONLY" && ipv6 != "" {
		return nil, s3fInvalid("the addresses given don't fit ipAddressType %s", addrType)
	}
	if ipv4 != "" {
		_, block, perr := net.ParseCIDR(network.cidr)
		if ip := net.ParseIP(ipv4); perr != nil || ip == nil || !block.Contains(ip) {
			return nil, s3fInvalid("ipv4Address %s is not in subnet %s (%s)", ipv4, network.subnet, network.cidr)
		}
	}
	if ipv6 != "" && net.ParseIP(ipv6) == nil {
		return nil, s3fInvalid("ipv6Address %s is not an IPv6 address", ipv6)
	}
	st := s.s3Files
	st.mu.Lock()
	defer st.mu.Unlock()
	f, err := st.fs(slrStr(in, "fileSystemId"))
	if err != nil {
		return nil, err
	}
	used := map[string]bool{}
	for _, m := range st.mountTargets {
		used[m.ipv4] = true
		if m.fs != f.id {
			continue
		}
		if m.az == network.az {
			return nil, s3fConflict("MountTarget", m.id, "file system %s already has mount target %s in %s", f.id, m.id, m.az)
		}
		if m.vpc != network.vpc {
			return nil, s3fConflict("MountTarget", m.id, "file system %s has mount targets in VPC %s; all must share one VPC", f.id, m.vpc)
		}
	}
	if ipv4 != "" && used[ipv4] {
		return nil, s3fConflict("MountTarget", ipv4, "ipv4Address %s is already in use", ipv4)
	}
	if len(st.mountTargets) >= s3fMaxMounts {
		return nil, s3fQuota("at most %d mount targets can exist", s3fMaxMounts)
	}
	id := "fsmt-" + slrHex(9)[:17]
	if addrType != "IPV6_ONLY" && ipv4 == "" {
		if ipv4 = s3fAssignIPv4(network.cidr, id, used); ipv4 == "" {
			return nil, s3fConflict("Subnet", network.subnet, "subnet %s has no free IPv4 addresses", network.subnet)
		}
	}
	if addrType != "IPV4_ONLY" && ipv6 == "" {
		ipv6 = "2600:1f18::" + id[5:9]
	}
	m := &s3fMount{id: id, fs: f.id, subnet: network.subnet, vpc: network.vpc, az: network.az, ipv4: ipv4, ipv6: ipv6,
		eni: "eni-" + slrHex(9)[:17], groups: network.groups, created: time.Now().UTC()}
	st.mountTargets[id] = m
	return m.describe(), nil
}

func (s *Server) s3fGetMountTarget(c slrCall) (map[string]any, *slrErr) {
	st := s.s3Files
	st.mu.Lock()
	defer st.mu.Unlock()
	m, err := st.mount(slrStr(c.in, "mountTargetId"))
	if err != nil {
		return nil, err
	}
	return m.describe(), nil
}

// s3fUpdateMountTarget replaces the groups, checked in EC2 against the mount
// target's subnet with this store's lock released.
func (s *Server) s3fUpdateMountTarget(c slrCall) (map[string]any, *slrErr) {
	id := slrStr(c.in, "mountTargetId")
	st := s.s3Files
	st.mu.Lock()
	m, err := st.mount(id)
	subnet := ""
	if m != nil {
		subnet = m.subnet
	}
	st.mu.Unlock()
	if err != nil {
		return nil, err
	}
	groups := slrStrings(slrList(c.in, "securityGroups"))
	if len(groups) == 0 {
		return nil, s3fInvalid("securityGroups must name at least one security group")
	}
	network, err := s.s3fLookupNetwork(subnet, groups)
	if err != nil {
		return nil, err
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	m, err = st.mount(id)
	if err != nil {
		return nil, err
	}
	m.groups = network.groups
	return m.describe(), nil
}

func (s *Server) s3fDeleteMountTarget(c slrCall) (map[string]any, *slrErr) {
	st := s.s3Files
	st.mu.Lock()
	defer st.mu.Unlock()
	m, err := st.mount(slrStr(c.in, "mountTargetId"))
	if err != nil {
		return nil, err
	}
	delete(st.mountTargets, m.id)
	return map[string]any{}, nil
}

func (s *Server) s3fListMountTargets(c slrCall) (map[string]any, *slrErr) {
	st := s.s3Files
	st.mu.Lock()
	defer st.mu.Unlock()
	fsID := ""
	if id := slrStr(c.in, "fileSystemId"); id != "" {
		f, err := st.fs(id)
		if err != nil {
			return nil, err
		}
		fsID = f.id
	}
	if id := slrStr(c.in, "accessPointId"); id != "" {
		ap, err := st.accessPoint(id)
		if err != nil {
			return nil, err
		}
		if fsID != "" && fsID != ap.fs {
			return map[string]any{"mountTargets": []any{}}, nil
		}
		fsID = ap.fs
	}
	var list []*s3fMount
	for _, m := range st.mountTargets {
		if fsID == "" || m.fs == fsID {
			list = append(list, m)
		}
	}
	sort.Slice(list, func(a, b int) bool { return list[a].id < list[b].id })
	limit, _ := slrInt(c.in, "maxResults")
	start, end, next, err := slrPage(len(list), slrStr(c.in, "nextToken"), int(limit), 100)
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, end-start)
	for _, m := range list[start:end] {
		out = append(out, m.describe())
	}
	return map[string]any{"mountTargets": out, "nextToken": next}, nil
}

// --- access points ---

func (st *s3fStore) accessPoint(id string) (*s3fAccessPoint, *slrErr) {
	id = s3fLastSegment(id, "access-point/")
	ap := st.accessPoints[id]
	if ap == nil {
		return nil, s3fNotFound("Access point", id)
	}
	return ap, nil
}

func (ap *s3fAccessPoint) describe(full bool) map[string]any {
	out := map[string]any{
		"accessPointArn": ap.arn, "accessPointId": ap.id, "fileSystemId": ap.fs, "status": "available", "ownerId": s3fAccount,
		"name": s3fTagName(ap.tags), "rootDirectory": slrClone(ap.root),
	}
	if len(ap.posix) > 0 {
		out["posixUser"] = slrClone(ap.posix)
	}
	if full {
		out["clientToken"] = ap.token
		out["tags"] = s3fTagList(ap.tags)
	}
	return out
}

// s3fCheckPath validates an access point root: absolute, at most four
// components, none starting with a dot.
func s3fCheckPath(path string) *slrErr {
	if path == "/" {
		return nil
	}
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if !strings.HasPrefix(path, "/") || len(parts) > 4 {
		return s3fInvalid("rootDirectory.path must be an absolute path of at most four components")
	}
	for _, p := range parts {
		if p == "" || strings.HasPrefix(p, ".") || strings.ContainsAny(p, "$#<>;`|&?{}^*\n") {
			return s3fInvalid("rootDirectory.path component %q is not allowed", p)
		}
	}
	return nil
}

func (s *Server) s3fCreateAccessPoint(c slrCall) (map[string]any, *slrErr) {
	in := c.in
	tags, err := s3fParseTags(slrList(in, "tags"))
	if err != nil {
		return nil, err
	}
	root := slrMap(in, "rootDirectory")
	if root == nil {
		root = map[string]any{}
	}
	if slrStr(root, "path") == "" {
		root["path"] = "/"
	}
	if err := s3fCheckPath(slrStr(root, "path")); err != nil {
		return nil, err
	}
	if posix := slrMap(in, "posixUser"); len(slrList(posix, "secondaryGids")) > 16 {
		return nil, s3fInvalid("posixUser.secondaryGids takes at most 16 IDs")
	}
	st := s.s3Files
	st.mu.Lock()
	defer st.mu.Unlock()
	f, err := st.fs(slrStr(in, "fileSystemId"))
	if err != nil {
		return nil, err
	}
	token := slrStr(in, "clientToken")
	for _, ap := range st.accessPoints {
		if token != "" && ap.token == token {
			return ap.describe(true), nil
		}
	}
	if len(st.accessPoints) >= s3fMaxAccess {
		return nil, s3fQuota("at most %d access points can exist", s3fMaxAccess)
	}
	if token == "" {
		token = uuid.NewString()
	}
	id := "fsap-" + slrHex(9)[:17]
	ap := &s3fAccessPoint{id: id, arn: f.arn + "/access-point/" + id, fs: f.id, token: token, posix: slrCloneMap(slrMap(in, "posixUser")), root: slrCloneMap(root), tags: tags}
	st.accessPoints[id] = ap
	return ap.describe(true), nil
}

func (s *Server) s3fGetAccessPoint(c slrCall) (map[string]any, *slrErr) {
	st := s.s3Files
	st.mu.Lock()
	defer st.mu.Unlock()
	ap, err := st.accessPoint(slrStr(c.in, "accessPointId"))
	if err != nil {
		return nil, err
	}
	return ap.describe(true), nil
}

func (s *Server) s3fDeleteAccessPoint(c slrCall) (map[string]any, *slrErr) {
	st := s.s3Files
	st.mu.Lock()
	defer st.mu.Unlock()
	ap, err := st.accessPoint(slrStr(c.in, "accessPointId"))
	if err != nil {
		return nil, err
	}
	delete(st.accessPoints, ap.id)
	return map[string]any{}, nil
}

func (s *Server) s3fListAccessPoints(c slrCall) (map[string]any, *slrErr) {
	st := s.s3Files
	st.mu.Lock()
	defer st.mu.Unlock()
	f, err := st.fs(slrStr(c.in, "fileSystemId"))
	if err != nil {
		return nil, err
	}
	var list []*s3fAccessPoint
	for _, ap := range st.accessPoints {
		if ap.fs == f.id {
			list = append(list, ap)
		}
	}
	sort.Slice(list, func(a, b int) bool { return list[a].id < list[b].id })
	limit, _ := slrInt(c.in, "maxResults")
	start, end, next, err := slrPage(len(list), slrStr(c.in, "nextToken"), int(limit), 100)
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, end-start)
	for _, ap := range list[start:end] {
		out = append(out, ap.describe(false))
	}
	return map[string]any{"accessPoints": out, "nextToken": next}, nil
}
