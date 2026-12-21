package host

import (
	"context"
	"errors"
	"net"

	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/proto"
)

type forbiddenError string

func (e forbiddenError) Error() string { return string(e) }

// Config holds dependencies for a host Server.
type Config struct {
	Node      *peer.Node
	Gate      *peer.StreamGate
	MountRoot func() string
}

// Server implements stateless host RPCs (wake, open, clip).
type Server struct {
	b         *peer.Node
	gate      *peer.StreamGate
	mountRoot func() string
}

// NewServer constructs a host Server from cfg.
func NewServer(cfg Config) *Server {
	return &Server{
		b:         cfg.Node,
		gate:      cfg.Gate,
		mountRoot: cfg.MountRoot,
	}
}

// RegisterHandlers registers host RPC handlers on rt.
func (d *Server) RegisterHandlers(rt *peer.Router) {
	rt.Handle(peer.OpWoL, peer.RouteBoth|peer.RouteTarget, 0, d.serveWoL)
	rt.Handle(peer.OpOpen, peer.RouteBoth|peer.RouteTarget, peer.FlagReveal, d.servePlumb)
	rt.Handle(peer.OpSnarf, peer.RouteAuto, peer.FlagWrite, d.serveSnarf)
}

func (d *Server) dialPeer(ctx context.Context, network, addr string) (net.Conn, error) {
	dctx, cancel := context.WithTimeout(ctx, proto.DialTimeout)
	defer cancel()
	return d.b.DialPeer(dctx, network, addr)
}

func hostErrRPCStatus(err error) peer.Status {
	if errors.Is(err, errSnarfTooLarge) {
		return peer.StatusTooLarge
	}
	if _, ok := errors.AsType[forbiddenError](err); ok {
		return peer.StatusForbidden
	}
	if _, ok := errors.AsType[proto.InputError](err); ok {
		return peer.StatusBadRequest
	}
	return peer.StatusInternal
}
