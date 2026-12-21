// Package plumb parses plain-text plumbing rule tables, resolves optional
// file and line:column addresses, and matches targets into command argv.
package plumb

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Hojun-Cho/yo/internal/wirepath"
)

const maxRulesBytes = 1 << 20

type targetKind uint8

const (
	kindNone targetKind = iota
	kindFile
	kindDir
)

type addrPoint struct {
	line int
	col  int
}

type address struct {
	start addrPoint
	end   addrPoint
}

func (a address) String() string {
	if a.start.line == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(strconv.Itoa(a.start.line))
	if a.start.col != 0 {
		b.WriteByte(':')
		b.WriteString(strconv.Itoa(a.start.col))
	}
	if a.end.line != 0 {
		b.WriteByte(',')
		b.WriteString(strconv.Itoa(a.end.line))
		if a.end.col != 0 {
			b.WriteByte(':')
			b.WriteString(strconv.Itoa(a.end.col))
		}
	}
	return b.String()
}

type target struct {
	kind    targetKind
	file    string
	addr    address
	literal bool
}

type fileReq uint8

const (
	reqNone fileReq = iota
	reqAny
	reqFile
	reqDir
)

type varKind uint8

const (
	varLiteral varKind = iota
	varData
	varWdir
	varFile
	varLine
	varCol
	varAddr
	varGroup
)

func (k varKind) optional() bool {
	return k == varLine || k == varCol || k == varAddr
}

var varNames = [...]string{
	varData: "data",
	varWdir: "wdir",
	varFile: "file",
	varLine: "line",
	varCol:  "col",
	varAddr: "addr",
}

type part struct {
	kind  varKind
	text  string
	group int
}

type token []part

// Rule is a parsed, validated plumbing rule.
type Rule struct {
	Line  int
	match *regexp.Regexp
	path  *regexp.Regexp
	addr  *regexp.Regexp
	req   fileReq
	argv  []token
}

// Result holds the winning rule line and its expanded argv.
type Result struct {
	Line int
	Argv []string
}

type stanzaState uint8

const (
	stanzaIdle stanzaState = iota
	stanzaOpen
	stanzaDone
)

// ParseRules parses a blank-line-separated plain-text rules table.
func ParseRules(r io.Reader) ([]Rule, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxRulesBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxRulesBytes {
		return nil, fmt.Errorf("rules exceed %d MiB limit", maxRulesBytes>>20)
	}

	var (
		rules  []Rule
		state  = stanzaIdle
		cur    Rule
		lineNo int
	)

	for raw := range strings.Lines(string(data)) {
		lineNo++
		line := strings.TrimSpace(raw)
		if line == "" {
			if state == stanzaOpen {
				return nil, fmt.Errorf("line %d: rule starting at line %d missing run command", lineNo, cur.Line)
			}
			state = stanzaIdle
			continue
		}
		if line[0] == '#' {
			continue
		}
		if state == stanzaDone {
			return nil, fmt.Errorf("line %d: missing blank line before new rule", lineNo)
		}
		if state == stanzaIdle {
			cur = Rule{Line: lineNo}
			state = stanzaOpen
		}

		kw, val := cutField(line)
		if val == "" {
			return nil, fmt.Errorf("line %d: missing argument for %q", lineNo, kw)
		}

		switch kw {
		case "match":
			if cur.match != nil {
				return nil, fmt.Errorf("line %d: duplicate match predicate", lineNo)
			}
			re, err := regexp.Compile(val)
			if err != nil {
				return nil, fmt.Errorf("line %d: match regex: %w", lineNo, err)
			}
			cur.match = re
		case "path":
			if cur.path != nil {
				return nil, fmt.Errorf("line %d: duplicate path predicate", lineNo)
			}
			re, err := regexp.Compile(val)
			if err != nil {
				return nil, fmt.Errorf("line %d: path regex: %w", lineNo, err)
			}
			if cur.req == reqNone {
				cur.req = reqAny
			}
			cur.path = re
		case "addr":
			if cur.addr != nil {
				return nil, fmt.Errorf("line %d: duplicate addr predicate", lineNo)
			}
			re, err := regexp.Compile(val)
			if err != nil {
				return nil, fmt.Errorf("line %d: addr regex: %w", lineNo, err)
			}
			cur.addr = re
		case "is":
			if cur.req == reqFile || cur.req == reqDir {
				return nil, fmt.Errorf("line %d: duplicate is predicate", lineNo)
			}
			switch val {
			case "file":
				cur.req = reqFile
			case "dir":
				cur.req = reqDir
			default:
				return nil, fmt.Errorf("line %d: unknown is target %q (want file or dir)", lineNo, val)
			}
		case "run":
			toks, err := parseTokens(val)
			if err != nil {
				return nil, fmt.Errorf("line %d: run: %w", lineNo, err)
			}
			if len(toks[0]) == 0 {
				return nil, fmt.Errorf("line %d: run command cannot be empty", lineNo)
			}
			cur.argv = toks
			if err := validateRule(&cur, lineNo); err != nil {
				return nil, err
			}
			rules = append(rules, cur)
			state = stanzaDone
		default:
			return nil, fmt.Errorf("line %d: unknown directive %q", lineNo, kw)
		}
	}

	if state == stanzaOpen {
		return nil, fmt.Errorf("line %d: rule starting at line %d missing run command", lineNo, cur.Line)
	}
	return rules, nil
}

