package peer

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/Hojun-Cho/yo/internal/sys"
	"github.com/Hojun-Cho/yo/internal/wirepath"
)

const (
	defaultListenPort = 9419
	peersFileName     = "peers"
	selfFileName      = "self"
	maxPeersFileBytes = 1 << 20
	maxPeers          = 4096
	maxPeerMACs       = 16
)

var ErrInvalidPeer = errors.New("invalid peer")

type Logf = func(format string, args ...any)

type Peer struct {
	Name  string
	IP    netip.Addr
	Addr  string
	OS    string
	MACs  []string
	Local bool
}

func (p Peer) Valid() bool { return p.Name != "" }
func (p Peer) Dialable() bool {
	_, port, err := net.SplitHostPort(strings.TrimSpace(p.Addr))
	return err == nil && port != "" && port != "0"
}

type Net struct {
	Self  Peer
	Peers []Peer
}

type LocalPeer struct {
	SelfHost string
	IsSelf   bool
	Peer     Peer
}

func PeersPath(stateDir string) string {
	return filepath.Join(stateDir, peersFileName)
}

func peersLockPath(stateDir string) string {
	return filepath.Join(stateDir, ".peers.lock")
}

func selfPath(stateDir string) string {
	return filepath.Join(stateDir, selfFileName)
}

// LoadSelfName reads the pinned local peer name from stateDir, or "".
func LoadSelfName(stateDir string) string {
	data, err := readSmallFile(selfPath(stateDir))
	if err != nil {
		return ""
	}
	name := strings.ToLower(strings.TrimSpace(string(data)))
	if !wirepath.ValidPeerName(name) {
		return ""
	}
	return name
}

func saveSelfName(stateDir, name string) error {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	return sys.WriteFileAtomic(selfPath(stateDir), []byte(name+"\n"), 0o600)
}

func parseHostIP(raw string) (ip netip.Addr, portStr string, hasPort bool, err error) {
	s := strings.TrimSpace(raw)
	host := s
	if h, p, serr := net.SplitHostPort(s); serr == nil {
		host = strings.TrimSpace(h)
		portStr = p
		hasPort = true
	} else if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		host = s[1 : len(s)-1]
	}
	ip, err = netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, portStr, hasPort, err
	}
	return ip.Unmap(), portStr, hasPort, nil
}

func parseStrictPort(s string, minPort uint16) (uint16, bool) {
	if s == "" || (len(s) > 1 && s[0] == '0') {
		return 0, false
	}
	v, err := strconv.ParseUint(s, 10, 16)
	if err != nil || uint16(v) < minPort {
		return 0, false
	}
	return uint16(v), true
}

func parseIPPort(s, kind string, minPort uint16, rejectUnspec bool) (netip.Addr, uint16, string, error) {
	ip, portStr, hasPort, err := parseHostIP(s)
	port := uint16(defaultListenPort)
	if hasPort {
		p, ok := parseStrictPort(portStr, minPort)
		if !ok {
			return netip.Addr{}, 0, "", fmt.Errorf("invalid port in %s address %q", kind, s)
		}
		port = p
	}
	if err != nil {
		return netip.Addr{}, 0, "", fmt.Errorf("invalid %s address %q", kind, s)
	}
	if !ip.IsValid() || ip.IsMulticast() || (rejectUnspec && ip.IsUnspecified()) {
		return netip.Addr{}, 0, "", fmt.Errorf("invalid %s IP %q", kind, ip)
	}
	return ip, port, net.JoinHostPort(ip.String(), strconv.Itoa(int(port))), nil
}

func parsePeerAddr(s string) (netip.Addr, uint16, string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return netip.Addr{}, 0, "", errors.New("empty peer address")
	}
	if strings.ContainsAny(s, " \t\r\n\x00") {
		return netip.Addr{}, 0, "", fmt.Errorf("invalid peer address %q", s)
	}
	return parseIPPort(s, "peer", 0, true)
}

func NormalizeListenAddr(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsAny(s, " \t\r\n\x00") {
		return "", errors.New("empty or invalid listen address")
	}
	if h, portStr, err := net.SplitHostPort(s); err == nil && strings.TrimSpace(h) == "" {
		p, ok := parseStrictPort(portStr, 1)
		if !ok {
			return "", fmt.Errorf("invalid port in listen address %q", s)
		}
		return ":" + strconv.Itoa(int(p)), nil
	}
	_, _, norm, err := parseIPPort(s, "listen", 1, false)
	return norm, err
}

