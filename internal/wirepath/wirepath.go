package wirepath

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"path"
	"path/filepath"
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

func cleanBoundedSegments(rest string, protectHome bool) ([]string, bool) {
	var stack []string
	for seg := range strings.SplitSeq(rest, "/") {
		switch seg {
		case "", ".":
		case "..":
			if len(stack) == 0 || (protectHome && len(stack) == 1 && stack[0] == "~") {
				return nil, false
			}
			stack = stack[:len(stack)-1]
		default:
			stack = append(stack, seg)
		}
	}
	return stack, true
}

func cleanBoundedSub(rest string) (string, bool) {
	stack, ok := cleanBoundedSegments(rest, true)
	if !ok {
		return "", false
	}
	if len(stack) == 0 {
		return "/", true
	}
	clean := "/" + strings.Join(stack, "/")
	if hasDirSuffix(rest) {
		clean += "/"
	}
	return clean, true
}

// CleanRemotePath normalizes a remote peer path (Unix, ~-relative, or Windows drive)
// into wire form, rejecting NUL bytes and escaping ".." segments.
func CleanRemotePath(raw string) (clean string, dirSuffix bool, err error) {
	if strings.ContainsRune(raw, 0) {
		return "", false, errors.New("invalid NUL byte in remote path")
	}
	if len(raw) == 2 && IsASCIIAlpha(raw[0]) && raw[1] == ':' {
		return "/" + string(raw[0]|0x20), true, nil
	}
	if IsWinDrivePath(raw) {
		drv := string(raw[0] | 0x20)
		tail := strings.ReplaceAll(raw[3:], `\`, "/")
		if !StaysWithinRoot(tail) {
			return "", false, fmt.Errorf("invalid remote path %q", raw)
		}
		dirSuffix = tail == "" || hasDirSuffix(tail)
		cleanTail := path.Clean("/" + tail)
		if cleanTail == "/" {
			return "/" + drv, true, nil
		}
		return "/" + drv + cleanTail, dirSuffix, nil
	}
	if raw == `~\` || strings.HasPrefix(raw, `~\`) {
		raw = "~/" + strings.ReplaceAll(raw[2:], `\`, "/")
	}
	isHome := raw == "~" || strings.HasPrefix(raw, "~/")
	var isAbs bool
	sub := raw
	if isHome {
		sub = strings.TrimPrefix(raw, "~")
	} else {
		isAbs = strings.HasPrefix(raw, "/")
	}
	dirSuffix = raw == "" || raw == "~" || hasDirSuffix(raw)
	parts, ok := cleanBoundedSegments(sub, false)
	if !ok {
		return "", false, fmt.Errorf("invalid remote path %q", raw)
	}
	if len(parts) == 0 {
		switch {
		case isHome:
			return "~", true, nil
		case isAbs:
			return "/", true, nil
		default:
			return "", true, nil
		}
	}
	clean = strings.Join(parts, "/")
	switch {
	case isHome:
		clean = "~/" + clean
	case isAbs:
		clean = "/" + clean
	case parts[0] == "~":
		clean = "./" + clean
	}
	return clean, dirSuffix, nil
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

type MountKind uint8

const (
	MountNone MountKind = iota
	MountInvalid
	MountRoot
	MountPeer
)

func NormalizeNetNPath(p string) string {
	peer, sub, kind := SplitNetNPath(p)
	switch kind {
	case MountNone:
		return p
	case MountInvalid:
		rest, _ := stripNetNPrefix(p, runtime.GOOS)
		if rest == "" {
			return "/n"
		}
		return "/n/" + rest
	case MountRoot:
		return "/n"
	default:
		if sub == "/" {
			return "/n/" + peer
		}
		return "/n/" + peer + strings.TrimSuffix(sub, "/")
	}
}

func JoinNetNPath(cwd, rel string) (peer, sub string, kind MountKind) {
	if cwd == "" || rel == "" || !strings.HasPrefix(cwd, "/") || strings.HasPrefix(rel, "/") {
		return "", "", MountNone
	}
	p, curSub, curKind := SplitNetNPath(cwd)
	switch curKind {
	case MountInvalid:
		return "", "", MountInvalid
	case MountRoot:
		return SplitNetNPath("/n/" + rel)
	case MountPeer:
		combined := strings.TrimPrefix(curSub, "/")
		if combined != "" && !strings.HasSuffix(combined, "/") {
			combined += "/"
		}
		combined += rel
		cleanSub, ok := cleanBoundedSub(combined)
		if !ok {
			return "", "", MountInvalid
		}
		return p, cleanSub, MountPeer
	}
	cand := cwd
	if !strings.HasSuffix(cand, "/") {
		cand += "/"
	}
	cand += rel
	return SplitNetNPath(cand)
}

func SplitNetNPath(p string) (peer, sub string, kind MountKind) {
	return splitNetNPath(p, runtime.GOOS)
}

func splitNetNPath(p, goos string) (peer, sub string, kind MountKind) {
	rest, isN := stripNetNPrefix(p, goos)
	if !isN {
		return "", "", MountNone
	}
	peer, sub, ok := splitMountTail(rest)
	if !ok {
		return "", "", MountInvalid
	}
	if peer == "" {
		return "", "", MountRoot
	}
	return peer, sub, MountPeer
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

func parseFileURI(raw string, allowWinDrive, allowFrag bool) (u *url.URL, hasFrag, ok bool) {
	if len(raw) < len("file:") || !strings.EqualFold(raw[:len("file:")], "file:") {
		return nil, false, false
	}
	beforeFrag := raw
	var rawFrag string
	if allowFrag {
		beforeFrag, rawFrag, hasFrag = strings.Cut(raw, "#")
		if strings.IndexByte(beforeFrag, '?') >= 0 {
			return nil, false, false
		}
	} else if strings.ContainsAny(raw, "?#") {
		return nil, false, false
	}
	if allowWinDrive && len(beforeFrag) >= 9 && strings.EqualFold(beforeFrag[:7], "file://") &&
		IsASCIIAlpha(beforeFrag[7]) && beforeFrag[8] == ':' &&
		(len(beforeFrag) == 9 || beforeFrag[9] == '/' || beforeFrag[9] == '\\') {
		if len(beforeFrag) == 9 {
			beforeFrag = "file:///" + beforeFrag[7:9] + "/"
		} else {
			beforeFrag = "file:///" + beforeFrag[7:]
		}
	}
	if len(beforeFrag) >= 7 && strings.EqualFold(beforeFrag[:7], "file://") {
		if slash := strings.IndexByte(beforeFrag[7:], '/'); slash >= 0 {
			beforeFrag = beforeFrag[:7+slash] + escapeRawPercents(beforeFrag[7+slash:])
		}
	} else {
		beforeFrag = beforeFrag[:5] + escapeRawPercents(beforeFrag[5:])
	}
	toParse := beforeFrag
	if hasFrag {
		toParse += "#" + rawFrag
	}
	parsed, err := url.Parse(toParse)
	if err != nil {
		return nil, false, false
	}
	return parsed, hasFrag, true
}

// ErrNotExported is returned when a local path is outside the exported tree.
var ErrNotExported = errors.New("path is not exported")

// IsHiddenExportPath reports whether clean (slash-separated) is a pseudo or /n path excluded from export.
func IsHiddenExportPath(clean string) bool {
	if runtime.GOOS == "windows" {
		return false
	}
	clean = StripDarwinNFirmlink(clean)
	top, _, _ := strings.Cut(strings.TrimPrefix(clean, "/"), "/")
	if runtime.GOOS == "darwin" {
		top = strings.ToLower(top)
	}
	switch top {
	case "proc", "sys", "dev", "n":
		return true
	}
	return false
}

// CutNetNHome splits a /n/<peer> home sub-path (/~ or /~/...) into its
// relative tail (empty for /~).
func CutNetNHome(sub string) (rest string, ok bool) {
	if sub == "/~" {
		return "", true
	}
	if rest, ok := strings.CutPrefix(sub, "/~/"); ok {
		return rest, true
	}
	return "", false
}

// StripNetNHome converts a /n/<peer> home sub-path (/~ or /~/...) to the
// home-relative wire form (~ or ~/...); other sub-paths are returned unchanged.
func StripNetNHome(sub string) string {
	if _, ok := CutNetNHome(sub); ok {
		return sub[1:]
	}
	return sub
}

func expandLocalHomeSub(raw, rest, home string) (string, error) {
	if home == "" || !filepath.IsAbs(home) {
		return "", fmt.Errorf("%s: %w", raw, errNotFound)
	}
	if runtime.GOOS == "windows" {
		if rest != "" {
			if err := ValidateWinPathSegs(raw, rest); err != nil {
				return "", err
			}
		}
	} else if strings.IndexByte(rest, 0) >= 0 {
		return "", fmt.Errorf("%s: %w", raw, errInvalidPath)
	}
	p := filepath.Clean(home)
	if rest != "" {
		p = filepath.Join(p, filepath.FromSlash(rest))
	}
	return p, nil
}

// SelfNetNToOS maps a /n/<self> sub-path (including /~ and /~/...) to its local
// OS path using home.
func SelfNetNToOS(cleanSub, home string) (string, error) {
	sub := StripDarwinNFirmlink(path.Clean(cleanSub))
	if rest, ok := CutNetNHome(sub); ok {
		return expandLocalHomeSub(cleanSub, rest, home)
	}
	return WirePathToOS(sub)
}

// ResolveSelfExportPath validates and maps a wire path on the local host to its OS path.
func ResolveSelfExportPath(cleanSub, home string, allowRoot bool) (localPath, realPath string, err error) {
	sub := StripDarwinNFirmlink(path.Clean(cleanSub))
	if (!allowRoot && sub == "/") || (runtime.GOOS == "windows" && sub == "/") || IsHiddenExportPath(sub) {
		return "", "", ErrNotExported
	}
	localPath, err = SelfNetNToOS(sub, home)
	if err != nil {
		return "", "", err
	}
	if !allowRoot && IsOSRootPath(localPath) {
		return "", "", ErrNotExported
	}
	resolved, err := filepath.EvalSymlinks(localPath)
	if err != nil {
		return "", "", err
	}
	cleanReal := filepath.Clean(resolved)
	if (!allowRoot && IsOSRootPath(cleanReal)) ||
		IsHiddenExportPath(filepath.ToSlash(cleanReal)) {
		return "", "", ErrNotExported
	}
	return localPath, cleanReal, nil
}

// CheckMountedContainment verifies that cand resolves within peerRoot after symlink resolution.
func CheckMountedContainment(peerRoot, cand string) error {
	realRoot, err := filepath.EvalSymlinks(peerRoot)
	if err != nil {
		return err
	}
	realCand, err := filepath.EvalSymlinks(cand)
	if err != nil {
		return err
	}
	if realCand != realRoot && !strings.HasPrefix(realCand, realRoot+string(filepath.Separator)) {
		return fmt.Errorf("escapes %s", peerRoot)
	}
	return nil
}

// ResolveMountedCwd resolves symlinks when rawCwd traverses into /n/<peer> or
// through /n/<peer>/~, returning a cleaned path without the Darwin firmlink.
func ResolveMountedCwd(rawCwd string) string {
	if rawCwd == "" {
		return ""
	}
	if _, sub, kind := SplitNetNPath(rawCwd); kind != MountNone {
		if kind != MountPeer {
			return rawCwd
		}
		if _, isHome := CutNetNHome(sub); !isHome {
			return rawCwd
		}
	}
	if realCwd, err := filepath.EvalSymlinks(rawCwd); err == nil && realCwd != rawCwd {
		if _, _, kind := SplitNetNPath(realCwd); kind != MountNone {
			return StripDarwinNFirmlink(filepath.Clean(realCwd))
		}
	}
	return rawCwd
}

type fileURIMode uint8

const (
	fileURIPath fileURIMode = iota
	fileURIPathFrag
	fileURIOSC7
)

func parseFileURIValidated(raw string, mode fileURIMode, allowWinDrive bool) (uHost, uriPath, frag string, hasFrag, ok bool) {
	var u *url.URL
	if mode == fileURIOSC7 {
		if strings.ContainsAny(raw, "?#") || len(raw) < len("file://") || !strings.EqualFold(raw[:len("file://")], "file://") {
			return "", "", "", false, false
		}
		var err error
		if u, err = url.Parse(raw); err != nil {
			return "", "", "", false, false
		}
	} else {
		u, hasFrag, ok = parseFileURI(raw, allowWinDrive, mode == fileURIPathFrag)
		if !ok {
			return "", "", "", false, false
		}
	}
	if u.User != nil || u.Port() != "" {
		return "", "", "", false, false
	}
	if !strings.HasPrefix(u.Path, "/") || strings.HasPrefix(u.Path, "//") {
		return "", "", "", false, false
	}
	if strings.Contains(u.RawPath, "%2f") || strings.Contains(u.RawPath, "%2F") {
		return "", "", "", false, false
	}
	if !utf8.ValidString(u.Path) {
		return "", "", "", false, false
	}
	if mode == fileURIOSC7 {
		if HasCtrlByte(u.Path) {
			return "", "", "", false, false
		}
	} else if strings.IndexByte(u.Path, 0) >= 0 {
		return "", "", "", false, false
	}
	return u.Hostname(), u.Path, u.Fragment, hasFrag, true
}

// ParseFileURI validates a file: URI (optionally with a #fragment) and returns
// its raw hostname, decoded absolute path, and decoded fragment without host matching.
func ParseFileURI(raw string, allowWinDrive, allowFrag bool) (uHost, uriPath, frag string, hasFrag, ok bool) {
	mode := fileURIPath
	if allowFrag {
		mode = fileURIPathFrag
	}
	return parseFileURIValidated(raw, mode, allowWinDrive)
}

func ParseFileURIPath(line, localHost string, allowWinDrive bool) (string, bool) {
	uHost, uriPath, _, _, ok := parseFileURIValidated(line, fileURIPath, allowWinDrive)
	if !ok || !MatchFileURIHost(uHost, localHost) {
		return "", false
	}
	return uriPath, true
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

// HasCtrlByte reports whether s contains any ASCII control byte (< 0x20 or 0x7f).
func HasCtrlByte(s string) bool {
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
	uHost, uriPath, _, _, ok := parseFileURIValidated(raw, fileURIOSC7, false)
	if !ok || !MatchFileURIHost(uHost, peerHost) {
		return "", false
	}
	return uriPath, true
}

func isFileURIHostByte(b byte) bool {
	return IsASCIIAlpha(b) || (b >= '0' && b <= '9') || b == '-' || b == '.' || b == '_'
}

// FormatFileURI encodes host and absPath as a standard RFC 8089 file:// URI.
func FormatFileURI(host, absPath string) (string, bool) {
	if !strings.HasPrefix(absPath, "/") || strings.HasPrefix(absPath, "//") || !utf8.ValidString(absPath) || HasCtrlByte(absPath) {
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

func expandSelfHomeURIPath(selfHome, rest string) (string, bool) {
	if selfHome == "" || strings.IndexByte(selfHome, 0) >= 0 || strings.IndexByte(rest, 0) >= 0 {
		return "", false
	}
	var base string
	switch {
	case IsWinDrivePath(selfHome):
		drv := strings.ToUpper(selfHome[:1]) + ":"
		tail := path.Clean("/" + strings.ReplaceAll(selfHome[2:], `\`, "/"))
		base = "/" + drv + tail
	case strings.HasPrefix(selfHome, "/"):
		base = path.Clean(selfHome)
	default:
		return "", false
	}
	if rest == "" {
		return base, true
	}
	return strings.TrimSuffix(base, "/") + "/" + rest, true
}

// PeerToLocal projects a remote OSC 7 URI path into the local /n/<peer> namespace,
// stripping /n/<self> back to the canonical local path.
func PeerToLocal(remotePath, peer, self, peerOS, selfHome string) (string, bool) {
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
	if mPeer, mSub, kind := splitNetNPath(remotePath, peerOS); kind != MountNone {
		switch kind {
		case MountInvalid:
			return "", false
		case MountRoot:
			return "/n", true
		}
		if self != "" && strings.EqualFold(mPeer, self) {
			if mSub == "/" {
				return "/", true
			}
			trimmed := strings.TrimSuffix(mSub, "/")
			if rest, ok := CutNetNHome(trimmed); ok {
				return expandSelfHomeURIPath(selfHome, rest)
			}
			return trimmed, true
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
