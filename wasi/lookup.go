//go:build (arm64 || amd64) && (darwin || linux || windows)

package wasi

import (
	"context"
	"errors"
	"math"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/partite-ai/watigo/component"
	"github.com/partite-ai/watigo/wasi/bindings/wasi/io/poll"
	ipnamelookup "github.com/partite-ai/watigo/wasi/bindings/wasi/sockets/ip-name-lookup"
	"github.com/partite-ai/watigo/wasi/bindings/wasi/sockets/network"
)

// maxResolvedAddresses is the most addresses a lookup returns; the rest
// are dropped.
const maxResolvedAddresses = 256

// nameLookupImpl is wasi:sockets/ip-name-lookup.
type nameLookupImpl storeState

// ResolveAddresses parses name as wasmtime does (as a URL's host): an IP
// address is returned as it is, without asking the network. A host name is
// converted to ASCII (IDNA), checked, and looked up in the background: the
// lookup lives until it's answered or the program drops the stream. A
// denial is the network's, so the program sees it from
// resolve-next-address.
func (w *nameLookupImpl) ResolveAddresses(ctx context.Context, _ network.Network, name string) component.Result[ipnamelookup.ResolveAddressStream, network.ErrorCode] {
	st := (*storeState)(w)
	host, ip, err := parseLookupName(name)
	if err == network.ErrorCodeNameUnresolvable {
		// As the resolver would refuse it: from resolve-next-address.
		return sockOK(ipnamelookup.NewResolveAddressStream(&resolveStream{done: closedChan, err: err}))
	}
	if err != nil {
		return sockFail[ipnamelookup.ResolveAddressStream](network.ErrorCodeInvalidArgument)
	}
	if ip.IsValid() {
		return sockOK(ipnamelookup.NewResolveAddressStream(&resolveStream{done: closedChan, addrs: []netip.Addr{ip.Unmap()}}))
	}
	if !addWithinLimit(&st.lookups, st.cfg.Limits.Sockets.MaxLookups) {
		return sockFail[ipnamelookup.ResolveAddressStream](network.ErrorCodeTemporaryResolverFailure)
	}
	lctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	r := &resolveStream{cancel: cancel}
	done := make(chan struct{})
	r.done = done
	go func() {
		addrs, err := st.cfg.Network.LookupNetIP(lctx, host)
		if err != nil {
			r.err = lookupErrorCode(err)
		}
		for _, a := range addrs[:min(len(addrs), maxResolvedAddresses)] {
			r.addrs = append(r.addrs, a.Unmap())
		}
		st.lookups.Add(-1)
		close(done)
	}()
	return sockOK(ipnamelookup.NewResolveAddressStream(r))
}

