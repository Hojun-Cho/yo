//go:build darwin

package cpu

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Hojun-Cho/yo/internal/fs"
	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/peer/rpctest"
)

func TestParseDropTokens(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		raw  string
		want []string
		ok   bool
	}{
		{"bare", "/Users/u/shot.png", []string{"/Users/u/shot.png"}, true},
		{"backslash_escaped", `/Users/u/a\ b.png `, []string{"/Users/u/a b.png"}, true},
		{"single_quoted_embedded", `'/Users/u/a'\''b c.png' '/Users/u/d.png'`, []string{"/Users/u/a'b c.png", "/Users/u/d.png"}, true},
		{"double_quoted_escapes", `"/Users/u/\$100 \` + "`x`" + ` \"q\".png"`, []string{"/Users/u/$100 `x` \"q\".png"}, true},
		{"empty", "   ", nil, false},
		{"newline", "/a.png\n/b.png", nil, false},
		{"unclosed_quote", "'/a.png", nil, false},
		{"too_many", strings.Repeat("/a.png ", maxDropFiles+1), nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := parseDropTokens(tc.raw)
			if ok != tc.ok || !slices.Equal(got, tc.want) {
				t.Errorf("parseDropTokens(%q) = (%q, %v), want (%q, %v)", tc.raw, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestFormatRemoteDropPaths(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		paths  []string
		peerOS string
		want   string
		ok     bool
	}{
		{[]string{"/tmp/stage/abc/12345678-shot.png"}, "linux", "/tmp/stage/abc/12345678-shot.png", true},
		{[]string{"/home/u/a b.png", "/home/u/x'y.png"}, "linux", `'/home/u/a b.png' '/home/u/x'\''y.png'`, true},
		{[]string{"/home/u/bad\x1b.png"}, "linux", "", false},
		{[]string{`C:\Users\u\stage\12345678-shot.png`}, "windows", `C:\Users\u\stage\12345678-shot.png`, true},
		{[]string{`C:\Users\John Doe\100%PATH$.png`}, "windows", `"C:\Users\John Doe\100%PATH$.png"`, true},
		{[]string{`C:\Users\u\bad"quote.png`}, "windows", "", false},
	} {
		got, ok := formatRemoteDropPaths(tc.paths, tc.peerOS)
		if ok != tc.ok || got != tc.want {
			t.Errorf("formatRemoteDropPaths(%q, %q) = (%q, %v), want (%q, %v)", tc.paths, tc.peerOS, got, ok, tc.want, tc.ok)
		}
	}
}

func startDropTestClient(t *testing.T, onSnarf func(*peer.Responder)) *peer.LocalClient {
	t.Helper()
	remoteLN, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = remoteLN.Close() })

	var boxGate peer.StreamGate
	t.Cleanup(boxGate.Close)
	boxNode := rpctest.NewNodeWithGate(t, "box", remoteLN.Addr().String(), "mac 127.0.0.1:9419\n", nil, &boxGate)
	boxFS := fs.NewTree(boxNode, &boxGate, func(string, ...any) {})
	t.Cleanup(boxFS.Close)
	boxRT := &peer.Router{Node: boxNode}
	boxFS.RegisterHandlers(boxRT)
	srvCtx, srvCancel := context.WithCancel(context.Background())
	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		_ = peer.ServeListener(srvCtx, remoteLN, func(w *peer.Responder, r *peer.Request) {
			boxRT.Serve(peer.Peer{Name: "mac"}, w, r)
		}, 5*time.Second)
	}()
	t.Cleanup(func() {
		srvCancel()
		_ = remoteLN.Close()
		<-srvDone
	})

	var macGate peer.StreamGate
	t.Cleanup(macGate.Close)
	macNode := rpctest.NewNodeWithGate(t, "mac", "127.0.0.1:9419", "box "+remoteLN.Addr().String()+"\n", (&net.Dialer{}).DialContext, &macGate)
	macFS := fs.NewTree(macNode, &macGate, func(string, ...any) {})
	t.Cleanup(macFS.Close)
	macRT := &peer.Router{Node: macNode}
	macFS.RegisterHandlers(macRT)
	macRT.Handle(peer.OpSnarf, peer.RouteLocal, 0, func(_ peer.Peer, w *peer.Responder, _ *peer.Request) {
		onSnarf(w)
	})
	return peer.NewLocalClient(startUnixTestLocalRouter(t, macRT))
}