func cleanConfigLine(raw string) string {
	line := strings.TrimSuffix(raw, "\r")
	if i := strings.IndexByte(line, '#'); i >= 0 {
		line = line[:i]
	}
	return strings.TrimSpace(line)
}

func readSmallFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	if fi.Size() > maxPeersFileBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", path, maxPeersFileBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxPeersFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxPeersFileBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", path, maxPeersFileBytes)
	}
	return data, nil
}

func localInterfacePrefixes() ([]netip.Prefix, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var out []netip.Prefix
	for _, a := range addrs {
		var (
			raw  net.IP
			mask net.IPMask
		)
		switch v := a.(type) {
		case *net.IPNet:
			raw = v.IP
			mask = v.Mask
		case *net.IPAddr:
			raw = v.IP
		}
		ip, ok := netip.AddrFromSlice(raw)
		if !ok {
			continue
		}
		ip = ip.Unmap()
		if !ip.IsValid() || ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() {
			continue
		}
		ones := ip.BitLen()
		if mask != nil {
			if mOnes, mBits := mask.Size(); mBits > 0 {
				if len(raw) == 16 && ip.Is4() && mBits == 128 && mOnes >= 96 {
					ones = mOnes - 96
				} else if mBits == ip.BitLen() {
					ones = mOnes
				}
			}
		}
		out = append(out, netip.PrefixFrom(ip, ones))
	}
	return out, nil
}

func ValidUnicastMAC(hw net.HardwareAddr) bool {
	return len(hw) == 6 && hw[0]&0x01 == 0 && (hw[0]|hw[1]|hw[2]|hw[3]|hw[4]|hw[5]) != 0
}

func ParseUnicastMAC(s string) (net.HardwareAddr, bool) {
	hw, err := net.ParseMAC(strings.TrimSpace(s))
	if err != nil || !ValidUnicastMAC(hw) {
		return nil, false
	}
	return hw, true
}

func NormalizeMACs(raw []string) []string {
	seen := make(map[string]struct{}, min(len(raw), maxPeerMACs))
	var out []string
	for _, s := range raw {
		hw, ok := ParseUnicastMAC(s)
		if !ok {
			continue
		}
		mac := hw.String()
		if _, dup := seen[mac]; dup {
			continue
		}
		seen[mac] = struct{}{}
		out = append(out, mac)
		if len(out) == maxPeerMACs {
			break
		}
	}
	return out
}

func parseMACList(raw string) ([]string, error) {
	seen := make(map[string]struct{}, 2)
	var out []string
	for tok := range strings.SplitSeq(raw, ",") {
		hw, ok := ParseUnicastMAC(tok)
		if !ok {
			return nil, fmt.Errorf("invalid MAC %q", tok)
		}
		mac := hw.String()
		if _, dup := seen[mac]; dup {
			continue
		}
		if len(out) >= maxPeerMACs {
			return nil, fmt.Errorf("exceeds %d MACs", maxPeerMACs)
		}
		seen[mac] = struct{}{}
		out = append(out, mac)
	}
	return out, nil
}

func parsePeersFile(data []byte) ([]Peer, error) {
	var out []Peer
	seenName := make(map[string]struct{})
	seenIP := make(map[netip.Addr]struct{})

	lineNo := 0
	for raw := range strings.SplitSeq(string(data), "\n") {
		lineNo++
		fields := strings.Fields(cleanConfigLine(raw))
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 2 && len(fields) != 3 {
			return nil, fmt.Errorf("peers:%d: expected <name> <ip[:port]> [mac[,mac...]]", lineNo)
		}
		name := fields[0]
		if !wirepath.ValidPeerName(name) {
			return nil, fmt.Errorf("peers:%d: invalid peer name %q", lineNo, name)
		}
		if _, dup := seenName[name]; dup {
			return nil, fmt.Errorf("peers:%d: duplicate peer name %q", lineNo, name)
		}
		seenName[name] = struct{}{}

		ip, _, addr, err := parsePeerAddr(fields[1])
		if err != nil {
			return nil, fmt.Errorf("peers:%d: %w", lineNo, err)
		}
		if _, dup := seenIP[ip]; dup {
			return nil, fmt.Errorf("peers:%d: duplicate peer IP %s", lineNo, ip)
		}
		seenIP[ip] = struct{}{}

		var macs []string
		if len(fields) == 3 {
			macs, err = parseMACList(fields[2])
			if err != nil {
				return nil, fmt.Errorf("peers:%d: %w", lineNo, err)
			}
		}

		if len(out) >= maxPeers {
			return nil, fmt.Errorf("peers:%d: exceeds %d peers", lineNo, maxPeers)
		}
		out = append(out, Peer{
			Name: name,
			IP:   ip,
			Addr: addr,
			MACs: macs,
		})
	}
	return out, nil
}