func validateRule(r *Rule, runLine int) error {
	if r.addr != nil {
		if r.req == reqDir {
			return fmt.Errorf("line %d: addr predicate cannot be used with is dir", runLine)
		}
		r.req = reqFile
	}
	matchGroups := 0
	if r.match != nil {
		matchGroups = r.match.NumSubexp()
	}
	cmdAllOpt := true
	for _, p := range r.argv[0] {
		if !p.kind.optional() {
			cmdAllOpt = false
			break
		}
	}
	if cmdAllOpt {
		return fmt.Errorf("line %d: run command cannot be only optional $line/$col/$addr", runLine)
	}
	for _, tok := range r.argv {
		for _, p := range tok {
			switch p.kind {
			case varFile:
				if r.req == reqNone {
					return fmt.Errorf("line %d: $file requires is, path, or addr predicate", runLine)
				}
			case varLine, varCol, varAddr:
				if r.req != reqFile && r.req != reqAny {
					return fmt.Errorf("line %d: $%s requires is file, path, or addr predicate", runLine, varNames[p.kind])
				}
			case varGroup:
				if r.match == nil || matchGroups == 0 {
					return fmt.Errorf("line %d: $%d requires a capturing match predicate", runLine, p.group)
				}
				if p.group > matchGroups {
					return fmt.Errorf("line %d: group $%d out of range for match (%d groups)", runLine, p.group, matchGroups)
				}
			}
		}
	}
	return nil
}

func cutField(s string) (string, string) {
	i := strings.IndexAny(s, " \t")
	if i < 0 {
		return s, ""
	}
	return s[:i], strings.TrimLeft(s[i+1:], " \t")
}

func parseTokens(s string) ([]token, error) {
	var toks []token
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) {
			break
		}
		var (
			parts []part
			lit   strings.Builder
		)
		flushLit := func() {
			if lit.Len() > 0 {
				parts = append(parts, part{kind: varLiteral, text: lit.String()})
				lit.Reset()
			}
		}
		for i < len(s) && s[i] != ' ' && s[i] != '\t' {
			switch s[i] {
			case '\'':
				i++
				end := strings.IndexByte(s[i:], '\'')
				if end < 0 {
					return nil, errors.New("unclosed single quote")
				}
				lit.WriteString(s[i : i+end])
				i += end + 1
			case '$':
				p, next, err := parseVar(s, i)
				if err != nil {
					return nil, err
				}
				if p.kind == varLiteral {
					lit.WriteString(p.text)
				} else {
					flushLit()
					parts = append(parts, p)
				}
				i = next
			default:
				lit.WriteByte(s[i])
				i++
			}
		}
		flushLit()
		toks = append(toks, parts)
	}
	return toks, nil
}

func parseVar(s string, pos int) (part, int, error) {
	i := pos + 1
	if i >= len(s) {
		return part{}, 0, errors.New("invalid $ at end of token (use $$ for literal $)")
	}
	if s[i] == '$' {
		return part{kind: varLiteral, text: "$"}, i + 1, nil
	}

	var (
		name string
		next int
	)
	switch {
	case s[i] >= '0' && s[i] <= '9':
		j := i
		for j < len(s) && s[j] >= '0' && s[j] <= '9' {
			j++
		}
		name, next = s[i:j], j
	case wirepath.IsASCIIAlpha(s[i]) || s[i] == '_':
		j := i + 1
		for j < len(s) && (wirepath.IsASCIIAlpha(s[j]) || s[j] == '_' || (s[j] >= '0' && s[j] <= '9')) {
			j++
		}
		name, next = s[i:j], j
	default:
		r, _ := utf8.DecodeRuneInString(s[i:])
		return part{}, 0, fmt.Errorf("invalid placeholder $%c (use $$ for literal $)", r)
	}

	p, err := lookupVar(name)
	if err != nil {
		return part{}, 0, err
	}
	return p, next, nil
}

