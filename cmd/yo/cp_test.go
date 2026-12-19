package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Hojun-Cho/yo/internal/fs"
	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/peer/rpctest"
	"github.com/Hojun-Cho/yo/internal/wirepath"
)

func TestCPArgs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		args      []string
		caller    string
		cwd       string
		wantDir   cpDirection
		wantSrcs  []cpRemoteSrc
		wantLocal []string
		wantDstP  string
		wantDstRP string
		wantDstL  string
		wantRec   bool
		wantUpd   bool
		wantInto  bool
	}{
		{name: "push_colon", args: []string{"./a:b.txt", "box:/home/"}, wantDir: cpPush, wantLocal: []string{"./a:b.txt"}, wantDstP: "box", wantDstRP: "/home", wantInto: true},
		{name: "push_rel", args: []string{"report.pdf", "box:docs/final.pdf"}, wantDir: cpPush, wantLocal: []string{"report.pdf"}, wantDstP: "box", wantDstRP: "docs/final.pdf"},
		{name: "push_root", args: []string{"report.pdf", "box:/"}, wantDir: cpPush, wantLocal: []string{"report.pdf"}, wantDstP: "box", wantDstRP: "/", wantInto: true},
		{name: "push_tilde", args: []string{"report.pdf", "desktop:~/"}, wantDir: cpPush, wantLocal: []string{"report.pdf"}, wantDstP: "desktop", wantDstRP: "~", wantInto: true},
		{name: "pull_abs", args: []string{"box:/home/docs/paper.pdf", "."}, wantDir: cpPull, wantSrcs: []cpRemoteSrc{{peer: "box", path: "/home/docs/paper.pdf"}}, wantDstL: "."},
		{name: "pull_win", args: []string{`desktop:C:\logs\app.log`, "."}, wantDir: cpPull, wantSrcs: []cpRemoteSrc{{peer: "desktop", path: "/c/logs/app.log"}}, wantDstL: "."},
		{name: "pull_win_n_drive", args: []string{`desktop:N:\logs\app.log`, "."}, wantDir: cpPull, wantSrcs: []cpRemoteSrc{{peer: "desktop", path: "/n/logs/app.log"}}, wantDstL: "."},
		{name: "p2p", args: []string{"box:a.bin", "thinkpad:dir/"}, wantDir: cpPeerToPeer, wantSrcs: []cpRemoteSrc{{peer: "box", path: "a.bin"}}, wantDstP: "thinkpad", wantDstRP: "dir", wantInto: true},
		{name: "p2p_mount", args: []string{"/n/box/work/a.bin", "/n/thinkpad/work/b.bin"}, wantDir: cpPeerToPeer, wantSrcs: []cpRemoteSrc{{peer: "box", path: "/work/a.bin"}}, wantDstP: "thinkpad", wantDstRP: "/work/b.bin"},
		{name: "p2p_mount_rel_cwd", args: []string{"a.bin", "thinkpad:dir/"}, cwd: "/n/box/work", wantDir: cpPeerToPeer, wantSrcs: []cpRemoteSrc{{peer: "box", path: "/work/a.bin"}}, wantDstP: "thinkpad", wantDstRP: "dir", wantInto: true},
		{name: "push_mount_rel_dot", args: []string{"/tmp/local.bin", "."}, cwd: "/System/Volumes/Data/n/box/work", wantDir: cpPush, wantLocal: []string{"/tmp/local.bin"}, wantDstP: "box", wantDstRP: "/work", wantInto: true},
		{name: "push_mount_rel_sub", args: []string{"/tmp/a.bin", "/tmp/b.bin", "sub/"}, cwd: "/n/box/work", wantDir: cpPush, wantLocal: []string{"/tmp/a.bin", "/tmp/b.bin"}, wantDstP: "box", wantDstRP: "/work/sub", wantInto: true},
		{name: "pull_mount_rel_cwd", args: []string{"a.bin", "/tmp/out.bin"}, cwd: "/n/box/work", wantDir: cpPull, wantSrcs: []cpRemoteSrc{{peer: "box", path: "/work/a.bin"}}, wantDstL: "/tmp/out.bin"},
		{name: "pull_mount_rel_dotdot_in_peer", args: []string{"../sibling.txt", "/tmp/out.txt"}, cwd: "/n/box/work", wantDir: cpPull, wantSrcs: []cpRemoteSrc{{peer: "box", path: "/sibling.txt"}}, wantDstL: "/tmp/out.txt"},
		{name: "stdin_in_mount_cwd", args: []string{"-", "notes.txt"}, cwd: "/n/box/work", wantDir: cpPushStdin, wantLocal: []string{"-"}, wantDstP: "box", wantDstRP: "/work/notes.txt"},
		{name: "mount_pull_firmlink", args: []string{"/System/Volumes/Data/n/thinkpad/var/log/app.log", "./app.log"}, wantDir: cpPull, wantSrcs: []cpRemoteSrc{{peer: "thinkpad", path: "/var/log/app.log"}}, wantDstL: "./app.log"},
		{name: "mount_push_colon_name", args: []string{"report.pdf", "/n/box/Downloads/"}, wantDir: cpPush, wantLocal: []string{"report.pdf"}, wantDstP: "box", wantDstRP: "/Downloads", wantInto: true},
		{name: "rec_pull", args: []string{"-r", "box:/home/dir/", "./out"}, wantDir: cpPull, wantSrcs: []cpRemoteSrc{{peer: "box", path: "/home/dir"}}, wantDstL: "./out", wantRec: true},
		{name: "rec_upd_push", args: []string{"-r", "-u", "./src", "box:"}, wantDir: cpPush, wantLocal: []string{"./src"}, wantDstP: "box", wantRec: true, wantUpd: true, wantInto: true},
		{name: "post_pos_flag_not_parsed", args: []string{"./src", "-ru", "box:"}, wantDir: cpPush, wantLocal: []string{"./src", "-ru"}, wantDstP: "box", wantInto: true},
		{name: "multi_push", args: []string{"-r", "a.pdf", "b.pdf", "box:dir/"}, wantDir: cpPush, wantLocal: []string{"a.pdf", "b.pdf"}, wantDstP: "box", wantDstRP: "dir", wantRec: true, wantInto: true},
		{name: "stdin_push", args: []string{"-", "box:notes.txt"}, wantDir: cpPushStdin, wantLocal: []string{"-"}, wantDstP: "box", wantDstRP: "notes.txt"},
		{name: "stdout_pull", args: []string{"box:notes.txt", "-"}, wantDir: cpPullStdout, wantSrcs: []cpRemoteSrc{{peer: "box", path: "notes.txt"}}, wantDstL: "-"},
		{name: "dotdot_in_remote_subpath", args: []string{"a.txt", "box:/tmp/a/../b.txt"}, wantDir: cpPush, wantLocal: []string{"a.txt"}, wantDstP: "box", wantDstRP: "/tmp/b.txt"},
		{name: "caller_push", args: []string{"report.pdf", ":"}, caller: "macbook", wantDir: cpPush, wantLocal: []string{"report.pdf"}, wantDstP: "macbook", wantInto: true},
		{name: "caller_pull", args: []string{":/home/docs/spec.md", "."}, caller: "macbook", wantDir: cpPull, wantSrcs: []cpRemoteSrc{{peer: "macbook", path: "/home/docs/spec.md"}}, wantDstL: "."},
		{name: "dot_colon_pull", args: []string{".:/tmp/a.txt", "/tmp/out.txt"}, cwd: "/n/box/work", wantDir: cpPull, wantSrcs: []cpRemoteSrc{{peer: "box", path: "/tmp/a.txt"}}, wantDstL: "/tmp/out.txt"},
		{name: "multi_pull", args: []string{"box:a.txt", "desktop:b.txt", "."}, wantDir: cpPull, wantSrcs: []cpRemoteSrc{{peer: "box", path: "a.txt"}, {peer: "desktop", path: "b.txt"}}, wantDstL: "."},
		{name: "multi_p2p", args: []string{"box:a.txt", "box:b.txt", "rig:dir/"}, wantDir: cpPeerToPeer, wantSrcs: []cpRemoteSrc{{peer: "box", path: "a.txt"}, {peer: "box", path: "b.txt"}}, wantDstP: "rig", wantDstRP: "dir", wantInto: true},
		{name: "mount_push_dotdot_dir", args: []string{"a.txt", "b.txt", "/n/box/dir/sub/.."}, wantDir: cpPush, wantLocal: []string{"a.txt", "b.txt"}, wantDstP: "box", wantDstRP: "/dir", wantInto: true},
		{name: "mount_push_root_cwd_dotdot_dir", args: []string{"a.txt", "b.txt", "n/box/dir/sub/.."}, cwd: "/", wantDir: cpPush, wantLocal: []string{"a.txt", "b.txt"}, wantDstP: "box", wantDstRP: "/dir", wantInto: true},
	} {
		got, err := parseCPArgs(tc.args, func() string { return tc.caller }, func() string { return tc.cwd })
		if err != nil || got.dir != tc.wantDir || !slices.Equal(got.remoteSrcs, tc.wantSrcs) ||
			!slices.Equal(got.localPaths, tc.wantLocal) || got.dstPeer != tc.wantDstP ||
			got.dstPath != tc.wantDstRP || got.dstLocal != tc.wantDstL ||
			got.recursive != tc.wantRec || got.update != tc.wantUpd || got.intoDir != tc.wantInto {
			t.Errorf("%s: parseCPArgs(%v, cwd=%q) = (%+v, err=%v)", tc.name, tc.args, tc.cwd, got, err)
		}
	}

	for _, bad := range [][]string{
		{"local1", "local2"},
		{"box:", "dst"},
		{"box:/", "dst"},
		{"box:/home/", "dst"},
		{"box:../secret", "dst"},
		{"box:/", "thinkpad:dst"},
		{"-R", "./src", "box:"},
		{"-u", "-", "box:notes.txt"},
		{"-bad-flag", "a", "box:"},
		{"/n/", "."},
		{"/System/Volumes/Data/n/", "."},
		{"/n//foo", "."},
		{"/n/box/..", "."},
		{"/n/box/../other/a.txt", "."},
		{`win:C:\..\etc`, "."},
		{"/n/ box /file", "."},
		{"a.pdf", "b.pdf", "box:file.txt"},
		{"-", "a.pdf", "box:"},
		{"box:a", "box:b", "-"},
		{"box:a", "box:b", "rig:file.txt"},
		{"a.pdf", "box:b", "."},
		{"-", "box:"},
		{"-", "box:dir/"},
		{"-r", "-", "box:notes.txt"},
		{"-r", "box:dir", "-"},
		{"-u", "box:a.txt", "-"},
		{"", "box:"},
		{"report.pdf", ":"},
	} {
		_, err := parseCPArgs(bad, nil, nil)
		assertUsageExit(t, err, "parseCPArgs("+strings.Join(bad, " ")+")")
	}
	got, err := parseCPArgsForOS([]string{`C:\local.txt`, "box:dst.txt"}, nil, nil, "windows")
	if err != nil || got.dir != cpPush || !slices.Equal(got.localPaths, []string{`C:\local.txt`}) || got.dstPeer != "box" || got.dstPath != "dst.txt" {
		t.Errorf("windows drive local push = (%+v, %v)", got, err)
	}
	_, err = parseCPArgs([]string{".", "/tmp/out"}, nil, func() string { return "/n/box/work" })
	assertUsageExit(t, err, "parseCPArgs(. /tmp/out in /n/box/work without -r)")
	for _, tc := range []struct {
		cwd  string
		args []string
	}{
		{"/n/box/proj", []string{"../../other/secret", "."}},
		{"/n/box/proj", []string{"../../../etc/passwd", "."}},
		{"/n/box/proj", []string{"a.txt", "../../other/dst"}},
		{"/n/box", []string{"..", "/tmp/out"}},
		{"/n", []string{"..", "/tmp/out"}},
		{"/System/Volumes/Data/n/box/proj", []string{"../../other/secret", "."}},
		{"/", []string{"n/box/../other/secret", "rig:dst"}},
		{"/", []string{"./n/box/../other/secret", "rig:dst"}},
		{"/", []string{"n/box/../../../etc/passwd", "rig:dst"}},
		{"/", []string{"n/", "rig:dst"}},
		{"/System/Volumes/Data", []string{"n/box/../other/secret", "rig:dst"}},
	} {
		_, err := parseCPArgs(tc.args, nil, func() string { return tc.cwd })
		assertUsageExit(t, err, "parseCPArgs("+strings.Join(tc.args, " ")+", cwd="+tc.cwd+")")
	}
	noCwd := func() string { t.Fatal("cwd resolved unexpectedly"); return "" }
	if _, err := parseCPArgs([]string{"-h"}, func() string { t.Fatal("caller resolved on -h"); return "" }, noCwd); err == nil {
		t.Error("parseCPArgs(-h) returned nil")
	}
	for _, args := range [][]string{
		{"box:a.txt", "rig:b.txt"},
		{"/n/box/a.txt", "/n/rig/b.txt"},
		{"/tmp/local.txt", "box:dst.txt"},
	} {
		if _, err := parseCPArgs(args, nil, noCwd); err != nil {
			t.Errorf("parseCPArgs(%v) with fatal cwd: %v", args, err)
		}
	}
}

