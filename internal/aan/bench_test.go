package aan_test

import (
	"net"
	"testing"

	"github.com/Hojun-Cho/yo/internal/aan"
)

func BenchmarkEndpointRoundTrip(b *testing.B) {
	srv := aan.New(aan.Config{})
	cli := aan.New(aan.Config{})
	c1, c2 := net.Pipe()
	done1 := make(chan struct{})
	done2 := make(chan struct{})
	recvCh := make(chan int, 64)
	go func() {
		defer close(done1)
		_ = srv.ServeResume(c1, 0, nil, nil, noopFrame)
	}()
	go func() {
		defer close(done2)
		_ = cli.ServeResume(c2, 0, nil, nil, func(_ byte, payload []byte) aan.FrameAction {
			recvCh <- len(payload)
			return aan.FrameContinue
		})
	}()
	b.Cleanup(func() {
		srv.Close()
		cli.Close()
		_ = c1.Close()
		_ = c2.Close()
		for {
			select {
			case <-done1:
				<-done2
				return
			case <-recvCh:
			}
		}
	})

	payload := make([]byte, 32<<10)
	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for b.Loop() {
		if _, err := srv.SendFrame(1, payload); err != nil {
			b.Fatal(err)
		}
		if n := <-recvCh; n != len(payload) {
			b.Fatalf("recv %d, want %d", n, len(payload))
		}
	}
	b.StopTimer()
}
