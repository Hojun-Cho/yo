package aan_test

import (
	"io"
	"net"
	"testing"

	"github.com/Hojun-Cho/yo/internal/aan"
)

func FuzzAANStream(f *testing.F) {
	f.Add(encodeWireFrame(wireFrame{flags: wireKindData, typ: typData, msg: 0, ack: 0, data: []byte("hello")}), uint8(0), uint8(0))
	f.Add(encodeWireFrame(wireFrame{flags: wireKindCtrl, typ: typSignal, msg: 0, ack: 1, data: []byte("INT")}), uint8(3), uint8(0))
	f.Add(encodeWireFrame(wireFrame{flags: wireKindPing, ack: 0}), uint8(0), uint8(0))
	f.Add(encodeWireFrame(wireFrame{flags: wireKindAck, ack: 2}), uint8(1), uint8(2))
	f.Add([]byte{0xff, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0}, uint8(0), uint8(0))

	f.Fuzz(func(t *testing.T, raw []byte, split uint8, actionMode uint8) {
		if len(raw) > 32<<10 {
			return
		}
		ep := aan.New(aan.Config{
			OnControl: func(byte, []byte) {},
		})
		defer ep.Close()
		_, _ = ep.SendFrame(typData, []byte("a"))
		_, _ = ep.SendFrame(typData, []byte("b"))

		c, s := net.Pipe()
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = ep.ServeResume(s, 0, nil, nil, func(byte, []byte) aan.FrameAction {
				switch actionMode % 3 {
				case 1:
					return aan.FrameStop
				case 2:
					return aan.FrameReject
				default:
					return aan.FrameContinue
				}
			})
		}()
		drainDone := make(chan struct{})
		go func() {
			defer close(drainDone)
			_, _ = io.Copy(io.Discard, c)
		}()

		step := int(split)
		if step == 0 || step >= len(raw) {
			_, _ = c.Write(raw)
		} else {
			for i := 0; i < len(raw); i += step {
				end := min(i+step, len(raw))
				if _, err := c.Write(raw[i:end]); err != nil {
					break
				}
			}
		}
		_ = c.Close()
		<-done
		<-drainDone
	})
}
