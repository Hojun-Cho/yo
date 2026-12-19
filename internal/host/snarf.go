package host

import (
	"errors"
	"fmt"

	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/proto"
)

var errSnarfTooLarge = errors.New("clipboard data too large")

func snarfTooLargeErr(max int) error {
	return fmt.Errorf("%w (max %d bytes)", errSnarfTooLarge, max)
}

// checkSnarf validates clipboard text, returning the status for bad data.
func checkSnarf(data []byte, bad peer.Status) (peer.Status, error) {
	if len(data) > proto.MaxSnarfBytes {
		return peer.StatusTooLarge, snarfTooLargeErr(proto.MaxSnarfBytes)
	}
	if err := proto.ValidateSnarf(data); err != nil {
		return bad, err
	}
	return 0, nil
}

func validateSnarfBody(write bool, body []byte) (peer.Status, error) {
	if !write {
		if len(body) != 0 {
			return peer.StatusBadRequest, errors.New("unexpected body on clipboard read")
		}
		return 0, nil
	}
	if len(body) == 0 {
		return peer.StatusBadRequest, errors.New("empty clipboard input")
	}
	return checkSnarf(body, peer.StatusBadRequest)
}

func (d *Server) serveSelfSnarf(w *peer.Responder, r *peer.Request, write bool) {
	if write {
		if err := platformSnarfWrite(r.Context(), r.Body); err != nil {
			w.Error(hostErrRPCStatus(err), err.Error())
			return
		}
		w.OK(0, nil, nil)
		return
	}
	data, err := platformSnarfRead(r.Context())
	if err != nil {
		w.Error(hostErrRPCStatus(err), err.Error())
		return
	}
	if st, err := checkSnarf(data, peer.StatusInternal); err != nil {
		w.Error(st, err.Error())
		return
	}
	w.OK(0, nil, data)
}

func (d *Server) serveSnarf(_ peer.Peer, w *peer.Responder, r *peer.Request) {
	write := r.Flags&peer.FlagWrite != 0
	if len(r.Meta) > 0 {
		w.Error(peer.StatusBadRequest, "invalid snarf meta")
		return
	}
	if st, err := validateSnarfBody(write, r.Body); err != nil {
		w.Error(st, err.Error())
		return
	}
	d.serveSelfSnarf(w, r, write)
}
