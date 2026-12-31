package dockercli

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
)

// TLS certificate inventory (F143).
//
// A handful of applications carry certificates inside their own data — a
// reverse proxy most obviously, where the certificate files and the routing
// table that references them are the deployment. For those, "did the files come
// back?" is not the same question as "did the volume come back", and the answer
// nobody wants to discover from a browser is that a certificate is missing,
// unreadable, or expired.
//
// Only the PUBLIC half is ever read. A certificate is a public document — it is
// handed to every client that connects — so copying it out to parse its validity
// dates adds no exposure. The private key beside it is the opposite, and it is
// never read: its presence is established by testing that the file exists, and
// its bytes never leave the container.

// maxCertFiles caps how many certificate files one scan returns, so a directory
// full of them cannot spawn unbounded work.
const maxCertFiles = 60

// maxCertFileSize caps the size of a file the scan will copy, as a `find -size`
// literal. A real certificate chain is a few kilobytes; anything approaching a
// megabyte is not one.
const maxCertFileSize = "1024k"

// certFileName holds the sidecar's output to a numbered .pem, so a (trusted)
// sidecar can only ever produce the shape we expect — defence in depth, the
// same discipline the SQLite snapshot extraction uses.
var certFileName = regexp.MustCompile(`^[0-9]+\.pem$`)

// CertFile is one certificate file read out of a container's volumes (F143).
type CertFile struct {
	// Path is the file's absolute path inside the container.
	Path string
	// PEM is the certificate's own bytes — the public half, nothing else.
	PEM []byte
	// HasKey reports that a private key file sits beside it. Established by
	// testing for the file; its contents are never read.
	HasKey bool
}

// CertScan is what one look for certificates found, and how far it can be
// trusted about what it did not find (FIX-068). A path missing from Files is
// absent only if the scan read every candidate there was.
type CertScan struct {
	Files []CertFile
	// Truncated says there were more candidate files than one scan reads, so a
	// file beyond the limit was never looked at.
	Truncated bool
	// Unread lists candidates that were found and could not be copied out.
	Unread []string
}

// ConfirmsAbsent reports whether the scan establishes that no certificate file
// is at path: it finished, it was not cut short, and it did not fail to read
// that very file. Anything less is "not known", which is not "missing".
func (s CertScan) ConfirmsAbsent(path string) bool {
	return !s.Truncated && !slices.Contains(s.Unread, path)
}

// The members the scan's helper writes beside the certificates. The completion
// member is written last and holds how many candidates there were in all: a
// stream without it is a scan that stopped part-way, whatever else it holds.
const (
	certIndexMember    = "index.txt"
	certUnreadMember   = "unread.txt"
	certCompleteMember = "complete.txt"
)

// ReadCertificates copies the certificate files under the given container
// directories out of a target's volumes, via a READ-ONLY sidecar (F143).
//
// Best-effort and bounded: an unreachable node, a sidecar image without the
// tools, or a root that does not exist yields fewer results or none, never an
// error that should fail a backup or a restore. The caller distinguishes "found
// nothing" from "could not look", because those call for opposite reactions.
func ReadCertificates(ctx context.Context, c *client.Client, targetID string, roots []string) (CertScan, error) {
	if len(roots) == 0 {
		return CertScan{}, nil
	}
	if err := ensureSidecar(ctx, c); err != nil {
		return CertScan{}, err
	}

	hostConfig, err := readerHostConfig(ctx, c, targetID)
	if err != nil {
		return CertScan{}, err
	}
	created, err := createHelper(ctx, c,
		&container.Config{Image: sidecarRef(), Cmd: []string{"sh", "-c", certScanScript(roots)}, AttachStdout: true, AttachStderr: true, Labels: sidecarLabels()},
		hostConfig)
	if err != nil {
		return CertScan{}, fmt.Errorf("certificate scan sidecar create: %w", err)
	}
	sidecarID := created.ID
	defer removeContainer(c, sidecarID)

	att, err := c.ContainerAttach(ctx, sidecarID, container.AttachOptions{Stream: true, Stdout: true, Stderr: true})
	if err != nil {
		return CertScan{}, fmt.Errorf("certificate scan attach: %w", err)
	}
	if err := c.ContainerStart(ctx, sidecarID, container.StartOptions{}); err != nil {
		att.Close()
		return CertScan{}, fmt.Errorf("certificate scan start: %w", err)
	}
	var stdout, stderr bytes.Buffer
	copyDone := make(chan error, 1)
	go func() { _, e := stdcopy.StdCopy(&stdout, &stderr, att.Reader); copyDone <- e }()
	var copyErr error
	select {
	case copyErr = <-copyDone:
	case <-ctx.Done():
		att.Close()
		return CertScan{}, ctx.Err()
	}
	att.Close()
	exitCode, err := helperExitCode(ctx, c, sidecarID)
	if err != nil {
		return CertScan{}, fmt.Errorf("certificate scan: its helper's outcome could not be read: %w", err)
	}
	return certScanFrom(stdout.Bytes(), stderr.String(), copyErr, exitCode)
}

