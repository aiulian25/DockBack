package storage

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"dockback/internal/egress"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// A destination decides how much a listing holds. A hostile or broken one could
// answer with endless entries or one endless folder, and a read token could ask
// again and again; a stalled SFTP server kept the goroutine and the socket after
// the request had gone.

func TestAListingBudgetStopsPastTheCap(t *testing.T) {
	var budget listingBudget
	for range maxListedEntries {
		if err := budget.take(); err != nil {
			t.Fatalf("within the cap: %v", err)
		}
	}
	if err := budget.take(); !errors.Is(err, ErrListingTooLong) {
		t.Fatalf("past the cap: want ErrListingTooLong, got %v", err)
	}
}

func TestACappedReaderStopsAndSaysSo(t *testing.T) {
	capped := &cappedReader{reader: strings.NewReader("0123456789"), left: 4}
	read, err := io.ReadAll(capped)
	if string(read) != "0123" || !errors.Is(err, ErrListingTooLong) || !capped.exceeded {
		t.Fatalf("read %q, err %v, exceeded %v", read, err, capped.exceeded)
	}
	whole := &cappedReader{reader: strings.NewReader("0123"), left: 4}
	if read, err := io.ReadAll(whole); string(read) != "0123" || err != nil || whole.exceeded {
		t.Fatalf("exactly the cap: read %q, err %v, exceeded %v", read, err, whole.exceeded)
	}
}

// The walk skips a folder it cannot read. A lost connection, an ended request or
// the cap is not such a folder: skipping them returned what was listed so far as
// if it were everything.
func TestAnSFTPListingThatCannotGoOnIsNotSkipped(t *testing.T) {
	live := context.Background()
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	cases := []struct {
		name   string
		ctx    context.Context
		capped *cappedReader
		err    error
		want   bool
	}{
		{"a missing folder", live, &cappedReader{}, &sftp.StatusError{Code: 2}, false},
		{"the cap", live, &cappedReader{exceeded: true}, sftp.ErrSSHFxConnectionLost, true},
		{"a lost connection", live, &cappedReader{}, sftp.ErrSSHFxConnectionLost, true},
		{"an ended request", ended, &cappedReader{}, nil, true},
	}
	for _, tc := range cases {
		if broken := sftpListingBroken(tc.ctx, tc.capped, tc.err) != nil; broken != tc.want {
			t.Errorf("%s: broken=%v, want %v", tc.name, broken, tc.want)
		}
	}
}

