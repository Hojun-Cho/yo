//go:build darwin

package cpu

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/Hojun-Cho/yo/internal/fs"
	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/sys"
	"github.com/Hojun-Cho/yo/internal/wirepath"
)

const (
	maxDropFiles     = 16
	dropSnarfTimeout = time.Second
)

func wantStageDir(usePTY bool, peerName, self, term string) bool {
	return usePTY &&
		!strings.EqualFold(term, "dumb") &&
		peerName != "" &&
		!strings.EqualFold(peerName, self) &&
		!strings.EqualFold(peerName, "self")
}

// parseDropTokens parses a single-line macOS terminal drop payload into file paths.
func parseDropTokens(raw string) ([]string, bool) {
	if len(raw) == 0 || len(raw) > maxPasteInspectBytes {
		return nil, false
	}
	for i := range len(raw) {
		if (raw[i] < 0x20 && raw[i] != '\t') || raw[i] == 0x7f {
			return nil, false
		}
	}

	var tokens []string
	var cur strings.Builder
	for i := 0; i < len(raw); {
		for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t') {
			i++
		}
		if i >= len(raw) {
			break
		}
		if len(tokens) >= maxDropFiles {
			return nil, false
		}
		cur.Reset()
		for i < len(raw) && raw[i] != ' ' && raw[i] != '\t' {
			switch raw[i] {
			case '\'':
				i++
				end := strings.IndexByte(raw[i:], '\'')
				if end < 0 {
					return nil, false
				}
				cur.WriteString(raw[i : i+end])
				i += end + 1
			case '"':
				i++
				closed := false
				for i < len(raw) {
					if raw[i] == '"' {
						i++
						closed = true
						break
					}
					if raw[i] == '\\' && i+1 < len(raw) && strings.IndexByte(`"$\`+"`", raw[i+1]) >= 0 {
						i++
					}
					cur.WriteByte(raw[i])
					i++
				}
				if !closed {
					return nil, false
				}
			case '\\':
				if i+1 >= len(raw) {
					return nil, false
				}
				cur.WriteByte(raw[i+1])
				i += 2
			default:
				cur.WriteByte(raw[i])
				i++
			}
		}
		if cur.Len() == 0 {
			return nil, false
		}
		tokens = append(tokens, cur.String())
	}
	return tokens, len(tokens) > 0
}

func targetMountToNative(cleanSub, peerOS string) (string, bool) {
	sub := path.Clean(cleanSub)
	if peerOS == "windows" {
		if sub == "/" {
			return "", false
		}
		p, err := wirepath.WinWireToOS(sub)
		return p, err == nil
	}
	return sub, true
}

func cleanStageName(origBase, randHex string) string {
	var b strings.Builder
	for _, r := range origBase {
		if r < 0x20 || r == 0x7f || unicode.IsSpace(r) || strings.ContainsRune(`/\<>:"|?*'$`+"`%!", r) {
			b.WriteByte('_')
			continue
		}
		b.WriteRune(r)
	}
	s := strings.TrimRight(b.String(), ". ")
	ext := path.Ext(s)
	if len(ext) > 16 || ext == s {
		ext = ""
	}
	stem := strings.TrimRight(truncateUTF8(s[:len(s)-len(ext)], 80-len(ext)), ". ")
	base := stem + ext
	if base == "" || base == "." || base == ".." {
		base = "file"
	}
	return randHex[:min(8, len(randHex))] + "-" + base
}

func isSafeBareUnixPath(s string) bool {
	for i := range len(s) {
		b := s[i]
		ok := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') ||
			b == '/' || b == '.' || b == '_' || b == '+' || b == '-'
		if !ok {
			return false
		}
	}
	return len(s) > 0
}

func formatRemoteDropPaths(paths []string, peerOS string) (string, bool) {
	var b strings.Builder
	for i, p := range paths {
		if p == "" || wirepath.HasCtrlByte(p) {
			return "", false
		}
		if i > 0 {
			b.WriteByte(' ')
		}
		if peerOS == "windows" {
			if strings.ContainsRune(p, '"') {
				return "", false
			}
			if strings.ContainsAny(p, " \t&|<>()^;,'") {
				b.WriteByte('"')
				b.WriteString(p)
				b.WriteByte('"')
			} else {
				b.WriteString(p)
			}
			continue
		}
		if isSafeBareUnixPath(p) {
			b.WriteString(p)
		} else {
			b.WriteByte('\'')
			b.WriteString(strings.ReplaceAll(p, "'", `'\''`))
			b.WriteByte('\'')
		}
	}
	return b.String(), true
}

func clipboardMatches(ctx context.Context, lc *peer.LocalClient, rawStr string) (bool, error) {
	cctx, cancel := context.WithTimeout(ctx, dropSnarfTimeout)
	defer cancel()
	rep, err := lc.Call(cctx, peer.OpSnarf, 0, nil, nil)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if err != nil {
		return false, nil
	}
	return strings.TrimSpace(string(rep.Body)) == strings.TrimSpace(rawStr), nil
}

