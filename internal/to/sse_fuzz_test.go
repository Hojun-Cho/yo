package to

import (
	"bytes"
	"strings"
	"testing"
	"testing/iotest"
	"unicode/utf8"
)

func FuzzParseSSE(f *testing.F) {
	f.Add([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	f.Add([]byte("event: error\ndata: {\"message\":\"rate limit\"}\n\n"))
	f.Add([]byte("data: {\"error\":{\"message\":\"overloaded\"}}\n\n"))
	f.Add([]byte(": keepalive\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"a\"}},{\"index\":1,\"delta\":{\"content\":\"b\"}}]}\n\ndata: [DONE]\n\n"))
	f.Add([]byte("data: \"not-json-obj\"\n\n"))
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > 64<<10 {
			return
		}
		var whole strings.Builder
		err1 := parseSSE(bytes.NewReader(raw), nil, func(s string) error {
			whole.WriteString(s)
			return nil
		})
		var oneByte strings.Builder
		err2 := parseSSE(iotest.OneByteReader(bytes.NewReader(raw)), nil, func(s string) error {
			oneByte.WriteString(s)
			return nil
		})
		if (err1 == nil) != (err2 == nil) || whole.String() != oneByte.String() {
			t.Fatalf("OneByteReader mismatch: whole=(%q, %v) oneByte=(%q, %v)", whole.String(), err1, oneByte.String(), err2)
		}
		if err1 == nil {
			out := whole.String()
			if strings.TrimSpace(out) == "" {
				t.Fatalf("parseSSE succeeded with blank output for %q", raw)
			}
			if !utf8.ValidString(out) {
				t.Fatalf("parseSSE emitted invalid UTF-8 %q", out)
			}
		}
	})
}
