package wirepath

import (
	"fmt"
	"net/netip"
	"net/url"
	"path"
	"runtime"
	"strings"
	"syscall"
	"unicode/utf8"
)

type pathError struct {
	msg   string
	errno syscall.Errno
}

func (e *pathError) Error() string { return e.msg }
func (e *pathError) Unwrap() error { return e.errno }

var (
	errInvalidPath error = &pathError{msg: "invalid path", errno: syscall.EINVAL}
	errNotFound    error = &pathError{msg: "no such file or directory", errno: syscall.ENOENT}
)

func IsASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isReservedWinName(seg string) bool {
	base := seg
	if dot := strings.IndexByte(base, '.'); dot >= 0 {
		base = base[:dot]
	}
	base = strings.TrimRight(base, " ")
	switch len(base) {
	case 3:
		return strings.EqualFold(base, "CON") || strings.EqualFold(base, "PRN") ||
			strings.EqualFold(base, "AUX") || strings.EqualFold(base, "NUL")
	case 4:
		if d := base[3]; d >= '1' && d <= '9' {
			p := base[:3]
			return strings.EqualFold(p, "COM") || strings.EqualFold(p, "LPT")
		}
	}
	return false
}

func ValidateWinPathSegs(raw, rest string) error {
	for i := range len(rest) {
		b := rest[i]
		if b < 0x20 || b == '\\' || b == ':' || b == '<' || b == '>' || b == '"' || b == '|' || b == '?' || b == '*' {
			return fmt.Errorf("%s: %w", raw, errInvalidPath)
		}
	}
	for seg := range strings.SplitSeq(rest, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.HasSuffix(seg, " ") || strings.HasSuffix(seg, ".") || isReservedWinName(seg) {
			return fmt.Errorf("%s: %w", raw, errInvalidPath)
		}
	}
	return nil
}

func StripDarwinNFirmlink(p string) string {
	const firmlink = "/System/Volumes/Data/n"
	if len(p) >= len(firmlink) && strings.EqualFold(p[:len(firmlink)], firmlink) {
		if len(p) == len(firmlink) {
			return "/n"
		}
		if p[len(firmlink)] == '/' {
			return "/n" + p[len(firmlink):]
		}
	}
	if runtime.GOOS == "darwin" {
		if p == "/N" {
			return "/n"
		}
		if after, ok := strings.CutPrefix(p, "/N/"); ok {
			return "/n/" + after
		}
	}
	return p
}

func StaysWithinRoot(rel string) bool {
	depth := 0
	for seg := range strings.SplitSeq(rel, "/") {
		switch seg {
		case "", ".":
		case "..":
			depth--
			if depth < 0 {
				return false
			}
		default:
			depth++
		}
	}
	return true
}

func stripNetNPrefix(p, goos string) (string, bool) {
	if !strings.HasPrefix(p, "/") {
		return "", false
	}
	s := p[1:]
	nextSeg := func() (seg, rest string, ok bool) {
		for {
			s = strings.TrimLeft(s, "/")
			if s == "" {
				return "", "", false
			}
			var has bool
			seg, rest, has = strings.Cut(s, "/")
			if seg == "." {
				if !has {
					return "", "", false
				}
				s = rest
				continue
			}
			return seg, rest, true
		}
	}
	seg, rest, ok := nextSeg()
	if !ok {
		return "", false
	}
	if seg == "n" || (goos == "darwin" && seg == "N") {
		return strings.TrimLeft(rest, "/"), true
	}
	if strings.EqualFold(seg, "System") {
		s = rest
		for _, want := range [3]string{"Volumes", "Data", "n"} {
			seg, rest, ok = nextSeg()
			if !ok || !strings.EqualFold(seg, want) {
				return "", false
			}
			s = rest
		}
		return strings.TrimLeft(rest, "/"), true
	}
	return "", false
}

func IsReservedPeerName(s string) bool {
	switch s {
	case "cp", "ps", "fwd", "open", "clip", "wake", "peer", "daemon", "help", "self":
		return true
	}
	return false
}

func ValidPeerName(s string) bool {
	if len(s) < 2 || len(s) > 63 || IsReservedPeerName(s) {
		return false
	}
	for i := range len(s) {
		b := s[i]
		if (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') {
			continue
		}
		if i > 0 && (b == '.' || b == '_' || b == '-') {
			continue
		}
		return false
	}
	return true
}

func hasDirSuffix(p string) bool {
	return p == "." || p == ".." || strings.HasSuffix(p, "/") || strings.HasSuffix(p, "/.") || strings.HasSuffix(p, "/..")
}