func lookupVar(name string) (part, error) {
	if name == "0" {
		return part{}, errors.New("unknown placeholder $0 (use $data)")
	}
	for k := varData; k <= varAddr; k++ {
		if varNames[k] == name {
			return part{kind: k}, nil
		}
	}
	if name[0] >= '0' && name[0] <= '9' {
		n, rest, ok := scanPos(name)
		if !ok || rest != "" {
			return part{}, fmt.Errorf("invalid capture group $%s", name)
		}
		return part{kind: varGroup, group: n}, nil
	}
	return part{}, fmt.Errorf("unknown placeholder $%s", name)
}

// scanPos parses a leading positive decimal integer [1-9][0-9]* that fits in int.
func scanPos(s string) (val int, rest string, ok bool) {
	if len(s) == 0 || s[0] < '1' || s[0] > '9' {
		return 0, s, false
	}
	i := 1
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	n, err := strconv.Atoi(s[:i])
	if err != nil {
		return 0, s, false
	}
	return n, s[i:], true
}

func isColSep(b byte, frag bool) bool {
	return b == ':' || (frag && (b == 'C' || b == 'c'))
}

func atAddrEnd(s string, frag bool) bool {
	return s == "" || (!frag && s[0] == ':')
}

func scanPoint(s string, frag bool) (pt addrPoint, explicitL bool, rest string, ok bool) {
	if frag && len(s) > 0 && (s[0] == 'L' || s[0] == 'l') {
		explicitL = true
		s = s[1:]
	}
	line, rest, ok := scanPos(s)
	if !ok {
		return addrPoint{}, false, s, false
	}
	if len(rest) > 0 && isColSep(rest[0], frag) {
		if col, after, cok := scanPos(rest[1:]); cok && atAddrEnd(after, frag) {
			return addrPoint{line: line, col: col}, explicitL, after, true
		}
		if frag && (rest[0] == 'C' || rest[0] == 'c') {
			return addrPoint{}, false, rest, false
		}
	}
	return addrPoint{line: line}, explicitL, rest, true
}

func parseAfterCol(line int, s string, frag bool) (address, bool) {
	col, rest, ok := scanPos(s)
	if !ok {
		return address{}, false
	}
	start := addrPoint{line: line, col: col}
	if atAddrEnd(rest, frag) {
		return address{start: start}, true
	}
	if rest[0] != '-' && rest[0] != ',' {
		return address{}, false
	}
	sep := rest[0]
	endPt, explicitL, after, ok := scanPoint(rest[1:], frag)
	if !ok || !atAddrEnd(after, frag) {
		return address{}, false
	}
	if endPt.col == 0 && sep == '-' && !explicitL {
		if endPt.line < col {
			return address{}, false
		}
		return address{start: start}, true
	}
	if endPt.line < line || (endPt.line == line && endPt.col != 0 && endPt.col < col) {
		return address{}, false
	}
	if endPt.line == line {
		return address{start: start}, true
	}
	return address{start: start, end: endPt}, true
}

func parseAddr(s string, frag bool) (address, bool) {
	if frag && len(s) > 0 && (s[0] == 'L' || s[0] == 'l') {
		s = s[1:]
	}
	line, rest, ok := scanPos(s)
	if !ok {
		return address{}, false
	}
	start := addrPoint{line: line}
	if rest == "" {
		return address{start: start}, true
	}
	if rest[0] == '-' || rest[0] == ',' {
		endPt, _, after, ok := scanPoint(rest[1:], frag)
		if !ok || !atAddrEnd(after, frag) || endPt.line < line {
			return address{}, false
		}
		if endPt.line == line {
			return address{start: start}, true
		}
		return address{start: start, end: endPt}, true
	}
	if !isColSep(rest[0], frag) {
		return address{}, false
	}
	if addr, ok := parseAfterCol(line, rest[1:], frag); ok {
		return addr, true
	}
	if !frag {
		return address{start: start}, true
	}
	return address{}, false
}

