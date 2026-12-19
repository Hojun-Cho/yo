//go:build !windows

package fwd

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/peer/rpctest"
	"github.com/Hojun-Cho/yo/internal/proto"
	"github.com/Hojun-Cho/yo/internal/sys"
)

func TestUnixProtectedSocketsAndNonSocketCollision(t *testing.T) {
	t.Parallel()
	protDir, err := os.MkdirTemp("", "yp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(protDir) })

	yoSock := filepath.Join(protDir, "yo.sock")
	ln, err := net.Listen("unix", yoSock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	workDir, err := os.MkdirTemp("", "yw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(workDir) })

	linkToSock := filepath.Join(workDir, "alias.sock")
	if err := os.Symlink(yoSock, linkToSock); err != nil {
		t.Fatal(err)
	}
	hardToSock := filepath.Join(workDir, "hard.sock")
	if err := os.Link(yoSock, hardToSock); err != nil {
		t.Fatal(err)
	}
	linkToDir := filepath.Join(workDir, "dirlink")
	if err := os.Symlink(protDir, linkToDir); err != nil {
		t.Fatal(err)
	}
	otherSock := filepath.Join(workDir, "other.sock")

	for _, target := range []string{
		yoSock,
		filepath.Join(protDir, "nfs.sock"),
		linkToSock,
		hardToSock,
		filepath.Join(linkToDir, "yo.sock"),
	} {
		if !isProtectedUnixSock(target, protDir) {
			t.Errorf("isProtectedUnixSock(%q, %q) = false, want true", target, protDir)
		}
	}
	if isProtectedUnixSock(otherSock, protDir) {
		t.Errorf("isProtectedUnixSock(%q, %q) = true, want false", otherSock, protDir)
	}

	var gate peer.StreamGate
	t.Cleanup(gate.Close)
	rt := &peer.Router{}
	NewServer(&gate).RegisterHandlers(rt)
	servePeer := func(w *peer.Responder, r *peer.Request) {
		rt.Serve(peer.Peer{Name: "box"}, w, r)
	}

	defaultDir := filepath.Dir(sys.DefaultSocketPath())
	for _, target := range []string{
		"unix:" + sys.DefaultSocketPath(),
		"unix:" + filepath.Join(defaultDir, "nfs.sock"),
	} {
		if c, _, done, err := rpctest.OpenStream(context.Background(), servePeer, peer.OpNetDial, 0, peer.AppendMeta(nil, target), nil); err == nil {
			_ = c.Close()
			<-done
			t.Errorf("OpNetDial(%q) succeeded, want StatusBadRequest", target)
		} else if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusBadRequest {
			t.Errorf("OpNetDial(%q) = %v, want StatusBadRequest", target, err)
		}
	}

	regFile := filepath.Join(workDir, "regular.txt")
	if err := os.WriteFile(regFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = RunClients(context.Background(), filepath.Join(workDir, "cli.sock"), "box", []string{"unix:" + regFile + ":8080"}, io.Discard)
	if _, ok := errors.AsType[proto.InputError](err); !ok {
		t.Errorf("RunClients over regular file err = %#v, want proto.InputError", err)
	}
	if b, rerr := os.ReadFile(regFile); rerr != nil || string(b) != "keep" {
		t.Errorf("regular file after collision = (%q, %v), want keep", b, rerr)
	}
}
