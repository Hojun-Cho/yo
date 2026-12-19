package plumb_test

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/Hojun-Cho/yo/internal/plumb"
)

func FuzzParseRules(f *testing.F) {
	f.Add("match ^https?://\\S+$\nrun open -- $data\n")
	f.Add("match ^([A-Za-z0-9_]+)\\(([1-9])\\)$\nrun show -t 'man '$1'('$2')' man $2 $1\n")
	f.Add("is file\nrun edit '' 'raw $file' -- $file $line $col $$\n")
	f.Add("is dir\nrun open -- $file\n")
	f.Add("is dir\nrun bad $line\n")
	f.Add("run echo $unknown\n")

	root := f.TempDir()
	work := filepath.Join(root, "work")
	if err := os.MkdirAll(filepath.Join(work, "sub"), 0o755); err != nil {
		f.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "main.go"), []byte("package main\n"), 0o600); err != nil {
		f.Fatal(err)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		rules, err := plumb.ParseRules(strings.NewReader(raw))
		if err != nil {
			return
		}
		for _, sample := range []string{"https://example.com", "main.go:10:2", "main.go:33-99", "sub", "printf(3)"} {
			res, ok := plumb.Match(rules, sample, work, root, "")
			if !ok {
				continue
			}
			if res.Line <= 0 || len(res.Argv) == 0 {
				t.Fatalf("invalid Result %+v for %q", res, raw)
			}
		}
	})
}

func FuzzMatch(f *testing.F) {
	for _, seed := range []string{
		"(https://go.dev),",
		"https://go.dev.",
		"[https://go.dev]?",
		`"main.go:42"`,
		"{main.go:42}",
		"main.go:42:10",
		"main.go:42:",
		"main.go:33-99",
		"main.go:33:10-40:5",
		"main.go:99:func",
		"foo:42",
		"~/notes.md:3",
		":42",
		"main.go/",
		"sub:42",
		"printf(3)",
		`"printf(3)"`,
		"net/http.Client.Do.",
		"...",
		"a::b",
		"((a)(b))",
		"'main.go:42')",
		"(,.)",
		"",
		"(((a",
		")(a)",
		"(https://en.wikipedia.org/wiki/Plan_9_(operating_system)).",
		"(한글),",
		"a b",
		"**main.go:42**",
		"*.go",
		"file:///work/main.go#L42",
		"file:///work/main.go#L42-L50",
		"file:///work/main.go#L42C10-L50C20",
		"file://localhost/work/main.go:42:10",
		"file://evil.example/work/main.go#L1",
		"(file:///work/main.go#L42).",
		"[Go](https://go.dev)",
		"([P9](https://en.wikipedia.org/wiki/Plan_9_(operating_system))),",
		"[a](b)(c)",
	} {
		f.Add(seed)
	}

	rules, err := plumb.ParseRules(strings.NewReader(`
match ^$
run empty

match ^https?://\S+$
run url $data

match ^([A-Za-z0-9_][A-Za-z0-9._-]*)\(([1-9][a-z]*)\)$
run man $2 $1 $data

is file
run file $file $line $col

is dir
run dir $file

match ^([a-z][A-Za-z0-9/_.-]*\.[A-Z][A-Za-z0-9_]*(?:\.[A-Za-z0-9_]+)*)(?:\(\))?$
run godoc $1 $data
`))
	if err != nil {
		f.Fatalf("ParseRules: %v", err)
	}

	root := f.TempDir()
	work := filepath.Join(root, "work")
	home := filepath.Join(root, "home")
	for _, d := range []string{filepath.Join(work, "sub"), home} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			f.Fatal(err)
		}
	}
	for rel, body := range map[string]string{
		"work/main.go":  "package main\n",
		"work/foo:42":   "x\n",
		"home/notes.md": "n\n",
	} {
		if err := os.WriteFile(filepath.Join(root, rel), []byte(body), 0o600); err != nil {
			f.Fatal(err)
		}
	}

	f.Fuzz(func(t *testing.T, data string) {
		res, ok := plumb.Match(rules, data, work, home, "mybox.local")
		if !ok {
			return
		}
		if res.Line <= 0 || len(res.Argv) == 0 {
			t.Fatalf("invalid Result %+v for data=%q", res, data)
		}
		if data != "" && res.Argv[0] == "empty" {
			t.Fatalf("non-empty data=%q trimmed to empty", data)
		}
		switch res.Argv[0] {
		case "file":
			if len(res.Argv) < 2 || len(res.Argv) > 4 || res.Argv[1] == "" {
				t.Fatalf("file invariant broken: %+v (data=%q)", res, data)
			}
			for _, num := range res.Argv[2:] {
				if num == "" || num[0] == '0' {
					t.Fatalf("invalid line/col %q: %+v (data=%q)", num, res, data)
				}
				if n, err := strconv.Atoi(num); err != nil || n <= 0 {
					t.Fatalf("invalid positive address %q: %+v (data=%q)", num, res, data)
				}
			}
		case "url", "man", "godoc":
			got := res.Argv[len(res.Argv)-1]
			if len(got) == 0 || len(got) > len(data) || !strings.Contains(data, got) {
				t.Fatalf("%s trim invariant broken: data=%q got=%q", res.Argv[0], data, got)
			}
			if utf8.ValidString(data) && !utf8.ValidString(got) {
				t.Fatalf("valid UTF-8 data=%q produced invalid UTF-8 got=%q", data, got)
			}
			if strings.IndexFunc(data, unicode.IsSpace) >= 0 && got != data {
				t.Fatalf("whitespace data=%q was trimmed to %q", data, got)
			}
		}
	})
}
