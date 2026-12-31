package dockercli

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/docker/docker/api/types"
)

// HostIPFromDockerAddress extracts a literal IPv4/IPv6 host from a DOCKER_HOST-style
// node address (e.g. "ssh://user@10.168.1.178:22", "tcp://10.0.0.5:2375"). It
// returns "" when the address has no host, is unparseable, or is addressed by a
// name rather than an IP (e.g. "tcp://socket-proxy:2375", "unix:///var/run/...").
// Used to prefill the source/target machine IPs for a cross-host restore remap.
func HostIPFromDockerAddress(addr string) string {
	if addr == "" {
		return ""
	}
	u, err := url.Parse(addr)
	if err != nil {
		return ""
	}
	h := u.Hostname()
	if net.ParseIP(h) != nil {
		return h
	}
	return ""
}

// ResolveHostIP is HostIPFromDockerAddress plus a DNS lookup for a node
// registered by HOSTNAME (F197).
//
// "We already have the machine's IP" is true even then — it is one resolution
// away, and a node addressed as tcp://hp.lan:2375 is exactly the node whose
// operator most needs the remap derived for them. IPv4 is preferred because the
// remap's job is rewriting the RFC1918 addresses people pin in compose files;
// an IPv6-only answer is returned rather than nothing.
//
// Empty when nothing resolves. The caller decides what that means — for an
// opt-in remap it must be a refusal, never a silent no-op.
func ResolveHostIP(ctx context.Context, addr string) string {
	if ip := HostIPFromDockerAddress(addr); ip != "" {
		return ip
	}
	u, err := url.Parse(addr)
	if err != nil {
		return ""
	}
	host := u.Hostname()
	if host == "" {
		// A bare "hp:2375" parses with no scheme and no hostname.
		if h, _, splitErr := net.SplitHostPort(addr); splitErr == nil {
			host = h
		} else {
			host = addr
		}
	}
	if host == "" || strings.ContainsAny(host, "/ ") {
		return ""
	}
	rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIP(rctx, "ip", host)
	if err != nil || len(ips) == 0 {
		return ""
	}
	for _, ip := range ips {
		if v4 := ip.To4(); v4 != nil {
			return v4.String()
		}
	}
	return ips[0].String()
}

// Whole-address remapping (FIX-067).
//
// The source address used to be found with a word-boundary pattern. That is
// right for IPv4 and wrong for IPv6, where a colon is a word boundary INSIDE an
// address: "[::1]" was never found, because "[" and ":" have no boundary between
// them, and remapping 2001:db8::1 rewrote the first part of 2001:db8::1:2, which
// is another machine. An address is now recognised as a whole: the text is read
// in runs of the characters an address is written with, and a run is replaced
// only when it IS the source address, in any spelling of it.
//
// Across families the rule is stated here and applied the same way everywhere:
//
//   - IPv6 to IPv4: an address written in URL brackets loses them
//     (http://[::1]:8080/ becomes http://192.0.2.9:8080/); a bare one is
//     replaced as it stands.
//   - IPv4 to IPv6: the address gains URL brackets where it is followed by a
//     colon (a port), or follows "//" or "@" (a URL authority), because a bare
//     IPv6 address there cannot be told from its port. Anywhere else it is bare.

type addressRemap struct {
	from     net.IP
	fromIsV4 bool
	to       string
	toIsV4   bool
}

// newAddressRemap is the remap from one machine address to another, and false
// when either is not an address or they are the same one.
func newAddressRemap(fromIP, toIP string) (addressRemap, bool) {
	from, to := net.ParseIP(fromIP), net.ParseIP(toIP)
	if from == nil || to == nil || from.Equal(to) {
		return addressRemap{}, false
	}
	return addressRemap{from: from, fromIsV4: !strings.Contains(fromIP, ":"), to: toIP, toIsV4: !strings.Contains(toIP, ":")}, true
}

func isAddressByte(c byte) bool {
	return c == ':' || c == '.' || isHexByte(c)
}