func sortPeers(peers []Peer) {
	slices.SortFunc(peers, func(a, b Peer) int {
		if c := cmp.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return cmp.Compare(a.Addr, b.Addr)
	})
}

func LoadPeersFile(stateDir string) ([]Peer, error) {
	if stateDir == "" {
		return nil, errors.New("empty state directory")
	}
	data, err := readSmallFile(PeersPath(stateDir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return parsePeersFile(data)
}

func formatPeerLine(p Peer) string {
	if len(p.MACs) > 0 {
		return fmt.Sprintf("%s\t%s\t%s", p.Name, p.Addr, strings.Join(p.MACs, ","))
	}
	return fmt.Sprintf("%s\t%s", p.Name, p.Addr)
}

func writePeersRaw(stateDir string, data []byte) error {
	if stateDir == "" {
		return errors.New("empty state directory")
	}
	if len(data) > maxPeersFileBytes {
		return fmt.Errorf("peers file exceeds %d bytes", maxPeersFileBytes)
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	return sys.WriteFileAtomic(PeersPath(stateDir), data, 0o600)
}

func splitConfigLines(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSuffix(line, "\r")
	}
	return lines
}

func joinConfigLines(lines []string) []byte {
	if len(lines) == 0 {
		return nil
	}
	return []byte(strings.Join(lines, "\n") + "\n")
}

func inlineComment(raw string) string {
	line := strings.TrimSuffix(raw, "\r")
	if i := strings.IndexByte(line, '#'); i >= 0 {
		return line[i:]
	}
	return ""
}

func AddPeer(stateDir, rawName, rawAddr, rawMACs string) error {
	name := strings.ToLower(strings.TrimSpace(rawName))
	if wirepath.IsReservedPeerName(name) {
		return fmt.Errorf("%w: %q is a reserved command name", ErrInvalidPeer, name)
	}
	if !wirepath.ValidPeerName(name) {
		return fmt.Errorf("%w: bad name %q (lowercase a-z, 0-9, ._-; 2-63 chars)", ErrInvalidPeer, rawName)
	}
	ip, _, addr, err := parsePeerAddr(rawAddr)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidPeer, err)
	}
	var (
		hasMACs bool
		macs    []string
	)
	if rawMACs != "" {
		hasMACs = true
		if strings.TrimSpace(rawMACs) == "-" {
			macs = nil
		} else {
			macs, err = parseMACList(rawMACs)
			if err != nil {
				return fmt.Errorf("%w: %v", ErrInvalidPeer, err)
			}
		}
	}
	if stateDir == "" {
		return errors.New("empty state directory")
	}
	return sys.WithFileLock(peersLockPath(stateDir), func() error {
		raw, err := readSmallFile(PeersPath(stateDir))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		peers, err := parsePeersFile(raw)
		if err != nil {
			return err
		}
		p := Peer{Name: name, IP: ip, Addr: addr, MACs: macs}
		var existing bool
		for _, ep := range peers {
			if ep.Name == name {
				if !hasMACs {
					p.MACs = ep.MACs
				}
				existing = true
			} else if ep.IP == ip {
				return fmt.Errorf("peer IP %s already assigned to %q", ip, ep.Name)
			}
		}
		lines := splitConfigLines(raw)
		if existing {
			for i, line := range lines {
				fields := strings.Fields(cleanConfigLine(line))
				if len(fields) > 0 && fields[0] == name {
					repl := formatPeerLine(p)
					if cmt := inlineComment(line); cmt != "" {
						repl += " " + cmt
					}
					lines[i] = repl
					break
				}
			}
		} else {
			if len(peers) >= maxPeers {
				return fmt.Errorf("exceeds %d peers", maxPeers)
			}
			lines = append(lines, formatPeerLine(p))
		}
		return writePeersRaw(stateDir, joinConfigLines(lines))
	})
}

