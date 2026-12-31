package dockercli

import (
	"archive/tar"
	"bytes"
	"io"
	"strconv"
	"strings"
	"testing"
)

// The sidecar's output shape is a contract between a shell script and this
// parser, so it is worth pinning: an index line per file, a numbered .pem
// beside it, and nothing else trusted.
func certTar(t *testing.T, index string, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	write := func(name, body string) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if index != "" {
		write("./index.txt", index)
	}
	for n, b := range files {
		write("./"+n, b)
	}
	// What a helper that finished always writes: how many candidates there were.
	write("./"+certCompleteMember, strconv.Itoa(strings.Count(index, "\n"))+"\n")
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestParseCertTar(t *testing.T) {
	raw := certTar(t,
		"1\t/etc/letsencrypt/live/npm-4/fullchain.pem\t1\n2\t/data/custom_ssl/cert.pem\t0\n",
		map[string]string{"1.pem": "PEM-ONE", "2.pem": "PEM-TWO"})

	scan, err := parseCertTar(raw)
	if err != nil {
		t.Fatal(err)
	}
	got := scan.Files
	if len(got) != 2 {
		t.Fatalf("expected two certificates, got %d", len(got))
	}
	byPath := map[string]CertFile{}
	for _, f := range got {
		byPath[f.Path] = f
	}
	le := byPath["/etc/letsencrypt/live/npm-4/fullchain.pem"]
	if string(le.PEM) != "PEM-ONE" || !le.HasKey {
		t.Errorf("certbot entry wrong: %+v", le)
	}
	if byPath["/data/custom_ssl/cert.pem"].HasKey {
		t.Error("a certificate with no key beside it must not claim one")
	}
}

func TestParseCertTarIgnoresUnexpectedMembers(t *testing.T) {
	// An index entry with no payload, a payload with no index entry, and a member
	// whose name is not the shape the sidecar produces. None may become a
	// certificate record — a scan that invents entries is worse than one that
	// finds nothing.
	raw := certTar(t, "1\t/a/fullchain.pem\t1\n3\t/c/fullchain.pem\t0\n",
		map[string]string{"1.pem": "ONE", "2.pem": "ORPHAN", "privkey.pem": "SECRET", "../escape.pem": "NOPE"})

	scan, err := parseCertTar(raw)
	if err != nil {
		t.Fatal(err)
	}
	got := scan.Files
	if len(got) != 1 || got[0].Path != "/a/fullchain.pem" {
		t.Fatalf("only the indexed, present certificate may be returned, got %+v", got)
	}
}

func TestParseCertTarEmpty(t *testing.T) {
	// The roots did not exist, or held nothing. "Found nothing" is a legitimate
	// answer and must not read as an error.
	got, err := parseCertTar(certTar(t, "", nil))
	if err != nil || len(got.Files) != 0 {
		t.Fatalf("an empty scan must be empty and silent, got %v / %v", got, err)
	}
	if !got.ConfirmsAbsent("/etc/letsencrypt/live/site/fullchain.pem") {
		t.Error("a scan that finished and found nothing establishes that nothing is there")
	}
}

// FIX-068. A scan that did not finish is a failure to look. It used to read as
// "no certificates", and a restore was then refused for certificates that had
// come back.

func TestAScanThatSentNothingIsNotAnEmptyInventory(t *testing.T) {
	if _, err := parseCertTar(nil); err == nil {
		t.Fatal("no output at all is a helper that never ran its scan, not an empty result")
	}
	if _, err := certScanFrom(nil, "sh: find: not found", nil, 127); err == nil || !strings.Contains(err.Error(), "exited 127") || !strings.Contains(err.Error(), "find: not found") {
		t.Fatalf("a helper that exits non-zero must be reported with what it said: %v", err)
	}
}

func TestAStreamThatBreaksOffIsNotAScan(t *testing.T) {
	whole := certTar(t, "1\t/a/fullchain.pem\t1\n", map[string]string{"1.pem": "ONE"})
	if _, err := parseCertTar(whole[:len(whole)/2]); err == nil {
		t.Error("half a stream must not be read as a result")
	}
	if _, err := certScanFrom(whole, "", io.ErrUnexpectedEOF, 0); err == nil {
		t.Error("a copy that failed must not be read as a result, whatever arrived")
	}
}

func TestATarWithoutItsCompletionRecordDidNotFinish(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: "./index.txt", Mode: 0o600, Size: 0, Typeflag: tar.TypeReg})
	_ = tw.Close()

	if _, err := parseCertTar(buf.Bytes()); err == nil {
		t.Fatal("a well-formed archive from a helper that never reached its last step is not a result")
	}
}

func TestATruncatedOrPartlyUnreadScanCannotConfirmAnAbsence(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	write := func(name, body string) {
		_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(body)), Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte(body))
	}
	write("./index.txt", "1\t/a/fullchain.pem\t1\n")
	write("./1.pem", "ONE")
	write("./"+certUnreadMember, "/b/cert.pem\n")
	write("./"+certCompleteMember, strconv.Itoa(maxCertFiles+5)+"\n")
	_ = tw.Close()

	scan, err := parseCertTar(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if !scan.Truncated || len(scan.Unread) != 1 || len(scan.Files) != 1 {
		t.Fatalf("scan = %+v", scan)
	}
	if scan.ConfirmsAbsent("/z/beyond-the-limit.pem") || scan.ConfirmsAbsent("/b/cert.pem") {
		t.Error("a scan that was cut short, or failed to read a file, cannot say that file is absent")
	}

	complete, err := parseCertTar(certTar(t, "1\t/a/fullchain.pem\t1\n", map[string]string{"1.pem": "ONE"}))
	if err != nil || complete.Truncated || !complete.ConfirmsAbsent("/b/cert.pem") {
		t.Errorf("a complete scan confirms what it did not find: %+v err=%v", complete, err)
	}
}
