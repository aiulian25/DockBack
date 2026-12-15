package storage

import (
	"context"
	"crypto/md5"
	"encoding/base64"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// The failure matrix's Object Lock row: an upload to a locked destination was
// refused by a server that enforces S3's rule for uploads under a retention
// period, because the parts of the upload carried no checksum. The mirror
// failed, and the backup stayed without its immutable copy.

const (
	lockModeHeader        = "X-Amz-Object-Lock-Mode"
	lockRetainUntilHeader = "X-Amz-Object-Lock-Retain-Until-Date"
	contentMD5Header      = "Content-Md5"
	checksumHeaderPrefix  = "X-Amz-Checksum-"
	// What the matrix's fixture server answered.
	checksumRuleRefusal = "Content-MD5 OR x-amz-checksum- HTTP header is required for Put Part requests with Object Lock parameters"
)

// checksumRuleS3 is a server that holds an upload to that rule: a part of an
// upload that was started with Object Lock parameters is refused unless it
// carries a Content-MD5 or an x-amz-checksum-* header.
type checksumRuleS3 struct {
	*httptest.Server
	guard           sync.Mutex
	lockMode        string
	retainUntil     string
	partContentMD5s []string
	refusedParts    int
}

func newChecksumRuleS3(t *testing.T) *checksumRuleS3 {
	t.Helper()
	server := &checksumRuleS3{}
	server.Server = httptest.NewServer(http.HandlerFunc(server.serve))
	t.Cleanup(server.Close)
	return server
}

func carriesChecksum(header http.Header) bool {
	if header.Get(contentMD5Header) != "" {
		return true
	}
	for name := range header {
		if strings.HasPrefix(name, checksumHeaderPrefix) {
			return true
		}
	}
	return false
}

func (server *checksumRuleS3) serve(response http.ResponseWriter, request *http.Request) {
	server.guard.Lock()
	defer server.guard.Unlock()
	_, _ = io.Copy(io.Discard, request.Body)
	query := request.URL.Query()
	startsUpload := request.Method == http.MethodPost && query.Has("uploads")
	uploadsPart := request.Method == http.MethodPut && query.Has("partNumber")
	completesUpload := request.Method == http.MethodPost && query.Has("uploadId")

	if startsUpload {
		server.lockMode = request.Header.Get(lockModeHeader)
		server.retainUntil = request.Header.Get(lockRetainUntilHeader)
		response.Header().Set("Content-Type", "application/xml")
		fmt.Fprint(response, `<?xml version="1.0" encoding="UTF-8"?><InitiateMultipartUploadResult><Bucket>backups</Bucket><Key>k</Key><UploadId>up-1</UploadId></InitiateMultipartUploadResult>`)
		return
	}
	if uploadsPart && server.lockMode != "" && !carriesChecksum(request.Header) {
		server.refusedParts++
		response.Header().Set("Content-Type", "application/xml")
		response.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(response, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>InvalidRequest</Code><Message>`+checksumRuleRefusal+`</Message></Error>`)
		return
	}
	if uploadsPart {
		server.partContentMD5s = append(server.partContentMD5s, request.Header.Get(contentMD5Header))
		response.Header().Set("ETag", `"d41d8cd98f00b204e9800998ecf8427e"`)
		return
	}
	if completesUpload {
		response.Header().Set("Content-Type", "application/xml")
		fmt.Fprint(response, `<?xml version="1.0" encoding="UTF-8"?><CompleteMultipartUploadResult><Bucket>backups</Bucket><Key>k</Key><ETag>"d41d8cd98f00b204e9800998ecf8427e"</ETag></CompleteMultipartUploadResult>`)
	}
}

func (server *checksumRuleS3) backend(t *testing.T, lockConfig map[string]string) *S3 {
	t.Helper()
	config := map[string]string{
		"endpoint": strings.TrimPrefix(server.URL, "http://"), "bucket": fakeS3Bucket,
		"access_key": fakeS3AccessKey, "secret_key": fakeS3SecretKey, "region": fakeS3Region, "insecure": "true",
	}
	maps.Copy(config, lockConfig)
	backend, err := NewS3(config)
	if err != nil {
		t.Fatal(err)
	}
	return backend
}

func TestALockedUploadCarriesTheChecksumS3Requires(t *testing.T) {
	server := newChecksumRuleS3(t)
	backend := server.backend(t, map[string]string{"object_lock": "compliance", "lock_days": "1"})
	const archive = "a locked archive"
	started := time.Now().UTC()

	size, err := backend.Put(context.Background(), "node/app/x.dback", strings.NewReader(archive))
	if err != nil {
		t.Fatalf("the upload to a locked destination was refused: %v", err)
	}
	if size != int64(len(archive)) {
		t.Errorf("size = %d, want %d", size, len(archive))
	}

	digest := md5.Sum([]byte(archive))
	wantContentMD5 := base64.StdEncoding.EncodeToString(digest[:])
	if len(server.partContentMD5s) != 1 || server.partContentMD5s[0] != wantContentMD5 {
		t.Errorf("the parts carried Content-MD5 %q, want one part with %q", server.partContentMD5s, wantContentMD5)
	}
	if server.refusedParts != 0 {
		t.Errorf("%d part(s) were refused on the way", server.refusedParts)
	}

	// The checksum must not have cost the upload its lock.
	if server.lockMode != "COMPLIANCE" {
		t.Errorf("lock mode = %q, want COMPLIANCE", server.lockMode)
	}
	retainUntil, err := time.Parse(time.RFC3339, server.retainUntil)
	if err != nil {
		t.Fatalf("retain-until %q: %v", server.retainUntil, err)
	}
	const oneDay = 24 * time.Hour
	if retainUntil.Before(started.Add(oneDay-time.Minute)) || retainUntil.After(started.Add(oneDay+time.Minute)) {
		t.Errorf("retain-until = %s, want one day after %s", retainUntil, started)
	}
}

func TestAnUploadWithoutALockIsNotHeldToTheRule(t *testing.T) {
	server := newChecksumRuleS3(t)
	backend := server.backend(t, nil)

	if _, err := backend.Put(context.Background(), "node/app/x.dback", strings.NewReader("an ordinary archive")); err != nil {
		t.Fatalf("an upload to a destination without a lock failed: %v", err)
	}
	if server.lockMode != "" || server.retainUntil != "" {
		t.Errorf("an unlocked destination sent lock parameters: mode %q, retain-until %q", server.lockMode, server.retainUntil)
	}
	if len(server.partContentMD5s) != 1 || server.partContentMD5s[0] != "" {
		t.Errorf("the parts carried Content-MD5 %q, want one part sent as before, without one", server.partContentMD5s)
	}
}

// Without this the first test proves nothing: the stand-in has to refuse what
// the fixture server refused.
func TestTheStandInRefusesALockedPartWithoutAChecksum(t *testing.T) {
	server := newChecksumRuleS3(t)
	send := func(url string, header http.Header, method string) *http.Response {
		request, err := http.NewRequest(method, url, strings.NewReader("part"))
		if err != nil {
			t.Fatal(err)
		}
		request.Header = header
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { response.Body.Close() })
		return response
	}

	send(server.URL+"/backups/k?uploads", http.Header{lockModeHeader: {"COMPLIANCE"}}, http.MethodPost)
	bare := send(server.URL+"/backups/k?partNumber=1&uploadId=up-1", http.Header{}, http.MethodPut)
	body, _ := io.ReadAll(bare.Body)
	if bare.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), checksumRuleRefusal) {
		t.Errorf("a locked part without a checksum got %d %s", bare.StatusCode, body)
	}
	for _, header := range []http.Header{{contentMD5Header: {"x"}}, {checksumHeaderPrefix + "Crc32c": {"x"}}} {
		if accepted := send(server.URL+"/backups/k?partNumber=1&uploadId=up-1", header, http.MethodPut); accepted.StatusCode != http.StatusOK {
			t.Errorf("a locked part with %v got %d", header, accepted.StatusCode)
		}
	}
}
