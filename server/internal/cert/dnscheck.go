package cert

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

// dns01PropagationCheckTimeout is the maximum time to wait for a DNS-01 TXT
// record to propagate and be visible on authoritative nameservers. 600s
// covers the real convergence window of the major Chinese DNS providers:
// the record reaches the provider's API in seconds (their default TTL of
// 600 only governs caching resolvers, but their NS clusters keep syncing
// across nodes for minutes, and the queried NS IP set can include late or
// filtered nodes — hitting i/o timeouts one poll at a time). The check
// therefore requires a strict majority of the discovered NS addresses to
// serve the value, and then cross-checks it against public recursive
// resolvers (the external view the CA sees; never the host's stub resolver),
// before the CA is notified; a single synced node no longer passes.
var dns01PropagationCheckTimeout = 600 * time.Second

// dns01PropagationCheckInterval is the polling interval between propagation checks.
var dns01PropagationCheckInterval = 5 * time.Second

// dns01PropagationMinWait is the brief quiet period before the first check to
// allow dns-mng synchronous provider writes to settle.
var dns01PropagationMinWait = 2 * time.Second

// dns01AttemptTimeout bounds one full polling attempt (authoritative queries
// plus the system-resolver fallback). Without it, a dropped UDP reply or an
// unreachable NS consumed the entire propagation window inside a single
// attempt — the loop then logged nothing between the first line and the raw
// deadline error, i.e. it did not visibly poll at all.
var dns01AttemptTimeout = 10 * time.Second

// dns01QueryTimeout bounds a single authoritative UDP query round trip. It is
// a variable so tests can shorten it.
var dns01QueryTimeout = 3 * time.Second

// dns01AuthoritativeCheck verifies that a DNS-01 TXT record is visible on the
// authoritative nameservers, polling until the record shows up or the
// propagation budget runs out; logf receives one progress line per attempt.
// It is a package-level variable so tests can stub it without spinning up
// real DNS nameservers.
var dns01AuthoritativeCheck = verifyDNSTXTPropagation

// systemTXTLookup is the system-resolver TXT lookup used only as the
// authoritative check's fallback (no NS discovered, or the queried NS return
// no TXT at all — CNAME delegation). Stage 2 does NOT use it: a stub resolver
// like systemd-resolved serves a cached NXDOMAIN that outlives propagation and
// would false-fail a converged record. It reads net.DefaultResolver at call
// time (not a bound method value) so tests that replace the resolver still
// take effect, and so tests can stub it outright.
var systemTXTLookup = func(ctx context.Context, fqdn string) ([]string, error) {
	return net.DefaultResolver.LookupTXT(ctx, fqdn)
}

// dns01PublicCheckTimeout bounds the public-resolver cross-check that runs
// after the authoritative quorum passes. The CA validates through its own
// recursive resolvers; three minutes is enough for a converged record to
// show up in the public view, and a longer wait would only burn the shared
// propagation budget on a broken host resolver.
var dns01PublicCheckTimeout = 3 * time.Minute

// dns01PublicResolvers are the recursive resolvers queried directly for the
// stage-2 external-view cross-check, in priority order. Google DNS comes first
// because Google Trust Services (and several other CAs) validate through its
// own resolvers, so a record visible there is the closest proxy for what the
// CA will see; AliDNS / DNSPod / 114DNS cover hosts whose egress filters
// 8.8.8.8.
//
// The host's own stub resolver (systemd-resolved's 127.0.0.53, dnsmasq, a
// provider's internal DNS) is deliberately never used for this stage: it
// caches the NXDOMAIN it returned before the provider wrote the record, so the
// negative answer outlives DNS propagation (systemd-resolved keeps it up to
// the SOA TTL) and made a fully propagated record look missing — a renewal
// then waited out the whole stage-2 budget and failed while 6/6 authoritative
// NS already served the value.
var dns01PublicResolvers = []string{"8.8.8.8:53", "1.1.1.1:53", "223.5.5.5:53", "119.29.29.29:53", "114.114.114.114:53"}