func TestCPMultiPull(t *testing.T) {
	t.Parallel()
	srcDir := t.TempDir()
	for _, name := range []string{"alpha.txt", "beta.txt"} {
		if err := os.WriteFile(filepath.Join(srcDir, name), []byte("data-"+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	alphaWire, ok := wirepath.OSPathToWire(filepath.Join(srcDir, "alpha.txt"))
	if !ok {
		t.Fatalf("OSPathToWire(%q) failed", srcDir)
	}
	betaWire, ok := wirepath.OSPathToWire(filepath.Join(srcDir, "beta.txt"))
	if !ok {
		t.Fatalf("OSPathToWire(%q) failed", srcDir)
	}

	node := rpctest.NewNode(t, "mac", "100.64.0.1:9419", "", nil)
	var gate peer.StreamGate
	ft := fs.NewTree(node, &gate, t.Logf)
	t.Cleanup(func() {
		gate.Close()
		ft.Close()
	})
	rt := &peer.Router{}
	ft.RegisterHandlers(rt)
	lc := newPipeLocalClient(t, rpctest.LocalHandler(rt))

	dstDir := t.TempDir()
	sp, err := parseCPArgs([]string{"self:" + alphaWire, "self:" + betaWire, dstDir}, nil, nil)
	if err != nil {
		t.Fatalf("parseCPArgs: %v", err)
	}
	var stdout, stderr bytes.Buffer
	if err := runCPWithClient(context.Background(), lc, sp, nil, &stdout, &stderr); err != nil {
		t.Fatalf("runCPWithClient(multi pull): %v", err)
	}
	for _, name := range []string{"alpha.txt", "beta.txt"} {
		if b, err := os.ReadFile(filepath.Join(dstDir, name)); err != nil || string(b) != "data-"+name {
			t.Errorf("multi pull %s = (%q, %v)", name, b, err)
		}
	}
}

func FuzzCleanRemotePath(f *testing.F) {
	for _, seed := range []string{"", ".", "/", "~", "~/a/b", `~\`, `~\a\b`, "/a//b/.", "./~", "./~/x", "a/../b", "a\x00b"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		clean, _, err := cleanRemotePath(raw)
		if err != nil {
			return
		}
		rawIsHome := raw == "~" || strings.HasPrefix(raw, "~/") || strings.HasPrefix(raw, `~\`)
		cleanIsHome := clean == "~" || strings.HasPrefix(clean, "~/")
		if cleanIsHome != rawIsHome {
			t.Fatalf("cleanRemotePath(%q) = %q home mismatch (cleanIsHome=%v, rawIsHome=%v)", raw, clean, cleanIsHome, rawIsHome)
		}
		if strings.ContainsRune(clean, 0) || strings.Contains(clean, "//") {
			t.Fatalf("cleanRemotePath(%q) = %q has NUL or //", raw, clean)
		}
		check := clean
		if check == "./~" || strings.HasPrefix(check, "./~/") {
			check = strings.TrimPrefix(check, "./")
		}
		for seg := range strings.SplitSeq(check, "/") {
			if seg == "." || seg == ".." {
				t.Fatalf("cleanRemotePath(%q) = %q has dot segment %q", raw, clean, seg)
			}
		}
		clean2, _, err2 := cleanRemotePath(clean)
		if err2 != nil || clean2 != clean {
			t.Fatalf("cleanRemotePath(%q) not idempotent: (%q, %v)", clean, clean2, err2)
		}
	})
}

func FuzzParseCPSpec(f *testing.F) {
	f.Add("report.pdf", "box:", false, false, "")
	f.Add("box:/home/a.bin", ".", false, false, "")
	f.Add("box:dir/", "rig:~/out/", true, false, "")
	f.Add("/n/box/a.bin", "/System/Volumes/Data/n/rig/b.bin", false, false, "")
	f.Add(":/docs/spec.md", ".", false, false, "macbook")
	f.Add(`desktop:C:\logs\app.log`, ".", false, false, "")
	f.Add("-", "box:notes.txt", false, false, "")
	f.Add("-", "box:notes.txt", false, true, "")
	f.Add("box:notes.txt", "-", false, false, "")
	f.Add("box:notes.txt", "-", false, true, "")
	f.Add("local1", "local2", false, false, "")
	f.Fuzz(func(t *testing.T, srcArg, dstArg string, recursive, useDash bool, callerPeer string) {
		var args []string
		if recursive {
			args = append(args, "-r")
		}
		if useDash {
			args = append(args, "--")
		}
		args = append(args, srcArg, dstArg)
		spec, err := parseCPArgs(args, func() string { return callerPeer }, nil)
		if err != nil {
			return
		}
		switch spec.dir {
		case cpPush, cpPushStdin, cpPull, cpPullStdout, cpPeerToPeer:
		default:
			t.Fatalf("invalid dir %v", spec.dir)
		}
		if useDash && (spec.dir == cpPushStdin || spec.dir == cpPullStdout) {
			t.Fatalf("dash-dash should treat '-' literally, got dir %v", spec.dir)
		}
		if spec.dir == cpPush || spec.dir == cpPushStdin || spec.dir == cpPeerToPeer {
			if spec.dstPeer == "" || strings.Contains(spec.dstPeer, "/") || spec.dstPeer == "." || spec.dstPeer == ".." {
				t.Fatalf("invalid dstPeer %q", spec.dstPeer)
			}
			if strings.ContainsRune(spec.dstPath, 0) || slices.Contains(strings.Split(spec.dstPath, "/"), "..") {
				t.Fatalf("invalid dstPath %q", spec.dstPath)
			}
		}
		if spec.dir == cpPull || spec.dir == cpPullStdout || spec.dir == cpPeerToPeer {
			if len(spec.remoteSrcs) == 0 {
				t.Fatalf("empty remoteSrcs for dir %v", spec.dir)
			}
			for _, rs := range spec.remoteSrcs {
				if rs.peer == "" || strings.Contains(rs.peer, "/") || rs.peer == "." || rs.peer == ".." {
					t.Fatalf("invalid src peer %q", rs.peer)
				}
				if strings.ContainsRune(rs.path, 0) || slices.Contains(strings.Split(rs.path, "/"), "..") {
					t.Fatalf("invalid src path %q", rs.path)
				}
				if !recursive && (rs.path == "" || rs.path == "/" || rs.path == "~") {
					t.Fatalf("non-recursive remote src empty path %q", rs.path)
				}
			}
		}
		if spec.dir == cpPull && spec.dstLocal == "" {
			t.Fatalf("pull empty dstLocal")
		}
	})
}
