package cpu

import (
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/Hojun-Cho/yo/internal/peer"
)

const (
	cpuFrameStdin  byte = 1
	cpuFrameStdout byte = 2
	cpuFrameStderr byte = 3
	cpuFrameResize byte = 4
	cpuFrameSignal byte = 5
	cpuFrameExit   byte = 6

	cpuReadChunkSize   = 32 << 10
	cpuScrollbackCap   = 256 << 10
	cpuMaxHandshake    = 256 << 10
	cpuMaxHandshakeCmd = 4096
	cpuMaxExtraEnv     = 32
	cpuMaxRetainedDone = 16
	cpuMaxLiveSessions = 64
	cpuTermGrace       = 2 * time.Second
)

var errSessionNotFound = errors.New("cpu session not found")

const (
	hsFlagPTY        uint16 = 1 << 0
	hsFlagRequireCwd uint16 = 1 << 1
	hsFlagStageDir   uint16 = 1 << 2
	hsFlagsValidMask        = hsFlagPTY | hsFlagRequireCwd | hsFlagStageDir
)

const (
	respFlagResumed uint8 = 1 << iota
	respFlagPTY
	respFlagStageDir
	respFlagsValidMask = respFlagResumed | respFlagPTY | respFlagStageDir
)

type cpuHandshake struct {
	Session    string
	InstID     string
	Acked      uint32
	Cmd        []string
	Cwd        string
	Term       string
	Caller     string
	PTY        bool
	RequireCwd bool
	WantStage  bool
	Rows       uint16
	Cols       uint16
	ExtraEnv   []string
}

type cpuHandshakeResp struct {
	InstID   string
	Host     string
	StageDir string
	Resumed  bool
	Acked    uint32
	BaseMsg  uint32
	PTY      bool
}

func appendMetaChecked(dst []byte, s string) ([]byte, error) {
	if len(s) > 0xffff {
		return nil, fmt.Errorf("handshake field exceeds 65535 bytes")
	}
	return peer.AppendMeta(dst, s), nil
}

func appendMetaSliceChecked(dst []byte, ss []string) ([]byte, error) {
	if len(ss) > 0xffff {
		return nil, fmt.Errorf("handshake slice exceeds 65535 entries")
	}
	dst = binary.BigEndian.AppendUint16(dst, uint16(len(ss)))
	var err error
	for _, s := range ss {
		if dst, err = appendMetaChecked(dst, s); err != nil {
			return nil, err
		}
	}
	return dst, nil
}

func encodeHandshakeReq(h cpuHandshake) ([]byte, error) {
	if len(h.Cmd) > cpuMaxHandshakeCmd {
		return nil, fmt.Errorf("too many command arguments (%d)", len(h.Cmd))
	}
	if len(h.ExtraEnv) > cpuMaxExtraEnv {
		return nil, fmt.Errorf("too many extra env vars (%d)", len(h.ExtraEnv))
	}
	var flags uint16
	if h.PTY {
		flags |= hsFlagPTY
	}
	if h.RequireCwd {
		flags |= hsFlagRequireCwd
	}
	if h.WantStage {
		flags |= hsFlagStageDir
	}
	buf := make([]byte, 10, 256)
	binary.BigEndian.PutUint16(buf[0:2], flags)
	binary.BigEndian.PutUint16(buf[2:4], h.Rows)
	binary.BigEndian.PutUint16(buf[4:6], h.Cols)
	binary.BigEndian.PutUint32(buf[6:10], h.Acked)
	var err error
	for _, s := range []string{h.Session, h.InstID, h.Cwd, h.Term, h.Caller} {
		if buf, err = appendMetaChecked(buf, s); err != nil {
			return nil, err
		}
	}
	if buf, err = appendMetaSliceChecked(buf, h.Cmd); err != nil {
		return nil, err
	}
	if buf, err = appendMetaSliceChecked(buf, h.ExtraEnv); err != nil {
		return nil, err
	}
	if len(buf) > cpuMaxHandshake {
		return nil, fmt.Errorf("handshake exceeds %d bytes", cpuMaxHandshake)
	}
	return buf, nil
}

func decodeHandshakeReq(body []byte) (cpuHandshake, error) {
	if len(body) < 10 {
		return cpuHandshake{}, errors.New("truncated cpu handshake")
	}
	flags := binary.BigEndian.Uint16(body[0:2])
	if flags&^hsFlagsValidMask != 0 {
		return cpuHandshake{}, fmt.Errorf("unknown cpu handshake flags 0x%x", flags)
	}
	h := cpuHandshake{
		PTY:        flags&hsFlagPTY != 0,
		RequireCwd: flags&hsFlagRequireCwd != 0,
		WantStage:  flags&hsFlagStageDir != 0,
		Rows:       binary.BigEndian.Uint16(body[2:4]),
		Cols:       binary.BigEndian.Uint16(body[4:6]),
		Acked:      binary.BigEndian.Uint32(body[6:10]),
	}
	rest := body[10:]
	var ok bool
	for _, dst := range []*string{&h.Session, &h.InstID, &h.Cwd, &h.Term, &h.Caller} {
		*dst, rest, ok = peer.ReadMeta(rest)
		if !ok {
			return cpuHandshake{}, errors.New("malformed cpu handshake metadata")
		}
	}
	if h.Cmd, rest, ok = peer.ReadMetaSlice(rest); !ok {
		return cpuHandshake{}, errors.New("malformed cpu handshake cmd")
	}
	if len(h.Cmd) > cpuMaxHandshakeCmd {
		return cpuHandshake{}, fmt.Errorf("too many command arguments (%d)", len(h.Cmd))
	}
	if h.ExtraEnv, rest, ok = peer.ReadMetaSlice(rest); !ok {
		return cpuHandshake{}, errors.New("malformed cpu handshake env")
	}
	if len(h.ExtraEnv) > cpuMaxExtraEnv {
		return cpuHandshake{}, fmt.Errorf("too many extra env vars (%d)", len(h.ExtraEnv))
	}
	if len(rest) != 0 {
		return cpuHandshake{}, errors.New("trailing bytes in cpu handshake")
	}
	return h, nil
}