func stageLocalFileToPeer(ctx context.Context, lc *peer.LocalClient, peerName, peerOS, stageDir, localPath string) (string, error) {
	f, err := os.Open(localPath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	name := cleanStageName(filepath.Base(localPath), sys.RandHex())
	var dstWire, dstNative string
	if peerOS == "windows" {
		wireDir, ok := wirepath.WinOSToWire(stageDir)
		if !ok {
			return "", fmt.Errorf("invalid windows stage dir %q", stageDir)
		}
		dstWire = wireDir + "/" + name
		dstNative = strings.TrimRight(stageDir, `\/`) + `\` + name
	} else {
		dstWire = path.Join(stageDir, name)
		dstNative = dstWire
	}
	if err := fs.PushReader(ctx, lc, f, peerName, dstWire); err != nil {
		return "", err
	}
	return dstNative, nil
}

func resolveDropPaste(ctx context.Context, lc *peer.LocalClient, peerName, peerOS, self, stageDir string, raw []byte) ([]byte, bool, error) {
	rawStr := string(raw)
	trailingWS := rawStr[len(strings.TrimRight(rawStr, " \t")):]

	tokens, ok := parseDropTokens(rawStr)
	if !ok {
		return nil, false, nil
	}

	type entry struct {
		native string
		local  string
	}
	entries := make([]entry, 0, len(tokens))
	needStage := false
	for _, tok := range tokens {
		if mPeer, mSub, kind := wirepath.SplitNetNPath(tok); kind != wirepath.MountNone {
			if kind != wirepath.MountPeer {
				return nil, false, nil
			}
			if strings.EqualFold(mPeer, peerName) {
				sub := path.Clean(mSub)
				if rest, isHome := wirepath.CutNetNHome(sub); isHome {
					hSub, err := fs.PeerHome(ctx, lc, mPeer)
					if ctx.Err() != nil {
						return nil, true, ctx.Err()
					}
					if err != nil || hSub == "" {
						return nil, false, nil
					}
					sub = path.Join(hSub, rest)
				}
				native, nok := targetMountToNative(sub, peerOS)
				if !nok {
					return nil, false, nil
				}
				entries = append(entries, entry{native: native})
				continue
			}
			if self != "" && strings.EqualFold(mPeer, self) {
				p, err := wirepath.SelfNetNToOS(mSub, sys.UserHomeDir())
				if err != nil || wirepath.IsOSRootPath(p) {
					return nil, false, nil
				}
				tok = p
			} else {
				return nil, false, nil
			}
		}

		if !strings.HasPrefix(tok, "/") {
			return nil, false, nil
		}
		clean := filepath.Clean(tok)
		fi, err := os.Stat(clean)
		if err != nil || !fi.Mode().IsRegular() {
			return nil, false, nil
		}
		needStage = true
		entries = append(entries, entry{local: clean})
	}
	if needStage && stageDir == "" {
		return nil, false, nil
	}

	// Finder drops do not update the general pasteboard, whereas Cmd+V does.
	if needStage {
		same, err := clipboardMatches(ctx, lc, rawStr)
		if err != nil {
			return nil, true, err
		}
		if same {
			return nil, false, nil
		}
	}

	out := make([]string, len(entries))
	for i, ent := range entries {
		if ent.native != "" {
			out[i] = ent.native
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, true, err
		}
		remotePath, err := stageLocalFileToPeer(ctx, lc, peerName, peerOS, stageDir, ent.local)
		if err != nil {
			return nil, true, err
		}
		out[i] = remotePath
	}

	formatted, fok := formatRemoteDropPaths(out, peerOS)
	if !fok {
		if needStage {
			return nil, true, fmt.Errorf("unquotable staged path")
		}
		return nil, false, nil
	}
	return []byte(formatted + trailingWS), true, nil
}

func (c *cpuClient) newDropHandler(stageDir string, remote2004 *atomic.Bool) func(context.Context, []byte) []byte {
	return func(pctx context.Context, raw []byte) []byte {
		rewritten, matched, derr := resolveDropPaste(pctx, c.lc, c.peer, c.peerOS, c.self, stageDir, raw)
		if derr != nil {
			if pctx.Err() == nil {
				c.writeStderr(fmt.Sprintf("\r\nyo: drop: %v\r\n", derr))
			}
			return nil
		}
		body := raw
		if matched {
			body = rewritten
		}
		if !remote2004.Load() {
			return bytes.Clone(body)
		}
		out := make([]byte, 0, len(bpStartBytes)+len(body)+len(bpEndBytes))
		out = append(out, bpStartBytes...)
		out = append(out, body...)
		out = append(out, bpEndBytes...)
		return out
	}
}