func TestDropStagingAndClipboard(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	homeShot := filepath.Join(home, "shot.png")
	if err := os.WriteFile(homeShot, []byte("self-home-png"), 0o600); err != nil {
		t.Fatal(err)
	}

	tmpDir := t.TempDir()
	srcFile := filepath.Join(tmpDir, "Screenshot 2026.png")
	wantData := []byte("real-png-payload")
	if err := os.WriteFile(srcFile, wantData, 0o600); err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(tmpDir, "folder")
	if err := os.Mkdir(subDir, 0o700); err != nil {
		t.Fatal(err)
	}

	stageDir := t.TempDir()
	var clipMode atomic.Int32 // 0=empty, 1=matches raw, 2=tooLarge error
	var clipVal atomic.Value
	clipVal.Store("")
	lc := startDropTestClient(t, func(w *peer.Responder) {
		switch clipMode.Load() {
		case 1:
			w.OK(0, nil, []byte(clipVal.Load().(string)))
		case 2:
			w.Error(peer.StatusTooLarge, "clipboard too large")
		default:
			w.OK(0, nil, nil)
		}
	})

	// Regular file under /tmp stages with readable name and intact bytes, preserving trailing space.
	raw := `'` + srcFile + `' `
	got, matched, err := resolveDropPaste(context.Background(), lc, "box", "linux", "mac", stageDir, []byte(raw))
	if err != nil || !matched {
		t.Fatalf("resolveDropPaste(/tmp file) = (%q, %v, %v)", got, matched, err)
	}
	if !strings.HasSuffix(string(got), " ") {
		t.Fatalf("missing preserved trailing space: %q", got)
	}
	stagedPath := strings.TrimSpace(string(got))
	if !strings.HasPrefix(stagedPath, stageDir+string(filepath.Separator)) || !strings.HasSuffix(stagedPath, "-Screenshot_2026.png") {
		t.Fatalf("stagedPath = %q, want under %q ending in -Screenshot_2026.png", stagedPath, stageDir)
	}
	if data, rerr := os.ReadFile(stagedPath); rerr != nil || string(data) != string(wantData) {
		t.Fatalf("staged content = (%q, %v), want %q", data, rerr, wantData)
	}

	// Clipboard match (Cmd+V of path) passes through without staging.
	clipVal.Store(raw + "\n")
	clipMode.Store(1)
	if got, matched, err := resolveDropPaste(context.Background(), lc, "box", "linux", "mac", stageDir, []byte(raw)); err != nil || matched || got != nil {
		t.Errorf("clipboard match = (%q, %v, %v), want passthrough", got, matched, err)
	}

	// Oversized/non-text clipboard still allows staging.
	clipMode.Store(2)
	if _, matched, err := resolveDropPaste(context.Background(), lc, "box", "linux", "mac", stageDir, []byte(raw)); err != nil || !matched {
		t.Errorf("tooLarge clipboard = (matched=%v, err=%v), want staged", matched, err)
	}

	// Long Korean names keep their extension and PowerShell metachars are sanitized.
	if got := cleanStageName(strings.Repeat("한", 27)+".png", "a1b2c3d4"); !strings.HasSuffix(got, ".png") || !strings.HasPrefix(got, "a1b2c3d4-") {
		t.Errorf("cleanStageName(long Korean) = %q, want .png suffix", got)
	}
	if got := cleanStageName("cost$usd%1`id`.png", "a1b2c3d4"); got != "a1b2c3d4-cost_usd_1_id_.png" {
		t.Errorf("cleanStageName(ps metachars) = %q", got)
	}

	// Zero-copy /n/<peer> rewrites directly even without StageDir, including peer ~ via daemon PeerHome.
	if got, matched, err := resolveDropPaste(context.Background(), lc, "win", "windows", "mac", "", []byte("'/n/win/c/Users/u/100%PATH$.png'")); err != nil || !matched || string(got) != `C:\Users\u\100%PATH$.png` {
		t.Errorf("zero-copy /n/win = (%q, %v, %v)", got, matched, err)
	}
	wantBoxHomeShot := filepath.Join(home, "shot.png")
	if got, matched, err := resolveDropPaste(context.Background(), lc, "box", "linux", "mac", "", []byte("/n/box/~/shot.png")); err != nil || !matched || string(got) != wantBoxHomeShot {
		t.Errorf("zero-copy /n/box/~/shot.png = (%q, %v, %v), want %q", got, matched, err, wantBoxHomeShot)
	}
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, matched, err := resolveDropPaste(cancelCtx, lc, "box", "linux", "mac", "", []byte("/n/box/~/shot.png")); !matched || !errors.Is(err, context.Canceled) {
		t.Errorf("canceled /n/box/~/shot.png = (matched=%v, err=%v), want context.Canceled", matched, err)
	}

	// Self-home mount path stages locally through SelfNetNToOS.
	clipMode.Store(0)
	gotSelf, matchedSelf, errSelf := resolveDropPaste(context.Background(), lc, "box", "linux", "mac", stageDir, []byte("/n/mac/~/shot.png"))
	if errSelf != nil || !matchedSelf || !strings.HasPrefix(string(gotSelf), stageDir+"/") {
		t.Fatalf("resolveDropPaste(/n/mac/~/shot.png) = (%q, %v, %v), want staged path under %s", gotSelf, matchedSelf, errSelf, stageDir)
	}
	if data, rerr := os.ReadFile(strings.TrimSpace(string(gotSelf))); rerr != nil || string(data) != "self-home-png" {
		t.Errorf("staged self-home file = (%q, %v), want %q", data, rerr, "self-home-png")
	}

	// Directories, missing paths, and unresolved peer ~ pass through untouched.
	for _, skip := range []string{subDir, filepath.Join(tmpDir, "missing.png"), "plain text"} {
		if got, matched, err := resolveDropPaste(context.Background(), lc, "box", "linux", "mac", stageDir, []byte(skip)); err != nil || matched || got != nil {
			t.Errorf("resolveDropPaste(%q) = (%q, %v, %v), want passthrough", skip, got, matched, err)
		}
	}
	if got, matched, err := resolveDropPaste(context.Background(), lc, "nonexistent-peer-test", "linux", "mac", stageDir, []byte("/n/nonexistent-peer-test/~/shot.png")); err != nil || matched || got != nil {
		t.Errorf("resolveDropPaste(unresolved peer ~) = (%q, %v, %v), want passthrough", got, matched, err)
	}
}
