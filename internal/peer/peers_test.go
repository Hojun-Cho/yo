package peer

import (
	"errors"
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/Hojun-Cho/yo/internal/wirepath"
)

func formatPeersFile(peers []Peer) []byte {
	var b strings.Builder
	for _, p := range peers {
		b.WriteString(formatPeerLine(p))
		b.WriteByte('\n')
	}
	return []byte(b.String())
}

func TestParsePeerAddr(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		in       string
		wantPort uint16
		wantAddr string
		ok       bool
	}{
		{"10.0.0.2", 9419, "10.0.0.2:9419", true},
		{"10.0.0.2:9420", 9420, "10.0.0.2:9420", true},
		{"[::1]:9419", 9419, "[::1]:9419", true},
		{"0.0.0.0:9419", 0, "", false},
		{"224.0.0.1:9419", 0, "", false},
		{"10.0.0.2:99999", 0, "", false},
		{"", 0, "", false},
	} {
		_, port, norm, err := parsePeerAddr(tc.in)
		if (err == nil) != tc.ok || (tc.ok && (port != tc.wantPort || norm != tc.wantAddr)) {
			t.Errorf("parsePeerAddr(%q) = (port=%d, addr=%q, err=%v), want (port=%d, addr=%q, ok=%v)",
				tc.in, port, norm, err, tc.wantPort, tc.wantAddr, tc.ok)
		}
	}
}

func TestNormalizeListenAddr(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		in   string
		want string
		ok   bool
	}{
		{":9419", ":9419", true},
		{"100.64.0.1", "100.64.0.1:9419", true},
		{"100.64.0.1:9420", "100.64.0.1:9420", true},
		{":0", "", false},
		{"224.0.0.1:9419", "", false},
	} {
		got, err := NormalizeListenAddr(tc.in)
		if (err == nil) != tc.ok || (tc.ok && got != tc.want) {
			t.Errorf("NormalizeListenAddr(%q) = (%q, %v), want (%q, ok=%v)", tc.in, got, err, tc.want, tc.ok)
		}
	}
}

func TestPeersFileRoundTripAndAddRemove(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	entries, err := parsePeersFile([]byte("# header\nbox 10.0.0.2\ndesktop 10.0.0.3:9420 # note\n"))
	if err != nil || len(entries) != 2 {
		t.Fatalf("parsePeersFile = (%+v, %v)", entries, err)
	}
	if err := os.WriteFile(PeersPath(dir), formatPeersFile(entries), 0o600); err != nil {
		t.Fatalf("write peers: %v", err)
	}
	loaded, err := LoadPeersFile(dir)
	if err != nil || len(loaded) != 2 || loaded[0].Name != "box" || loaded[1].Addr != "10.0.0.3:9420" {
		t.Errorf("LoadPeersFile = (%+v, %v)", loaded, err)
	}

	if _, err := parsePeersFile([]byte("box 10.0.0.2\nbox 10.0.0.3\n")); err == nil {
		t.Error("parsePeersFile accepted duplicate name")
	}
	if _, err := parsePeersFile([]byte("p1 10.0.0.2\np2 10.0.0.2\n")); err == nil {
		t.Error("parsePeersFile accepted duplicate IP")
	}

	if err := AddPeer(dir, "Alpha", "10.0.0.5", ""); err != nil {
		t.Fatalf("AddPeer(Alpha): %v", err)
	}
	if err := AddPeer(dir, "dup", "10.0.0.5:9421", ""); err == nil {
		t.Error("AddPeer accepted duplicate IP for different peer")
	}
	for _, reserved := range []string{"cp", "ps", "fwd", "open", "clip", "wake", "peer", "daemon", "help", "self"} {
		if !wirepath.IsReservedPeerName(reserved) {
			t.Errorf("IsReservedPeerName(%q) = false, want true", reserved)
		}
		if err := AddPeer(dir, reserved, "10.0.0.9", ""); !errors.Is(err, ErrInvalidPeer) {
			t.Errorf("AddPeer(%q) err = %v, want ErrInvalidPeer", reserved, err)
		}
		if _, err := parsePeersFile([]byte(reserved + " 10.0.0.9\n")); err == nil {
			t.Errorf("parsePeersFile(%q) succeeded, want error", reserved)
		}
	}
	if err := AddPeer(dir, "alpha", "10.0.0.6:9421", ""); err != nil {
		t.Fatalf("AddPeer(upsert): %v", err)
	}
	loaded, err = LoadPeersFile(dir)
	if err != nil || len(loaded) != 3 || loaded[2].Name != "alpha" || loaded[2].Addr != "10.0.0.6:9421" {
		t.Errorf("LoadPeersFile after AddPeer = (%+v, %v)", loaded, err)
	}
	if err := RemovePeer(dir, "missing"); err == nil {
		t.Error("RemovePeer(missing) succeeded, want error")
	}
	if err := RemovePeer(dir, "Alpha"); err != nil {
		t.Errorf("RemovePeer(Alpha): %v", err)
	}
	if loaded, err := LoadPeersFile(dir); err != nil || len(loaded) != 2 {
		t.Errorf("LoadPeersFile after RemovePeer = (%+v, %v)", loaded, err)
	}
}

