package server

import (
	"fmt"
	"net/http"
)

// WorkSpaces Instances volumes: EC2 volumes, created, modified, attached to a
// workspace instance's EC2 instance and deleted through the EC2 store (with
// wsiStore.mu released).

type wsiVolumeLimits struct{ minSize, maxSize, minIops, maxIops, maxThroughput int }

// EBS limits per volume type; iops/throughput are 0 where they can't be set.
var wsiVolumeTypes = map[string]wsiVolumeLimits{
	"gp2": {1, 16384, 0, 0, 0}, "gp3": {1, 16384, 3000, 16000, 1000},
	"io1": {4, 16384, 100, 64000, 0}, "io2": {4, 16384, 100, 64000, 0},
	"st1": {125, 16384, 0, 0, 0}, "sc1": {125, 16384, 0, 0, 0}, "standard": {1, 1024, 0, 0, 0},
}

// wsiCheckVolume validates size, iops and throughput for a volume type; a
// zero value means "not set".
func wsiCheckVolume(volumeType string, size, iops, throughput int) *cborErr {
	lim, ok := wsiVolumeTypes[volumeType]
	if !ok {
		return wsiInvalid("VolumeType " + volumeType + " is not supported")
	}
	if size != 0 && (size < lim.minSize || size > lim.maxSize) {
		return wsiInvalid(fmt.Sprintf("a %s volume must be %d-%d GiB", volumeType, lim.minSize, lim.maxSize))
	}
	if iops != 0 && (lim.maxIops == 0 || iops < lim.minIops || iops > lim.maxIops) {
		return wsiInvalid("Iops is not valid for a " + volumeType + " volume")
	}
	if throughput != 0 && (lim.maxThroughput == 0 || throughput < 125 || throughput > lim.maxThroughput) {
		return wsiInvalid("Throughput is not valid for a " + volumeType + " volume")
	}
	return nil
}

func wsiInt32(v int) *int32 {
	if v == 0 {
		return nil
	}
	n := int32(v)
	return &n
}

func (s *Server) wsiCreateVolume(req cborRequest) (map[string]any, *cborErr) {
	volumeType := cborStr(req.in, "VolumeType")
	if volumeType == "" {
		volumeType = "gp3"
	}
	size, iops, throughput := cborNum(req.in, "SizeInGB", 0), cborNum(req.in, "Iops", 0), cborNum(req.in, "Throughput", 0)
	snapshot := cborStr(req.in, "SnapshotId")
	if size == 0 && snapshot == "" {
		return nil, wsiInvalid("one of SizeInGB or SnapshotId is required")
	}
	if encrypted, _ := cborBool(req.in, "Encrypted"); cborStr(req.in, "KmsKeyId") != "" && !encrypted {
		return nil, wsiInvalid("KmsKeyId requires Encrypted to be true")
	}
	if err := wsiCheckVolume(volumeType, size, iops, throughput); err != nil {
		return nil, err
	}
	if snapshot != "" {
		snaps := s.ec2.DescribeSnapshots([]string{snapshot})
		if len(snaps) != 1 {
			return nil, wsiNotFound("snapshot", snapshot)
		}
		if size == 0 {
			size = int(snaps[0].VolumeSize)
		} else if size < int(snaps[0].VolumeSize) {
			return nil, wsiInvalid("SizeInGB must be at least the snapshot size")
		}
	}

	token := cborStr(req.in, "ClientToken")
	st := s.workspacesInstances
	st.mu.Lock()
	id, hit, mismatch := st.tokens.lookup("CreateVolume", token, req.in)
	st.mu.Unlock()
	if mismatch {
		return nil, wsiConflict("volume", token, "ClientToken %s was already used with different parameters", token)
	}
	if hit {
		return map[string]any{"VolumeId": id}, nil
	}

	// ponytail: two concurrent first calls with one token may both create a
	// volume; a reservation like CreateWorkspaceInstance's fixes that if needed.
	vol, err := s.ec2.CreateVolume(int32(size), cborStr(req.in, "AvailabilityZone"), volumeType, snapshot, wsiSpecTags(req.in, "volume"))
	if err != nil {
		return nil, wsiEC2Err(err, snapshot)
	}
	if iops != 0 || throughput != 0 {
		if _, err := s.ec2.ModifyVolume(vol.ID, nil, wsiInt32(iops), wsiInt32(throughput), nil, nil); err != nil {
			return nil, wsiEC2Err(err, vol.ID)
		}
	}
	st.mu.Lock()
	st.tokens.remember("CreateVolume", token, req.in, vol.ID)
	st.mu.Unlock()
	return map[string]any{"VolumeId": vol.ID}, nil
}

