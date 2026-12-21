package egress

import (
	"context"
	"errors"
	"net"
	"net/http"
	neturl "net/url"
	"testing"
	"time"
)

const defaultTestTimeout = 2 * time.Second

// An allowed name, or any name under an allowed domain, resolved to whatever its
// DNS said, after the guard had approved the name: 127.0.0.1, the cloud metadata
// service at 169.254.169.254, a private address (hosted finding
// acf_e65e792c84704bbe5681ba54b51bf2be).

func recordingDialer(dialed *[]string) DialFunc {
	return func(_ context.Context, _, address string) (net.Conn, error) {
		*dialed = append(*dialed, address)
		return nil, errors.New("base reached")
	}
}

func TestAnAllowedNameIsNotDialedAtAnInternalAddress(t *testing.T) {
	internal := map[string]string{
		"loopback":              "127.0.0.1",
		"cloud metadata":        "169.254.169.254",
		"private":               "10.0.0.5",
		"another private range": "172.20.1.20",
		"carrier-grade NAT":     "100.64.1.1",
		"unspecified":           "0.0.0.0",
		"IPv6 loopback":         "::1",
		"IPv6 unique local":     "fd00::5",
		"IPv6 link-local":       "fe80::1",
		"IPv4-mapped private":   "::ffff:10.0.0.5",
	}
	for name, address := range internal {
		answerDNS(t, map[string][]string{"backups.example.com": {address}})
		var dialed []string
		guard := Parse([]string{"*.example.com"}).GuardDial(recordingDialer(&dialed))
		if _, err := guard(context.Background(), "tcp", "backups.example.com:443"); err == nil || err.Error() == "base reached" {
			t.Errorf("%s (%s): want the dial refused, got %v", name, address, err)
		}
		if len(dialed) != 0 {
			t.Errorf("%s: dialed %v", name, dialed)
		}
	}
}

func TestAListedNetworkIsReachedByName(t *testing.T) {
	answerDNS(t, map[string][]string{"nas.home.arpa": {"10.168.1.20"}})
	var dialed []string
	guard := Parse([]string{"nas.home.arpa", "10.168.1.0/24"}).GuardDial(recordingDialer(&dialed))
	if _, err := guard(context.Background(), "tcp", "nas.home.arpa:445"); err == nil || err.Error() != "base reached" {
		t.Fatalf("want the dial through, got %v", err)
	}
	if len(dialed) != 1 || dialed[0] != "10.168.1.20:445" {
		t.Fatalf("want the listed address dialed, got %v", dialed)
	}
}

// A name that answers with both is dialed only at the address the list allows.
func TestOnlyTheAllowedAddressesOfANameAreDialed(t *testing.T) {
	answerDNS(t, map[string][]string{"backups.example.com": {"127.0.0.1", publicAddress}})
	var dialed []string
	guard := Parse([]string{"backups.example.com"}).GuardDial(recordingDialer(&dialed))
	_, _ = guard(context.Background(), "tcp", "backups.example.com:443")
	if len(dialed) != 1 || dialed[0] != publicAddress+":443" {
		t.Fatalf("want only the public address dialed, got %v", dialed)
	}
}

func TestAnInternalAddressIsRecordedInAuditMode(t *testing.T) {
	answerDNS(t, map[string][]string{"backups.example.com": {"169.254.169.254"}})
	seen := recorder(t)
	withAudit(t, true)
	var dialed []string
	guard := Parse([]string{"backups.example.com"}).GuardDial(recordingDialer(&dialed))
	_, _ = guard(context.Background(), "tcp", "backups.example.com:443")
	if len(dialed) != 1 || dialed[0] != "backups.example.com:443" {
		t.Errorf("auditing: the dial must go ahead as before, got %v", dialed)
	}
	if len(*seen) != 1 || (*seen)[0] != "169.254.169.254" {
		t.Errorf("auditing: the address enforcement would refuse should be recorded, got %v", *seen)
	}
}

func TestAnIPLiteralIsMatchedAsWritten(t *testing.T) {
	answerDNS(t, nil)
	var dialed []string
	guard := Parse([]string{"10.0.0.5"}).GuardDial(recordingDialer(&dialed))
	if _, err := guard(context.Background(), "tcp", "10.0.0.5:22"); err == nil || err.Error() != "base reached" {
		t.Fatalf("a listed IP: want the dial through, got %v", err)
	}
}

// Through a proxy the dial guard sees only the proxy, so the request's own host
// is checked before the proxy is used.
func TestAProxiedRequestIsCheckedForItsOwnHost(t *testing.T) {
	t.Cleanup(func() { Configure(nil) })
	Configure([]string{"allowed.example.com", "proxy.internal"})
	proxyURL, _ := neturl.Parse("http://proxy.internal:3128")
	proxy := GuardProxy(func(*http.Request) (*neturl.URL, error) { return proxyURL, nil })

	refused, _ := http.NewRequest(http.MethodGet, "https://elsewhere.example.net/x", nil)
	if _, err := proxy(refused); err == nil {
		t.Error("a request for a host the list does not name went to the proxy")
	}
	allowed, _ := http.NewRequest(http.MethodGet, "https://allowed.example.com/x", nil)
	if got, err := proxy(allowed); err != nil || got != proxyURL {
		t.Errorf("an allowed host: got %v, %v", got, err)
	}
}

// The clients that dial for themselves go through the same guard.
func TestDialTimeoutRefusesAnInternalAddress(t *testing.T) {
	t.Cleanup(func() { Configure(nil) })
	answerDNS(t, map[string][]string{"sftp.example.com": {"127.0.0.1"}})
	Configure([]string{"sftp.example.com"})
	if conn, err := DialTimeout("tcp", "sftp.example.com:22", defaultTestTimeout); err == nil {
		conn.Close()
		t.Fatal("want the dial refused")
	}
}