// lookupErrorCode classifies a failed lookup: wasmtime calls every failure
// name-unresolvable, but a DNS error that may pass is
// temporary-resolver-failure.
func lookupErrorCode(err error) network.ErrorCode {
	var code network.ErrorCode
	if errors.As(err, &code) {
		return code
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && (dnsErr.IsTimeout || dnsErr.IsTemporary) {
		return network.ErrorCodeTemporaryResolverFailure
	}
	return network.ErrorCodeNameUnresolvable
}

// resolveStream is a resolve-address-stream: its addresses, once the
// lookup's goroutine has closed done.
type resolveStream struct {
	done   <-chan struct{}
	cancel context.CancelFunc // ends the lookup, if one runs
	addrs  []netip.Addr
	err    error // a network.ErrorCode
	next   int
}

func (r *resolveStream) ResolveNextAddress(ctx context.Context) component.Result[component.Option[network.IpAddress], network.ErrorCode] {
	type next = component.Option[network.IpAddress]
	if !isClosed(r.done) {
		return sockFail[next](network.ErrorCodeWouldBlock)
	}
	if r.err != nil {
		return sockFail[next](errOf[network.ErrorCode](r.err))
	}
	if r.next >= len(r.addrs) {
		return sockOK(component.None[network.IpAddress]())
	}
	r.next++
	return sockOK(component.Some(ipToWIT(r.addrs[r.next-1])))
}

func (r *resolveStream) Subscribe(ctx context.Context) poll.Pollable { return donePollable(r.done) }

func (r *resolveStream) Drop() {
	if r.cancel != nil {
		r.cancel()
	}
}

// ---------------------------------------------------------------------------
// Names.

// parseLookupName parses a name to resolve, as wasmtime does with
// url::Host::parse: an IPv6 address, bare or in brackets, or a domain,
// percent-decoded and converted to ASCII (IDNA), which is an IPv4 address
// if it ends in a number (as "127.1" and "0x7f.1" do). err is
// invalid-argument if it is none of these, and name-unresolvable for a
// domain too long for DNS, which isn't looked up.
func parseLookupName(name string) (host string, ip netip.Addr, err error) {
	invalid := network.ErrorCodeInvalidArgument
	if strings.HasPrefix(name, "[") {
		if !strings.HasSuffix(name, "]") {
			return "", netip.Addr{}, invalid
		}
		ip, err := netip.ParseAddr(name[1 : len(name)-1])
		if err != nil || !ip.Is6() || ip.Zone() != "" {
			return "", netip.Addr{}, invalid
		}
		return "", ip, nil
	}
	if ip, err := netip.ParseAddr(name); err == nil && ip.Is6() && ip.Zone() == "" {
		return "", ip, nil
	}
	// A malformed escape leaves a "%", which a host can't have.
	s, err := url.PathUnescape(name)
	if err != nil || !utf8.ValidString(s) {
		return "", netip.Addr{}, invalid
	}
	// Converting to ASCII neither adds nor removes forbidden characters.
	if s == "" || strings.ContainsFunc(s, forbiddenInDomain) {
		return "", netip.Addr{}, invalid
	}
	host, err = domainToASCII(s)
	if err != nil {
		return "", netip.Addr{}, err
	}
	if endsInNumber(host) {
		ip, ok := parseWebIPv4(host)
		if !ok {
			return "", netip.Addr{}, invalid
		}
		return "", ip, nil
	}
	if !fitsDNS(host) {
		return "", netip.Addr{}, network.ErrorCodeNameUnresolvable
	}
	return host, netip.Addr{}, nil
}

// DNS's longest label, and longest name without its final dot, in bytes.
const (
	maxDNSLabel = 63
	maxDNSName  = 253
)

// fitsDNS is whether a domain in ASCII is short enough for DNS.
func fitsDNS(host string) bool {
	host = strings.TrimSuffix(host, ".")
	if len(host) > maxDNSName {
		return false
	}
	for l := range strings.SplitSeq(host, ".") {
		if len(l) > maxDNSLabel {
			return false
		}
	}
	return true
}

// forbiddenInDomain is whether a domain can't have c: the URL standard's
// forbidden domain code points.
func forbiddenInDomain(c rune) bool {
	return c <= ' ' || c == 0x7f || strings.ContainsRune(`#%/:<>?@[\]^|`, c)
}

// domainToASCII is IDNA's ToASCII, simplified: the dots IDNA takes for
// dots are dots, the name is lower-cased, and each label not in ASCII is
// punycode, prefixed with "xn--". (Unicode normalization and IDNA's
// mappings and checks beyond that aren't done.) A label not in ASCII with
// more characters than DNS's labels have bytes is name-unresolvable
// without being encoded: its punycode would be longer, and encoding takes
// time quadratic in its length.
func domainToASCII(s string) (string, error) {
	s = strings.NewReplacer("。", ".", "．", ".", "｡", ".").Replace(s)
	labels := strings.Split(strings.ToLower(s), ".")
	for i, l := range labels {
		if !isASCII(l) {
			if utf8.RuneCountInString(l) > maxDNSLabel {
				return "", network.ErrorCodeNameUnresolvable
			}
			p, ok := punycode(l)
			if !ok {
				return "", network.ErrorCodeInvalidArgument
			}
			labels[i] = "xn--" + p
		}
	}
	return strings.Join(labels, "."), nil
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// punycode encodes s (RFC 3492). ok is false if it overflows.
func punycode(s string) (string, bool) {
	const (
		base, tmin, tmax = 36, 1, 26
		initialN         = 128
		initialBias      = 72
	)
	rs := []rune(s)
	var out []byte
	for _, r := range rs {
		if r < initialN {
			out = append(out, byte(r))
		}
	}
	b := len(out)
	if b > 0 {
		out = append(out, '-')
	}
	n, delta, bias := initialN, 0, initialBias
	for h := b; h < len(rs); {
		m := math.MaxInt32
		for _, r := range rs {
			if int(r) >= n && int(r) < m {
				m = int(r)
			}
		}
		if m-n > (math.MaxInt32-delta)/(h+1) {
			return "", false
		}
		delta += (m - n) * (h + 1)
		n = m
		for _, r := range rs {
			if int(r) < n {
				if delta++; delta == math.MaxInt32 {
					return "", false
				}
			}
			if int(r) != n {
				continue
			}
			q := delta
			for k := base; ; k += base {
				t := min(max(k-bias, tmin), tmax)
				if q < t {
					break
				}
				out = append(out, punycodeDigit(t+(q-t)%(base-t)))
				q = (q - t) / (base - t)
			}
			out = append(out, punycodeDigit(q))
			bias = punycodeAdapt(delta, h+1, h == b)
			delta = 0
			h++
		}
		delta++
		n++
	}
	return string(out), true
}

func punycodeDigit(d int) byte {
	if d < 26 {
		return byte('a' + d)
	}
	return byte('0' + d - 26)
}

func punycodeAdapt(delta, points int, first bool) int {
	const base, tmin, tmax, skew, damp = 36, 1, 26, 38, 700
	if first {
		delta /= damp
	} else {
		delta /= 2
	}
	delta += delta / points
	k := 0
	for delta > (base-tmin)*tmax/2 {
		delta /= base - tmin
		k += base
	}
	return k + (base-tmin+1)*delta/(delta+skew)
}

// endsInNumber is the URL standard's "ends in a number": whether a domain
// is to be parsed as an IPv4 address.
func endsInNumber(s string) bool {
	parts := strings.Split(s, ".")
	if parts[len(parts)-1] == "" {
		if len(parts) == 1 {
			return false
		}
		parts = parts[:len(parts)-1]
	}
	last := parts[len(parts)-1]
	if last != "" && strings.Trim(last, "0123456789") == "" {
		return true
	}
	_, ok := parseWebIPv4Number(last)
	return ok
}

// parseWebIPv4 is the URL standard's IPv4 parser: one to four numbers,
// decimal, octal (with a leading 0) or hex (0x), the last filling the
// bytes the others don't.
func parseWebIPv4(s string) (netip.Addr, bool) {
	parts := strings.Split(s, ".")
	if parts[len(parts)-1] == "" && len(parts) > 1 {
		parts = parts[:len(parts)-1]
	}
	if len(parts) > 4 {
		return netip.Addr{}, false
	}
	var v uint64
	for i, p := range parts {
		n, ok := parseWebIPv4Number(p)
		if !ok {
			return netip.Addr{}, false
		}
		if i < len(parts)-1 {
			if n > 255 {
				return netip.Addr{}, false
			}
			v |= n << (8 * (3 - i))
			continue
		}
		if n >= 1<<(8*(5-len(parts))) {
			return netip.Addr{}, false
		}
		v += n
	}
	return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}), true
}

// parseWebIPv4Number parses one of an IPv4 address's numbers. One too
// large for a uint64 is the largest, too large for an address.
func parseWebIPv4Number(s string) (uint64, bool) {
	if s == "" {
		return 0, false
	}
	radix := 10
	switch {
	case len(s) >= 2 && (s[:2] == "0x" || s[:2] == "0X"):
		s, radix = s[2:], 16
	case len(s) >= 2 && s[0] == '0':
		s, radix = s[1:], 8
	}
	if s == "" {
		return 0, true
	}
	n, err := strconv.ParseUint(s, radix, 64)
	return n, err == nil || errors.Is(err, strconv.ErrRange) // too large: the maximum
}