// webdavFolder answers a PROPFIND of the root with itself and the entries write
// produces, as a WebDAV server lists a folder.
func webdavFolder(t *testing.T, write func(w io.Writer) error) *WebDAV {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != propfindMethod {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusMultiStatus)
		fmt.Fprint(w, `<?xml version="1.0"?><d:multistatus xmlns:d="DAV:">`)
		fmt.Fprint(w, `<d:response><d:href>/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
		if write(w) == nil {
			fmt.Fprint(w, `</d:multistatus>`)
		}
	}))
	t.Cleanup(server.Close)
	backend, err := NewFromConfig(TypeWebDAV, map[string]string{"url": server.URL})
	if err != nil {
		t.Fatal(err)
	}
	return backend.(*WebDAV)
}

func webdavFile(w io.Writer, index int) error {
	_, err := fmt.Fprintf(w, `<d:response><d:href>/f%d</d:href><d:propstat><d:prop><d:getcontentlength>1</d:getcontentlength><d:resourcetype/></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`, index)
	return err
}

func TestAWebDAVListingStopsPastTheEntryCap(t *testing.T) {
	folder := webdavFolder(t, func(w io.Writer) error {
		for index := range maxListedEntries + 1 {
			if err := webdavFile(w, index); err != nil {
				return err
			}
		}
		return nil
	})
	keys, err := folder.List(context.Background(), "")
	if !errors.Is(err, ErrListingTooLong) || keys != nil {
		t.Fatalf("want the listing refused, got %d keys and %v", len(keys), err)
	}
}

// One folder whose answer never ends is cut off while it is read.
func TestAnEndlessWebDAVFolderIsCutOff(t *testing.T) {
	folder := webdavFolder(t, func(w io.Writer) error {
		for index := 0; ; index++ {
			if err := webdavFile(w, index); err != nil {
				return err
			}
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	keys, err := folder.List(ctx, "")
	if !errors.Is(err, ErrListingTooLong) || keys != nil {
		t.Fatalf("want the listing refused, got %d keys and %v", len(keys), err)
	}
}

// startStalledSFTPServer accepts the SSH connection and the sftp subsystem, then
// never answers. released is closed once the client has let the connection go.
func startStalledSFTPServer(t *testing.T) (addr string, released <-chan struct{}) {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	config := &ssh.ServerConfig{NoClientAuth: true}
	config.AddHostKey(signer)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	letGo := make(chan struct{})
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, channels, requests, err := ssh.NewServerConn(conn, config)
		if err != nil {
			return
		}
		go ssh.DiscardRequests(requests)
		for incoming := range channels {
			channel, channelRequests, err := incoming.Accept()
			if err != nil {
				continue
			}
			go func() {
				for request := range channelRequests {
					_ = request.Reply(request.Type == "subsystem", nil)
				}
			}()
			_, _ = io.Copy(io.Discard, channel)
			close(letGo)
			return
		}
	}()
	return listener.Addr().String(), letGo
}

func TestAStalledSFTPServerIsLetGoWhenTheRequestEnds(t *testing.T) {
	addr, released := startStalledSFTPServer(t)
	backend, err := NewSFTP(sftpTestCfg(addr))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := backend.(*SFTP).List(ctx, ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want the listing to give up with the request, got %v", err)
	}
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("the connection to the stalled server was still open five seconds after the request ended")
	}
}

// SFTP and SMB dialed for themselves, after the egress guard had approved only
// the name. They now dial through it: an allowed name that resolves to loopback
// reaches nothing until the address is listed (hosted finding
// acf_e65e792c84704bbe5681ba54b51bf2be).
func TestSFTPAndSMBDialThroughTheEgressGuard(t *testing.T) {
	t.Cleanup(func() { egress.Configure(nil) })
	root := t.TempDir()
	sftpAddr, _, stop := startSFTPServer(t, root)
	defer stop()
	_, sftpPort, _ := net.SplitHostPort(sftpAddr)
	sftpConfig := sftpTestCfg(sftpAddr)
	sftpConfig["host"] = "localhost"
	sftpBackend, err := NewSFTP(sftpConfig)
	if err != nil {
		t.Fatal(err)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	var smbConnections atomic.Int32
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			smbConnections.Add(1)
			conn.Close()
		}
	}()
	_, smbPort, _ := net.SplitHostPort(listener.Addr().String())
	smbBackend, err := NewSMB(map[string]string{"host": "localhost", "port": smbPort, "share": "backups", "username": "u", "password": "p"})
	if err != nil {
		t.Fatal(err)
	}

	egress.Configure([]string{"localhost"})
	if err := sftpBackend.(*SFTP).Ping(context.Background()); err == nil || !strings.Contains(err.Error(), "egress denied") {
		t.Errorf("SFTP to a name that resolves to loopback: want refused, got %v", err)
	}
	if _, _, cleanup, err := smbBackend.session(); err == nil || !strings.Contains(err.Error(), "egress denied") {
		if cleanup != nil {
			cleanup()
		}
		t.Errorf("SMB to a name that resolves to loopback: want refused, got %v", err)
	}
	if n := smbConnections.Load(); n != 0 {
		t.Errorf("the refused SMB dial still connected %d time(s)", n)
	}

	egress.Configure([]string{"localhost", "127.0.0.1", "::1"})
	if err := sftpBackend.(*SFTP).Ping(context.Background()); err != nil {
		t.Errorf("SFTP with the address listed (port %s): %v", sftpPort, err)
	}
}
