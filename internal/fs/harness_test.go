package fs_test

import (
	"archive/tar"
	"bufio"
	"cmp"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Hojun-Cho/yo/internal/fs"
	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/peer/rpctest"
	"github.com/Hojun-Cho/yo/internal/wirepath"
)

const (
	wireHdrLen      = 9
	wireMaxFrameLen = 1 << 20
	wireAttrLen     = 62
	wireCPChunkSize = 64 << 10

	wireOpStat        byte = 1
	wireOpReadDir     byte = 2
	wireOpReadlink    byte = 3
	wireOpRead        byte = 4
	wireOpWrite       byte = 5
	wireOpCreate      byte = 6
	wireOpMkdir       byte = 7
	wireOpSymlink     byte = 8
	wireOpRemove      byte = 9
	wireOpRename      byte = 10
	wireOpSetAttr     byte = 11
	wireOpFsync       byte = 12
	wireOpStatFS      byte = 13
	wireOpTarGet      byte = 14
	wireOpTarPut      byte = 15
	wireOpManifest    byte = 16
	wireOpReadDirNext byte = 17
	wireOpCloseHandle byte = 18
	wireOpError       byte = 0x7f

	wireErrPerm   uint8 = 1
	wireErrNoEnt  uint8 = 2
	wireErrIO     uint8 = 3
	wireErrExist  uint8 = 4
	wireErrInval  uint8 = 7
	wireErrNoSpc  uint8 = 8
	wireErrStale  uint8 = 12
	wireErrNotSup uint8 = 13

	wireTypeReg  uint8 = 1
	wireTypeDir  uint8 = 2
	wireTypeLink uint8 = 3

	wireRemoveFile uint8 = 1
	wireRemoveDir  uint8 = 2

	wireCreateExcl  uint8 = 1 << 0
	wireCreateTrunc uint8 = 1 << 1

	wireSetMode  uint8 = 1
	wireSetSize  uint8 = 2
	wireSetAtime uint8 = 4
	wireSetMtime uint8 = 8

	wireTarFlagMode         uint8 = 1 << 0
	wireTarFlagSkip         uint8 = 1 << 1
	wireTarFlagHaveManifest uint8 = 1 << 2
	wireTarFlagRaw          uint8 = 1 << 3

	wireManifestRecursive uint8 = 1 << 0
	wireManifestInto      uint8 = 1 << 1

	wireCPGet      byte = 1
	wireCPPut      byte = 2
	wireCPSend     byte = 3
	wireCPManifest byte = 4

	wireCPFlagRecursive uint8 = 1 << 0
	wireCPFlagInto      uint8 = 1 << 1
	wireCPFlagSkip      uint8 = 1 << 2
	wireCPFlagRaw       uint8 = 1 << 3

	wireCPData  byte = 1
	wireCPDone  byte = 2
	wireCPError byte = 3
)

type wireBuf []byte

func newWire() wireBuf                 { return make(wireBuf, wireHdrLen, 64) }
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
	binary.BigEndian.PutUint32(w[0:4], uint32(len(w)-wireHdrLen))
	w[4] = op
	binary.BigEndian.PutUint32(w[5:9], tag)
	return w
}

func wireErrFrame(tag uint32, code uint8, msg string) []byte {
	return newWire().u8(code).str(msg).frame(wireOpError, tag)
}

func readWireFrame(r io.Reader) (op byte, tag uint32, payload []byte, err error) {
	var hdr [wireHdrLen]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:4])
	payload = make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, 0, nil, err
	}
	return hdr[4], binary.BigEndian.Uint32(hdr[5:9]), payload, nil
}

func callWire(t *testing.T, cli io.Writer, br io.Reader, op byte, tag uint32, req wireBuf) (byte, []byte) {
	t.Helper()
	if _, err := cli.Write(req.frame(op, tag)); err != nil {
		t.Fatal(err)
	}
	rop, rtag, pl, err := readWireFrame(br)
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

func makeCPMeta(subOp byte, flags uint8, parts ...string) []byte {
	meta := make([]byte, 2, 64)
	meta[0] = subOp
	meta[1] = flags
	for _, s := range parts {
		meta = peer.AppendMeta(meta, s)
	}
	return meta
}

func writeCPChunks(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n := min(len(data), wireCPChunkSize)
		if _, err := w.Write(append(newWire(), data[:n]...).frame(wireCPData, 0)); err != nil {
			return err
		}
		data = data[n:]
	}
	_, err := w.Write(newWire().frame(wireCPDone, 0))
	return err
}