func RemovePeer(stateDir, rawName string) error {
	name := strings.ToLower(strings.TrimSpace(rawName))
	if name == "" {
		return fmt.Errorf("%w: peer name required", ErrInvalidPeer)
	}
	if stateDir == "" {
		return errors.New("empty state directory")
	}
	return sys.WithFileLock(peersLockPath(stateDir), func() error {
		raw, err := readSmallFile(PeersPath(stateDir))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("peer %q not found", name)
			}
			return err
		}
		if _, err := parsePeersFile(raw); err != nil {
			return err
		}
		lines := splitConfigLines(raw)
		out := make([]string, 0, len(lines))
		removed := false
		for _, line := range lines {
			fields := strings.Fields(cleanConfigLine(line))
			if len(fields) > 0 && fields[0] == name {
				removed = true
				continue
			}
			out = append(out, line)
		}
		if !removed {
			return fmt.Errorf("peer %q not found", name)
		}
		if err := writePeersRaw(stateDir, joinConfigLines(out)); err != nil {
			return err
		}
		if LoadSelfName(stateDir) == name {
			_ = os.Remove(selfPath(stateDir))
		}
		return nil
	})
}

func DialablePeers(nm Net) []Peer {
	var out []Peer
	for _, p := range nm.Peers {
		if p.Valid() && p.Dialable() {
			out = append(out, p)
		}
	}
	sortPeers(out)
	return out
}

func MatchPeer(nm Net, query string) (Peer, bool, error) {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return Peer{}, false, errors.New("empty peer name")
	}
	for _, p := range nm.Peers {
		if p.Name == q {
			return p, true, nil
		}
	}
	if ip, err := netip.ParseAddr(q); err == nil {
		ip = ip.Unmap()
		for _, p := range nm.Peers {
			pIP := p.IP
			if !pIP.IsValid() && p.Addr != "" {
				pIP, _, _, _ = parseHostIP(p.Addr)
			}
			if pIP == ip {
				return p, true, nil
			}
		}
	}
	return Peer{}, false, nil
}

func ResolvePeerNode(nm Net, query string) (Peer, error) {
	p, ok, err := MatchPeer(nm, query)
	if err != nil {
		return Peer{}, err
	}
	if !ok {
		return Peer{}, fmt.Errorf("peer %q not found", query)
	}
	if !p.Dialable() {
		return Peer{}, fmt.Errorf("peer %q is outbound-only", query)
	}
	return p, nil
}

func IsSelfQuery(nm Net, query string) bool {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" || q == "self" {
		return true
	}
	if addr, err := netip.ParseAddr(q); err == nil {
		ip := addr.Unmap()
		if ip.IsLoopback() {
			return true
		}
		if nm.Self.IP.IsValid() && nm.Self.IP.Unmap() == ip {
			return true
		}
		if nm.Self.Addr != "" {
			if selfIP, _, _, perr := parseHostIP(nm.Self.Addr); perr == nil && selfIP.IsValid() && !selfIP.IsUnspecified() && selfIP == ip {
				return true
			}
		}
		return false
	}
	if nm.Self.Valid() {
		return q == nm.Self.Name
	}
	if hasPeerName(nm.Peers, q) {
		return false
	}
	return q == SelfHostName(nm)
}

func hasPeerName(peers []Peer, name string) bool {
	for _, p := range peers {
		if p.Name == name {
			return true
		}
	}
	return false
}

func OSShortHostName() string {
	h, err := os.Hostname()
	if err != nil {
		return ""
	}
	h = strings.ToLower(strings.TrimSpace(h))
	if short, _, ok := strings.Cut(h, "."); ok && short != "" {
		return short
	}
	return h
}

func SelfHostName(nm Net) string {
	if nm.Self.Valid() {
		return nm.Self.Name
	}
	for _, cand := range [3]string{OSShortHostName(), "localhost", "self"} {
		if cand != "" && !hasPeerName(nm.Peers, cand) {
			return cand
		}
	}
	return "self"
}

func ResolveLocalPeer(nm Net, peerQuery string) (LocalPeer, error) {
	selfHost := SelfHostName(nm)
	if IsSelfQuery(nm, peerQuery) {
		return LocalPeer{SelfHost: selfHost, IsSelf: true}, nil
	}
	p, err := ResolvePeerNode(nm, peerQuery)
	if err != nil {
		return LocalPeer{SelfHost: selfHost}, err
	}
	return LocalPeer{
		SelfHost: selfHost,
		Peer:     p,
	}, nil
}