func cleanBoundedSub(rest string) (string, bool) {
	if !StaysWithinRoot(rest) {
		return "", false
	}
	clean := path.Clean("/" + rest)
	if clean != "/" && hasDirSuffix(rest) {
		clean += "/"
	}
	return clean, true
}

func splitMountTail(rest string) (peer, sub string, ok bool) {
	for {
		rest = strings.TrimLeft(rest, "/")
		if rest == "" || rest == "." {
			return "", "", true
		}
		if after, cut := strings.CutPrefix(rest, "./"); cut {
			rest = after
			continue
		}
		break
	}
	rawPeer, tail, hasSlash := strings.Cut(rest, "/")
	if !ValidPeerName(rawPeer) {
		return "", "", false
	}
	if !hasSlash || tail == "" {
		return rawPeer, "/", true
	}
	cleanSub, ok := cleanBoundedSub(tail)
	if !ok {
		return "", "", false
	}
	return rawPeer, cleanSub, true
}

func NormalizeNetNPath(p string) string {
	peer, sub, isMount, ok := SplitNetNPath(p)
	if !isMount {
		return p
	}
	if !ok {
		rest, _ := stripNetNPrefix(p, runtime.GOOS)
		if rest == "" {
			return "/n"
		}
		return "/n/" + rest
	}
	if peer == "" {
		return "/n"
	}
	if sub == "/" {
		return "/n/" + peer
	}
	return "/n/" + peer + strings.TrimSuffix(sub, "/")
}

func JoinNetNPath(cwd, rel string) (peer, sub string, isMount, ok bool) {
	if cwd == "" || rel == "" || !strings.HasPrefix(cwd, "/") || strings.HasPrefix(rel, "/") {
		return "", "", false, false
	}
	if p, curSub, curMount, curOK := SplitNetNPath(cwd); curMount {
		if !curOK {
			return "", "", true, false
		}
		if p == "" {
			return SplitNetNPath("/n/" + rel)
		}
		combined := strings.TrimPrefix(curSub, "/")
		if combined != "" && !strings.HasSuffix(combined, "/") {
			combined += "/"
		}
		combined += rel
		cleanSub, ok := cleanBoundedSub(combined)
		if !ok {
			return "", "", true, false
		}
		return p, cleanSub, true, true
	}
	cand := cwd
	if !strings.HasSuffix(cand, "/") {
		cand += "/"
	}
	cand += rel
	return SplitNetNPath(cand)
}

func SplitNetNPath(p string) (peer, sub string, isMount, ok bool) {
	return splitNetNPath(p, runtime.GOOS)
}

func splitNetNPath(p, goos string) (peer, sub string, isMount, ok bool) {
	rest, isN := stripNetNPrefix(p, goos)
	if !isN {
		return "", "", false, false
	}
	peer, sub, ok = splitMountTail(rest)
	return peer, sub, true, ok
}

func IsWinDrivePath(p string) bool {
	return len(p) >= 3 && IsASCIIAlpha(p[0]) && p[1] == ':' && (p[2] == '/' || p[2] == '\\')
}

func IsAbsTargetPath(p string) bool {
	return strings.HasPrefix(p, "/") || IsWinDrivePath(p)
}

