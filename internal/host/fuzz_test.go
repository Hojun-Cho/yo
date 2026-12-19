package host

import (
	"reflect"
	"testing"
)

func FuzzDecodeWakeResult(f *testing.F) {
	f.Add(encodeWakeResult(WakeResult{
		MACs:   []string{"00:11:22:33:44:55"},
		Relays: []string{"self", "box"},
		Errors: []string{"nas: timeout"},
	}))
	f.Add(encodeWakeResult(WakeResult{}))
	f.Add([]byte{0xff, 0xff})

	f.Fuzz(func(t *testing.T, data []byte) {
		r, err := DecodeWakeResult(data)
		if err != nil {
			return
		}
		r2, err := DecodeWakeResult(encodeWakeResult(r))
		if err != nil {
			t.Fatalf("round-trip decode failed: %v", err)
		}
		if !reflect.DeepEqual(r, r2) {
			t.Fatalf("round-trip mismatch:\n1: %+v\n2: %+v", r, r2)
		}
	})
}