func peerFromWdir(wdir string) (normWdir, peerName, peerRoot string) {
	if wdir == "" {
		return "", "", ""
	}
	normWdir = wirepath.StripDarwinNFirmlink(filepath.Clean(wdir))
	if peer, _, kind := wirepath.SplitNetNPath(normWdir); kind == wirepath.MountPeer {
		return normWdir, peer, "/n/" + peer
	}
	return normWdir, "", ""
}

func candidates(raw, wdir, home string, peerHome func() string) []string {
	if raw == "" {
		return nil
	}
	normWdir, peerName, peerRoot := peerFromWdir(wdir)
	if peerRoot == "" {
		if filepath.IsAbs(home) {
			if raw == "~" {
				raw = home
			} else if strings.HasPrefix(raw, "~/") {
				raw = strings.TrimRight(home, "/") + raw[1:]
			}
		}
		if filepath.IsAbs(raw) || wdir == "" {
			return []string{raw}
		}
		if wdir == "/" {
			return []string{"/" + raw}
		}
		return []string{strings.TrimRight(wdir, "/") + "/" + raw}
	}

	if drv, ok := wirepath.WinFileURIDrivePath(raw); ok {
		if wireSub, ok := wirepath.WinOSToWire(drv); ok {
			return []string{peerRoot + wireSub}
		}
	}
	if wirepath.IsWinDrivePath(raw) {
		if wireSub, ok := wirepath.WinOSToWire(raw); ok {
			return []string{peerRoot + wireSub}
		}
	}

	if strings.HasPrefix(raw, "/") {
		if _, _, kind := wirepath.SplitNetNPath(raw); kind != wirepath.MountNone {
			if kind == wirepath.MountInvalid {
				return nil
			}
			return []string{wirepath.NormalizeNetNPath(raw)}
		}
		clean := path.Clean(raw)
		if clean == "/" {
			return []string{peerRoot}
		}
		return []string{peerRoot + clean}
	}

	base, rel := normWdir, raw
	backslashOnly := false
	if raw == "~" || strings.HasPrefix(raw, "~/") || strings.HasPrefix(raw, `~\`) {
		if peerHome == nil {
			return nil
		}
		link := peerHome()
		if link == "" {
			return nil
		}
		hp, hSub, kind := wirepath.JoinNetNPath(peerRoot, link)
		if kind != wirepath.MountPeer || !strings.EqualFold(hp, peerName) {
			return nil
		}
		if _, isHome := wirepath.CutNetNHome(strings.TrimSuffix(hSub, "/")); isHome {
			return nil
		}
		base = peerRoot
		if hSub != "/" {
			base = peerRoot + strings.TrimSuffix(hSub, "/")
		}
		if len(raw) <= 2 {
			return []string{base}
		}
		backslashOnly = raw[1] == '\\'
		rel = raw[2:]
		if backslashOnly {
			rel = strings.ReplaceAll(rel, `\`, "/")
		}
		rel = strings.TrimLeft(rel, "/")
		if rel == "" {
			return []string{base}
		}
	}

	contained := func(r string) (string, bool) {
		p, sub, kind := wirepath.JoinNetNPath(base, r)
		if kind != wirepath.MountPeer || !strings.EqualFold(p, peerName) {
			return "", false
		}
		if sub == "/" {
			return peerRoot, true
		}
		return peerRoot + sub, true
	}
	var out []string
	if p, ok := contained(rel); ok {
		out = append(out, p)
	}
	if !backslashOnly && strings.ContainsRune(rel, '\\') && !strings.HasPrefix(rel, `\`) {
		if p, ok := contained(strings.ReplaceAll(rel, `\`, "/")); ok {
			out = append(out, p)
		}
	}
	return out
}

func statPath(raw, wdir, home string, peerHome func() string) (target, bool) {
	_, _, wdirPeerRoot := peerFromWdir(wdir)
	for _, p := range candidates(raw, wdir, home, peerHome) {
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		clean := filepath.Clean(p)
		if clean != p && strings.Contains(p, "..") {
			if fi2, err2 := os.Stat(clean); err2 != nil || !os.SameFile(fi, fi2) {
				clean = strings.TrimRight(p, "/")
				if clean == "" {
					clean = "/"
				}
			}
		}
		clean = wirepath.StripDarwinNFirmlink(clean)
		if pPeer, _, kind := wirepath.SplitNetNPath(clean); kind == wirepath.MountPeer {
			if err := wirepath.CheckMountedContainment("/n/"+pPeer, clean); err != nil {
				continue
			}
		} else if wdirPeerRoot != "" {
			continue
		}
		if fi.IsDir() {
			return target{kind: kindDir, file: clean}, true
		}
		if fi.Mode().IsRegular() {
			return target{kind: kindFile, file: clean}, true
		}
	}
	return target{}, false
}

func resolveTarget(data, wdir, home, host string, peerHome func() string) target {
	if data == "" {
		return target{}
	}
	if len(data) >= 6 && strings.EqualFold(data[:5], "file:") && data[5] == '/' {
		return resolveFileURI(data, wdir, host)
	}
	if t, ok := statPath(data, wdir, home, peerHome); ok {
		t.literal = true
		return t
	}
	return resolveColonAddr(data, wdir, home, peerHome)
}

func resolveColonAddr(data, wdir, home string, peerHome func() string) target {
	if strings.IndexByte(data, '\n') >= 0 {
		return target{}
	}
	for i := 1; i < len(data); i++ {
		if data[i] != ':' {
			continue
		}
		addr, ok := parseAddr(data[i+1:], false)
		if !ok {
			continue
		}
		if t, ok := statPath(data[:i], wdir, home, peerHome); ok && t.kind == kindFile {
			t.addr = addr
			return t
		}
	}
	return target{}
}

func resolveFileURI(raw, wdir, host string) target {
	_, peerName, _ := peerFromWdir(wdir)
	uHost, uriPath, frag, hasFrag, ok := wirepath.ParseFileURI(raw, peerName != "", true)
	if !ok {
		return target{}
	}
	isNetN := wirepath.IsNetNPath(uriPath)
	uriHost := host
	if peerName != "" && !isNetN {
		uriHost = peerName
	}
	if !wirepath.MatchFileURIHost(uHost, uriHost) {
		return target{}
	}
	if hasFrag {
		addr, ok := parseAddr(frag, true)
		if !ok {
			return target{}
		}
		if t, ok := statPath(uriPath, wdir, "", nil); ok && t.kind == kindFile {
			t.addr = addr
			return t
		}
		return target{}
	}
	if t, ok := statPath(uriPath, wdir, "", nil); ok {
		return t
	}
	return resolveColonAddr(uriPath, wdir, "", nil)
}

const (
	openBrackets  = "([{<"
	closeBrackets = ")]}>"
)

func buildBracketMatch(s string) []int {
	// 1-based partner index so zero value represents unmatched.
	match := make([]int, len(s))
	var stacks [4][]int
	for i := 0; i < len(s); i++ {
		if k := strings.IndexByte(openBrackets, s[i]); k >= 0 {
			stacks[k] = append(stacks[k], i)
		} else if k := strings.IndexByte(closeBrackets, s[i]); k >= 0 {
			if n := len(stacks[k]); n > 0 {
				j := stacks[k][n-1]
				stacks[k] = stacks[k][:n-1]
				match[j] = i + 1
				match[i] = j + 1
			}
		}
	}
	return match
}

func trimToken(s string) string {
	var match []int
	lo, hi := 0, len(s)
	for lo < hi {
		last := hi - 1
		first, end := s[lo], s[last]

		switch end {
		case ',', ';', '!', '?':
			hi--
			continue
		case '.':
			if last > lo && s[last-1] != '.' && s[last-1] != '/' {
				hi--
				continue
			}
		case ':':
			if last > lo && s[last-1] != ':' {
				hi--
				continue
			}
		}

		if lo < last && first == end && (first == '"' || first == '\'' || first == '`' || first == '*') {
			lo++
			hi--
			continue
		}

		fOpen := strings.IndexByte(openBrackets, first) >= 0
		eClose := strings.IndexByte(closeBrackets, end) >= 0
		if fOpen || eClose {
			if match == nil {
				match = buildBracketMatch(s)
			}
			if fOpen && match[lo] == last+1 {
				lo++
				hi--
				continue
			}
			if first == '[' && end == ')' && match[lo] > 0 {
				closeSq := match[lo] - 1
				if closeSq+2 < last && s[closeSq+1] == '(' && match[closeSq+1] == last+1 {
					lo = closeSq + 2
					hi = last
					continue
				}
			}
			if fOpen && match[lo] == 0 {
				lo++
				continue
			}
			if eClose && match[last] == 0 {
				hi--
				continue
			}
		}
		break
	}

	if lo < hi {
		return s[lo:hi]
	}
	return s
}

