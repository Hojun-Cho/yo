package fs

import (
	"bufio"
	"context"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"

	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/peer/rpctest"
	"github.com/Hojun-Cho/yo/internal/wirepath"
)

type wireBuf []byte

func newWire() wireBuf                 { return make(wireBuf, fsHdrLen, 64) }
func (w wireBuf) u8(v uint8) wireBuf   { return append(w, v) }
func (w wireBuf) u32(v uint32) wireBuf { return binary.BigEndian.AppendUint32(w, v) }
func (w wireBuf) u64(v uint64) wireBuf { return binary.BigEndian.AppendUint64(w, v) }
func (w wireBuf) str(s string) wireBuf {
	return append(binary.BigEndian.AppendUint16(w, uint16(len(s))), s...)
}
func (w wireBuf) data(b []byte) wireBuf {
	return append(binary.BigEndian.AppendUint32(w, uint32(len(b))), b...)
}
func (w wireBuf) frame(op byte, tag uint32) []byte {
	binary.BigEndian.PutUint32(w[0:4], uint32(len(w)-fsHdrLen))
	w[4] = op
	binary.BigEndian.PutUint32(w[5:9], tag)
	return w
}

func callWire(t *testing.T, cli io.Writer, br io.Reader, op byte, tag uint32, req wireBuf) (byte, []byte) {
	t.Helper()
	if _, err := cli.Write(req.frame(op, tag)); err != nil {
		t.Fatal(err)
	}
	rop, rtag, pl, err := readFSFrame(br)
	if err != nil {
		t.Fatal(err)
	}
	if rtag != tag {
		t.Fatalf("tag = %d, want %d", rtag, tag)
	}
	return rop, pl
}

func decodeWireErr(payload []byte) (uint8, string) {
	if len(payload) < 3 {
		return 0, ""
	}
	code := payload[0]
	n := binary.BigEndian.Uint16(payload[1:3])
	if int(3+n) > len(payload) {
		return code, ""
	}
	return code, string(payload[3 : 3+n])
}

func mustWirePath(t testing.TB, p string) string {
	t.Helper()
	wp, ok := wirepath.OSPathToWire(p)
	if !ok {
		t.Fatalf("OSPathToWire(%q) = false", p)
	}
	return wp
}

func startTreeStream(t testing.TB) (net.Conn, *bufio.Reader) {
	t.Helper()
	ft, _, cleanup := newTestTree(t, "", "", nil)
	t.Cleanup(cleanup)
	return openTreeStream(t, ft)
}

func openTreeStream(t testing.TB, ft *Tree) (net.Conn, *bufio.Reader) {
	t.Helper()
	rt := &peer.Router{}
	ft.RegisterHandlers(rt)
	ctx, cancel := context.WithCancel(context.Background())
	cli, _, done, err := rpctest.OpenStream(ctx, func(w *peer.Responder, r *peer.Request) {
		rt.Serve(peer.Peer{Name: "self"}, w, r)
	}, peer.OpFS, 0, nil, nil)
	if err != nil {
		cancel()
		t.Fatalf("OpenStream(OpFS): %v", err)
	}
	t.Cleanup(func() {
		cancel()
		_ = cli.Close()
		<-done
	})
	return cli, bufio.NewReader(cli)
}

func startTreePeerHandler(t testing.TB) (func(*peer.Responder, *peer.Request), func()) {
	t.Helper()
	node := rpctest.NewNode(t, "remote", "100.64.0.20:9419", "", nil)
	gate := &peer.StreamGate{}
	ft := NewTree(node, gate, func(string, ...any) {})
	rt := &peer.Router{}
	ft.RegisterHandlers(rt)
	return func(w *peer.Responder, r *peer.Request) {
			rt.Serve(peer.Peer{Name: "self"}, w, r)
		}, func() {
			gate.Close()
			ft.Close()
		}
}

func newTestTree(t testing.TB, selfAddr, peersText string, dial func(context.Context, string, string) (net.Conn, error)) (*Tree, *peer.StreamGate, func()) {
	t.Helper()
	node := rpctest.NewNode(t, "local", selfAddr, peersText, dial)
	gate := &peer.StreamGate{}
	ft := NewTree(node, gate, t.Logf)
	return ft, gate, func() {
		gate.Close()
		ft.Close()
	}
}

func startPeerTree(t *testing.T) (*Tree, *peer.StreamGate, *peer.Router) {
	t.Helper()
	h, stopPeer := startTreePeerHandler(t)
	peerSrv := rpctest.NewServer(h)
	t.Cleanup(func() {
		peerSrv.Close()
		stopPeer()
	})

	ft, gate, cleanup := newTestTree(t, "100.64.0.10:9419", "box "+peerSrv.Addr+"\n", peerSrv.Dial)
	t.Cleanup(cleanup)
	rt := &peer.Router{}
	ft.RegisterHandlers(rt)
	return ft, gate, rt
}

func startPipeServer(ctx context.Context, h func(*peer.Responder, *peer.Request)) (*rpctest.PipeListener, func()) {
	pl := rpctest.NewPipeListener()
	srvCtx, srvCancel := context.WithCancel(ctx)
	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		_ = peer.ServeListener(srvCtx, pl, h, 10*time.Second)
	}()
	return pl, func() {
		srvCancel()
		_ = pl.Close()
		<-srvDone
	}
}

func startPipePeerServer(t testing.TB, ctx context.Context) (*rpctest.PipeListener, func()) {
	t.Helper()
	srvCtx, srvCancel := context.WithCancel(ctx)
	h, stopPeer := startTreePeerHandler(t)
	pl, stop := startPipeServer(srvCtx, h)
	return pl, func() {
		srvCancel()
		stop()
		stopPeer()
	}
}
