package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/csv"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Backup Search's view of the Backup store: the completed, indexed S3 and EBS
// recovery points a search scope selects, and the items in each. S3 items
// are the bucket's objects as of the backup; Stackyard keeps no file-level
// EBS data, so an EBS recovery point holds a fixed set of system files whose
// sizes are derived from the volume ID (deterministic per volume).

const (
	bksMaxItemsPerPoint = 10000
	bksMaxResults       = 10000
	bksMaxScan          = 100000 // items scanned per search job
)

var bksEBSFiles = []string{"/etc/fstab", "/etc/hostname", "/etc/os-release", "/home/ec2-user/.bash_profile", "/var/log/cloud-init.log", "/var/log/messages"}

// bksPoint is a snapshot of one recovery point.
type bksPoint struct {
	arn, vault, source, rtype string
	created, indexed          time.Time
	tags                      map[string]string
	failure                   string // why its items couldn't be read
	count                     int    // items scanned in it
}

// bksItem is one searchable item of a recovery point.
type bksItem struct {
	point             int // index into the job's points
	key               string
	size              int64
	etag, version     string
	created, modified time.Time
}

// bksRecoveryPoints snapshots the Backup store's completed, indexed S3 and
// EBS recovery points under the Backup lock only (callers hold no lock).
func (s *Server) bksRecoveryPoints() []bksPoint {
	st := s.backup
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make([]bksPoint, 0, len(st.recoveryPoints))
	for arn, rp := range st.recoveryPoints {
		rtype := bkStr(rp.rec, "ResourceType")
		indexed := bkStr(rp.rec, "IndexStatus")
		if bkStr(rp.rec, "Status") != "COMPLETED" || (rtype != "S3" && rtype != "EBS") || (indexed != "ACTIVE" && indexed != "PENDING") {
			continue
		}
		created, _ := slrTime(rp.rec["CreationDate"])
		p := bksPoint{arn: arn, vault: bkStr(rp.rec, "BackupVaultName"), source: bkStr(rp.rec, "ResourceArn"), rtype: rtype, created: created, indexed: created, tags: map[string]string{}}
		if rp.index != nil {
			if t, ok := slrTime(rp.index["IndexCreationDate"]); ok {
				p.indexed = t
			}
		}
		for k, v := range st.tags[arn] {
			p.tags[k] = v
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].arn < out[j].arn })
	return out
}

// bksSelect keeps the points the scope selects.
func bksSelect(points []bksPoint, scope map[string]any) []bksPoint {
	rtype := ""
	if types := slrStrings(slrList(scope, "BackupResourceTypes")); len(types) > 0 {
		rtype = types[0]
	}
	window := slrMap(scope, "BackupResourceCreationTime")
	after, hasAfter := slrTime(window["CreatedAfter"])
	before, hasBefore := slrTime(window["CreatedBefore"])
	sources := slrStrings(slrList(scope, "SourceResourceArns"))
	backups := slrStrings(slrList(scope, "BackupResourceArns"))
	tags := slrMap(scope, "BackupResourceTags")
	var out []bksPoint
	for _, p := range points {
		if p.rtype != rtype || (hasAfter && p.created.Before(after)) || (hasBefore && p.created.After(before)) {
			continue
		}
		if len(sources) > 0 && !containsString(sources, p.source) {
			continue
		}
		if len(backups) > 0 && !containsString(backups, p.arn) {
			continue
		}
		matched := true
		for k, v := range tags {
			if want, _ := v.(string); p.tags[k] != want {
				matched = false
				break
			}
		}
		if matched {
			out = append(out, p)
		}
	}
	return out
}

// bksItems reads the items of each point (no lock held: S3 and EC2 take
// their own). A point whose source is gone is marked failed.
func (s *Server) bksItems(points []bksPoint) []bksItem {
	var items []bksItem
	for i := range points {
		p := &points[i]
		if len(items) >= bksMaxScan {
			p.failure = "the search job reached its limit of scanned items"
			continue
		}
		switch p.rtype {
		case "S3":
			bucket := strings.SplitN(strings.TrimPrefix(p.source, "arn:aws:s3:::"), "/", 2)[0]
			objects, err := s.s3.ListObjects(bucket, "")
			if err != nil {
				p.failure = "source bucket " + bucket + " is no longer available"
				continue
			}
			for _, o := range objects {
				if o.UpdatedAt.After(p.created.Add(time.Second)) || p.count >= bksMaxItemsPerPoint || len(items) >= bksMaxScan {
					continue
				}
				p.count++
				items = append(items, bksItem{point: i, key: o.Key, size: int64(o.SizeBytes), etag: o.ETag, version: o.VersionID, created: o.UpdatedAt, modified: o.UpdatedAt})
			}
		case "EBS":
			volume := p.source[strings.LastIndex(p.source, "/")+1:]
			vols := s.ec2.DescribeVolumes([]string{volume})
			if len(vols) != 1 {
				p.failure = "source volume " + volume + " is no longer available"
				continue
			}
			p.count = len(bksEBSFiles)
			for _, path := range bksEBSFiles {
				sum := sha256.Sum256([]byte(volume + path))
				size := int64(64 + binary.BigEndian.Uint32(sum[:4])%65536)
				items = append(items, bksItem{point: i, key: path, size: size, created: vols[0].CreateTime, modified: p.created})
			}
		}
	}
	return items
}

