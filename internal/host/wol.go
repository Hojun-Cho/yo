package host

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Hojun-Cho/yo/internal/peer"
)

const (
	wolDefaultRelayWait = 2 * time.Second
	maxWoLErrLen        = 256
	maxWoLErrs          = 64
)

func capWoLErr(s string) string {
	if len(s) <= maxWoLErrLen {
		return s
	}
	n := maxWoLErrLen
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func capWoLErrs(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	if len(in) > maxWoLErrs {
		in = in[:maxWoLErrs]
	}
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = capWoLErr(s)
	}
	return out
}

// WakeResult summarizes a local and relayed Wake-on-LAN attempt.
type WakeResult struct {
	MACs   []string
	Relays []string
	Errors []string
}

// encodeWakeResult encodes r for the OpWoL local RPC reply.
func encodeWakeResult(r WakeResult) []byte {
	var b []byte
	b = peer.AppendMetaSlice(b, r.MACs)
	b = peer.AppendMetaSlice(b, r.Relays)
	return peer.AppendMetaSlice(b, r.Errors)
}

// DecodeWakeResult decodes an OpWoL local RPC reply body.
func DecodeWakeResult(b []byte) (WakeResult, error) {
	var r WakeResult
	var ok bool
	if r.MACs, b, ok = peer.ReadMetaSlice(b); !ok {
		return WakeResult{}, errors.New("malformed wake macs")
	}
	if r.Relays, b, ok = peer.ReadMetaSlice(b); !ok {
		return WakeResult{}, errors.New("malformed wake relays")
	}
	if r.Errors, b, ok = peer.ReadMetaSlice(b); !ok || len(b) != 0 {
		return WakeResult{}, errors.New("malformed wake errors")
	}
	return r, nil
}

func encodeWoLReply(sent bool, errs []string) []byte {
	var flag byte
	if sent {
		flag = 1
	}
	return peer.AppendMetaSlice([]byte{flag}, errs)
}

func decodeWoLReply(b []byte) (sent bool, errs []string, err error) {
	if len(b) < 1 || b[0] > 1 {
		return false, nil, errors.New("invalid wol reply")
	}
	errs, rest, ok := peer.ReadMetaSlice(b[1:])
	if !ok || len(rest) != 0 {
		return false, nil, errors.New("invalid wol errors")
	}
	return b[0] == 1, errs, nil
}

func (d *Server) serveWoL(caller peer.Peer, resp *peer.Responder, r *peer.Request) {
	if d.gate.Paused() {
		resp.Error(peer.StatusUnavailable, "node is paused")
		return
	}
	if !caller.Local {
		raw, rest, ok := peer.ReadMetaSlice(r.Meta)
		if !ok || len(rest) != 0 || len(raw) == 0 {
			resp.Error(peer.StatusBadRequest, "missing mac")
			return
		}
		macs := peer.NormalizeMACs(raw)
		if len(macs) == 0 {
			resp.Error(peer.StatusBadRequest, "invalid mac")
			return
		}
		sent, errs := sendLocalWoL(macs)
		resp.OK(0, nil, encodeWoLReply(sent, capWoLErrs(errs)))
		return
	}

	if len(r.Meta) != 0 {
		resp.Error(peer.StatusBadRequest, "invalid wake meta")
		return
	}
	target := strings.TrimSpace(r.Target)
	if target == "" {
		resp.Error(peer.StatusBadRequest, "missing target")
		return
	}
	macs, candidates, err := planWake(d.b.Net(), target, localWakeMACs())
	if err != nil {
		resp.Error(peer.StatusBadRequest, err.Error())
		return
	}

	localSent, localErrs := sendLocalWoL(macs)
	var relays, wolErrs []string
	if len(candidates) > 0 {
		relays, wolErrs = relayWoL(r.Context(), d.b.DialPeer, candidates, macs)
	}
	if localSent {
		relays = append([]string{"self"}, relays...)
	}
	for _, e := range localErrs {
		wolErrs = append(wolErrs, "self: "+e)
	}
	resp.OK(0, nil, encodeWakeResult(WakeResult{MACs: macs, Relays: relays, Errors: capWoLErrs(wolErrs)}))
}

// planWake resolves target (peer name or unicast MAC) against nm and selfMACs
// into normalized target MACs and dialable relay peers excluding the target.
func planWake(nm peer.Net, target string, selfMACs []string) (macs []string, candidates []peer.Peer, err error) {
	var targetName string
	if hw, ok := peer.ParseUnicastMAC(target); ok {
		macStr := hw.String()
		macs = []string{macStr}
		if slices.Contains(selfMACs, macStr) {
			return nil, nil, fmt.Errorf("cannot wake self: %s", macStr)
		}
		for _, p := range nm.Peers {
			if p.Valid() && slices.Contains(p.MACs, macStr) {
				targetName = p.Name
				break
			}
		}
	} else if _, parseErr := net.ParseMAC(strings.TrimSpace(target)); parseErr == nil {
		return nil, nil, fmt.Errorf("invalid WoL MAC address %q", target)
	} else {
		if peer.IsSelfQuery(nm, target) {
			return nil, nil, errors.New("cannot wake self")
		}
		matched, ok, err := peer.MatchPeer(nm, target)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			return nil, nil, fmt.Errorf("peer %q not found", target)
		}
		targetName = matched.Name
		macs = slices.Clone(matched.MACs)
		if len(macs) == 0 {
			return nil, nil, fmt.Errorf("%s: no WoL MAC", target)
		}
	}

	for _, c := range peer.DialablePeers(nm) {
		if targetName != "" && c.Name == targetName {
			continue
		}
		candidates = append(candidates, c)
	}
	return macs, candidates, nil
}