// dns01PublicQueryTimeout bounds one UDP query to a public resolver. Separate
// from dns01QueryTimeout so the five-resolver sweep in a single attempt stays
// inside the attempt budget even when several resolvers are filtered.
var dns01PublicQueryTimeout = 1200 * time.Millisecond

// queryPublicTXTServer queries one public recursive resolver for TXT records
// (recursion desired). A variable so tests can stub the external view.
var queryPublicTXTServer = func(ctx context.Context, serverAddr, fqdn string) ([]string, error) {
	return queryRecursiveTXTServer(ctx, serverAddr, fqdn)
}

// discoverAuthoritativeNS resolves the authoritative nameserver addresses
// for a zone. It is a package-level variable so tests can point the
// propagation check at fake nameservers without real DNS.
var discoverAuthoritativeNS = discoverAuthoritativeAddrs

// buildDNSQuery builds an RFC 1035 UDP DNS query packet for TXT records of the given FQDN.
func buildDNSQuery(fqdn string, recursionDesired bool) ([]byte, uint16, error) {
	var idBytes [2]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		idBytes = [2]byte{0x12, 0x34}
	}
	id := binary.BigEndian.Uint16(idBytes[:])

	var flags uint16
	if recursionDesired {
		flags |= 0x0100 // RD bit set
	}

	// Header: ID (2), Flags (2), QDCOUNT (2), ANCOUNT (2), NSCOUNT (2), ARCOUNT (2)
	buf := make([]byte, 12)
	binary.BigEndian.PutUint16(buf[0:2], id)
	binary.BigEndian.PutUint16(buf[2:4], flags)
	binary.BigEndian.PutUint16(buf[4:6], 1) // QDCOUNT = 1

	// Encode QNAME
	clean := strings.TrimSuffix(strings.TrimSpace(fqdn), ".")
	for _, label := range strings.Split(clean, ".") {
		if len(label) == 0 || len(label) > 63 {
			return nil, 0, fmt.Errorf("invalid DNS label in %q: %q", fqdn, label)
		}
		buf = append(buf, byte(len(label)))
		buf = append(buf, label...)
	}
	buf = append(buf, 0) // root label terminator

	// QTYPE = 16 (TXT), QCLASS = 1 (IN)
	var tail [4]byte
	binary.BigEndian.PutUint16(tail[0:2], 16)
	binary.BigEndian.PutUint16(tail[2:4], 1)
	buf = append(buf, tail[:]...)

	return buf, id, nil
}

// readDNSName reads a domain name from a DNS packet starting at offset, handling pointers.
func readDNSName(msg []byte, offset int) (string, int, error) {
	var labels []string
	visited := 0
	curr := offset
	jumped := false
	nextOffset := offset

	for {
		visited++
		if visited > 100 || curr >= len(msg) {
			return "", 0, errors.New("invalid or looping DNS name")
		}
		length := int(msg[curr])
		if length == 0 {
			if !jumped {
				nextOffset = curr + 1
			}
			break
		}
		if length&0xC0 == 0xC0 { // Pointer
			if curr+1 >= len(msg) {
				return "", 0, errors.New("truncated DNS pointer")
			}
			ptr := (int(length&0x3F) << 8) | int(msg[curr+1])
			if !jumped {
				nextOffset = curr + 2
				jumped = true
			}
			curr = ptr
			continue
		}
		if length&0xC0 != 0 {
			return "", 0, errors.New("unsupported label type")
		}
		curr++
		if curr+length > len(msg) {
			return "", 0, errors.New("truncated DNS label")
		}
		labels = append(labels, string(msg[curr:curr+length]))
		curr += length
		if !jumped {
			nextOffset = curr
		}
	}
	return strings.Join(labels, "."), nextOffset, nil
}

// dnsRcodeError is a DNS-level negative answer: the server replied, but with a
// non-zero RCODE (3 = NXDOMAIN, 2 = SERVFAIL, 5 = REFUSED). It is a response,
// not a transport failure — callers must not treat it as "resolver
// unreachable", or a worldwide NXDOMAIN would look like a blocked network and
// let the stage-2 cross-check pass without any external evidence.
type dnsRcodeError struct{ code int }