func TestPeerQueries(t *testing.T) {
	t.Parallel()

	nm := Net{
		Self: Peer{Name: "mac", Addr: "100.64.0.1:9419", OS: "darwin"},
		Peers: []Peer{
			{Name: "desktop", Addr: "100.64.0.3:9419", OS: "windows"},
			{Name: "box", Addr: "100.64.0.2:9419", OS: "linux"},
			{Name: "offline", Addr: "100.64.0.4:0"},
			{Name: "empty"},
		},
	}

	targets := DialablePeers(nm)
	if len(targets) != 2 || targets[0].Name != "box" || targets[1].Name != "desktop" {
		t.Errorf("DialablePeers = %+v", targets)
	}
	if !IsSelfQuery(nm, "self") || !IsSelfQuery(nm, "mac") || !IsSelfQuery(nm, "127.0.0.1") || !IsSelfQuery(nm, "100.64.0.1") {
		t.Error("IsSelfQuery missed self form")
	}
	outboundSelf := Net{Self: Peer{Name: "mac", IP: netip.MustParseAddr("100.64.0.1")}}
	if !IsSelfQuery(outboundSelf, "100.64.0.1") {
		t.Error("IsSelfQuery missed outbound-only self IP")
	}
	if IsSelfQuery(nm, "box") || IsSelfQuery(nm, "100.64.0.2") {
		t.Error("IsSelfQuery falsely matched remote peer")
	}

	lp, err := ResolveLocalPeer(nm, "100.64.0.2")
	if err != nil || lp.IsSelf || lp.Peer.Name != "box" || lp.Peer.Addr != "100.64.0.2:9419" {
		t.Errorf("ResolveLocalPeer(IP) = (%+v, %v)", lp, err)
	}
	lp, err = ResolveLocalPeer(nm, "self")
	if err != nil || !lp.IsSelf {
		t.Errorf("ResolveLocalPeer(self) = (%+v, %v)", lp, err)
	}
	if _, err := ResolveLocalPeer(nm, "unknown"); err == nil {
		t.Error("ResolveLocalPeer(unknown) succeeded, want error")
	}
	if _, err := ResolvePeerNode(nm, "offline"); err == nil {
		t.Error("ResolvePeerNode(inbound-only) succeeded, want error")
	}
}

