package cpu

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/Hojun-Cho/yo/internal/peer/rpctest"
)

func TestResolveCwd(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix paths")
	}
	workDir := t.TempDir()
	realWorkDir, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		realWorkDir = workDir
	}
	node := rpctest.NewNode(t, "box", "100.64.0.2:9419", "mac 100.64.0.1:9419\nwin 100.64.0.3:9419\nother 100.64.0.4:9419\nphone 100.64.0.5:0\n", nil)
	nm := node.Net()

	mountRoot := t.TempDir()
	macProj := filepath.Join(mountRoot, "mac", "Users", "me", "proj")
	winProj := filepath.Join(mountRoot, "win", "c", "Users", "me", "proj")
	otherRoot := filepath.Join(mountRoot, "other")
	otherProj := filepath.Join(otherRoot, "okdir")
	phoneProj := filepath.Join(mountRoot, "phone", "proj")
	for _, d := range []string{macProj, winProj, otherProj, phoneProj} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	inPeerLink := filepath.Join(mountRoot, "mac", "cur")
	if err := os.Symlink(filepath.Join("Users", "me", "proj"), inPeerLink); err != nil {
		t.Fatal(err)
	}
	escapeLink := filepath.Join(mountRoot, "mac", "escape")
	if err := os.Symlink(workDir, escapeLink); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		raw        string
		callerPeer string
		callerSelf bool
		mountRoot  string
		want       string
		wantErr    bool
	}{
		{"/n/box" + workDir, "mac", false, "", realWorkDir, false},
		{"/System/Volumes/Data/n/box" + workDir, "mac", false, "", realWorkDir, false},
		{"/n/other/okdir", "mac", false, "", "", false},
		{"/n/other/okdir", "mac", false, mountRoot, otherProj, false},
		{"/n/other", "mac", false, mountRoot, otherRoot, false},
		{"/n/phone/proj", "mac", false, mountRoot, "", false},
		{"/n/unknown/okdir", "mac", false, mountRoot, "", false},
		{"//n/other/okdir", "mac", false, "", "", false},
		{"/n/other/n/logs", "mac", false, "", "", false},
		{"/n/box" + filepath.Join(workDir, "no-such-dir"), "mac", false, "", "", true},
		{"/n/ box /tmp", "mac", false, "", "", true},
		{"/n", "box", true, "", "", false},
		{"/n/other/missing-local-dir", "box", true, "", "", true},
		{workDir, "box", true, "", workDir, false},
		{"/nonexistent/remote-host/dir", "mac", false, mountRoot, "", false},
		{"/Users/me/proj", "mac", false, mountRoot, macProj, false},
		{"/cur", "mac", false, mountRoot, inPeerLink, false},
		{"/escape", "mac", false, mountRoot, "", false},
		{"/proj", "phone", false, mountRoot, "", false},
		{"/Users/me/proj", "mac", false, "", "", false},
		{`C:\Users\me\proj`, "win", false, mountRoot, winProj, false},
		{"/Users/me/proj", "bad/peer", false, mountRoot, "", false},
	} {
		got, err := resolveCwd(tc.raw, nm, tc.callerPeer, tc.callerSelf, tc.mountRoot, false)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("resolveCwd(%q, caller=%q, self=%v, mount=%q, false) = (%q, %v), want (%q, err=%v)", tc.raw, tc.callerPeer, tc.callerSelf, tc.mountRoot, got, err, tc.want, tc.wantErr)
		}
	}

	devLink := filepath.Join(workDir, "devlink")
	if err := os.Symlink("/dev", devLink); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveCwd("/n/box"+devLink, nm, "mac", false, mountRoot, false); err == nil {
		t.Error("resolveCwd(symlink->/dev) succeeded, want error")
	}

	// RequireCwd fails closed on empty, unmounted, :0 peer, unexported, or escaping dirs.
	for _, tc := range []struct {
		name       string
		raw        string
		callerPeer string
		callerSelf bool
		mountRoot  string
		want       string
		wantErr    bool
	}{
		{"ok_self_export", "/n/box" + workDir, "mac", false, "", realWorkDir, false},
		{"ok_mounted_peer", "/Users/me/proj", "mac", false, mountRoot, macProj, false},
		{"ok_other_peer", "/n/other/okdir", "mac", false, mountRoot, otherProj, false},
		{"ok_self_local", workDir, "box", true, "", workDir, false},
		{"fail_empty", "", "mac", false, mountRoot, "", true},
		{"fail_unmounted_caller", "/Users/me/proj", "mac", false, "", "", true},
		{"fail_unmounted_other", "/n/other/okdir", "mac", false, "", "", true},
		{"fail_outbound_only_peer", "/proj", "phone", false, mountRoot, "", true},
		{"fail_outbound_only_other", "/n/phone/proj", "mac", false, mountRoot, "", true},
		{"fail_unexported_proc", "/n/box/proc", "mac", false, mountRoot, "", true},
		{"fail_unexported_dev_symlink", "/n/box" + devLink, "mac", false, mountRoot, "", true},
		{"fail_symlink_escape", "/escape", "mac", false, mountRoot, "", true},
		{"fail_mount_root_only", "/n", "box", true, mountRoot, "", true},
		{"fail_relative_self", "rel/dir", "box", true, mountRoot, "", true},
		{"fail_relative_remote", "rel/dir", "mac", false, mountRoot, "", true},
		{"fail_missing_dir", "/Users/me/missing", "mac", false, mountRoot, "", true},
	} {
		got, err := resolveCwd(tc.raw, nm, tc.callerPeer, tc.callerSelf, tc.mountRoot, true)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("requireCwd %s: resolveCwd(%q) = (%q, %v), want (%q, err=%v)", tc.name, tc.raw, got, err, tc.want, tc.wantErr)
		}
	}

	// Server.resolveTargetDir honors RequireCwd even for interactive shells (empty Cmd).
	srv := NewServer(Config{Node: node})
	if _, err := srv.resolveTargetDir(cpuCaller{direct: "mac"}, cpuHandshake{Cwd: "/Users/me/proj", RequireCwd: true}); err == nil {
		t.Error("resolveTargetDir(RequireCwd=true, empty Cmd, unmounted) succeeded, want error")
	}
	if dir, err := srv.resolveTargetDir(cpuCaller{direct: "mac"}, cpuHandshake{Cwd: "/Users/me/proj", RequireCwd: false}); err != nil || dir != "" {
		t.Errorf("resolveTargetDir(RequireCwd=false, empty Cmd, unmounted) = (%q, %v), want (\"\", nil)", dir, err)
	}
}