func (e *dnsRcodeError) Error() string { return fmt.Sprintf("DNS error RCODE %d", e.code) }

// parseDNSTXTResponse parses a raw DNS response and returns all TXT record strings found in the answer section.
func parseDNSTXTResponse(msg []byte, expectedID uint16) ([]string, error) {
	if len(msg) < 12 {
		return nil, errors.New("DNS message too short")
	}
	id := binary.BigEndian.Uint16(msg[0:2])
	if id != expectedID {
		return nil, fmt.Errorf("DNS message ID mismatch (got %d, want %d)", id, expectedID)
	}
	flags := binary.BigEndian.Uint16(msg[2:4])
	if flags&0x8000 == 0 {
		return nil, errors.New("DNS message is not a response")
	}
	rcode := flags & 0x000F
	if rcode != 0 {
		return nil, &dnsRcodeError{code: int(rcode)}
	}

	qdCount := int(binary.BigEndian.Uint16(msg[4:6]))
	anCount := int(binary.BigEndian.Uint16(msg[6:8]))

	curr := 12
	// Skip question section
	for i := 0; i < qdCount; i++ {
		_, next, err := readDNSName(msg, curr)
		if err != nil {
			return nil, fmt.Errorf("parsing question name: %w", err)
		}
		curr = next + 4 // skip QTYPE (2) + QCLASS (2)
		if curr > len(msg) {
			return nil, errors.New("truncated question section")
		}
	}

	var txts []string
	// Parse answer section
	for i := 0; i < anCount; i++ {
		if curr >= len(msg) {
			break
		}
		_, next, err := readDNSName(msg, curr)
		if err != nil {
			return nil, fmt.Errorf("parsing answer name: %w", err)
		}
		curr = next
		if curr+10 > len(msg) {
			return nil, errors.New("truncated answer header")
		}
		rtype := binary.BigEndian.Uint16(msg[curr : curr+2])
		rclass := binary.BigEndian.Uint16(msg[curr+2 : curr+4])
		// ttl := binary.BigEndian.Uint32(msg[curr+4 : curr+8])
		rdlen := int(binary.BigEndian.Uint16(msg[curr+8 : curr+10]))
		curr += 10

		if curr+rdlen > len(msg) {
			return nil, errors.New("truncated answer rdata")
		}

		if rtype == 16 && rclass == 1 { // TXT in class IN
			rdata := msg[curr : curr+rdlen]
			var parts []string
			rpos := 0
			for rpos < len(rdata) {
				slen := int(rdata[rpos])
				rpos++
				if rpos+slen > len(rdata) {
					break
				}
				parts = append(parts, string(rdata[rpos:rpos+slen]))
				rpos += slen
			}
			txts = append(txts, strings.Join(parts, ""))
		}
		curr += rdlen
	}

	return txts, nil
}

// queryAuthoritativeServer queries a single authoritative nameserver over UDP
// for the TXT records of fqdn (recursion not desired).
func queryAuthoritativeServer(ctx context.Context, serverAddr, fqdn string) ([]string, error) {
	return queryTXTServer(ctx, serverAddr, fqdn, false, dns01QueryTimeout)
}

// queryRecursiveTXTServer queries a single recursive resolver over UDP with the
// recursion-desired bit set (the public-resolver stage-2 check).
func queryRecursiveTXTServer(ctx context.Context, serverAddr, fqdn string) ([]string, error) {
	return queryTXTServer(ctx, serverAddr, fqdn, true, dns01PublicQueryTimeout)
}

