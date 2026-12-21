package rpctest

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Hojun-Cho/yo/internal/peer"
)

type pipeConn struct {
	r    net.Conn
	w    net.Conn
	addr net.Addr
}

func (p *pipeConn) Read(b []byte) (int, error)  { return p.r.Read(b) }
func (p *pipeConn) Write(b []byte) (int, error) { return p.w.Write(b) }
func (p *pipeConn) CloseWrite() error           { return p.w.Close() }
func (p *pipeConn) LocalAddr() net.Addr         { return p.addr }
func (p *pipeConn) RemoteAddr() net.Addr        { return p.addr }
func (p *pipeConn) SetDeadline(t time.Time) error {
	return errors.Join(p.r.SetReadDeadline(t), p.w.SetWriteDeadline(t))
}
func (p *pipeConn) SetReadDeadline(t time.Time) error  { return p.r.SetReadDeadline(t) }
func (p *pipeConn) SetWriteDeadline(t time.Time) error { return p.w.SetWriteDeadline(t) }
func (p *pipeConn) Close() error                       { return errors.Join(p.r.Close(), p.w.Close()) }

func HalfClosePipe() (net.Conn, net.Conn) {
	addr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
	r1, w1 := net.Pipe()
	r2, w2 := net.Pipe()
	return &pipeConn{r: r1, w: w2, addr: addr}, &pipeConn{r: r2, w: w1, addr: addr}
}

type PipeListener struct {
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
	addr   net.Addr
}

func NewPipeListener() *PipeListener {
	return &PipeListener{
		ch:     make(chan net.Conn, 32),
		closed: make(chan struct{}),
		addr:   &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1},
	}
}

func (l *PipeListener) Accept() (net.Conn, error) {
	select {
	case <-l.closed:
		return nil, net.ErrClosed
	default:
	}
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *PipeListener) Close() error {
	l.once.Do(func() {
		close(l.closed)
		for {
			select {
			case c := <-l.ch:
				_ = c.Close()
			default:
				return
			}
		}
	})
	return nil
}

func (l *PipeListener) Addr() net.Addr { return l.addr }

func (l *PipeListener) Dial(ctx context.Context, _, _ string) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case <-l.closed:
		return nil, net.ErrClosed
	default:
	}
	c1, c2 := HalfClosePipe()
	select {
	case l.ch <- c2:
		select {
		case <-l.closed:
			_ = c1.Close()
			_ = c2.Close()
			return nil, net.ErrClosed
		default:
			return c1, nil
		}
	case <-l.closed:
		_ = c1.Close()
		_ = c2.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_ = c1.Close()
		_ = c2.Close()
		return nil, ctx.Err()
	}
}

func LocalHandler(rt *peer.Router) func(*peer.Responder, *peer.Request) {
	return func(w *peer.Responder, r *peer.Request) {
		var selfName string
		if rt.Node != nil {
			selfName = rt.Node.SelfName()
		}
		rt.Serve(peer.Peer{Name: selfName, Local: true}, w, r)
	}
}

func Do(h func(*peer.Responder, *peer.Request), op peer.Op, flags uint8, meta, body []byte) (peer.Reply, error) {
	c1, c2 := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		peer.ServeConn(context.Background(), c2, h, 5*time.Second)
	}()
	rep, err := peer.Call(context.Background(), func(context.Context, string, string) (net.Conn, error) {
		return c1, nil
	}, "pipe", "test", op, flags, meta, body, 5*time.Second)
	_ = c1.Close()
	<-done
	return rep, err
}

func OpenStream(ctx context.Context, h func(*peer.Responder, *peer.Request), op peer.Op, flags uint8, meta, body []byte) (net.Conn, peer.StreamHead, <-chan struct{}, error) {
	c1, c2 := HalfClosePipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		peer.ServeConn(ctx, c2, h, 5*time.Second)
	}()
	conn, head, err := peer.OpenStream(ctx, func(context.Context, string, string) (net.Conn, error) {
		return c1, nil
	}, "pipe", "test", op, flags, meta, body, 5*time.Second)
	if err != nil {
		_ = c1.Close()
		<-done
		return nil, peer.StreamHead{}, nil, err
	}
	return conn, head, done, nil
}

type Server struct {
	Addr     string
	Listener net.Listener
	cancel   context.CancelFunc
	done     chan struct{}
}

func NewServer(h func(*peer.Responder, *peer.Request)) *Server {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic("rpctest.NewServer: " + err.Error())
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = peer.ServeListener(ctx, ln, h, 10*time.Second)
	}()
	return &Server{
		Addr:     ln.Addr().String(),
		Listener: ln,
		cancel:   cancel,
		done:     done,
	}
}

func (s *Server) Dial(ctx context.Context, _, _ string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "tcp", s.Addr)
}

func (s *Server) Close() {
	s.cancel()
	_ = s.Listener.Close()
	<-s.done
}

func NewNode(t testing.TB, selfName, listenAddr, peersText string, dial func(context.Context, string, string) (net.Conn, error)) *peer.Node {
	t.Helper()
	return NewNodeWithGate(t, selfName, listenAddr, peersText, dial, nil)
}

func NewNodeWithGate(t testing.TB, selfName, listenAddr, peersText string, dial func(context.Context, string, string) (net.Conn, error), gate *peer.StreamGate) *peer.Node {
	t.Helper()
	dir := t.TempDir()
	var localIPs []netip.Addr
	if name := strings.ToLower(strings.TrimSpace(selfName)); name != "" {
		selfIP := netip.MustParseAddr("198.51.100.1")
		selfAddr := selfIP.String() + ":0"
		if listenAddr != "" {
			if host, _, err := net.SplitHostPort(listenAddr); err == nil {
				if ip, err := netip.ParseAddr(host); err == nil {
					ip = ip.Unmap()
					if ip.IsValid() && !ip.IsLoopback() && !ip.IsUnspecified() && !ip.IsMulticast() {
						selfIP = ip
						selfAddr = listenAddr
					}
				}
			}
		}
		hasSelf := false
		for line := range strings.SplitSeq(peersText, "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 2 && strings.EqualFold(fields[0], name) {
				hasSelf = true
				host := fields[1]
				if h, _, err := net.SplitHostPort(host); err == nil {
					host = h
				}
				if ip, err := netip.ParseAddr(host); err == nil {
					selfIP = ip.Unmap()
				}
				break
			}
		}
		if !hasSelf {
			peersText = name + " " + selfAddr + "\n" + peersText
		}
		localIPs = []netip.Addr{selfIP}
	}
	if peersText != "" {
		if err := os.WriteFile(peer.PeersPath(dir), []byte(peersText), 0o600); err != nil {
			t.Fatalf("write peers: %v", err)
		}
	}
	n, err := peer.NewNode(peer.Config{
		StateDir:   dir,
		ListenAddr: listenAddr,
		Gate:       gate,
		LocalIPs:   func() ([]netip.Addr, error) { return localIPs, nil },
		Dial:       dial,
		Logf:       t.Logf,
	})
	if err != nil {
		t.Fatalf("peer.NewNode: %v", err)
	}
	t.Cleanup(n.Close)
	return n
}