func CleanTargetPath(p string) string {
	if IsWinDrivePath(p) {
		rest := path.Clean("/" + strings.ReplaceAll(p[2:], `\`, "/"))
		return p[:2] + strings.ReplaceAll(rest, "/", `\`)
	}
	c := path.Clean(p)
	if IsWinDrivePath(c) {
		return "./" + c
	}
	return c
}

func WinWireToOS(cleanWire string) (string, error) {
	if !strings.HasPrefix(cleanWire, "/") || strings.ContainsRune(cleanWire, '\\') {
		return "", fmt.Errorf("%s: %w", cleanWire, errInvalidPath)
	}
	if cleanWire == "/" {
		return "/", nil
	}
	drv, rest, hasRest := strings.Cut(strings.TrimPrefix(cleanWire, "/"), "/")
	if len(drv) != 1 || !IsASCIIAlpha(drv[0]) {
		return "", fmt.Errorf("%s: %w", cleanWire, errNotFound)
	}
	root := string([]byte{drv[0] &^ 0x20, ':', '\\'})
	if !hasRest || rest == "" {
		return root, nil
	}
	if err := ValidateWinPathSegs(cleanWire, rest); err != nil {
		return "", err
	}
	return root + strings.ReplaceAll(rest, "/", `\`), nil
}

func WinOSToWire(localAbs string) (string, bool) {
	if strings.HasPrefix(localAbs, `\\?\`) && len(localAbs) >= 6 && IsASCIIAlpha(localAbs[4]) && localAbs[5] == ':' {
		localAbs = localAbs[4:]
	}
	if len(localAbs) < 2 || !IsASCIIAlpha(localAbs[0]) || localAbs[1] != ':' {
		return "", false
	}
	rest := strings.ReplaceAll(localAbs[2:], `\`, "/")
	if rest != "" && !strings.HasPrefix(rest, "/") {
		return "", false
	}
	drv := string(localAbs[0] | 0x20)
	cleanRest := path.Clean("/" + rest)
	if cleanRest == "/" {
		return "/" + drv, true
	}
	return "/" + drv + cleanRest, true
}

func WirePathToOS(cleanWire string) (string, error) {
	if runtime.GOOS == "windows" {
		return WinWireToOS(cleanWire)
	}
	if !strings.HasPrefix(cleanWire, "/") || strings.IndexByte(cleanWire, 0) >= 0 {
		return "", fmt.Errorf("%s: %w", cleanWire, errInvalidPath)
	}
	return cleanWire, nil
}

func OSPathToWire(localAbs string) (string, bool) {
	if runtime.GOOS == "windows" {
		return WinOSToWire(localAbs)
	}
	if !strings.HasPrefix(localAbs, "/") {
		return "", false
	}
	return path.Clean(localAbs), true
}

func NormalizeReadlink(target string) string {
	if runtime.GOOS == "windows" {
		if wire, ok := WinOSToWire(target); ok {
			return wire
		}
		return strings.ReplaceAll(target, `\`, "/")
	}
	return target
}

func isHexByte(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func escapeRawPercents(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && (i+2 >= len(s) || !isHexByte(s[i+1]) || !isHexByte(s[i+2])) {
			if b.Len() == 0 {
				b.Grow(len(s) + 8)
				b.WriteString(s[:i])
			}
			b.WriteString("%25")
			continue
		}
		if b.Len() > 0 {
			b.WriteByte(s[i])
		}
	}
	if b.Len() == 0 {
		return s
	}
	return b.String()
}

func parseFileURI(raw string, allowWinDrive bool) (*url.URL, bool) {
	if len(raw) < len("file:") || !strings.EqualFold(raw[:len("file:")], "file:") {
		return nil, false
	}
	if allowWinDrive && len(raw) >= 9 && strings.EqualFold(raw[:7], "file://") &&
		IsASCIIAlpha(raw[7]) && raw[8] == ':' &&
		(len(raw) == 9 || raw[9] == '/' || raw[9] == '\\') {
		if len(raw) == 9 {
			raw = "file:///" + raw[7:9] + "/"
		} else {
			raw = "file:///" + raw[7:]
		}
	}
	if len(raw) >= 7 && strings.EqualFold(raw[:7], "file://") {
		if slash := strings.IndexByte(raw[7:], '/'); slash >= 0 {
			raw = raw[:7+slash] + escapeRawPercents(raw[7+slash:])
		}
	} else {
		raw = raw[:5] + escapeRawPercents(raw[5:])
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, false
	}
	return u, true
}

func ParseFileURIPath(line, localHost string, allowWinDrive bool) (string, bool) {
	if strings.ContainsAny(line, "?#") {
		return "", false
	}
	u, ok := parseFileURI(line, allowWinDrive)
	if !ok || u.User != nil || u.Port() != "" || !MatchFileURIHost(u.Hostname(), localHost) {
		return "", false
	}
	if !strings.HasPrefix(u.Path, "/") || strings.HasPrefix(u.Path, "//") {
		return "", false
	}
	if strings.Contains(u.RawPath, "%2f") || strings.Contains(u.RawPath, "%2F") {
		return "", false
	}
	if strings.IndexByte(u.Path, 0) >= 0 || !utf8.ValidString(u.Path) {
		return "", false
	}
	return u.Path, true
}

func WinFileURIDrivePath(p string) (string, bool) {
	if len(p) >= 3 && p[0] == '/' && IsASCIIAlpha(p[1]) && p[2] == ':' {
		if len(p) == 3 {
			return p[1:] + "/", true
		}
		if p[3] == '/' || p[3] == '\\' {
			return strings.ReplaceAll(p[1:], `\`, "/"), true
		}
	}
	return "", false
}

func matchLocalOrShortHost(h, target string) bool {
	if target == "" {
		return false
	}
	if strings.EqualFold(h, target) {
		return true
	}
	if strings.IndexByte(target, '.') < 0 {
		return strings.EqualFold(h, target+".local")
	}
	short, _, _ := strings.Cut(target, ".")
	return short != "" && strings.EqualFold(h, short)
}

// MatchFileURIHost reports whether uHost from a file:// URI refers to localHost
// (empty, localhost, loopback IP, matching IP, or local/short hostname).
func MatchFileURIHost(uHost, host string) bool {
	if uHost == "" {
		return true
	}
	h := strings.TrimSuffix(uHost, ".")
	if h == "" {
		return false
	}
	if strings.EqualFold(h, "localhost") {
		return true
	}
	rh := strings.TrimSuffix(strings.TrimSpace(host), ".")
	if ip, err := netip.ParseAddr(h); err == nil {
		if ip.Zone() != "" || ip.Is4In6() {
			return false
		}
		if ip.IsLoopback() {
			return true
		}
		if rh == "" {
			return false
		}
		rip, rerr := netip.ParseAddr(rh)
		return rerr == nil && rip.Zone() == "" && !rip.Is4In6() && ip == rip
	}
	if rh == "" {
		return false
	}
	if _, err := netip.ParseAddr(rh); err == nil {
		return false
	}
	return matchLocalOrShortHost(h, rh)
}

func IsNetNPath(p string) bool {
	_, ok := stripNetNPrefix(p, runtime.GOOS)
	return ok
}

func IsOSRootPath(p string) bool {
	if runtime.GOOS == "windows" {
		return p == "/" || p == `\` || (len(p) == 3 && IsASCIIAlpha(p[0]) && p[1] == ':' && p[2] == '\\')
	}
	return p == "/"
}

func hasCtrlByte(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

// ParseOSC7URI extracts the decoded path from a strict RFC 8089 file:// URI
// whose host is empty, loopback, or matches peerHost.
func ParseOSC7URI(raw, peerHost string) (string, bool) {
	if len(raw) < len("file://") || !strings.EqualFold(raw[:len("file://")], "file://") {
		return "", false
	}
	if strings.ContainsAny(raw, "?#") {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Port() != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	if !MatchFileURIHost(u.Hostname(), peerHost) {
		return "", false
	}
	if !strings.HasPrefix(u.Path, "/") || strings.HasPrefix(u.Path, "//") {
		return "", false
	}
	if strings.Contains(u.RawPath, "%2f") || strings.Contains(u.RawPath, "%2F") {
		return "", false
	}
	if !utf8.ValidString(u.Path) || hasCtrlByte(u.Path) {
		return "", false
	}
	return u.Path, true
}

func isFileURIHostByte(b byte) bool {
	return IsASCIIAlpha(b) || (b >= '0' && b <= '9') || b == '-' || b == '.' || b == '_'
}

// FormatFileURI encodes host and absPath as a standard RFC 8089 file:// URI.
func FormatFileURI(host, absPath string) (string, bool) {
	if !strings.HasPrefix(absPath, "/") || strings.HasPrefix(absPath, "//") || !utf8.ValidString(absPath) || hasCtrlByte(absPath) {
		return "", false
	}
	if host != "" {
		if strings.TrimSuffix(host, ".") == "" {
			return "", false
		}
		for i := range len(host) {
			if !isFileURIHostByte(host[i]) {
				return "", false
			}
		}
	}
	return (&url.URL{Scheme: "file", Host: host, Path: absPath}).String(), true
}

// PeerToLocal projects a remote OSC 7 URI path into the local /n/<peer> namespace,
// stripping /n/<self> back to the canonical local path.
func PeerToLocal(remotePath, peer, self, peerOS string) (string, bool) {
	peer = strings.ToLower(peer)
	if !ValidPeerName(peer) || !strings.HasPrefix(remotePath, "/") {
		return "", false
	}
	if peerOS == "windows" {
		drv, ok := WinFileURIDrivePath(remotePath)
		if !ok {
			return "", false
		}
		wireSub, ok := WinOSToWire(drv)
		if !ok {
			return "", false
		}
		return "/n/" + peer + wireSub, true
	}
	if mPeer, mSub, isMount, ok := splitNetNPath(remotePath, peerOS); isMount {
		if !ok {
			return "", false
		}
		if mPeer == "" {
			return "/n", true
		}
		if self != "" && strings.EqualFold(mPeer, self) {
			if mSub == "/" {
				return "/", true
			}
			return strings.TrimSuffix(mSub, "/"), true
		}
		if mSub == "/" {
			return "/n/" + mPeer, true
		}
		return "/n/" + mPeer + strings.TrimSuffix(mSub, "/"), true
	}
	clean := path.Clean(remotePath)
	if clean == "/" {
		return "/n/" + peer, true
	}
	return "/n/" + peer + clean, true
}