func writeCPStatus(w io.Writer, st peer.Status, msg string) error {
	if st == peer.StatusOK {
		_, err := w.Write(newWire().frame(wireCPDone, 0))
		return err
	}
	_, err := w.Write(newWire().u8(uint8(st)).str(msg).frame(wireCPError, 0))
	return err
}

func callCPManifest(ctx context.Context, lc *peer.LocalClient, peerName, p, rootName string, recursive, into bool) ([]byte, bool, error) {
	var flags uint8
	if recursive {
		flags |= wireCPFlagRecursive
	}
	if into {
		flags |= wireCPFlagInto
	}
	hc, _, err := lc.OpenStream(ctx, peer.OpCP, 0, makeCPMeta(wireCPManifest, flags, peerName, p, rootName), nil)
	if err != nil {
		return nil, false, err
	}
	defer hc.Close()
	stop := context.AfterFunc(ctx, func() { _ = hc.Close() })
	defer stop()

	op, _, pl, err := readWireFrame(hc)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		return nil, false, err
	}
	if op != wireCPData || len(pl) < 1 {
		return nil, false, fmt.Errorf("unexpected manifest frame op=%d len=%d", op, len(pl))
	}
	return pl[1:], pl[0]&1 != 0, nil
}

type manifestEntry struct {
	size  int64
	mtime int64
}

func parseManifestBytes(t *testing.T, raw []byte) map[string]manifestEntry {
	t.Helper()
	if len(raw) == 0 {
		return nil
	}
	if len(raw) < 4 {
		t.Fatalf("short manifest len=%d", len(raw))
	}
	cnt := binary.BigEndian.Uint32(raw[:4])
	b := raw[4:]
	out := make(map[string]manifestEntry, cnt)
	for range cnt {
		if len(b) < 2 {
			t.Fatalf("truncated manifest name len")
		}
		n := int(binary.BigEndian.Uint16(b[:2]))
		b = b[2:]
		if len(b) < n+16 {
			t.Fatalf("truncated manifest entry")
		}
		name := string(b[:n])
		b = b[n:]
		sz := int64(binary.BigEndian.Uint64(b[:8]))
		mt := int64(binary.BigEndian.Uint64(b[8:16]))
		b = b[16:]
		out[name] = manifestEntry{size: sz, mtime: mt}
	}
	if len(b) != 0 {
		t.Fatalf("trailing manifest bytes: %d", len(b))
	}
	return out
}

type countingConn struct {
	net.Conn
	onReq func(byte)
	buf   []byte
}

func (c *countingConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return c.Conn.Close()
}

func (c *countingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && c.onReq != nil {
		c.buf = append(c.buf, p[:n]...)
		for len(c.buf) >= wireHdrLen {
			bodyLen := int(binary.BigEndian.Uint32(c.buf[:4]))
			if len(c.buf) < wireHdrLen+bodyLen {
				break
			}
			c.onReq(c.buf[4])
			c.buf = c.buf[wireHdrLen+bodyLen:]
		}
	}
	return n, err
}

type pacedTarPutConn struct {
	net.Conn
	replied    atomic.Bool
	onBodyRead func()
}

func (c *pacedTarPutConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return c.Conn.Close()
}

func (c *pacedTarPutConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.replied.Store(true)
	}
	return n, err
}

