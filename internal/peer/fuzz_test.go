package peer

import (
	"bytes"
	"reflect"
	"testing"

	"github.com/Hojun-Cho/yo/internal/wirepath"
)

func FuzzDecodeHead(f *testing.F) {
	var hdr [HeadSize]byte
	encodeHead(&hdr, uint8(OpWoL), FlagStream, 12, 34)
	f.Add(hdr[:])
	f.Add([]byte("Y3\x01\x00\xff\xff\x00\x00\x00\x01"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) < HeadSize {
			return
		}
		var b [HeadSize]byte
		copy(b[:], data[:HeadSize])
		code, flags, metaLen, bodyLen, ok := decodeHead(b)
		if !ok {
			return
		}
		var out [HeadSize]byte
		encodeHead(&out, code, flags, metaLen, bodyLen)
		if out != b {
			t.Fatalf("round-trip mismatch: %x != %x", out, b)
		}
	})
}

func FuzzReadMetaSlice(f *testing.F) {
	f.Add(AppendMetaSlice(nil, []string{"a", "", "bc"}))
	f.Add([]byte{0xff, 0xff})
	f.Fuzz(func(t *testing.T, data []byte) {
		ss, rest, ok := ReadMetaSlice(data)
		if !ok {
			return
		}
		re := AppendMetaSlice(nil, ss)
		if !bytes.Equal(re, data[:len(data)-len(rest)]) {
			t.Fatalf("re-encoded slice mismatch")
		}
	})
}

func FuzzParsePeersFile(f *testing.F) {
	f.Add([]byte("box 10.0.0.2 AA-BB-CC-DD-EE-FF,10:22:33:44:55:66\ndesktop 10.0.0.3:9420 # hi\n"))
	f.Add([]byte("# empty\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		entries, err := parsePeersFile(data)
		if err != nil {
			return
		}
		for _, e := range entries {
			if !wirepath.ValidPeerName(e.Name) || !e.IP.IsValid() || e.Addr == "" {
				t.Fatalf("parsePeersFile returned invalid entry %+v", e)
			}
		}
		re, err := parsePeersFile(formatPeersFile(entries))
		if err != nil {
			t.Fatalf("formatPeersFile round-trip parse failed: %v", err)
		}
		if !reflect.DeepEqual(entries, re) {
			t.Fatalf("formatPeersFile round-trip mismatch:\n1: %+v\n2: %+v", entries, re)
		}
	})
}
