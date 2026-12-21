package cpu

import (
	"bytes"

	"github.com/Hojun-Cho/yo/internal/wirepath"
)

const maxOSCCwdBytes = 8192

type oscState uint8

const (
	oscText oscState = iota
	oscIntro
	oscURI
	oscURIEsc
)

var osc7Intro = [4]byte{0x1b, ']', '7', ';'}

type cwdFilter struct {
	state                                        oscState
	held                                         []byte
	peer, peerHost, self, peerOS, host, selfHome string
	seen                                         bool
}

func (f *cwdFilter) process(in, out []byte) []byte {
	out = out[:0]
	for i := 0; i < len(in); {
		if f.state == oscText {
			esc := bytes.IndexByte(in[i:], 0x1b)
			if esc < 0 {
				return append(out, in[i:]...)
			}
			out = append(out, in[i:i+esc]...)
			f.held = append(f.held[:0], 0x1b)
			f.state = oscIntro
			i += esc + 1
			continue
		}
		b := in[i]
		switch f.state {
		case oscIntro:
			if b == osc7Intro[len(f.held)] {
				f.held = append(f.held, b)
				if len(f.held) == len(osc7Intro) {
					f.state = oscURI
				}
				i++
				continue
			}
			out = append(out, f.held...)
			f.held = f.held[:0]
			f.state = oscText
		case oscURI:
			if b == 0x07 {
				out = f.finish(f.held[len(osc7Intro):], "\x07", 0x07, out)
				i++
				continue
			}
			if b == 0x1b {
				f.held = append(f.held, b)
				f.state = oscURIEsc
				i++
				continue
			}
			if b < 0x20 || b == 0x7f || len(f.held) >= maxOSCCwdBytes {
				out = append(out, f.held...)
				f.held = f.held[:0]
				f.state = oscText
				continue
			}
			f.held = append(f.held, b)
			i++
		case oscURIEsc:
			if b == '\\' {
				out = f.finish(f.held[len(osc7Intro):len(f.held)-1], "\x1b\\", '\\', out)
				i++
				continue
			}
			out = append(out, f.held[:len(f.held)-1]...)
			f.held = append(f.held[:0], 0x1b)
			f.state = oscIntro
		}
	}
	return out
}

func (f *cwdFilter) finish(uriBytes []byte, term string, rawEnd byte, out []byte) []byte {
	f.seen = true
	raw := string(uriBytes)
	remotePath, ok := wirepath.ParseOSC7URI(raw, f.peer)
	if !ok && f.peerHost != "" {
		remotePath, ok = wirepath.ParseOSC7URI(raw, f.peerHost)
	}
	if ok {
		if localPath, ok := wirepath.PeerToLocal(remotePath, f.peer, f.self, f.peerOS, f.selfHome); ok {
			if uri, ok := wirepath.FormatFileURI(f.host, localPath); ok {
				out = append(out, "\x1b]7;"...)
				out = append(out, uri...)
				out = append(out, term...)
				f.held = f.held[:0]
				f.state = oscText
				return out
			}
		}
	}
	out = append(out, f.held...)
	out = append(out, rawEnd)
	f.held = f.held[:0]
	f.state = oscText
	return out
}

func (f *cwdFilter) end(out []byte, localCwd string) []byte {
	if len(f.held) > 0 {
		out = append(out, f.held...)
		f.held = f.held[:0]
		f.state = oscText
	}
	if f.seen && localCwd != "" {
		if uri, ok := wirepath.FormatFileURI(f.host, localCwd); ok {
			out = append(out, "\x1b]7;"...)
			out = append(out, uri...)
			out = append(out, "\x1b\\"...)
		}
	}
	return out
}
