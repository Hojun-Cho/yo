package cpu

import (
	"bytes"
	"context"
	"testing"
)

func TestCPUEscapeFilter(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		chunks   []string
		wantOut  string
		wantDet  bool
		wantHelp bool
	}{
		{
			name:    "detach_at_start",
			chunks:  []string{"~."},
			wantDet: true,
		},
		{
			name:    "detach_split_chunks_after_cr",
			chunks:  []string{"ls\r", "~", "."},
			wantOut: "ls\r",
			wantDet: true,
		},
		{
			name:    "detach_after_lf",
			chunks:  []string{"hi\n~.ignored"},
			wantOut: "hi\n",
			wantDet: true,
		},
		{
			name:    "literal_tilde_midline",
			chunks:  []string{"echo ~.\n"},
			wantOut: "echo ~.\n",
		},
		{
			name:    "double_tilde_sends_one",
			chunks:  []string{"~~."},
			wantOut: "~.",
		},
		{
			name:     "help_keeps_line_start",
			chunks:   []string{"~?", "~."},
			wantDet:  true,
			wantHelp: true,
		},
		{
			name:    "unknown_escape_passes_through",
			chunks:  []string{"~x~."},
			wantOut: "~x~.",
		},
		{
			name:    "tilde_newline_rearms_line_start",
			chunks:  []string{"~\n~."},
			wantOut: "~\n",
			wantDet: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var f cpuEscapeFilter
			var got []byte
			var scratch []byte
			var detached, help bool
			for _, ch := range tc.chunks {
				out, d, h := f.process([]byte(ch), scratch)
				got = append(got, out...)
				if h {
					help = true
				}
				if d {
					detached = true
					break
				}
			}
			if string(got) != tc.wantOut || detached != tc.wantDet || help != tc.wantHelp {
				t.Errorf("got (%q, detach=%v, help=%v), want (%q, detach=%v, help=%v)",
					string(got), detached, help, tc.wantOut, tc.wantDet, tc.wantHelp)
			}
		})
	}
}

func TestStdinQueue(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	q := newStdinQueue()
	if q.enqueue([]byte("hello ")) || q.enqueue([]byte("world")) {
		t.Fatal("enqueue warned unexpectedly")
	}
	chunk, ok := q.next(ctx, nil)
	if !ok || string(chunk) != "hello world" {
		t.Fatalf("next = (%q, %v), want (\"hello world\", true)", chunk, ok)
	}

	full := bytes.Repeat([]byte("a"), maxClientStdinQueue)
	if q.enqueue(full) {
		t.Fatal("exact-capacity enqueue warned")
	}
	if !q.enqueue([]byte("b")) {
		t.Fatal("overflow enqueue did not warn")
	}
	if q.enqueue([]byte("c")) {
		t.Fatal("second overflow enqueue warned twice")
	}
	chunk, ok = q.next(ctx, chunk)
	if !ok || len(chunk) != maxClientStdinQueue {
		t.Fatalf("dequeued len = %d (ok=%v), want %d", len(chunk), ok, maxClientStdinQueue)
	}
	if q.enqueue(full) {
		t.Fatal("refill enqueue warned")
	}
	if !q.enqueue([]byte("d")) {
		t.Fatal("overflow after dequeue did not warn again")
	}
	q.close()
	if q.enqueue([]byte("after-close")) {
		t.Fatal("enqueue after close warned")
	}
	chunk, ok = q.next(ctx, chunk)
	if !ok || len(chunk) != maxClientStdinQueue {
		t.Fatalf("drain after close = (%d, %v), want (%d, true)", len(chunk), ok, maxClientStdinQueue)
	}
	if _, ok := q.next(ctx, chunk); ok {
		t.Fatal("next after close returned ok=true")
	}
	q.drainCleanup()
	if q.enqueue([]byte("after-done")) {
		t.Fatal("enqueue after drainCleanup warned")
	}
}

func TestPrependWinLocalBin(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		home, pathEnv, want string
	}{
		{`C:\Users\alice`, `C:\Windows\System32;C:\Go\bin`, `C:\Users\alice\.local\bin;C:\Users\alice\go\bin;C:\Windows\System32;C:\Go\bin`},
		{`C:\Users\alice\`, `C:\Windows;c:\users\ALICE\.local\bin\;C:\Users\Alice\go\bin;C:\Go\bin`, `C:\Users\alice\.local\bin;C:\Users\alice\go\bin;C:\Windows;C:\Go\bin`},
		{`C:\Users\alice`, `"C:\Users\alice\.local\bin";"C:\Users\alice\go\bin\";C:\Windows`, `C:\Users\alice\.local\bin;C:\Users\alice\go\bin;C:\Windows`},
		{`C:\Users\alice`, "", `C:\Users\alice\.local\bin;C:\Users\alice\go\bin`},
		{"", `C:\Windows`, `C:\Windows`},
	} {
		if got := prependWinLocalBin(tc.home, tc.pathEnv); got != tc.want {
			t.Errorf("prependWinLocalBin(%q, %q) = %q, want %q", tc.home, tc.pathEnv, got, tc.want)
		}
	}
}