func isHexByte(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func isDottedByte(c byte) bool { return c == '.' || (c >= '0' && c <= '9') }

// isWordByte reports a character that makes what it touches part of a longer
// word, not an address standing on its own.
func isWordByte(c byte) bool {
	return c == '_' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// rewrite replaces every whole occurrence of the source address in text and
// returns the result with how many it replaced.
func (m addressRemap) rewrite(text string) (string, int) {
	var out strings.Builder
	replaced := 0
	for at := 0; at < len(text); {
		if !isAddressByte(text[at]) {
			out.WriteByte(text[at])
			at++
			continue
		}
		end := at
		for end < len(text) && isAddressByte(text[end]) {
			end++
		}
		if m.fromIsV4 {
			replaced += m.rewriteDotted(text, at, end, &out)
			at = end
			continue
		}
		changed, next := m.rewriteColoned(text, at, end, &out)
		replaced += changed
		at = next
	}
	if replaced == 0 {
		return text, 0
	}
	return out.String(), replaced
}

// trimmedAddress narrows a run to the address in it: without one colon in front
// (the separator of "name:address"), and without the full stops or the one
// colon that punctuation leaves behind it. A double colon belongs to an address.
func trimmedAddress(text string, start, end int) (int, int) {
	if end-start >= 2 && text[start] == ':' && text[start+1] != ':' {
		start++
	}
	for end > start && text[end-1] == '.' {
		end--
	}
	if end-start >= 2 && text[end-1] == ':' && text[end-2] != ':' {
		end--
	}
	return start, end
}

// rewriteColoned handles one run when the source is an IPv6 address: the run is
// replaced if, as a whole, it is that address. It returns where reading resumes,
// which is past a closing bracket the replacement made unnecessary.
func (m addressRemap) rewriteColoned(text string, start, end int, out *strings.Builder) (replaced, next int) {
	from, to := trimmedAddress(text, start, end)
	if !m.isSourceV6(text, from, to) {
		out.WriteString(text[start:end])
		return 0, end
	}
	bracketed := from > 0 && text[from-1] == '[' && to < len(text) && text[to] == ']'
	if bracketed && m.toIsV4 && from == start {
		// The opening bracket is the last thing written; the closing one is skipped.
		written := out.String()
		out.Reset()
		out.WriteString(written[:len(written)-1])
		out.WriteString(m.to)
		out.WriteString(text[to:end])
		return 1, end + 1
	}
	out.WriteString(text[start:from])
	out.WriteString(m.to)
	out.WriteString(text[to:end])
	return 1, end
}

func (m addressRemap) isSourceV6(text string, from, to int) bool {
	candidate := text[from:to]
	if !strings.Contains(candidate, ":") {
		return false
	}
	if from > 0 && text[from-1] != ':' && isWordByte(text[from-1]) {
		return false
	}
	if to < len(text) && isWordByte(text[to]) {
		return false
	}
	parsed := net.ParseIP(candidate)
	// An IPv4-mapped address is not the IPv6 source, whatever it maps to.
	return parsed != nil && parsed.To4() == nil && parsed.Equal(m.from)
}

// rewriteDotted handles one run when the source is an IPv4 address. A run that
// is an IPv6 address is left whole, including an IPv4-mapped one; otherwise each
// dotted part of it that is the source address is replaced.
func (m addressRemap) rewriteDotted(text string, start, end int, out *strings.Builder) int {
	from, to := trimmedAddress(text, start, end)
	if whole := text[from:to]; strings.Contains(whole, ":") && net.ParseIP(whole) != nil {
		out.WriteString(text[start:end])
		return 0
	}
	replaced := 0
	for at := start; at < end; {
		if !isDottedByte(text[at]) {
			out.WriteByte(text[at])
			at++
			continue
		}
		partEnd := at
		for partEnd < end && isDottedByte(text[partEnd]) {
			partEnd++
		}
		first, last := at, partEnd
		for first < last && text[first] == '.' {
			first++
		}
		for last > first && text[last-1] == '.' {
			last--
		}
		if !m.isSourceV4(text, first, last) {
			out.WriteString(text[at:partEnd])
			at = partEnd
			continue
		}
		out.WriteString(text[at:first])
		out.WriteString(m.targetFor(text, first, last))
		out.WriteString(text[last:partEnd])
		replaced++
		at = partEnd
	}
	return replaced
}

func (m addressRemap) isSourceV4(text string, from, to int) bool {
	if from > 0 && isWordByte(text[from-1]) {
		return false
	}
	if to < len(text) && isWordByte(text[to]) {
		return false
	}
	parsed := net.ParseIP(text[from:to]).To4()
	return parsed != nil && parsed.Equal(m.from)
}

// targetFor is the target as it must be written in place of an IPv4 source:
// in URL brackets when it is IPv6 and stands where a port or a URL authority
// would otherwise run into it.
func (m addressRemap) targetFor(text string, from, to int) string {
	if m.toIsV4 {
		return m.to
	}
	beforePort := to < len(text) && text[to] == ':'
	inAuthority := (from >= 2 && text[from-2:from] == "//") || (from >= 1 && text[from-1] == '@')
	if beforePort || inAuthority {
		return "[" + m.to + "]"
	}
	return m.to
}

// isSource reports whether a value that holds one address and nothing else is
// the source address, in any spelling, with or without URL brackets.
func (m addressRemap) isSource(address string) bool {
	parsed := net.ParseIP(strings.TrimSuffix(strings.TrimPrefix(address, "["), "]"))
	if parsed == nil {
		return false
	}
	if isV4 := parsed.To4() != nil && !strings.Contains(address, ":"); isV4 != m.fromIsV4 {
		return false
	}
	return parsed.Equal(m.from)
}

// extraHostSeparators are how a "name<sep>address" entry may be written.
const extraHostSeparators = ":="

// rewriteExtraHost remaps one "name:address" (or "name=address") entry. The
// name ends at the first separator, so a name made of hexadecimal letters is
// never read as the start of the address.
func (m addressRemap) rewriteExtraHost(entry string) (string, bool) {
	split := strings.IndexAny(entry, extraHostSeparators)
	if split < 0 {
		return entry, false
	}
	address := entry[split+1:]
	if !m.isSource(address) {
		return entry, false
	}
	target := m.to
	if strings.HasPrefix(address, "[") && !m.toIsV4 {
		target = "[" + m.to + "]"
	}
	return entry[:split+1] + target, true
}

// RemapTextHostIP replaces every whole occurrence of fromIP with toIP in a text
// blob (used for the reconstructed compose file), returning the new bytes and the
// number of substitutions. A no-op (0 changes, original bytes) when the IPs are
// invalid, equal, or absent.
func RemapTextHostIP(data []byte, fromIP, toIP string) ([]byte, int) {
	remap, usable := newAddressRemap(fromIP, toIP)
	if !usable {
		return data, 0
	}
	rewritten, replaced := remap.rewrite(string(data))
	if replaced == 0 {
		return data, 0
	}
	return []byte(rewritten), replaced
}

// RemapContainerHostIP rewrites a container's saved `docker inspect` JSON so that a
// SOURCE machine IP is replaced by the TARGET machine IP wherever it appears in the
// bits that break a cross-host restore:
//
//   - published-port host IPs (HostConfig.PortBindings[*].HostIP) — a port pinned
//     to an IP that doesn't exist on the new host fails to bind, so the container
//     won't start; remapping to the target's own IP preserves the LAN-specific
//     binding rather than widening it to all interfaces;
//   - environment values (Config.Env) — self-referential advertise/URL vars;
//   - extra host entries (HostConfig.ExtraHosts, "name:ip").
//
// It returns the (possibly rewritten) JSON and the number of substitutions. On any
// problem — invalid IPs, equal IPs, unparseable JSON — it returns the original
// bytes with 0 changes (and an error only for genuinely bad input), so a restore is
// never blocked by a best-effort remap.
func RemapContainerHostIP(inspectJSON []byte, fromIP, toIP string) ([]byte, int, error) {
	if net.ParseIP(fromIP) == nil || net.ParseIP(toIP) == nil {
		return inspectJSON, 0, fmt.Errorf("remap needs two valid IP addresses")
	}
	remap, usable := newAddressRemap(fromIP, toIP)
	if !usable {
		return inspectJSON, 0, nil
	}
	var insp types.ContainerJSON
	if err := json.Unmarshal(inspectJSON, &insp); err != nil {
		return inspectJSON, 0, err
	}
	changes := 0

	if insp.HostConfig != nil {
		// Published-port host IPs: a HostIP is a single address, in any spelling.
		for _, binds := range insp.HostConfig.PortBindings {
			for i := range binds {
				if remap.isSource(binds[i].HostIP) {
					binds[i].HostIP = toIP
					changes++
				}
			}
		}
		// Extra hosts: "name:ip".
		for i, entry := range insp.HostConfig.ExtraHosts {
			if rewritten, changed := remap.rewriteExtraHost(entry); changed {
				insp.HostConfig.ExtraHosts[i] = rewritten
				changes++
			}
		}
	}
	if insp.Config != nil {
		for i, entry := range insp.Config.Env {
			if rewritten, replaced := remap.rewrite(entry); replaced > 0 {
				insp.Config.Env[i] = rewritten
				changes++
			}
		}
	}

	if changes == 0 {
		return inspectJSON, 0, nil
	}
	out, err := json.MarshalIndent(&insp, "", "  ")
	if err != nil {
		return inspectJSON, 0, err
	}
	return out, changes, nil
}