// wsiAllocatedEC2 returns the EC2 instance of an allocated workspace instance.
func (s *Server) wsiAllocatedEC2(id string) (string, *cborErr) {
	st := s.workspacesInstances
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	in, err := st.lookupLocked(id)
	if err != nil {
		return "", err
	}
	if in.state != "ALLOCATED" || in.ec2ID == "" {
		return "", wsiConflict("instance", id, "workspace instance %s is %s; volumes need an ALLOCATED instance", id, in.state)
	}
	return in.ec2ID, nil
}

func (s *Server) wsiAssociateVolume(req cborRequest) (map[string]any, *cborErr) {
	ec2ID, cerr := s.wsiAllocatedEC2(cborStr(req.in, "WorkspaceInstanceId"))
	if cerr != nil {
		return nil, cerr
	}
	volumeID := cborStr(req.in, "VolumeId")
	if _, err := s.ec2.AttachVolume(volumeID, ec2ID, cborStr(req.in, "Device")); err != nil {
		return nil, wsiEC2Err(err, volumeID)
	}
	return map[string]any{}, nil
}

func (s *Server) wsiDisassociateVolume(req cborRequest) (map[string]any, *cborErr) {
	ec2ID, cerr := s.wsiAllocatedEC2(cborStr(req.in, "WorkspaceInstanceId"))
	if cerr != nil {
		return nil, cerr
	}
	volumeID := cborStr(req.in, "VolumeId")
	force := cborStr(req.in, "DisassociateMode") == "FORCE"
	if _, err := s.ec2.DetachVolume(volumeID, ec2ID, cborStr(req.in, "Device"), force); err != nil {
		return nil, wsiEC2Err(err, volumeID)
	}
	return map[string]any{}, nil
}

func (s *Server) wsiModifyVolume(req cborRequest) (map[string]any, *cborErr) {
	volumeID := cborStr(req.in, "VolumeId")
	vols := s.ec2.DescribeVolumes([]string{volumeID})
	if len(vols) != 1 {
		return nil, wsiNotFound("volume", volumeID)
	}
	cur := vols[0]
	volumeType := cborStr(req.in, "VolumeType")
	if volumeType == "" {
		volumeType = cur.VolumeType
	}
	size, iops, throughput := cborNum(req.in, "SizeInGB", 0), cborNum(req.in, "Iops", 0), cborNum(req.in, "Throughput", 0)
	if size == 0 && iops == 0 && throughput == 0 && volumeType == cur.VolumeType {
		return nil, wsiInvalid("ModifyVolume needs at least one change")
	}
	if size != 0 && size < int(cur.SizeGiB) {
		return nil, wsiInvalid("a volume can't be made smaller")
	}
	if err := wsiCheckVolume(volumeType, size, iops, throughput); err != nil {
		return nil, err
	}

	st := s.workspacesInstances
	st.mu.Lock()
	now := st.now()
	if last, ok := st.modified[volumeID]; ok && now.Sub(last) < wsiModifyWindow {
		st.mu.Unlock()
		return nil, wsiResourceErr(http.StatusTooManyRequests, "VolumeModificationRateExceededException", "volume", volumeID,
			"volume %s was modified in the last 6 hours", volumeID)
	}
	st.mu.Unlock()

	var typ *string
	if volumeType != cur.VolumeType {
		typ = &volumeType
	}
	mod, err := s.ec2.ModifyVolume(volumeID, wsiInt32(size), wsiInt32(iops), wsiInt32(throughput), typ, nil)
	if err != nil {
		return nil, wsiEC2Err(err, volumeID)
	}

	st.mu.Lock()
	for id, at := range st.modified {
		if now.Sub(at) >= wsiModifyWindow || len(st.modified) >= wsiMaxModRecords {
			delete(st.modified, id)
		}
	}
	st.modified[volumeID] = now
	st.mu.Unlock()
	return map[string]any{
		"VolumeId": volumeID, "TargetSize": float64(mod.TargetSize), "TargetVolumeType": mod.TargetVolumeType,
		"TargetIops": float64(mod.TargetIops), "TargetThroughput": float64(mod.TargetThroughput),
	}, nil
}

func (s *Server) wsiDeleteVolume(req cborRequest) (map[string]any, *cborErr) {
	volumeID := cborStr(req.in, "VolumeId")
	if err := s.ec2.DeleteVolume(volumeID); err != nil {
		return nil, wsiEC2Err(err, volumeID)
	}
	return map[string]any{}, nil
}
