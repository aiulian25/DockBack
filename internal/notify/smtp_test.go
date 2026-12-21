package notify

import (
	"bufio"
	"net"
	"net/smtp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"dockback/internal/egress"
)

// fakeMailServer answers SMTP without STARTTLS or AUTH, keeps the last message,
// and counts connections.
type fakeMailServer struct {
	addr        string
	connections atomic.Int32
	received    atomic.Pointer[string]
}

func startFakeMailServer(t *testing.T) *fakeMailServer {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	server := &fakeMailServer{addr: listener.Addr().String()}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			server.connections.Add(1)
			go server.serve(conn)
		}
	}()
	return server
}

func (server *fakeMailServer) serve(conn net.Conn) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	reply := func(line string) { _, _ = conn.Write([]byte(line + "\r\n")) }
	reply("220 fake ready")
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		command := strings.ToUpper(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(command, "EHLO"), strings.HasPrefix(command, "HELO"):
			reply("250 fake")
		case command == "DATA":
			reply("354 go ahead")
			var message strings.Builder
			for {
				dataLine, err := reader.ReadString('\n')
				if err != nil || dataLine == ".\r\n" {
					break
				}
				message.WriteString(dataLine)
			}
			body := message.String()
			server.received.Store(&body)
			reply("250 queued")
		case command == "QUIT":
			reply("221 bye")
			return
		default:
			reply("250 ok")
		}
	}
}

func (server *fakeMailServer) config(t *testing.T) EmailConfig {
	host, port, _ := net.SplitHostPort(server.addr)
	portNumber, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	return EmailConfig{Host: host, Port: portNumber, From: "dockback@example.test", To: "operator@example.test"}
}

// The mail server's name was approved and then resolved by smtp.SendMail's own
// dial. An allowed name that resolves to loopback now reaches nothing until the
// address itself is listed (hosted finding acf_e65e792c84704bbe5681ba54b51bf2be).
func TestEmailGoesOnlyWhereTheListAllowsTheAddress(t *testing.T) {
	t.Cleanup(func() { egress.Configure(nil) })
	server := startFakeMailServer(t)
	cfg := server.config(t)
	cfg.Host = "localhost"
	d := &Dispatcher{}

	egress.Configure([]string{"localhost"})
	if err := d.sendEmail(cfg, SevInfo, "t", "m"); err == nil || !strings.Contains(err.Error(), "egress denied") {
		t.Fatalf("a name that resolves to loopback: want the mail refused, got %v", err)
	}
	if n := server.connections.Load(); n != 0 {
		t.Fatalf("the refused mail still connected %d time(s)", n)
	}

	egress.Configure([]string{"localhost", "127.0.0.1", "::1"})
	if err := d.sendEmail(cfg, SevInfo, "the subject", "the message"); err != nil {
		t.Fatalf("with the address listed: %v", err)
	}
	if body := server.received.Load(); body == nil || !strings.Contains(*body, "the message") {
		t.Fatalf("the mail did not arrive: %v", body)
	}
}

// A server that offers no AUTH is refused rather than sent the mail without the
// credentials the operator configured, as smtp.SendMail does.
func TestEmailWithCredentialsNeedsAServerThatOffersAuth(t *testing.T) {
	server := startFakeMailServer(t)
	conn, err := net.Dial("tcp", server.addr)
	if err != nil {
		t.Fatal(err)
	}
	auth := smtp.PlainAuth("", "user", "password", "localhost")
	err = sendMailOver(conn, "localhost", auth, "dockback@example.test", []string{"operator@example.test"}, []byte("body"))
	if err == nil || !strings.Contains(err.Error(), "AUTH") {
		t.Fatalf("want the mail refused for want of AUTH, got %v", err)
	}
	if server.received.Load() != nil {
		t.Fatal("the mail was sent without the configured credentials")
	}
}

func TestAnAddressWithALineBreakIsRefused(t *testing.T) {
	server := startFakeMailServer(t)
	conn, err := net.Dial("tcp", server.addr)
	if err != nil {
		t.Fatal(err)
	}
	err = sendMailOver(conn, "localhost", nil, "dockback@example.test", []string{"operator@example.test\r\nRCPT TO:<other@example.test>"}, []byte("body"))
	if err == nil {
		t.Fatal("an address with a line break was sent")
	}
}