func wolBroadcastIface(iface net.Interface) bool {
	want := net.FlagUp | net.FlagBroadcast | net.FlagRunning
	return iface.Flags&want == want && iface.Flags&net.FlagLoopback == 0 && peer.ValidUnicastMAC(iface.HardwareAddr)
}

func localWakeMACs() []string {
	if macs, handled := detectPlatformWakeMACs(); handled {
		return macs
	}
	ifs, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var raw []string
	for _, iface := range ifs {
		if wolBroadcastIface(iface) && iface.HardwareAddr[0]&0x02 == 0 {
			raw = append(raw, iface.HardwareAddr.String())
		}
	}
	return peer.NormalizeMACs(raw)
}

// broadcastWoL sends Wake-on-LAN magic packets for macs to dst over conn.
func broadcastWoL(conn net.PacketConn, dst net.Addr, macs []net.HardwareAddr) (sent bool, errs []string) {
	for _, hw := range macs {
		var pkt [102]byte
		for i := range 6 {
			pkt[i] = 0xff
		}
		for i := 6; i < len(pkt); i += 6 {
			copy(pkt[i:i+6], hw)
		}
		if nw, werr := conn.WriteTo(pkt[:], dst); werr == nil && nw == len(pkt) {
			sent = true
		} else {
			errs = append(errs, fmt.Sprintf("%s -> %s: %v", dst, hw, cmp.Or(werr, io.ErrShortWrite)))
		}
	}
	return sent, errs
}

func sendLocalWoL(macs []string) (sent bool, errs []string) {
	if len(macs) == 0 {
		return false, nil
	}
	validMACs := make([]net.HardwareAddr, 0, len(macs))
	for _, macStr := range macs {
		if hw, ok := peer.ParseUnicastMAC(macStr); ok {
			validMACs = append(validMACs, hw)
		} else {
			errs = append(errs, fmt.Sprintf("%s: invalid MAC", macStr))
		}
	}
	if len(validMACs) == 0 {
		return false, errs
	}

	ifaces, err := net.Interfaces()
	if err != nil {
		return false, append(errs, err.Error())
	}

	type bcastKey struct {
		iface string
		bcast [4]byte
	}
	type bcastTarget struct {
		iface   string
		localIP [4]byte
		bcast   [4]byte
	}
	seen := make(map[bcastKey]struct{})
	var targets []bcastTarget
	for _, ifc := range ifaces {
		if !wolBroadcastIface(ifc) {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			addr, ok := netip.AddrFromSlice(ipNet.IP)
			if !ok {
				continue
			}
			addr = addr.Unmap()
			ones, bits := ipNet.Mask.Size()
			if !addr.Is4() || bits != 32 || ones < 8 || ones > 30 ||
				addr.IsLoopback() || addr.IsUnspecified() || addr.IsLinkLocalUnicast() || addr.IsMulticast() {
				continue
			}
			a4 := addr.As4()
			var bcast [4]byte
			binary.BigEndian.PutUint32(bcast[:], binary.BigEndian.Uint32(a4[:])|(^uint32(0)>>ones))
			key := bcastKey{iface: ifc.Name, bcast: bcast}
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			targets = append(targets, bcastTarget{iface: ifc.Name, localIP: a4, bcast: bcast})
		}
	}
	if len(targets) == 0 {
		if len(errs) == 0 {
			errs = append(errs, "no broadcast LAN interface")
		}
		return false, errs
	}

	for _, t := range targets {
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: t.localIP[:], Port: 0})
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s (%s): %v", t.iface, netip.AddrFrom4(t.localIP), err))
			continue
		}
		dst := &net.UDPAddr{IP: t.bcast[:], Port: 9}
		ok, werrs := broadcastWoL(conn, dst, validMACs)
		if ok {
			sent = true
		}
		for _, e := range werrs {
			errs = append(errs, t.iface+": "+e)
		}
		_ = conn.Close()
	}
	return sent, errs
}

// relayWoL fans out OpWoL requests for macs to candidates via dialFn.
func relayWoL(ctx context.Context, dialFn func(context.Context, string, string) (net.Conn, error), candidates []peer.Peer, macs []string) (relays, errs []string) {
	type relayOutcome struct {
		sent bool
		errs []string
	}
	outcomes := make([]relayOutcome, len(candidates))
	meta := peer.AppendMetaSlice(nil, macs)
	var wg sync.WaitGroup
	for i, cand := range candidates {
		wg.Add(1)
		go func(idx int, c peer.Peer) {
			defer wg.Done()
			var out relayOutcome
			reqCtx, cancel := context.WithTimeout(ctx, wolDefaultRelayWait)
			rep, err := peer.Call(reqCtx, dialFn, "tcp", c.Addr, peer.OpWoL, 0, meta, nil, wolDefaultRelayWait)
			cancel()
			if err != nil {
				out.errs = append(out.errs, c.Name+": "+err.Error())
				outcomes[idx] = out
				return
			}
			sent, rerrs, derr := decodeWoLReply(rep.Body)
			if derr != nil {
				out.errs = append(out.errs, c.Name+": "+derr.Error())
				outcomes[idx] = out
				return
			}
			out.sent = sent
			for _, e := range rerrs {
				out.errs = append(out.errs, c.Name+": "+e)
			}
			outcomes[idx] = out
		}(i, cand)
	}
	wg.Wait()

	for i, out := range outcomes {
		if out.sent {
			relays = append(relays, candidates[i].Name)
		}
		errs = append(errs, out.errs...)
	}
	return relays, errs
}