func encodeHandshakeResp(r cpuHandshakeResp) ([]byte, error) {
	var flags uint8
	if r.Resumed {
		flags |= respFlagResumed
	}
	if r.PTY {
		flags |= respFlagPTY
	}
	if r.StageDir != "" {
		flags |= respFlagStageDir
	}
	buf := make([]byte, 9, 64)
	buf[0] = flags
	binary.BigEndian.PutUint32(buf[1:5], r.Acked)
	binary.BigEndian.PutUint32(buf[5:9], r.BaseMsg)
	buf, err := appendMetaChecked(buf, r.InstID)
	if err != nil {
		return nil, err
	}
	buf, err = appendMetaChecked(buf, r.Host)
	if err != nil {
		return nil, err
	}
	if r.StageDir != "" {
		buf, err = appendMetaChecked(buf, r.StageDir)
		if err != nil {
			return nil, err
		}
	}
	if len(buf) > cpuMaxHandshake {
		return nil, fmt.Errorf("handshake response exceeds %d bytes", cpuMaxHandshake)
	}
	return buf, nil
}

func decodeHandshakeResp(body []byte) (cpuHandshakeResp, error) {
	if len(body) < 9 {
		return cpuHandshakeResp{}, errors.New("truncated cpu handshake response")
	}
	flags := body[0]
	if flags&^respFlagsValidMask != 0 {
		return cpuHandshakeResp{}, fmt.Errorf("unknown cpu handshake response flags 0x%x", flags)
	}
	r := cpuHandshakeResp{
		Resumed: flags&respFlagResumed != 0,
		PTY:     flags&respFlagPTY != 0,
		Acked:   binary.BigEndian.Uint32(body[1:5]),
		BaseMsg: binary.BigEndian.Uint32(body[5:9]),
	}
	var ok bool
	r.InstID, body, ok = peer.ReadMeta(body[9:])
	if !ok {
		return cpuHandshakeResp{}, errors.New("malformed cpu handshake response metadata")
	}
	r.Host, body, ok = peer.ReadMeta(body)
	if !ok {
		return cpuHandshakeResp{}, errors.New("malformed cpu handshake response host")
	}
	if flags&respFlagStageDir != 0 {
		r.StageDir, body, ok = peer.ReadMeta(body)
		if !ok || r.StageDir == "" {
			return cpuHandshakeResp{}, errors.New("malformed cpu handshake response stage dir")
		}
	}
	if len(body) != 0 {
		return cpuHandshakeResp{}, errors.New("trailing bytes in cpu handshake response")
	}
	return r, nil
}

func encodeResize(rows, cols uint16) []byte {
	var b [4]byte
	binary.BigEndian.PutUint16(b[0:2], rows)
	binary.BigEndian.PutUint16(b[2:4], cols)
	return b[:]
}

func decodeResize(p []byte) (rows, cols uint16, ok bool) {
	if len(p) != 4 {
		return 0, 0, false
	}
	return binary.BigEndian.Uint16(p[0:2]), binary.BigEndian.Uint16(p[2:4]), true
}

func encodeExit(code int32) []byte {
	var out [4]byte
	binary.BigEndian.PutUint32(out[:], uint32(code))
	return out[:]
}

func decodeExit(p []byte) (code int, ok bool) {
	if len(p) != 4 {
		return 1, false
	}
	return int(int32(binary.BigEndian.Uint32(p))), true
}

func encodePeerSessions(list []PeerSessions) []byte {
	n := min(len(list), 0xffff)
	buf := binary.BigEndian.AppendUint16(make([]byte, 0, 2+n*32), uint16(n))
	for _, ps := range list[:n] {
		buf = peer.AppendMeta(buf, truncateUTF8(ps.Peer, 0xffff))
		var errMsg string
		if ps.Err != nil {
			errMsg = truncateUTF8(ps.Err.Error(), 0xffff)
		}
		buf = peer.AppendMeta(buf, errMsg)
		m := min(len(ps.Lines), 0xffff)
		buf = binary.BigEndian.AppendUint16(buf, uint16(m))
		for _, ln := range ps.Lines[:m] {
			buf = peer.AppendMeta(buf, truncateUTF8(ln, 0xffff))
		}
	}
	return buf
}

func decodePeerSessions(raw []byte) ([]PeerSessions, error) {
	if len(raw) < 2 {
		return nil, errors.New("truncated peer sessions")
	}
	n := int(binary.BigEndian.Uint16(raw[:2]))
	rest := raw[2:]
	if n > len(rest)/6 {
		return nil, errors.New("malformed peer sessions count")
	}
	out := make([]PeerSessions, n)
	for i := range n {
		var name, errMsg string
		var lines []string
		var ok bool
		if name, rest, ok = peer.ReadMeta(rest); !ok {
			return nil, errors.New("malformed peer session name")
		}
		if errMsg, rest, ok = peer.ReadMeta(rest); !ok {
			return nil, errors.New("malformed peer session error")
		}
		if lines, rest, ok = peer.ReadMetaSlice(rest); !ok {
			return nil, errors.New("malformed peer session lines")
		}
		ps := PeerSessions{Peer: name, Lines: lines}
		if errMsg != "" {
			ps.Err = errors.New(errMsg)
		}
		out[i] = ps
	}
	if len(rest) != 0 {
		return nil, errors.New("trailing bytes in peer sessions")
	}
	return out, nil
}
