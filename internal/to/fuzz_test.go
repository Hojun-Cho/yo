package to_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/Hojun-Cho/yo/internal/to"
)

func FuzzCleanWrap(f *testing.F) {
	f.Add("  hello\n  world\n", "안녕\n세계")
	f.Add("a\r\nb\r\n", "x\ny")
	f.Add("│ col │", "\n  │ 열 │ \n")
	f.Add("    a\n      b", "x\n  y")
	f.Add("    a\n  b", "  x\ny")
	f.Add("\n  a\n\n  b\n\n", "x\n\ny")
	f.Fuzz(func(t *testing.T, in, out string) {
		cleaned, wrap := to.Clean(in)
		if cleaned != "" {
			if cleaned2, _ := to.Clean(cleaned); cleaned2 != cleaned {
				t.Fatalf("Clean not idempotent: Clean(%q) = %q, then %q", in, cleaned, cleaned2)
			}
		}

		for _, sample := range []string{out, cleaned} {
			var whole bytes.Buffer
			w1 := to.NewWrapStream(&whole, wrap)
			_, err1 := w1.Write([]byte(sample))
			if err1 == nil {
				err1 = w1.Flush()
			}
			if err1 == nil {
				err1 = w1.Flush()
			}

			var streamed bytes.Buffer
			w2 := to.NewWrapStream(&streamed, wrap)
			var err2 error
			for i := range len(sample) {
				if _, err2 = w2.Write([]byte{sample[i]}); err2 != nil {
					break
				}
			}
			if err2 == nil {
				err2 = w2.Flush()
			}
			if err2 == nil {
				err2 = w2.Flush()
			}

			if (err1 == nil) != (err2 == nil) {
				t.Fatalf("error mismatch: whole=%v 1-byte=%v (in=%q, sample=%q)", err1, err2, in, sample)
			}
			if err1 == nil && streamed.String() != whole.String() {
				t.Fatalf("1-byte stream %q != whole %q (in=%q, sample=%q)", streamed.String(), whole.String(), in, sample)
			}
		}
	})
}

func FuzzParseConfig(f *testing.F) {
	f.Add("# comment\nurl https://openrouter.ai/api/v1\nmodel m\nkey k\nparam temperature null\n")
	f.Add("param reasoning {\"enabled\":false}\n")
	f.Add("unknown x\n")
	f.Add("param model \"x\"\n")
	f.Add("param stream false\n")
	f.Fuzz(func(t *testing.T, raw string) {
		cfg, err := to.ParseConfig(strings.NewReader(raw))
		if err != nil {
			return
		}
		for _, reserved := range []string{"model", "stream", "messages"} {
			if _, ok := cfg.Params[reserved]; ok {
				t.Fatalf("reserved param %s accepted for %q", reserved, raw)
			}
		}
	})
}