// queryTXTServer is the shared RFC 1035 TXT query transport.
func queryTXTServer(ctx context.Context, serverAddr, fqdn string, recursionDesired bool, queryTimeout time.Duration) ([]string, error) {
	req, id, err := buildDNSQuery(fqdn, recursionDesired)
	if err != nil {
		return nil, err
	}

	d := net.Dialer{Timeout: queryTimeout}
	conn, err := d.DialContext(ctx, "udp", serverAddr)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	// One query costs at most queryTimeout — never the caller's whole
	// remaining budget. Setting the connection deadline straight to the
	// context deadline let a single dropped UDP reply stall the entire
	// propagation window with no polling in between.
	readDeadline := time.Now().Add(queryTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(readDeadline) {
		readDeadline = ctxDeadline
	}
	_ = conn.SetDeadline(readDeadline)

	if _, err := conn.Write(req); err != nil {
		return nil, err
	}

	resp := make([]byte, 4096)
	n, err := conn.Read(resp)
	if err != nil {
		return nil, err
	}

	return parseDNSTXTResponse(resp[:n], id)
}

// findZoneNameservers finds the authoritative nameservers for a given domain by climbing up labels.
func findZoneNameservers(ctx context.Context, fqdn string) ([]string, error) {
	name := strings.TrimPrefix(strings.TrimSuffix(fqdn, "."), "_acme-challenge.")
	labels := strings.Split(name, ".")

	for i := 0; i < len(labels)-1; i++ {
		cand := strings.Join(labels[i:], ".")
		nss, err := net.DefaultResolver.LookupNS(ctx, cand)
		if err == nil && len(nss) > 0 {
			var hosts []string
			for _, ns := range nss {
				h := strings.TrimSuffix(strings.TrimSpace(ns.Host), ".")
				if h != "" {
					hosts = append(hosts, h)
				}
			}
			if len(hosts) > 0 {
				return hosts, nil
			}
		}
	}
	return nil, errors.New("no authoritative nameservers found")
}

// discoverAuthoritativeAddrs resolves the authoritative nameservers for fqdn
// (see findZoneNameservers) down to UDP query addresses, bounded by one
// attempt's budget. Discovery happens once per verification: re-resolving NS
// and A/AAAA records on every polling attempt only wastes budget on resolver
// round trips.
func discoverAuthoritativeAddrs(ctx context.Context, budget time.Duration, fqdn string) ([]string, error) {
	if budget > dns01AttemptTimeout {
		budget = dns01AttemptTimeout
	}
	if budget < 0 {
		budget = 0
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	hosts, err := findZoneNameservers(ctx, fqdn)
	if err != nil {
		return nil, err
	}
	var addrs []string
	for _, host := range hosts {
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			continue
		}
		for _, ip := range ips {
			addrs = append(addrs, net.JoinHostPort(ip.IP.String(), "53"))
		}
	}
	if len(addrs) == 0 {
		return nil, errors.New("authoritative nameservers resolved to no queryable addresses")
	}
	return addrs, nil
}

// rotateNSAddrs rotates the authoritative NS order once per attempt. The
// per-attempt budget is shared across the list, so a fixed order would let a
// slow or filtered head server starve every trailing nameserver. Extracted as
// a pure helper so the rotation can be pinned by unit tests without spinning
// up UDP servers.
func rotateNSAddrs(nsAddrs []string, attempt int) []string {
	n := len(nsAddrs)
	if n <= 1 {
		return nsAddrs
	}
	r := (attempt - 1) % n
	if r < 0 {
		r += n
	}
	return append(append([]string{}, nsAddrs[r:]...), nsAddrs[:r]...)
}

// queryAuthoritativeTXTServer queries one authoritative nameserver for the
// TXT records of fqdn. It is a package-level variable so tests can stub the
// transport and pin the quorum logic without real UDP sockets (loopback UDP
// replies are not deliverable in some sandboxes).
var queryAuthoritativeTXTServer = queryAuthoritativeServer

// lookupAuthoritativeTXT queries the pre-resolved authoritative nameserver
// addresses for fqdn and checks whether want is present in the returned TXT
// records. It passes when a strict majority of the nameservers that actually
// answered serve the value (quorum = answered/2+1) — a single synced node is
// not enough, because the CA may query any node, and a first-hit pass let an
// issuance notify the CA while most of the provider's cluster had not
// converged yet (ZeroSSL, 2026-11-05).
//
// Unreachable addresses are deliberately excluded from the denominator: a
// dual-stack NS set routinely advertises addresses of a family this host has
// no route to at all — IPv6 glue on a v4-only host, or the A records on a
// v6-only host — and counting them as "did not serve the record" made the
// quorum mathematically unreachable (6 reachable of 12 discovered, quorum
// 7). Once one address of a family answers ENETUNREACH the rest of that
// family is skipped, so the per-attempt budget is not spent on impossible
// dials either. The rule is family-agnostic: either direction gets the same
// treatment.
//
// It returns the number of nameservers that served the value, the number that
// answered, and the total discovered, so the caller can log the real quorum
// and diagnose a partial sync.
// When no addresses were discovered, or no authoritative query answered at
// all, it falls back to the system resolver — the path the no-NS case
// relies on. The fallback is also consulted when every answering
// nameserver returned no TXT records at all (a CNAME-delegated
// _acme-challenge, where the zone NS answers with a CNAME instead of TXT);
// when nameservers do return TXT records, the system resolver never
// overrides them. detail explains the miss (or a resolver-side pass) so
// the polling log and the final timeout error can distinguish "DNS
// answered, record not propagated yet" from "NS unreachable".
func lookupAuthoritativeTXT(ctx context.Context, nsAddrs []string, fqdn, want string) (found bool, hits, answered, total int, detail string) {
	total = len(nsAddrs)
	var anyTXT bool
	var failures int
	var lastErr error
	skipV4, skipV6 := false, false
	for _, addr := range nsAddrs {
		if err := ctx.Err(); err != nil {
			break
		}
		switch nsAddrFamily(addr) {
		case 4:
			if skipV4 {
				continue
			}
		case 6:
			if skipV6 {
				continue
			}
		}
		txts, qErr := queryAuthoritativeTXTServer(ctx, addr, fqdn)
		if qErr != nil {
			failures++
			lastErr = qErr
			if unreachableQueryErr(qErr) {
				switch nsAddrFamily(addr) {
				case 4:
					skipV4 = true
				case 6:
					skipV6 = true
				}
			}
			continue
		}
		answered++
		if len(txts) > 0 {
			anyTXT = true
		}
		for _, t := range txts {
			if t == want {
				hits++
				break
			}
		}
	}

	// Quorum over the nameservers that answered, never over the discovered set.
	if answered > 0 {
		quorum := answered/2 + 1
		if hits >= quorum {
			d := fmt.Sprintf("可应答权威 NS %d/%d 已见记录", hits, answered)
			if failures > 0 {
				d += fmt.Sprintf("（另有 %d 个地址不可达或查询失败，未计入分母）", failures)
			}
			return true, hits, answered, total, d
		}
	}

	// The system resolver is the source of truth only when the
	// authoritative path yielded nothing usable: no nameserver answered,
	// or every answer carried no TXT records at all (CNAME delegation).
	if answered == 0 || !anyTXT {
		if sysTxts, err := systemTXTLookup(ctx, fqdn); err == nil {
			for _, t := range sysTxts {
				if t == want {
					if len(nsAddrs) == 0 {
						return true, 0, 0, total, "系统解析器已见记录"
					}
					return true, 0, answered, total, "系统解析器已见记录（权威 NS 未返回 TXT 记录）"
				}
			}
		} else if answered == 0 {
			// Both paths failed and nothing answered: surface both errors.
			if lastErr != nil {
				return false, hits, 0, total, fmt.Sprintf("权威 NS 查询失败: %v；系统解析器失败: %v", lastErr, err)
			}
			return false, hits, 0, total, fmt.Sprintf("未定位到权威 NS，系统解析器失败: %v", err)
		}
	}

	failSuffix := ""
	if failures > 0 {
		failSuffix = fmt.Sprintf("；另有 %d 个地址不可达或查询失败（最后一次: %v）", failures, lastErr)
	}
	if hits > 0 {
		quorum := answered/2 + 1
		return false, hits, answered, total, fmt.Sprintf("仅 %d/%d 个可应答权威 NS 见到该 TXT 记录（需至少 %d 个）%s", hits, answered, quorum, failSuffix)
	}
	if answered > 0 {
		// Reachable and answering — the record simply has not shown up yet,
		// which is the normal state while propagation is in flight.
		return false, hits, answered, total, "DNS 已应答但尚未返回该 TXT 记录" + failSuffix
	}
	if lastErr != nil {
		return false, hits, 0, total, fmt.Sprintf("权威 NS 查询失败: %v；系统解析器未见记录%s", lastErr, failSuffix)
	}
	return false, hits, 0, total, "未定位到权威 NS，系统解析器未见记录"
}

// nsAddrFamily returns 4 or 6 for an IP-literal "host:port" nameserver
// address, and 0 when the host is a name or otherwise unparsable.
func nsAddrFamily(addr string) int {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	ip := net.ParseIP(strings.TrimSpace(host))
	if ip == nil {
		return 0
	}
	if ip.To4() != nil {
		return 4
	}
	return 6
}

// unreachableQueryErr reports whether the UDP query failed because the host
// has no route to that address family at all, as opposed to a nameserver
// that is merely slow or filtered.
func unreachableQueryErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "network is unreachable") || strings.Contains(msg, "no route to host")
}

