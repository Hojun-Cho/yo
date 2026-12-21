package cpu

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/Hojun-Cho/yo/internal/aan"
	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/proto"
)

// Config holds dependencies for a CPU session Server.
type Config struct {
	Node      *peer.Node
	Gate      *peer.StreamGate
	MountRoot func() string
	StageRoot string
}

// Server manages anonymous and persistent remote CPU sessions over aan.
type Server struct {
	b         *peer.Node
	gate      *peer.StreamGate
	mountRoot func() string
	stageRoot string

	mu       sync.Mutex
	sessions map[string]*cpuSession
	spawning map[string]struct{}
	spawnWG  sync.WaitGroup
	closed   bool

	closeOnce sync.Once
}

// NewServer constructs a CPU session Server from cfg.
func NewServer(cfg Config) *Server {
	var stageRoot string
	if cfg.StageRoot != "" {
		stageRoot = filepath.Clean(cfg.StageRoot)
	}
	return &Server{
		b:         cfg.Node,
		gate:      cfg.Gate,
		mountRoot: cfg.MountRoot,
		stageRoot: stageRoot,
	}
}

// SweepStageRoot clears stale stage directories from a prior daemon run.
// Callers must invoke it only after establishing daemon exclusivity.
func (s *Server) SweepStageRoot() error {
	if s.stageRoot == "" {
		return nil
	}
	if err := os.RemoveAll(s.stageRoot); err != nil {
		return err
	}
	return os.MkdirAll(s.stageRoot, 0o700)
}

func (s *Server) OnRouteChange() {
	s.mu.Lock()
	endpoints := make([]*aan.Endpoint, 0, len(s.sessions))
	for _, sess := range s.sessions {
		if sess.state.attached() {
			endpoints = append(endpoints, sess.aan)
		}
	}
	s.mu.Unlock()
	for _, ep := range endpoints {
		ep.Probe()
	}
}

func (s *Server) Close() {
	s.closeOnce.Do(s.closeAllCPUSessions)
}

func (s *Server) RegisterHandlers(rt *peer.Router) {
	rt.Handle(peer.OpCPUList, peer.RouteAuto, 0, s.serveList)
	rt.Handle(peer.OpCPUKill, peer.RouteAuto, 0, s.serveKill)
	rt.Handle(peer.OpCPU, peer.RouteAuto|peer.RouteResume, peer.FlagStream, s.serveCPU)
}

func (s *Server) serveList(caller peer.Peer, w *peer.Responder, r *peer.Request) {
	if caller.Local && r.Target == "" {
		nm := s.b.Net()
		selfHost := peer.SelfHostName(nm)
		peers := peer.DialablePeers(nm)
		res := make([]PeerSessions, 1+len(peers))
		res[0] = PeerSessions{Peer: selfHost, Lines: proto.SplitTSVLines([]byte(s.formatSessionsTSV()))}
		var wg sync.WaitGroup
		for i, p := range peers {
			wg.Add(1)
			go func(idx int, p peer.Peer) {
				defer wg.Done()
				qctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
				defer cancel()
				rep, err := peer.Call(qctx, s.b.DialPeer, "tcp", p.Addr, peer.OpCPUList, 0, nil, nil, 3*time.Second)
				if err != nil {
					if errors.Is(err, context.DeadlineExceeded) && r.Context().Err() == nil {
						err = errors.New("unreachable (timeout)")
					}
					res[idx] = PeerSessions{Peer: p.Name, Err: err}
					return
				}
				res[idx] = PeerSessions{Peer: p.Name, Lines: proto.SplitTSVLines(rep.Body)}
			}(i+1, p)
		}
		wg.Wait()
		w.OK(0, nil, encodePeerSessions(res))
		return
	}
	w.OK(0, nil, []byte(s.formatSessionsTSV()))
}

func (s *Server) serveKill(_ peer.Peer, w *peer.Responder, r *peer.Request) {
	if len(r.Body) != 0 {
		w.Error(peer.StatusBadRequest, "unexpected body")
		return
	}
	var name string
	if !peer.ReadMetaExact(r.Meta, &name) {
		w.Error(peer.StatusBadRequest, "malformed cpu kill meta")
		return
	}
	name = strings.TrimSpace(name)
	if !proto.ValidSessionTarget(name) {
		w.Error(peer.StatusBadRequest, fmt.Sprintf("invalid session name %q", name))
		return
	}
	if err := s.killSession(name); err != nil {
		w.Error(rpcStatus(err), err.Error())
		return
	}
	w.OK(0, nil, nil)
}

func (s *Server) serveCPU(caller peer.Peer, w *peer.Responder, r *peer.Request) {
	if len(r.Meta) != 0 {
		w.Error(peer.StatusBadRequest, "unexpected cpu meta")
		return
	}
	req, err := decodeHandshakeReq(r.Body)
	if err != nil {
		w.Error(peer.StatusBadRequest, err.Error())
		return
	}
	if s.gate.Paused() {
		w.Error(peer.StatusUnavailable, "node is paused")
		return
	}

	var replyPeer string
	if caller.Local {
		replyPeer = cmp.Or(caller.Name, s.b.SelfName())
		if r.Target != "" {
			req.WantStage = false
		}
	}

	var (
		hc      net.Conn
		untrack func()
	)
	defer func() {
		if untrack != nil {
			untrack()
		}
		if hc != nil {
			_ = hc.Close()
		}
	}()
	accept := func(resp cpuHandshakeResp) (net.Conn, error) {
		resp.Host, _ = os.Hostname()
		extra, err := encodeHandshakeResp(resp)
		if err != nil {
			w.Error(peer.StatusInternal, err.Error())
			return nil, err
		}
		if s.gate.Paused() {
			w.Error(peer.StatusUnavailable, "node is paused")
			return nil, errors.New("node is paused")
		}
		c, err := w.AcceptStream(peer.PackStreamMeta(replyPeer, runtime.GOOS, extra))
		if err != nil {
			return nil, err
		}
		u, ok := s.gate.TrackPeer(c, caller.IP)
		if !ok {
			return nil, errors.New("node is paused")
		}
		hc, untrack = c, u
		return c, nil
	}
	s.serveCPUSession(w, accept, caller.Name, caller.Local, req)
}

func rpcStatus(err error) peer.Status {
	if errors.Is(err, errSessionNotFound) {
		return peer.StatusNotFound
	}
	if _, ok := errors.AsType[proto.InputError](err); ok {
		return peer.StatusBadRequest
	}
	return peer.StatusInternal
}