// bksMatches applies the item filters: filters are ORed, the attributes of
// one filter ANDed, and the conditions of one attribute ORed.
func bksMatches(item bksItem, rtype string, filters map[string]any) bool {
	key := "S3ItemFilters"
	if rtype == "EBS" {
		key = "EBSItemFilters"
	}
	list := slrList(filters, key)
	if len(list) == 0 {
		return true
	}
	for _, raw := range list {
		f, _ := raw.(map[string]any)
		ok := bksMatchStrings(slrList(f, "ObjectKeys"), item.key) && bksMatchStrings(slrList(f, "FilePaths"), item.key) &&
			bksMatchLongs(slrList(f, "Sizes"), item.size) && bksMatchTimes(slrList(f, "CreationTimes"), item.created) &&
			bksMatchTimes(slrList(f, "LastModificationTimes"), item.modified) &&
			bksMatchStrings(slrList(f, "VersionIds"), item.version) && bksMatchStrings(slrList(f, "ETags"), item.etag)
		if ok {
			return true
		}
	}
	return false
}

func bksMatchStrings(conds []any, v string) bool {
	if len(conds) == 0 {
		return true
	}
	for _, raw := range conds {
		c, _ := raw.(map[string]any)
		want := slrStr(c, "Value")
		var hit bool
		switch slrStr(c, "Operator") {
		case "NOT_EQUALS_TO":
			hit = v != want
		case "CONTAINS":
			hit = strings.Contains(v, want)
		case "DOES_NOT_CONTAIN":
			hit = !strings.Contains(v, want)
		case "BEGINS_WITH":
			hit = strings.HasPrefix(v, want)
		case "ENDS_WITH":
			hit = strings.HasSuffix(v, want)
		case "DOES_NOT_BEGIN_WITH":
			hit = !strings.HasPrefix(v, want)
		case "DOES_NOT_END_WITH":
			hit = !strings.HasSuffix(v, want)
		default:
			hit = v == want
		}
		if hit {
			return true
		}
	}
	return false
}

func bksCompare(cmp int, op string) bool {
	switch op {
	case "NOT_EQUALS_TO":
		return cmp != 0
	case "LESS_THAN_EQUAL_TO":
		return cmp <= 0
	case "GREATER_THAN_EQUAL_TO":
		return cmp >= 0
	}
	return cmp == 0
}

func bksMatchLongs(conds []any, v int64) bool {
	if len(conds) == 0 {
		return true
	}
	for _, raw := range conds {
		c, _ := raw.(map[string]any)
		want, _ := slrInt(c, "Value")
		cmp := 0
		if v < want {
			cmp = -1
		} else if v > want {
			cmp = 1
		}
		if bksCompare(cmp, slrStr(c, "Operator")) {
			return true
		}
	}
	return false
}

func bksMatchTimes(conds []any, v time.Time) bool {
	if len(conds) == 0 {
		return true
	}
	for _, raw := range conds {
		c, _ := raw.(map[string]any)
		want, ok := slrTime(c["Value"])
		if ok && bksCompare(v.Truncate(time.Second).Compare(want.Truncate(time.Second)), slrStr(c, "Operator")) {
			return true
		}
	}
	return false
}

// bksResultItem is a ListSearchJobResults entry.
func bksResultItem(p bksPoint, it bksItem) map[string]any {
	if p.rtype == "EBS" {
		return map[string]any{"EBSResultItem": map[string]any{
			"BackupResourceArn": p.arn, "SourceResourceArn": p.source, "BackupVaultName": p.vault, "FileSystemIdentifier": "xvda1",
			"FilePath": it.key, "FileSize": it.size, "CreationTime": slrEpoch(it.created), "LastModifiedTime": slrEpoch(it.modified),
		}}
	}
	out := map[string]any{
		"BackupResourceArn": p.arn, "SourceResourceArn": p.source, "BackupVaultName": p.vault,
		"ObjectKey": it.key, "ObjectSize": it.size, "CreationTime": slrEpoch(it.created), "ETag": it.etag,
	}
	if it.version != "" {
		out["VersionId"] = it.version
	}
	return map[string]any{"S3ResultItem": out}
}

// bksCSV renders search results as the CSV an export job writes.
func bksCSV(points []bksPoint, items []bksItem, rtype string) []byte {
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	if rtype == "EBS" {
		_ = w.Write([]string{"BackupResourceArn", "SourceResourceArn", "BackupVaultName", "FileSystemIdentifier", "FilePath", "FileSize", "CreationTime", "LastModifiedTime"})
	} else {
		_ = w.Write([]string{"BackupResourceArn", "SourceResourceArn", "BackupVaultName", "ObjectKey", "ObjectSize", "CreationTime", "ETag", "VersionId"})
	}
	for _, it := range items {
		p := points[it.point]
		size := strconv.FormatInt(it.size, 10)
		if rtype == "EBS" {
			_ = w.Write([]string{p.arn, p.source, p.vault, "xvda1", it.key, size, it.created.Format(time.RFC3339), it.modified.Format(time.RFC3339)})
		} else {
			_ = w.Write([]string{p.arn, p.source, p.vault, it.key, size, it.created.Format(time.RFC3339), it.etag, it.version})
		}
	}
	w.Flush()
	return buf.Bytes()
}