// Match evaluates rules top to bottom and returns the first match.
// When data is a single whitespace-free token with outer delimiters or trailing
// prose punctuation, match-only rules try the unwrapped token first and raw
// data second; file and path rules keep raw data when it names an existing
// literal file, and otherwise try the unwrapped token before raw data.
func Match(rules []Rule, data, wdir, home, host string) (Result, bool) {
	trimmed := data
	if data != "" && strings.IndexFunc(data, unicode.IsSpace) < 0 {
		trimmed = trimToken(data)
	}
	hasTrim := trimmed != data

	_, _, wdirPeerRoot := peerFromWdir(wdir)
	var (
		peerHomeDone bool
		peerHomeVal  string
	)
	peerHome := func() string {
		if !peerHomeDone {
			if wdirPeerRoot != "" {
				peerHomeVal, _ = os.Readlink(wdirPeerRoot + "/~")
			}
			peerHomeDone = true
		}
		return peerHomeVal
	}

	var cache [2]struct {
		done bool
		t    target
	}
	resolve := func(idx int, s string) target {
		if !cache[idx].done {
			cache[idx].t = resolveTarget(s, wdir, home, host, peerHome)
			cache[idx].done = true
		}
		return cache[idx].t
	}

	tryRule := func(r *Rule, idx int, cand string) (Result, bool) {
		var sub []string
		if r.match != nil {
			sub = r.match.FindStringSubmatch(cand)
			if sub == nil {
				return Result{}, false
			}
		}
		var t target
		if r.req != reqNone {
			if idx == 1 && resolve(0, data).literal {
				return Result{}, false
			}
			t = resolve(idx, cand)
			switch r.req {
			case reqAny:
				if t.kind == kindNone {
					return Result{}, false
				}
			case reqFile:
				if t.kind != kindFile {
					return Result{}, false
				}
			case reqDir:
				if t.kind != kindDir {
					return Result{}, false
				}
			}
		}
		if r.path != nil && !r.path.MatchString(t.file) {
			return Result{}, false
		}
		if r.addr != nil && !r.addr.MatchString(t.addr.String()) {
			return Result{}, false
		}
		argv := make([]string, 0, len(r.argv))
		for _, tok := range r.argv {
			val := expandToken(tok, cand, wdir, t, sub)
			if val == "" && len(tok) == 1 && tok[0].kind.optional() {
				continue
			}
			argv = append(argv, val)
		}
		return Result{Line: r.Line, Argv: argv}, true
	}

	for i := range rules {
		r := &rules[i]
		if hasTrim && ((r.match != nil && r.req == reqNone) || (r.req != reqNone && !resolve(0, data).literal)) {
			if res, ok := tryRule(r, 1, trimmed); ok {
				return res, true
			}
			if res, ok := tryRule(r, 0, data); ok {
				return res, true
			}
			continue
		}
		if res, ok := tryRule(r, 0, data); ok {
			return res, true
		}
		if hasTrim {
			if res, ok := tryRule(r, 1, trimmed); ok {
				return res, true
			}
		}
	}
	return Result{}, false
}

func expandToken(tok token, data, wdir string, t target, sub []string) string {
	if len(tok) == 0 {
		return ""
	}
	if len(tok) == 1 && tok[0].kind == varLiteral {
		return tok[0].text
	}
	var b strings.Builder
	for _, p := range tok {
		switch p.kind {
		case varLiteral:
			b.WriteString(p.text)
		case varData:
			b.WriteString(data)
		case varWdir:
			b.WriteString(wdir)
		case varFile:
			b.WriteString(t.file)
		case varLine:
			if t.addr.start.line != 0 {
				b.WriteString(strconv.Itoa(t.addr.start.line))
			}
		case varCol:
			if t.addr.start.col != 0 {
				b.WriteString(strconv.Itoa(t.addr.start.col))
			}
		case varAddr:
			b.WriteString(t.addr.String())
		case varGroup:
			b.WriteString(sub[p.group])
		}
	}
	return b.String()
}