func TestPeersFileMACColumn(t *testing.T) {
	t.Parallel()

	entries, err := parsePeersFile([]byte("desktop 100.64.0.2 AA-BB-CC-DD-EE-FF,10:22:33:44:55:66,aa:bb:cc:dd:ee:ff # comment\nbox 100.64.0.3:9420\n"))
	if err != nil {
		t.Fatalf("parsePeersFile: %v", err)
	}
	if len(entries) != 2 || !slices.Equal(entries[0].MACs, []string{"aa:bb:cc:dd:ee:ff", "10:22:33:44:55:66"}) || len(entries[1].MACs) != 0 {
		t.Fatalf("parsePeersFile = %+v", entries)
	}
	re, err := parsePeersFile(formatPeersFile(entries))
	if err != nil || len(re) != 2 || !slices.Equal(re[0].MACs, entries[0].MACs) || len(re[1].MACs) != 0 {
		t.Fatalf("formatPeersFile round-trip = (%+v, %v)", re, err)
	}

	for _, bad := range []string{
		"desktop 100.64.0.2 ff:ff:ff:ff:ff:ff\n",
		"desktop 100.64.0.2 00:00:00:00:00:00\n",
		"desktop 100.64.0.2 not-a-mac\n",
		"desktop 100.64.0.2 aa:bb:cc:dd:ee:ff extra\n",
	} {
		if _, err := parsePeersFile([]byte(bad)); err == nil {
			t.Errorf("parsePeersFile(%q) succeeded, want error", bad)
		}
	}

	dir := t.TempDir()
	if err := AddPeer(dir, "desktop", "100.64.0.2", "AA-BB-CC-DD-EE-FF"); err != nil {
		t.Fatalf("AddPeer with MAC: %v", err)
	}
	if err := AddPeer(dir, "desktop", "100.64.0.20:9500", ""); err != nil {
		t.Fatalf("AddPeer upsert without MAC: %v", err)
	}
	loaded, err := LoadPeersFile(dir)
	if err != nil || len(loaded) != 1 || loaded[0].Addr != "100.64.0.20:9500" || !slices.Equal(loaded[0].MACs, []string{"aa:bb:cc:dd:ee:ff"}) {
		t.Fatalf("upsert should preserve MACs: (%+v, %v)", loaded, err)
	}
	if err := AddPeer(dir, "desktop", "100.64.0.20:9500", "-"); err != nil {
		t.Fatalf("AddPeer clear MAC: %v", err)
	}
	loaded, err = LoadPeersFile(dir)
	if err != nil || len(loaded) != 1 || len(loaded[0].MACs) != 0 {
		t.Fatalf("AddPeer(-) should clear MACs: (%+v, %v)", loaded, err)
	}
	if err := AddPeer(dir, "desktop", "100.64.0.20", "ff:ff:ff:ff:ff:ff"); !errors.Is(err, ErrInvalidPeer) {
		t.Errorf("AddPeer(invalid MAC) err = %v, want ErrInvalidPeer", err)
	}
}

func TestPeersPreservesComments(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	initial := "# Home mesh\n\nbox    100.64.0.2   # office linux\n# Workstations\ndesktop  100.64.0.3:9420\n"
	if err := os.WriteFile(PeersPath(dir), []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := AddPeer(dir, "nas", "100.64.0.4", ""); err != nil {
		t.Fatalf("AddPeer(nas): %v", err)
	}
	if err := AddPeer(dir, "box", "100.64.0.22:9500", ""); err != nil {
		t.Fatalf("AddPeer(upsert box): %v", err)
	}
	if err := RemovePeer(dir, "desktop"); err != nil {
		t.Fatalf("RemovePeer(desktop): %v", err)
	}

	gotBytes, err := os.ReadFile(PeersPath(dir))
	if err != nil {
		t.Fatalf("read peers: %v", err)
	}
	want := "# Home mesh\n\nbox\t100.64.0.22:9500 # office linux\n# Workstations\nnas\t100.64.0.4:9419\n"
	if string(gotBytes) != want {
		t.Errorf("peers file =\n%q\nwant:\n%q", string(gotBytes), want)
	}

	crlfDir := t.TempDir()
	if err := os.WriteFile(PeersPath(crlfDir), []byte("# hdr\r\nbox 100.64.0.2\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := AddPeer(crlfDir, "nas", "100.64.0.4", ""); err != nil {
		t.Fatalf("AddPeer on CRLF file: %v", err)
	}
	crlfGot, err := os.ReadFile(PeersPath(crlfDir))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(crlfGot), "\r") {
		t.Errorf("CRLF peers file kept CR after AddPeer: %q", string(crlfGot))
	}
}