// lookupAuthoritativeTXTValues returns every TXT string currently published
// at fqdn, asking the first authoritative server that answers (system
// resolver as fallback for CNAME-delegated names). Used only on the failure
// path to tell "record not propagated yet" apart from "the DNS backend
// replaced our record set".
func lookupAuthoritativeTXTValues(ctx context.Context, fqdn string) ([]string, error) {
	if addrs, err := discoverAuthoritativeNS(ctx, 10*time.Second, fqdn); err == nil {
		for _, addr := range addrs {
			if txts, qErr := queryAuthoritativeTXTServer(ctx, addr, fqdn); qErr == nil {
				return txts, nil
			}
		}
	}
	return net.DefaultResolver.LookupTXT(ctx, fqdn)
}

// detectReplacement checks, after a propagation failure, whether a sibling
// batch record for the same FQDN is already visible while the missing one
// is not. Batch present only works if the DNS backend appends values for a
// shared FQDN; if it replaces them, the earlier record vanishes while the
// later one shows up, which is exactly this signature. It returns a
// human-readable hint, or "" when there is no such evidence (no siblings,
// probe failure, or the missing record showing up after all). probe is a
// seam so tests can stub the DNS lookup.
func detectReplacement(fqdn, missing string, siblingTXTs []string, probe func(context.Context, string) ([]string, error)) string {
	if len(siblingTXTs) == 0 {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	vals, err := probe(ctx, fqdn)
	if err != nil {
		return ""
	}
	present := make(map[string]bool, len(vals))
	for _, v := range vals {
		present[v] = true
	}
	if present[missing] {
		return ""
	}
	for _, sib := range siblingTXTs {
		if present[sib] {
			return fmt.Sprintf("同一域名 %s 下已有其他待验证记录生效、唯独本条缺失，DNS 服务端可能以覆盖而非追加方式写入 TXT（请检查 dns-mng 的 present 是否为追加语义）", fqdn)
		}
	}
	return ""
}

// dns01PollSchedule returns the polling interval for the given elapsed time since
// the start of propagation checks.
//   - 0 to 60s: every 3s (dense polling for fast-converging DNS providers);
//   - 60s to 180s: every 10s;
//   - after 180s (up to 600s total budget): every 30s (prevents log spamming
//     over the 10-minute window while continuing to monitor slow NS clusters).
var dns01PollSchedule = func(elapsed time.Duration) time.Duration {
	if elapsed < 60*time.Second {
		return 3 * time.Second
	}
	if elapsed < 180*time.Second {
		return 10 * time.Second
	}
	return 30 * time.Second
}

// betterAttempt reports whether this attempt carries more information than the
// best one seen so far: more hits, or the same hits confirmed by more answering
// nameservers. The timeout error quotes that attempt, so a tie on hits must
// prefer the wider denominator instead of freezing on whatever came first.
func betterAttempt(hits, answered, bestHits, bestAnswered int) bool {
	return hits > bestHits || (hits == bestHits && answered > bestAnswered)
}

// verifyDNSTXTPropagation polls authoritative nameservers until the expected
// TXT value is visible on a strict majority of them, then cross-checks it
// through the system resolver (the external, recursive view the CA sees)
// before reporting success. Every attempt is reported through logf, and the
// timeout error always carries the attempt count and the last attempt's
// reason — never a bare context deadline.
func verifyDNSTXTPropagation(ctx context.Context, logf func(format string, args ...any), fqdn, want string) error {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if dns01PropagationMinWait > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(dns01PropagationMinWait):
		}
	}

	start := time.Now()
	// The loop's own deadline is what produces the diagnostic timeout
	// message, so clamp it to the caller's context too: a batch DNS-01 order
	// shares one context across records, and the record that runs out of
	// shared budget must still end with the readable timeout instead of the
	// raw context.DeadlineExceeded.
	deadline := start.Add(dns01PropagationCheckTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}

	nsAddrs, nsErr := discoverAuthoritativeNS(ctx, time.Until(deadline), fqdn)
	if len(nsAddrs) == 0 {
		if nsErr != nil {
			logf("未定位到权威 NS（%v），改用系统解析器轮询 TXT 生效", nsErr)
		} else {
			logf("未定位到权威 NS，改用系统解析器轮询 TXT 生效")
		}
	} else {
		logf("已定位权威 NS（%d 个地址），采用阶梯式轮询，最长等待 %s",
			len(nsAddrs), time.Until(deadline).Round(time.Second))
	}

	attempt := 0
	detail := "尚未探测"
	bestHits, bestAnswered, bestTotal := 0, 0, 0
	timeoutErr := func() error {
		msg := fmt.Sprintf("DNS 传播校验超时（已等待 %s）: %s 的 TXT 记录 %q 未能在权威 NS 生效（共探测 %d 次，最后一次: %s）",
			time.Since(start).Round(time.Second), fqdn, want, attempt, detail)
		if bestAnswered > 0 {
			msg += fmt.Sprintf("；最多 %d/%d 个可应答权威 NS 见到记录（共发现 %d 个地址）", bestHits, bestAnswered, bestTotal)
		}
		return errors.New(msg)
	}
	quorumHits, quorumTotal := 0, 0
	for {
		elapsed := time.Since(start)
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return timeoutErr()
		}
		budget := dns01AttemptTimeout
		if remaining < budget {
			budget = remaining
		}
		attempt++
		attemptCtx, cancel := context.WithTimeout(ctx, budget)
		// Rotate the NS order each attempt: the per-attempt budget is
		// shared across the list, so a fixed order would starve trailing
		// nameservers whenever the head ones are slow or filtered.
		// Rotation spreads the budget across all of them over attempts.
		addrs := rotateNSAddrs(nsAddrs, attempt)
		found, hits, answered, total, d := lookupAuthoritativeTXT(attemptCtx, addrs, fqdn, want)
		cancel()
		if betterAttempt(hits, answered, bestHits, bestAnswered) {
			bestHits, bestAnswered, bestTotal = hits, answered, total
		}
		if found {
			quorumHits, quorumTotal = hits, answered
			if hits > 0 {
				logf("第 %d 次探测命中（%d/%d 个可应答权威 NS 已见记录），TXT 记录已生效", attempt, hits, answered)
			} else {
				// Passed via the system resolver (no NS discovered, or the
				// zone NS returned no TXT at all): the external view is
				// already proven by the same resolver, so stage 2 is moot.
				logf("第 %d 次探测命中（%s），TXT 记录已生效", attempt, d)
				return nil
			}
			break
		}
		if attempt == 1 || !errors.Is(attemptCtx.Err(), context.DeadlineExceeded) {
			detail = d
		}
		logf("第 %d 次探测未见记录（%s），继续轮询...", attempt, detail)

		wait := dns01PollSchedule(elapsed)
		if remaining = time.Until(deadline); remaining < wait {
			wait = remaining
		}
		select {
		case <-ctx.Done():
			if !time.Now().Before(deadline) {
				return timeoutErr()
			}
			return ctx.Err()
		case <-time.After(wait):
		}
	}

	// Stage 2: public-resolver cross-check. The authoritative quorum proves
	// the provider's cluster converged, but the CA validates through its
	// own recursive resolvers — a second, external view must see the value
	// before the CA is notified.
	return verifyPublicTXTPropagation(ctx, logf, fqdn, want, deadline, quorumHits, quorumTotal)
}

