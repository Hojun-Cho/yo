// Package plumb parses plain-text plumbing rule tables, resolves optional
// file and line:column addresses, and matches targets into command argv.
package plumb

import (
	"errors"
	"fmt"
	"io"
	"net/url"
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

type target struct {
	kind    targetKind
	file    string
	line    string
	col     string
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
	varGroup
)

var varNames = [...]string{
	varData: "data",
	varWdir: "wdir",
	varFile: "file",
	varLine: "line",
	varCol:  "col",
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
	matchGroups := 0
	if r.match != nil {
		matchGroups = r.match.NumSubexp()
	}
	cmdAllOpt := true
	for _, p := range r.argv[0] {
		if p.kind != varLine && p.kind != varCol {
			cmdAllOpt = false
			break
		}
	}
	if cmdAllOpt {
		return fmt.Errorf("line %d: run command cannot be only optional $line/$col", runLine)
	}
	for _, tok := range r.argv {
		for _, p := range tok {
			switch p.kind {
			case varFile:
				if r.req == reqNone {
					return fmt.Errorf("line %d: $file requires is or path predicate", runLine)
				}
			case varLine, varCol:
				if r.req != reqFile && r.req != reqAny {
					return fmt.Errorf("line %d: $%s requires is file or path predicate", runLine, varNames[p.kind])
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
	for k := varData; k <= varCol; k++ {
		if varNames[k] == name {
			return part{kind: k}, nil
		}
	}
	if name[0] >= '0' && name[0] <= '9' {
		num, rest, ok := scanPos(name)
		if !ok || rest != "" {
			return part{}, fmt.Errorf("invalid capture group $%s", name)
		}
		n, _ := strconv.Atoi(num)
		return part{kind: varGroup, group: n}, nil
	}
	return part{}, fmt.Errorf("unknown placeholder $%s", name)
}

// scanPos parses a leading positive decimal integer [1-9][0-9]* that fits in int.
func scanPos(s string) (num, rest string, ok bool) {
	if len(s) == 0 || s[0] < '1' || s[0] > '9' {
		return "", s, false
	}
	i := 1
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if _, err := strconv.Atoi(s[:i]); err != nil {
		return "", s, false
	}
	return s[:i], s[i:], true
}

func scanRangeEnd(s string, frag bool) (rest string, ok bool) {
	if len(s) == 0 || s[0] != '-' {
		return s, false
	}
	s = s[1:]
	if frag && len(s) > 0 && (s[0] == 'L' || s[0] == 'l') {
		s = s[1:]
	}
	_, s, ok = scanPos(s)
	if !ok {
		return s, false
	}
	if len(s) > 0 && (s[0] == ':' || (frag && (s[0] == 'C' || s[0] == 'c'))) {
		if _, after, ok := scanPos(s[1:]); ok {
			s = after
		} else if frag && (s[0] == 'C' || s[0] == 'c') {
			return s, false
		}
	}
	return s, true
}

func parseAddr(s string, frag bool) (line, col string, ok bool) {
	if frag && len(s) > 0 && (s[0] == 'L' || s[0] == 'l') {
		s = s[1:]
	}
	line, rest, ok := scanPos(s)
	if !ok {
		return "", "", false
	}
	if rest == "" {
		return line, "", true
	}
	if rest[0] == '-' {
		after, ok := scanRangeEnd(rest, frag)
		if ok && (after == "" || (!frag && after[0] == ':')) {
			return line, "", true
		}
		return "", "", false
	}
	if rest[0] == ':' || (frag && (rest[0] == 'C' || rest[0] == 'c')) {
		if c, afterCol, ok := scanPos(rest[1:]); ok {
			if afterCol == "" || (!frag && afterCol[0] == ':') {
				return line, c, true
			}
			if afterCol[0] == '-' {
				if afterEnd, ok := scanRangeEnd(afterCol, frag); ok && (afterEnd == "" || (!frag && afterEnd[0] == ':')) {
					return line, c, true
				}
			}
		}
		if !frag {
			return line, "", true
		}
	}
	return "", "", false
}

func peerFromWdir(wdir string) (normWdir, peerName, peerRoot string) {
	if wdir == "" {
		return "", "", ""
	}
	normWdir = wirepath.StripDarwinNFirmlink(filepath.Clean(wdir))
	if peer, _, isMount, ok := wirepath.SplitNetNPath(normWdir); isMount && ok && peer != "" {
		return normWdir, peer, "/n/" + peer
	}
	return normWdir, "", ""
}

func candidates(raw, wdir, home string) []string {
	if raw == "" {
		return nil
	}
	normWdir, _, peerRoot := peerFromWdir(wdir)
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
		if _, _, isMount, ok := wirepath.SplitNetNPath(raw); isMount {
			if !ok {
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

	wdirSub := strings.TrimPrefix(strings.TrimPrefix(normWdir, peerRoot), "/")
	contained := func(rel string) (string, bool) {
		combined := rel
		if wdirSub != "" {
			combined = wdirSub + "/" + rel
		}
		if !wirepath.StaysWithinRoot(combined) {
			return "", false
		}
		return path.Clean(strings.TrimRight(normWdir, "/") + "/" + rel), true
	}
	var out []string
	if p, ok := contained(raw); ok {
		out = append(out, p)
	}
	if strings.ContainsRune(raw, '\\') && !strings.HasPrefix(raw, `\`) {
		if p, ok := contained(strings.ReplaceAll(raw, `\`, "/")); ok {
			out = append(out, p)
		}
	}
	return out
}

func statPath(raw, wdir, home string) (target, bool) {
	for _, p := range candidates(raw, wdir, home) {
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
		if fi.IsDir() {
			return target{kind: kindDir, file: clean}, true
		}
		if fi.Mode().IsRegular() {
			return target{kind: kindFile, file: clean}, true
		}
	}
	return target{}, false
}

func resolveTarget(data, wdir, home, host string) target {
	if data == "" {
		return target{}
	}
	if len(data) >= 6 && strings.EqualFold(data[:5], "file:") && data[5] == '/' {
		return resolveFileURI(data, wdir, host)
	}
	if t, ok := statPath(data, wdir, home); ok {
		t.literal = true
		return t
	}
	return resolveColonAddr(data, wdir, home)
}

func resolveColonAddr(data, wdir, home string) target {
	if strings.IndexByte(data, '\n') >= 0 {
		return target{}
	}
	for i := 1; i < len(data); i++ {
		if data[i] != ':' {
			continue
		}
		line, col, ok := parseAddr(data[i+1:], false)
		if !ok {
			continue
		}
		if t, ok := statPath(data[:i], wdir, home); ok && t.kind == kindFile {
			t.line, t.col = line, col
			return t
		}
	}
	return target{}
}

func resolveFileURI(raw, wdir, host string) target {
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "file") || u.User != nil ||
		u.Port() != "" || u.ForceQuery || u.RawQuery != "" || !strings.HasPrefix(u.Path, "/") ||
		strings.HasPrefix(u.Path, "//") || strings.Contains(u.RawPath, "%2f") ||
		strings.Contains(u.RawPath, "%2F") || strings.IndexByte(u.Path, 0) >= 0 ||
		!utf8.ValidString(u.Path) {
		return target{}
	}
	isNetN := wirepath.IsNetNPath(u.Path)
	_, peerName, _ := peerFromWdir(wdir)
	uriHost := host
	if peerName != "" && !isNetN {
		uriHost = peerName
	}
	if !wirepath.MatchFileURIHost(u.Hostname(), uriHost) {
		return target{}
	}
	if strings.IndexByte(raw, '#') >= 0 {
		line, col, ok := parseAddr(u.Fragment, true)
		if !ok {
			return target{}
		}
		if t, ok := statPath(u.Path, wdir, ""); ok && t.kind == kindFile {
			t.line, t.col = line, col
			return t
		}
		return target{}
	}
	if t, ok := statPath(u.Path, wdir, ""); ok {
		return t
	}
	return resolveColonAddr(u.Path, wdir, "")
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
// data second; file and path rules try raw data first (skipping unwrapping
// when raw names an existing literal file) and the unwrapped token second.
func Match(rules []Rule, data, wdir, home, host string) (Result, bool) {
	trimmed := data
	if data != "" && strings.IndexFunc(data, unicode.IsSpace) < 0 {
		trimmed = trimToken(data)
	}
	hasTrim := trimmed != data

	var cache [2]struct {
		done bool
		t    target
	}
	resolve := func(idx int, s string) target {
		if !cache[idx].done {
			cache[idx].t = resolveTarget(s, wdir, home, host)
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
		argv := make([]string, 0, len(r.argv))
		for _, tok := range r.argv {
			val := expandToken(tok, cand, wdir, t, sub)
			if val == "" && len(tok) == 1 && (tok[0].kind == varLine || tok[0].kind == varCol) {
				continue
			}
			argv = append(argv, val)
		}
		return Result{Line: r.Line, Argv: argv}, true
	}

	for i := range rules {
		r := &rules[i]
		if hasTrim && r.match != nil && r.req == reqNone {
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
			b.WriteString(t.line)
		case varCol:
			b.WriteString(t.col)
		case varGroup:
			b.WriteString(sub[p.group])
		}
	}
	return b.String()
}
