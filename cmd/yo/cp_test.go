package main

import (
	"strings"
	"testing"
)

func TestCPArgs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		args      []string
		caller    string
		cwd       string
		wantDir   cpDirection
		wantLocal string
		wantSrcP  string
		wantSrcRP string
		wantDstP  string
		wantDstRP string
		wantDstL  string
		wantInto  bool
	}{
		{name: "push_colon", args: []string{"./a:b.txt", "box:/home/"}, wantDir: cpPush, wantLocal: "./a:b.txt", wantDstP: "box", wantDstRP: "/home", wantInto: true},
		{name: "push_rel", args: []string{"report.pdf", "box:docs/final.pdf"}, wantDir: cpPush, wantLocal: "report.pdf", wantDstP: "box", wantDstRP: "docs/final.pdf"},
		{name: "push_tilde", args: []string{"report.pdf", "desktop:~/"}, wantDir: cpPush, wantLocal: "report.pdf", wantDstP: "desktop", wantDstRP: "~", wantInto: true},
		{name: "push_caller", args: []string{"report.pdf", ":"}, caller: "macbook", wantDir: cpPush, wantLocal: "report.pdf", wantDstP: "macbook", wantDstRP: "", wantInto: true},
		{name: "pull_abs", args: []string{"box:/home/docs/paper.pdf", "."}, wantDir: cpPull, wantSrcP: "box", wantSrcRP: "/home/docs/paper.pdf", wantDstL: "."},
		{name: "pull_win", args: []string{`desktop:C:\logs\app.log`, "."}, wantDir: cpPull, wantSrcP: "desktop", wantSrcRP: "/c/logs/app.log", wantDstL: "."},
		{name: "push_mount_rel_dot", args: []string{"/tmp/local.bin", "."}, cwd: "/System/Volumes/Data/n/box/work", wantDir: cpPush, wantLocal: "/tmp/local.bin", wantDstP: "box", wantDstRP: "/work", wantInto: true},
		{name: "pull_mount_rel_dotdot_in_peer", args: []string{"../sibling.txt", "/tmp/out.txt"}, cwd: "/n/box/work", wantDir: cpPull, wantSrcP: "box", wantSrcRP: "/sibling.txt", wantDstL: "/tmp/out.txt"},
		{name: "stdin_in_mount_cwd", args: []string{"-", "notes.txt"}, cwd: "/n/box/work", wantDir: cpPushStdin, wantDstP: "box", wantDstRP: "/work/notes.txt"},
		{name: "stdin_push", args: []string{"-", "box:notes.txt"}, wantDir: cpPushStdin, wantDstP: "box", wantDstRP: "notes.txt"},
		{name: "stdout_pull", args: []string{"box:notes.txt", "-"}, wantDir: cpPullStdout, wantSrcP: "box", wantSrcRP: "notes.txt"},
		{name: "caller_pull", args: []string{":/home/docs/spec.md", "."}, caller: "macbook", wantDir: cpPull, wantSrcP: "macbook", wantSrcRP: "/home/docs/spec.md", wantDstL: "."},
		{name: "dot_colon_pull", args: []string{".:/tmp/a.txt", "/tmp/out.txt"}, cwd: "/n/box/work", wantDir: cpPull, wantSrcP: "box", wantSrcRP: "/tmp/a.txt", wantDstL: "/tmp/out.txt"},
		{name: "pull_mount_tilde", args: []string{"/n/box/~/a.txt", "."}, wantDir: cpPull, wantSrcP: "box", wantSrcRP: "~/a.txt", wantDstL: "."},
		{name: "push_mount_tilde_dir", args: []string{"a.txt", "/n/box/~"}, wantDir: cpPush, wantLocal: "a.txt", wantDstP: "box", wantDstRP: "~", wantInto: true},
	} {
		got, err := parseCPArgs(tc.args, func() string { return tc.caller }, func() string { return tc.cwd })
		if err != nil || got.dir != tc.wantDir || got.localSrc != tc.wantLocal ||
			got.srcPeer != tc.wantSrcP || got.srcPath != tc.wantSrcRP ||
			got.dstPeer != tc.wantDstP || got.dstPath != tc.wantDstRP ||
			got.dstLocal != tc.wantDstL || got.intoDir != tc.wantInto {
			t.Errorf("%s: parseCPArgs(%v, cwd=%q) = (%+v, err=%v)", tc.name, tc.args, tc.cwd, got, err)
		}
	}

	for _, bad := range [][]string{
		{"local1", "local2"},
		{"box:a.txt", "rig:b.txt"},
		{"/n/box/a.txt", "/n/rig/b.txt"},
		{"box:", "dst"},
		{"box:../secret", "dst"},
		{"-r", "./src", "box:"},
		{"/n/", "."},
		{"/n/box/../other/a.txt", "."},
		{"/n/box/~/../etc/passwd", "."},
		{`win:C:\..\etc`, "."},
		{"a.pdf", "b.pdf", "box:"},
		{"-", "box:dir/"},
		{"report.pdf", ":"},
	} {
		_, err := parseCPArgs(bad, nil, nil)
		assertUsageExit(t, err, "parseCPArgs("+strings.Join(bad, " ")+")")
	}
	got, err := parseCPArgsForOS([]string{`C:\local.txt`, "box:dst.txt"}, nil, nil, "windows")
	if err != nil || got.dir != cpPush || got.localSrc != `C:\local.txt` || got.dstPeer != "box" || got.dstPath != "dst.txt" {
		t.Errorf("windows drive local push = (%+v, %v)", got, err)
	}
	_, err = parseCPArgs([]string{".", "/tmp/out"}, nil, func() string { return "/n/box/work" })
	assertUsageExit(t, err, "parseCPArgs(. /tmp/out in /n/box/work)")
	for _, tc := range []struct {
		cwd  string
		args []string
	}{
		{"/n/box/proj", []string{"../../other/secret", "."}},
		{"/n/box/~/proj", []string{"../../other/secret", "."}},
		{"/n/box", []string{"..", "/tmp/out"}},
		{"/", []string{"n/box/../other/secret", "rig:dst"}},
		{"/System/Volumes/Data", []string{"n/box/../other/secret", "rig:dst"}},
	} {
		_, err := parseCPArgs(tc.args, nil, func() string { return tc.cwd })
		assertUsageExit(t, err, "parseCPArgs("+strings.Join(tc.args, " ")+", cwd="+tc.cwd+")")
	}
	noCwd := func() string { t.Fatal("cwd resolved unexpectedly"); return "" }
	if _, err := parseCPArgs([]string{"/tmp/local.txt", "box:dst.txt"}, nil, noCwd); err != nil {
		t.Errorf("parseCPArgs with fatal cwd: %v", err)
	}
}