// verifyPublicTXTPropagation is the second stage of the propagation check:
// after the authoritative quorum passes, the TXT value must also be visible on
// at least one public recursive resolver (the external view the CA sees)
// before the CA is notified. Resolvers are queried directly over UDP
// (dns01PublicResolvers); the host's stub resolver is never used, because it
// serves a cached NXDOMAIN that outlives the provider's write (see the
// dns01PublicResolvers comment).
//
// When no public resolver is reachable at all (egress filtered, offline
// resolver ports), the check logs a warning and lets the issuance proceed:
// the authoritative quorum is already proven, the CA performs its own
// validation, and blocking for three minutes on an unverifiable external view
// only turned a network restriction into a failed renewal.
func verifyPublicTXTPropagation(ctx context.Context, logf func(format string, args ...any), fqdn, want string, deadline time.Time, quorumHits, quorumTotal int) error {
	start := time.Now()
	stageDeadline := deadline
	if cap := start.Add(dns01PublicCheckTimeout); cap.Before(stageDeadline) {
		stageDeadline = cap
	}
	detail := "尚未探测"
	anyAnswered := false
	timeoutErr := func() error {
		quorumClause := "已在系统解析器生效"
		if quorumTotal > 0 {
			quorumClause = fmt.Sprintf("已在可应答权威 NS 生效（%d/%d，其余地址不可达或未应答）", quorumHits, quorumTotal)
		}
		return fmt.Errorf("DNS 公共解析器校验超时（已等待 %s）: %s 的 TXT 记录 %q %s，但公共解析器未见记录（最后一次: %s）；CA 可能同样查不到，请等待 DNS 传播完成后再试",
			time.Since(start).Round(time.Second), fqdn, want, quorumClause, detail)
	}
	elapsed := time.Duration(0)
	for {
		if !time.Now().Before(stageDeadline) {
			if !anyAnswered {
				logf("公共解析器全部不可达（最后一次: %s），跳过外部视角复核，直接通知 CA", detail)
				return nil
			}
			return timeoutErr()
		}
		answered, seenBy, lastErr := queryPublicResolvers(ctx, fqdn, want)
		if answered > 0 {
			anyAnswered = true
		}
		if seenBy != "" {
			logf("公共解析器 %s 已见 TXT 记录（%d/%d 个可达解析器应答），外部视角确认", seenBy, answered, len(dns01PublicResolvers))
			return nil
		}
		if answered > 0 {
			detail = fmt.Sprintf("公共解析器已应答（%d/%d 个可达）但尚未返回该 TXT 记录", answered, len(dns01PublicResolvers))
		} else if lastErr != nil {
			detail = fmt.Sprintf("公共解析器查询失败: %v", lastErr)
		} else {
			detail = "公共解析器不可达"
		}
		logf("公共解析器未见记录（%s），继续等待...", detail)

		wait := dns01PollSchedule(elapsed)
		if remaining := time.Until(stageDeadline); remaining < wait {
			wait = remaining
		}
		select {
		case <-ctx.Done():
			if !time.Now().Before(stageDeadline) {
				return timeoutErr()
			}
			return ctx.Err()
		case <-time.After(wait):
		}
		elapsed = time.Since(start)
	}
}

// queryPublicResolvers asks every configured public resolver for the TXT
// records of fqdn and reports how many answered, which one served want (empty
// when none did), and the last transport error. It stops at the first
// resolver that serves want. A DNS-level error RCODE counts as an answer (the
// resolver is reachable, the record simply is not there).
func queryPublicResolvers(ctx context.Context, fqdn, want string) (answered int, seenBy string, lastErr error) {
	for _, server := range dns01PublicResolvers {
		if ctx.Err() != nil {
			break
		}
		txts, err := queryPublicTXTServer(ctx, server, fqdn)
		if err != nil {
			var rcodeErr *dnsRcodeError
			if errors.As(err, &rcodeErr) {
				answered++
			}
			lastErr = err
			continue
		}
		answered++
		for _, t := range txts {
			if t == want {
				return answered, server, nil
			}
		}
	}
	return answered, "", lastErr
}