// certScanScript is what the helper runs: it copies the candidate certificate
// files under roots to /out, with an index, and writes the archive of /out to
// its output. Pure, so the script and the parser can be checked against each other.
func certScanScript(roots []string) string {
	// Collect candidates first, into a file, so the numbering loop below is NOT a
	// pipeline: busybox ash runs the right-hand side of a pipe in a subshell, and
	// a counter incremented there would be lost.
	var script strings.Builder
	script.WriteString("mkdir -p /out; { for d in")
	for _, r := range roots {
		script.WriteString(" '")
		script.WriteString(shellEscape(r))
		script.WriteString("'")
	}
	script.WriteString(`; do [ -d "$d" ] || continue; ` +
		`find "$d" -type f -size -` + maxCertFileSize +
		` \( -name 'fullchain.pem' -o -name 'cert.pem' -o -name 'certificate.pem' -o -name '*.crt' \) 2>/dev/null; ` +
		`done; } > /tmp/certall 2>/dev/null; ` +
		`total=$(wc -l < /tmp/certall); head -n ` + fmt.Sprint(maxCertFiles) + ` /tmp/certall > /tmp/certlist; ` +
		`i=0; while IFS= read -r f; do i=$((i+1)); ` +
		// A candidate that cannot be copied is named, not dropped: its absence
		// from the result is then known to be a failed read.
		`cp "$f" "/out/$i.pem" 2>/dev/null || { printf '%s\n' "$f" >> /out/` + certUnreadMember + `; continue; }; ` +
		// The private key's presence, and only its presence. Nothing reads it.
		`dd=$(dirname "$f"); k=0; ` +
		`[ -f "$dd/privkey.pem" ] && k=1; ` +
		`for kf in "$dd"/*.key; do [ -f "$kf" ] && k=1; done; ` +
		`printf '%s\t%s\t%s\n' "$i" "$f" "$k" >> /out/` + certIndexMember + `; ` +
		// Written last, so a helper that died earlier leaves no claim to have finished.
		`done < /tmp/certlist; printf '%s\n' "$total" > /out/` + certCompleteMember + `; tar -cf - -C /out .`)
	return script.String()
}

// helperExitCode waits, within ctx, for a helper that has closed its output to
// exit, and returns its exit code.
func helperExitCode(ctx context.Context, c *client.Client, helperID string) (int64, error) {
	exited, failed := c.ContainerWait(ctx, helperID, container.WaitConditionNotRunning)
	select {
	case status := <-exited:
		return status.StatusCode, nil
	case err := <-failed:
		return 0, err
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// certScanFrom judges a finished helper run. Only a stream that was read to its
// end, from a helper that exited cleanly, and that carries the helper's own
// completion member is a scan; anything else is a failure to look, and is
// returned as one so that nothing is concluded from what it did not list.
func certScanFrom(output []byte, said string, copyErr error, exitCode int64) (CertScan, error) {
	if copyErr != nil {
		return CertScan{}, fmt.Errorf("certificate scan: its output broke off: %w", copyErr)
	}
	if exitCode != 0 {
		return CertScan{}, fmt.Errorf("certificate scan: its helper exited %d: %s", exitCode, strings.TrimSpace(said))
	}
	return parseCertTar(output)
}

// parseCertTar turns the sidecar's tar (index.txt + numbered .pem files, the
// unread list and the completion member) into the scan. Split out so the
// parsing is testable without Docker.
//
// No bytes at all, and a tar without the completion member, are both a scan
// that did not finish: an empty archive reads as "end of file" straight away,
// which used to pass for "the target holds no certificates".
func parseCertTar(raw []byte) (CertScan, error) {
	type entry struct {
		path   string
		hasKey bool
	}
	index := map[string]entry{}
	pems := map[string][]byte{}
	scan := CertScan{}
	candidates, completed := 0, false

	tr := tar.NewReader(bytes.NewReader(raw))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return CertScan{}, fmt.Errorf("certificate scan output: %w", err)
		}
		if h.FileInfo().IsDir() {
			continue
		}
		base := filepath.Base(h.Name)
		switch {
		case base == certIndexMember:
			b, _ := io.ReadAll(io.LimitReader(tr, 1<<20))
			for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
				parts := strings.Split(line, "\t")
				if len(parts) < 3 {
					continue
				}
				index[strings.TrimSpace(parts[0])] = entry{path: parts[1], hasKey: strings.TrimSpace(parts[2]) == "1"}
			}
		case base == certUnreadMember:
			b, _ := io.ReadAll(io.LimitReader(tr, 1<<20))
			scan.Unread = strings.Split(strings.TrimSpace(string(b)), "\n")
		case base == certCompleteMember:
			b, _ := io.ReadAll(io.LimitReader(tr, 1<<10))
			total, err := strconv.Atoi(strings.TrimSpace(string(b)))
			if err != nil {
				return CertScan{}, fmt.Errorf("certificate scan output: its completion record is unreadable: %q", strings.TrimSpace(string(b)))
			}
			candidates, completed = total, true
		case certFileName.MatchString(base):
			b, _ := io.ReadAll(io.LimitReader(tr, 1<<20))
			pems[strings.TrimSuffix(base, ".pem")] = b
		}
	}
	if !completed {
		return CertScan{}, errors.New("certificate scan: its helper sent no completion record, so it did not finish")
	}
	scan.Truncated = candidates > maxCertFiles

	for n, e := range index {
		pem, ok := pems[n]
		if !ok || len(pem) == 0 || e.path == "" {
			continue
		}
		scan.Files = append(scan.Files, CertFile{Path: e.path, PEM: pem, HasKey: e.hasKey})
	}
	return scan, nil
}

// certScanTimeout bounds a certificate scan. It reads a handful of small files,
// so anything beyond this is a stuck sidecar rather than slow work.
const certScanTimeout = 2 * time.Minute

// ReadCertificatesBounded is ReadCertificates with its own timeout, so a caller
// on a long-lived context cannot hang on it.
func ReadCertificatesBounded(ctx context.Context, c *client.Client, targetID string, roots []string) (CertScan, error) {
	cctx, cancel := context.WithTimeout(ctx, certScanTimeout)
	defer cancel()
	return ReadCertificates(cctx, c, targetID, roots)
}
