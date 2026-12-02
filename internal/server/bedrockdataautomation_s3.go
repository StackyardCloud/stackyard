package server

import (
	"fmt"
	"strings"
)

// Bedrock Data Automation reads and writes Stackyard S3 on the caller's
// behalf as the bedrock.amazonaws.com service principal: every object read
// and written is authorized for both the caller and that principal. Reads
// take one named object at a time and are bounded in bytes; callers bound how
// many objects they read. Nothing here runs under a store lock.

const (
	bdaServicePrincipal = "bedrock.amazonaws.com"
	bdaMaxObjectBytes   = 10 << 20
)

type bdaWrite struct {
	bucket, key, contentType string
	body                     []byte
}

func (w bdaWrite) uri() string { return "s3://" + w.bucket + "/" + w.key }

// bdaReadObject reads the object at uri (a version when version is set), at
// most max bytes.
func (s *Server) bdaReadObject(c s3Caller, uri, version string, max int) ([]byte, string, error) {
	bucket, key, err := pszS3Path(uri)
	if err != nil {
		return nil, "", err
	}
	if key == "" || strings.HasSuffix(key, "/") {
		return nil, "", fmt.Errorf("%s does not name an object", uri)
	}
	if !authorizeServiceS3Version(s.s3, c, bdaServicePrincipal, bucket, key, version, "s3:GetObject") {
		return nil, "", fmt.Errorf("access denied reading %s", uri)
	}
	obj, err := s.s3.GetObject(bucket, key)
	if version != "" {
		obj, err = s.s3.GetObjectVersion(bucket, key, version)
	}
	if err != nil {
		return nil, "", fmt.Errorf("%s can't be read", uri)
	}
	if len(obj.Body) > max {
		return nil, "", fmt.Errorf("%s is larger than the %d bytes Stackyard reads", uri, max)
	}
	return obj.Body, obj.ContentType, nil
}

// bdaJoinKey places name under the prefix of an s3:// URI.
func bdaJoinKey(uri, name string) (string, string, error) {
	bucket, key, err := pszS3Path(uri)
	if err != nil {
		return "", "", err
	}
	if key != "" && !strings.HasSuffix(key, "/") {
		key += "/"
	}
	return bucket, key + name, nil
}

// bdaAuthorizeWrites checks every write before any is made and returns why
// one is refused, or "".
func (s *Server) bdaAuthorizeWrites(c s3Caller, writes []bdaWrite) string {
	for _, w := range writes {
		if _, err := s.s3.GetBucket(w.bucket); err != nil {
			return fmt.Sprintf("output bucket %s does not exist", w.bucket)
		}
		if !s.authorizeServiceS3As(c, bdaServicePrincipal, w.bucket, w.key, "s3:PutObject") {
			return "access denied writing " + w.uri()
		}
	}
	return ""
}

func (s *Server) bdaPutAll(writes []bdaWrite) {
	for _, w := range writes {
		_, _ = s.s3.PutObject(w.bucket, w.key, w.contentType, w.body, nil, "", "")
	}
}