func (c *pacedTarPutConn) Read(p []byte) (int, error) {
	if c.replied.Load() {
		if c.onBodyRead != nil {
			c.onBodyRead()
		}
		if len(p) > 16<<10 {
			p = p[:16<<10]
		}
	}
	return c.Conn.Read(p)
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

func openTreeStream(t testing.TB, ft *fs.Tree) (net.Conn, *bufio.Reader) {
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

func startTreePeerHandler(ctx context.Context, wrap func(n int32, hc net.Conn) net.Conn) (func(*peer.Responder, *peer.Request), func()) {
	gate := &peer.StreamGate{}
	ft := fs.NewTree(nil, gate, func(string, ...any) {})
	rt := &peer.Router{}
	ft.RegisterHandlers(rt)
	if wrap == nil {
		return func(w *peer.Responder, r *peer.Request) {
				rt.Serve(peer.Peer{Name: "self"}, w, r)
			}, func() {
				gate.Close()
				ft.Close()
			}
	}
	pl, stopPipe := startPipeServer(ctx, func(w *peer.Responder, r *peer.Request) {
		rt.Serve(peer.Peer{Name: "self"}, w, r)
	})
	var streams atomic.Int32
	proxyRT := &peer.Router{}
	proxyRT.Handle(peer.OpFS, peer.RoutePeer, peer.FlagStream, func(_ peer.Peer, w *peer.Responder, r *peer.Request) {
		realConn, _, err := peer.OpenStream(r.Context(), pl.Dial, "tcp", "pipe", peer.OpFS, 0, nil, nil, 5*time.Second)
		if err != nil {
			w.Error(peer.StatusBadGateway, err.Error())
			return
		}
		defer realConn.Close()
		hc, err := w.AcceptStream(peer.PackStreamMeta("", runtime.GOOS))
		if err != nil {
			return
		}
		defer hc.Close()
		n := streams.Add(1)
		conn := hc
		if wrap != nil {
			conn = wrap(n, hc)
		}
		peer.SpliceHalfClose(conn, realConn)
	})
	return func(w *peer.Responder, r *peer.Request) {
			proxyRT.Serve(peer.Peer{Name: "self"}, w, r)
		}, func() {
			gate.Close()
			ft.Close()
			stopPipe()
		}
}

func newTestTree(t testing.TB, selfAddr, peersText string, dial func(context.Context, string, string) (net.Conn, error)) (*fs.Tree, *peer.StreamGate, func()) {
	t.Helper()
	node := rpctest.NewNode(t, "self", selfAddr, peersText, dial)
	gate := &peer.StreamGate{}
	ft := fs.NewTree(node, gate, t.Logf)
	return ft, gate, func() {
		gate.Close()
		ft.Close()
	}
}

func startPeerTree(t *testing.T, extra ...func(op byte)) (*fs.Tree, *peer.StreamGate, *peer.Router) {
	t.Helper()
	var wrap func(int32, net.Conn) net.Conn
	if len(extra) > 0 && extra[0] != nil {
		fn := extra[0]
		wrap = func(_ int32, hc net.Conn) net.Conn {
			return &countingConn{Conn: hc, onReq: fn}
		}
	}
	h, stopPeer := startTreePeerHandler(context.Background(), wrap)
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

func startPipePeerServer(ctx context.Context, wrap func(dials int32, hc net.Conn) net.Conn) (*rpctest.PipeListener, func()) {
	srvCtx, srvCancel := context.WithCancel(ctx)
	h, stopPeer := startTreePeerHandler(srvCtx, wrap)
	pl, stop := startPipeServer(srvCtx, h)
	return pl, func() {
		srvCancel()
		stop()
		stopPeer()
	}
}

func startTreePeerPipe(ctx context.Context, ft *fs.Tree) (*rpctest.PipeListener, func()) {
	rt := &peer.Router{}
	ft.RegisterHandlers(rt)
	return startPipeServer(ctx, func(w *peer.Responder, r *peer.Request) {
		rt.Serve(peer.Peer{}, w, r)
	})
}

func writeTarEOF(tw *tar.Writer) error {
	return tw.WriteHeader(&tar.Header{
		Name:       "yo-eof",
		Typeflag:   tar.TypeReg,
		Format:     tar.FormatPAX,
		PAXRecords: map[string]string{"YO.eof": "1"},
	})
}

func writeTarFile(w io.Writer, name string, r io.Reader, size int64, perm os.FileMode, mtime time.Time) error {
	if perm &= 0o777; perm == 0 {
		perm = 0o644
	}
	if mtime.IsZero() {
		mtime = time.Now()
	}
	tw := tar.NewWriter(w)
	hdr := &tar.Header{
		Name:     cmp.Or(name, "stdin"),
		Mode:     int64(perm),
		Size:     size,
		ModTime:  mtime,
		Typeflag: tar.TypeReg,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		_ = tw.Close()
		return err
	}
	if n, err := io.Copy(tw, io.LimitReader(r, size)); err != nil {
		_ = tw.Close()
		return err
	} else if n != size {
		_ = tw.Close()
		return io.ErrUnexpectedEOF
	}
	if err := writeTarEOF(tw); err != nil {
		_ = tw.Close()
		return err
	}
	return tw.Close()
}

func tarStreamLocalClient(raw []byte) *peer.LocalClient {
	return &peer.LocalClient{
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			cli, srv := rpctest.HalfClosePipe()
			go peer.ServeConn(ctx, srv, func(w *peer.Responder, _ *peer.Request) {
				hc, err := w.AcceptStream(nil)
				if err != nil {
					return
				}
				defer hc.Close()
				_ = writeCPChunks(hc, raw)
				_ = writeCPStatus(hc, peer.StatusOK, "")
			}, 5*time.Second)
			return cli, nil
		},
	}
}

func pullTarBytes(raw []byte, srcPath, dst string, opts fs.CopyOptions) error {
	return fs.Pull(context.Background(), tarStreamLocalClient(raw), "box", srcPath, dst, opts)
}

func pullTarBytesWriter(raw []byte, srcPath string, w io.Writer) error {
	return fs.PullWriter(context.Background(), tarStreamLocalClient(raw), "box", srcPath, w)
}
