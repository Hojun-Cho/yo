package plumb_test

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Hojun-Cho/yo/internal/plumb"
)

func TestParseRulesAndExpansion(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	work := filepath.Join(root, "work")
	alt := filepath.Join(root, "alt")
	shared := filepath.Join(root, "shared")
	sharedFolder := filepath.Join(shared, "folder")
	for _, d := range []string{work, alt, sharedFolder} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for rel, body := range map[string]string{
		"work/main.go":   "package main\n",
		"alt/app.go":     "package alt\n",
		"shared/doc.txt": "doc\n",
	} {
		if err := os.WriteFile(filepath.Join(root, rel), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	qRoot := regexp.QuoteMeta(root)
	raw := "# top comment\r\n\r\n" +
		"# URL rule with inline # and rc-style adjacent literal\r\n" +
		"match ^https?://\\S+$\r\n" +
		"run open -- $data'#frag'\r\n" +
		"# trailing comment after run\r\n\r\n" +
		"# man page with adjacent quoted concatenation\r\n" +
		"match ^([A-Za-z0-9_][A-Za-z0-9._-]*)\\(([1-9][a-z]*)\\)$\r\n" +
		"run show -q -t 'man '$1'('$2')' man -P 'col -bx' $2 $1\r\n\r\n" +
		"# capturing path must not shadow match captures; path before is file\r\n" +
		"match ^([a-z]+)\\.go(?::.*)?$\r\n" +
		"path ^" + qRoot + "/(alt)/\r\n" +
		"is file\r\n" +
		"run alt-edit $1 '' 'raw $file \\n' \"lit\" -- $file $line $col $$ $wdir\r\n\r\n" +
		"# path-only matches both regular files and directories\r\n" +
		"path ^" + qRoot + "/shared/\r\n" +
		"run shared -- $file $line $col\r\n\r\n" +
		"# addr before is file matches ranges and expands $addr\r\n" +
		"addr ,\r\n" +
		"is file\r\n" +
		"run range -- $file $addr\r\n\r\n" +
		"# standalone addr predicate implies file (skips dirs)\r\n" +
		"addr ^$\r\n" +
		"path ^" + qRoot + "/work/\r\n" +
		"run unaddr -- $file $addr\r\n\r\n" +
		"# plain file rule expands optional $line and $col\r\n" +
		"is file\r\n" +
		"run edit -- $file $line $col\r\n\r\n" +
		"# dir rule\r\n" +
		"is dir\r\n" +
		"run open-dir -- $file\r\n\r\n" +
		"# catch-all\r\n" +
		"run fallback $data\r\n"

	rules, err := plumb.ParseRules(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("ParseRules: %v", err)
	}
	if len(rules) != 9 {
		t.Fatalf("len(rules) = %d, want 9", len(rules))
	}

	res, ok := plumb.Match(rules, "https://example.com/p", work, "", "")
	if !ok || res.Line != 4 || !slices.Equal(res.Argv, []string{"open", "--", "https://example.com/p#frag"}) {
		t.Errorf("URL = (%+v, %v)", res, ok)
	}

	res, ok = plumb.Match(rules, "printf(3)", work, "", "")
	wantMan := []string{"show", "-q", "-t", "man printf(3)", "man", "-P", "col -bx", "3", "printf"}
	if !ok || !slices.Equal(res.Argv, wantMan) {
		t.Errorf("man = (%+v, %v), want %q", res, ok, wantMan)
	}

	appGo := filepath.Join(alt, "app.go")
	res, ok = plumb.Match(rules, "app.go:7:3", alt, "", "")
	wantAlt := []string{"alt-edit", "app", "", `raw $file \n`, `"lit"`, "--", appGo, "7", "3", "$", alt}
	if !ok || !slices.Equal(res.Argv, wantAlt) {
		t.Errorf("match+path+file = (%+v, %v), want %q", res, ok, wantAlt)
	}

	mainGo := filepath.Join(work, "main.go")
	sharedDoc := filepath.Join(shared, "doc.txt")
	for _, tc := range []struct {
		in   string
		want []string
	}{
		{"main.go", []string{"unaddr", "--", mainGo}},
		{"main.go:42", []string{"edit", "--", mainGo, "42"}},
		{"main.go:42:10", []string{"edit", "--", mainGo, "42", "10"}},
		{"main.go:68-420", []string{"range", "--", mainGo, "68,420"}},
		{"main.go:68,420", []string{"range", "--", mainGo, "68,420"}},
		{sharedDoc + ":5", []string{"shared", "--", sharedDoc, "5"}},
		{sharedFolder, []string{"shared", "--", sharedFolder}},
		{work, []string{"open-dir", "--", work}},
	} {
		res, ok = plumb.Match(rules, tc.in, work, "", "")
		if !ok || !slices.Equal(res.Argv, tc.want) {
			t.Errorf("Match(%q) = (%+v, %v), want %q", tc.in, res, ok, tc.want)
		}
	}

	empty, err := plumb.ParseRules(strings.NewReader("# only comments\n\n  # indented\n"))
	if err != nil || len(empty) != 0 {
		t.Errorf("ParseRules(empty) = (%d rules, %v), want (0, nil)", len(empty), err)
	}
}

func TestParseRulesErrors(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"unknown_directive", "bogus foo\nrun echo $data\n"},
		{"missing_arg", "match\nrun echo $data\n"},
		{"missing_run_eof", "match foo\n"},
		{"missing_run_blank", "match foo\n\nrun echo $data\n"},
		{"missing_blank_between_rules", "match foo\nrun echo $data\nmatch bar\nrun echo $data\n"},
		{"dup_match", "match a\nmatch b\nrun echo $data\n"},
		{"dup_path", "path a\npath b\nrun echo $file\n"},
		{"dup_addr", "addr ,\naddr :\nrun echo $addr\n"},
		{"dup_is", "is file\nis dir\nrun echo $file\n"},
		{"bad_is_kind", "is fifo\nrun echo $data\n"},
		{"is_extra_arg", "match (a)\nis file $1\nrun echo $file\n"},
		{"bad_match_regex", "match [unclosed\nrun echo $data\n"},
		{"bad_path_regex", "path (\nrun echo $file\n"},
		{"bad_addr_regex", "addr [\nrun echo $file\n"},
		{"addr_with_dir", "is dir\naddr ,\nrun echo $file\n"},
		{"addr_before_dir", "addr ,\nis dir\nrun echo $file\n"},
		{"empty_cmd_single", "run '' arg\n"},
		{"optional_only_cmd_line", "is file\nrun $line arg\n"},
		{"optional_only_cmd_col", "is file\nrun $col arg\n"},
		{"optional_only_cmd_addr", "is file\nrun $addr arg\n"},
		{"unclosed_single", "run echo 'oops\n"},
		{"unknown_var", "run echo $flie\n"},
		{"braced_var_unsupported", "run echo ${data}\n"},
		{"dollar_zero", "match (a)\nrun echo $0\n"},
		{"leading_zero_group", "match (a)\nrun echo $01\n"},
		{"bare_dollar_end", "run echo $\n"},
		{"bare_dollar_punct", "run echo $-\n"},
		{"bare_dollar_utf8", "run echo $한\n"},
		{"file_without_req", "match foo\nrun echo $file\n"},
		{"line_without_req", "match foo\nrun echo $line\n"},
		{"col_without_req", "match foo\nrun echo $col\n"},
		{"addr_without_req", "match foo\nrun echo $addr\n"},
		{"line_on_dir", "is dir\nrun echo $line\n"},
		{"col_on_dir", "is dir\nrun echo $col\n"},
		{"addr_on_dir", "is dir\nrun echo $addr\n"},
		{"group_without_match", "path (a)\nrun echo $1\n"},
		{"group_without_capture", "match foo\nrun echo $1\n"},
		{"group_oob_match", "match (a)\nrun echo $2\n"},
	} {
		if _, err := plumb.ParseRules(strings.NewReader(tc.raw)); err == nil {
			t.Errorf("ParseRules(%s) succeeded, want error", tc.name)
		}
	}
}

func TestResolveAndAddresses(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	work := filepath.Join(root, "work")
	sub := filepath.Join(work, "sub")
	home := filepath.Join(root, "home")
	for _, d := range []string{sub, home} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for rel, body := range map[string]string{
		"work/main.go":    "package main\n",
		"work/my file.go": "package space\n",
		"work/100%.go":    "package pct\n",
		"work/a":          "single char\n",
		"work/foo:42":     "literal colon\n",
		"work/bar:1":      "literal colon 1\n",
		"home/notes.md":   "notes\n",
	} {
		if err := os.WriteFile(filepath.Join(root, rel), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mainGo := filepath.Join(work, "main.go")
	linkGo := filepath.Join(work, "link.go")
	if err := os.Symlink(mainGo, linkGo); err != nil {
		t.Fatal(err)
	}
	otherB := filepath.Join(root, "other", "a", "b")
	if err := os.MkdirAll(otherB, 0o755); err != nil {
		t.Fatal(err)
	}
	otherX := filepath.Join(root, "other", "a", "x.go")
	if err := os.WriteFile(otherX, []byte("package x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(otherB, filepath.Join(work, "lnk")); err != nil {
		t.Fatal(err)
	}

	rules, err := plumb.ParseRules(strings.NewReader("is file\nrun file $file $line $col\n\nis dir\nrun dir $file\n"))
	if err != nil {
		t.Fatalf("ParseRules: %v", err)
	}
	addrRules, err := plumb.ParseRules(strings.NewReader("is file\nrun addr $file $addr\n"))
	if err != nil {
		t.Fatalf("ParseRules(addr): %v", err)
	}

	for _, tc := range []struct {
		name     string
		data     string
		wdir     string
		host     string
		want     []string
		wantAddr string
	}{
		{"rel_file", "main.go", work, "", []string{"file", mainGo}, ""},
		{"rel_line", "main.go:42", work, "", []string{"file", mainGo, "42"}, "42"},
		{"rel_line_col", "main.go:42:10", work, "", []string{"file", mainGo, "42", "10"}, "42:10"},
		{"line_range", "main.go:33-99", work, "", []string{"file", mainGo, "33"}, "33,99"},
		{"line_range_comma", "main.go:68,420", work, "", []string{"file", mainGo, "68"}, "68,420"},
		{"line_range_equal", "main.go:68-68", work, "", []string{"file", mainGo, "68"}, "68"},
		{"single_line_col_span", "main.go:33:10-33:40", work, "", []string{"file", mainGo, "33", "10"}, "33:10"},
		{"file_uri_single_line_col_span", "file://" + mainGo + "#L33C10-L33C40", root, "", []string{"file", mainGo, "33", "10"}, "33:10"},
		{"line_range_endcol", "main.go:33-99:5", work, "", []string{"file", mainGo, "33"}, "33,99:5"},
		{"line_range_msg", "main.go:33-99: warning", work, "", []string{"file", mainGo, "33"}, "33,99"},
		{"col_range", "main.go:33:10-40", work, "", []string{"file", mainGo, "33", "10"}, "33:10"},
		{"col_range_comma_line", "main.go:33:10,40", work, "", []string{"file", mainGo, "33", "10"}, "33:10,40"},
		{"span_range", "main.go:33:10-40:5", work, "", []string{"file", mainGo, "33", "10"}, "33:10,40:5"},
		{"span_range_comma", "main.go:33:10,40:5", work, "", []string{"file", mainGo, "33", "10"}, "33:10,40:5"},
		{"grep_unindented", "main.go:99:func", work, "", []string{"file", mainGo, "99"}, "99"},
		{"rg_col_unindented", "main.go:99:1:func", work, "", []string{"file", mainGo, "99", "1"}, "99:1"},
		{"grep_digits_prefix", "main.go:42:10px;", work, "", []string{"file", mainGo, "42"}, "42"},
		{"grep_csv_numbers", "main.go:42:10,5", work, "", []string{"file", mainGo, "42"}, "42"},
		{"grep_rev_span_lines", "main.go:40:10-33:5", work, "", []string{"file", mainGo, "40"}, "40"},
		{"grep_rev_span_cols", "main.go:33:10-33:5", work, "", []string{"file", mainGo, "33"}, "33"},
		{"compiler_diag_col", "main.go:42:10: error: undefined", work, "", []string{"file", mainGo, "42", "10"}, "42:10"},
		{"single_char_file", "a:10:20", work, "", []string{"file", filepath.Join(work, "a"), "10", "20"}, "10:20"},
		{"literal_colon_wins", "foo:42", work, "", []string{"file", filepath.Join(work, "foo:42")}, ""},
		{"literal_colon_line", "bar:1:20", work, "", []string{"file", filepath.Join(work, "bar:1"), "20"}, "20"},
		{"symlink_line", "link.go:5", work, "", []string{"file", linkGo, "5"}, "5"},
		{"abs_clean", filepath.Join(work, "sub", "..", "main.go") + ":7", root, "", []string{"file", mainGo, "7"}, "7"},
		{"dir", "sub", work, "", []string{"dir", sub}, ""},
		{"dir_slash", "sub/", work, "", []string{"dir", sub}, ""},
		{"dir_dot", "sub/.", work, "", []string{"dir", sub}, ""},
		{"root_dir", "/", work, "", []string{"dir", "/"}, ""},
		{"tilde_home", "~", work, "", []string{"dir", home}, ""},
		{"tilde_slash", "~/", work, "", []string{"dir", home}, ""},
		{"tilde_file_line", "~/notes.md:3", work, "", []string{"file", filepath.Join(home, "notes.md"), "3"}, "3"},
		{"file_uri_plain", "file://" + mainGo, root, "", []string{"file", mainGo}, ""},
		{"file_uri_line", "file://" + mainGo + "#L42", root, "", []string{"file", mainGo, "42"}, "42"},
		{"file_uri_range", "file://" + mainGo + "#L42-L50", root, "", []string{"file", mainGo, "42"}, "42,50"},
		{"file_uri_col_C", "file://" + mainGo + "#L42C10", root, "", []string{"file", mainGo, "42", "10"}, "42:10"},
		{"file_uri_col_colon", "file://" + mainGo + "#L42:10", root, "", []string{"file", mainGo, "42", "10"}, "42:10"},
		{"file_uri_col_to_line", "file://" + mainGo + "#L42C10-L50", root, "", []string{"file", mainGo, "42", "10"}, "42:10,50"},
		{"file_uri_span", "file://" + mainGo + "#L42C10-L50C20", root, "", []string{"file", mainGo, "42", "10"}, "42:10,50:20"},
		{"file_uri_bare_line", "file://" + mainGo + "#42", root, "", []string{"file", mainGo, "42"}, "42"},
		{"file_uri_colon_addr", "file://" + mainGo + ":42:10", root, "", []string{"file", mainGo, "42", "10"}, "42:10"},
		{"file_uri_dir", "file://" + sub, root, "", []string{"dir", sub}, ""},
		{"file_uri_space", "file://" + work + "/my%20file.go#L3", root, "", []string{"file", filepath.Join(work, "my file.go"), "3"}, "3"},
		{"file_uri_percent", "file://" + work + "/100%25.go#L2", root, "", []string{"file", filepath.Join(work, "100%.go"), "2"}, "2"},
		{"file_uri_raw_percent", "file://" + work + "/100%.go#L2", root, "", []string{"file", filepath.Join(work, "100%.go"), "2"}, "2"},
		{"file_uri_localhost", "file://localhost" + mainGo + "#L42", root, "", []string{"file", mainGo, "42"}, "42"},
		{"file_uri_ipv4_loopback", "file://127.0.0.1" + mainGo + "#L42", root, "", []string{"file", mainGo, "42"}, "42"},
		{"file_uri_ipv6_loopback", "file://[::1]" + mainGo + "#L42", root, "", []string{"file", mainGo, "42"}, "42"},
		{"file_uri_host_exact", "file://mybox.local" + mainGo + "#L42", root, "mybox.local", []string{"file", mainGo, "42"}, "42"},
		{"file_uri_host_short", "file://mybox" + mainGo + "#L42", root, "mybox.local", []string{"file", mainGo, "42"}, "42"},
		{"file_uri_host_local", "file://mybox.local" + mainGo + "#L42", root, "mybox", []string{"file", mainGo, "42"}, "42"},
	} {
		res, ok := plumb.Match(rules, tc.data, tc.wdir, home, tc.host)
		if !ok || !slices.Equal(res.Argv, tc.want) {
			t.Errorf("%s: Match(%q) = (%+v, %v), want %q", tc.name, tc.data, res, ok, tc.want)
		}
		if tc.want[0] == "file" {
			wantA := []string{"addr", tc.want[1]}
			if tc.wantAddr != "" {
				wantA = append(wantA, tc.wantAddr)
			}
			ares, aok := plumb.Match(addrRules, tc.data, tc.wdir, home, tc.host)
			if !aok || !slices.Equal(ares.Argv, wantA) {
				t.Errorf("%s: addr Match(%q) = (%+v, %v), want %q", tc.name, tc.data, ares, aok, wantA)
			}
		}
	}

	// Symlink traversal with .. must keep a path that resolves to the stat'd file.
	if res, ok := plumb.Match(rules, "lnk/../x.go:5", work, home, ""); !ok || len(res.Argv) != 3 || res.Argv[2] != "5" {
		t.Errorf("symlink ..: Match = (%+v, %v), want file + line 5", res, ok)
	} else {
		gotInfo, err1 := os.Stat(res.Argv[1])
		wantInfo, err2 := os.Stat(otherX)
		if err1 != nil || err2 != nil || !os.SameFile(gotInfo, wantInfo) {
			t.Errorf("symlink ..: resolved %q (err=%v) does not refer to %q", res.Argv[1], err1, otherX)
		}
	}

	for _, tc := range []struct {
		name string
		data string
	}{
		{"zero_line", "main.go:0"},
		{"overflow_line", "main.go:99999999999999999999999"},
		{"bad_range_alpha", "main.go:33-abc"},
		{"bad_range_zero", "main.go:33-0"},
		{"incomplete_range", "main.go:33-"},
		{"bad_comma_alpha", "main.go:68,abc"},
		{"incomplete_comma_colon", "main.go:68,: warning"},
		{"bad_comma_zero", "main.go:68,0"},
		{"reversed_range", "main.go:420-68"},
		{"reversed_comma_range", "main.go:420,68"},
		{"multiline", "main.go:42\nextra"},
		{"bare_line", ":42"},
		{"file_trailing_slash", "main.go/"},
		{"file_trailing_dot", "main.go/."},
		{"file_trailing_dotdot", "main.go/.."},
		{"file_slash_before_line", "main.go/:42"},
		{"dir_with_line", "sub:42"},
		{"missing", "nope.go:1"},
		{"empty", ""},
		{"file_uri_remote", "file://other" + mainGo + "#L42"},
		{"file_uri_bad_frag", "file://" + mainGo + "#L0"},
		{"file_uri_bad_range", "file://" + mainGo + "#L42-bad"},
		{"file_uri_bad_comma", "file://" + mainGo + "#L68,bad"},
		{"file_uri_reversed_range", "file://" + mainGo + "#L50-L42"},
		{"file_uri_reversed_span_cols", "file://" + mainGo + "#L42C10-L42C5"},
		{"file_uri_bad_col", "file://" + mainGo + "#L42C0"},
		{"file_uri_dir_frag", "file://" + sub + "#L1"},
		{"file_uri_encoded_slash", "file://" + work + "%2Fmain.go"},
		{"file_uri_double_slash", "file:///" + mainGo},
		{"file_uri_empty_query", "file://" + mainGo + "?#L1"},
		{"file_uri_query", "file://" + mainGo + "?x=1"},
	} {
		if res, ok := plumb.Match(rules, tc.data, work, home, "mybox.local"); ok {
			t.Errorf("%s: Match(%q) unexpectedly matched %+v", tc.name, tc.data, res)
		}
	}
	if res, ok := plumb.Match(rules, "file://mybox.local"+mainGo+"#L42", work, home, "mybox.lan"); ok {
		t.Errorf("file_uri_dotted_nonlocal unexpectedly matched %+v", res)
	}
	// Peer confinement: /n/<peer> wdir must not fall through to local files.
	for _, in := range []string{
		"file:///etc/hosts",
		"../../../../etc/hosts",
		"~/notes.md",
		"~/../../../../etc/hosts",
		`~\..\..\..\..\etc\hosts`,
	} {
		if res, ok := plumb.Match(rules, in, "/n/nonexistent-peer-test/home", home, ""); ok {
			t.Errorf("peer wdir %q unexpectedly matched %+v", in, res)
		}
	}
	if res, ok := plumb.Match(rules, "~/etc/hosts", "/n/nonexistent-peer-test/home", "/n/nonexistent-peer-test/../../n/nonexistent-peer-test/home", ""); ok {
		t.Errorf("peer wdir escaped home unexpectedly matched %+v", res)
	}
}

func TestMatchPrecedenceAndUnwrapping(t *testing.T) {
	t.Parallel()

	rulesText := `
match ^https?://\S+$
run open -- $data

match ^([A-Za-z0-9_][A-Za-z0-9._-]*)\(([1-9][a-z]*)\)$
run man $2 $1

match ^\(foo\)$
run explicit-parens $data

match ^only-this$
is file
run gated -- $file

is file
path (?i)\.pdf$
run pdf -- $file

is file
addr ,
run show -t $file:$addr -l $addr cat -- $file

is file
run edit -- $file $line $col

is dir
run dir -- $file

match ^([a-z][A-Za-z0-9/_.-]*\.[A-Z][A-Za-z0-9_]*(?:\.[A-Za-z0-9_]+)*)(?:\(\))?$
run godoc $1
`
	rules, err := plumb.ParseRules(strings.NewReader(rulesText))
	if err != nil {
		t.Fatalf("ParseRules: %v", err)
	}

	root := t.TempDir()
	work := filepath.Join(root, "work")
	sub := filepath.Join(work, "sub")
	home := filepath.Join(root, "home")
	for _, d := range []string{sub, home} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for rel, body := range map[string]string{
		"work/main.go":             "package main\n",
		"work/(foo)":               "literal foo\n",
		"work/(literal)":           "literal parens\n",
		"work/literal":             "plain literal\n",
		"work/main.go,":            "literal comma\n",
		"work/(doc.pdf)":           "literal pdf parens\n",
		"work/doc.pdf":             "%PDF\n",
		"work/(main.go:68-420)":    "literal range parens\n",
		"work/a b; $wdir $(id).go": "special\n",
	} {
		if err := os.WriteFile(filepath.Join(root, rel), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	mainGo := filepath.Join(work, "main.go")
	docPDF := filepath.Join(work, "doc.pdf")

	for _, tc := range []struct {
		in   string
		want []string
	}{
		{"https://go.dev", []string{"open", "--", "https://go.dev"}},
		{"https://go.dev.", []string{"open", "--", "https://go.dev"}},
		{"https://go.dev)", []string{"open", "--", "https://go.dev"}},
		{"(https://go.dev),", []string{"open", "--", "https://go.dev"}},
		{"<https://go.dev>", []string{"open", "--", "https://go.dev"}},
		{"[https://go.dev]?", []string{"open", "--", "https://go.dev"}},
		{"[Go](https://go.dev)", []string{"open", "--", "https://go.dev"}},
		{"([Go](https://go.dev)),", []string{"open", "--", "https://go.dev"}},
		{"https://en.wikipedia.org/wiki/Plan_9_(operating_system)", []string{"open", "--", "https://en.wikipedia.org/wiki/Plan_9_(operating_system)"}},
		{"(https://en.wikipedia.org/wiki/Plan_9_(operating_system)).", []string{"open", "--", "https://en.wikipedia.org/wiki/Plan_9_(operating_system)"}},
		{"[P9](https://en.wikipedia.org/wiki/Plan_9_(operating_system)).", []string{"open", "--", "https://en.wikipedia.org/wiki/Plan_9_(operating_system)"}},
		{"printf(3)", []string{"man", "3", "printf"}},
		{"(printf(3)),", []string{"man", "3", "printf"}},
		{"(foo)", []string{"explicit-parens", "(foo)"}},
		{"(literal)", []string{"edit", "--", filepath.Join(work, "(literal)")}},
		{"main.go,", []string{"edit", "--", filepath.Join(work, "main.go,")}},
		{"(doc.pdf)", []string{"edit", "--", filepath.Join(work, "(doc.pdf)")}},
		{"doc.pdf", []string{"pdf", "--", docPDF}},
		{"[doc.pdf],", []string{"pdf", "--", docPDF}},
		{`"main.go:42"`, []string{"edit", "--", mainGo, "42"}},
		{"(main.go:68:10)", []string{"edit", "--", mainGo, "68", "10"}},
		{"main.go:68-70:5,", []string{"show", "-t", mainGo + ":68,70:5", "-l", "68,70:5", "cat", "--", mainGo}},
		{"main.go:68:10-70:5.", []string{"show", "-t", mainGo + ":68:10,70:5", "-l", "68:10,70:5", "cat", "--", mainGo}},
		{"main.go:33:10-33:40", []string{"edit", "--", mainGo, "33", "10"}},
		{"'main.go:42',", []string{"edit", "--", mainGo, "42"}},
		{"`main.go:33-99`;", []string{"show", "-t", mainGo + ":33,99", "-l", "33,99", "cat", "--", mainGo}},
		{"(file://" + mainGo + "#L68-L420).", []string{"show", "-t", mainGo + ":68,420", "-l", "68,420", "cat", "--", mainGo}},
		{"(main.go:68-420)", []string{"edit", "--", filepath.Join(work, "(main.go:68-420)")}},
		{"**main.go:42:10**", []string{"edit", "--", mainGo, "42", "10"}},
		{"[main.go](file://" + mainGo + "#L42)", []string{"edit", "--", mainGo, "42"}},
		{"(sub/.)", []string{"dir", "--", sub}},
		{"fmt.Println()", []string{"godoc", "fmt.Println"}},
		{"(net/http.Client.Do).", []string{"godoc", "net/http.Client.Do"}},
		{"a b; $wdir $(id).go", []string{"edit", "--", filepath.Join(work, "a b; $wdir $(id).go")}},
	} {
		res, ok := plumb.Match(rules, tc.in, work, home, "")
		if !ok || !slices.Equal(res.Argv, tc.want) {
			t.Errorf("Match(%q) = (%+v, %v), want %q", tc.in, res, ok, tc.want)
		}
	}

	// Sentinel boundary inputs must not match.
	sentinelRules, err := plumb.ParseRules(strings.NewReader(
		"match ^$\nrun empty\n\n" +
			"match ^\\.\\.$\nrun dotdot\n\n" +
			"match ^a\\)\\(b$\nrun corrupt\n\n" +
			"is file\nrun edit $file\n",
	))
	if err != nil {
		t.Fatalf("ParseRules sentinel: %v", err)
	}
	for _, in := range []string{
		"()", `""`, "''", ",,,", "(,.)", "(((",
		"...", "(...)", "(a)(b)", "[a](b)(c)", "[a]()", "*.go", "*main.go", "main.go*",
		"(main.go\t)", "(main.go\n)", "(main.go\u00a0)",
	} {
		if res, ok := plumb.Match(sentinelRules, in, work, home, ""); ok {
			t.Errorf("Match(%q) unexpectedly matched %+v", in, res)
		}
	}

	// Colon-stripped targets (e.g. gcc/grep main.go:42:) still retry trimmed token for match+is rules.
	colonRules, err := plumb.ParseRules(strings.NewReader("match :[0-9]+$\nis file\nrun goto $file:$line\n\nis file\nrun plain $file\n"))
	if err != nil {
		t.Fatalf("ParseRules colon: %v", err)
	}
	res, ok := plumb.Match(colonRules, "main.go:42:", work, home, "")
	if !ok || !slices.Equal(res.Argv, []string{"goto", mainGo + ":42"}) {
		t.Errorf("match+is on main.go:42: = (%+v, %v), want [goto %s:42]", res, ok, mainGo)
	}

	// Unconditional catch-all receives raw data.
	catchAll, err := plumb.ParseRules(strings.NewReader("is file\nrun edit $file\n\nrun fallback $data\n"))
	if err != nil {
		t.Fatalf("ParseRules catch-all: %v", err)
	}
	res, ok = plumb.Match(catchAll, "(unmatched)", work, home, "")
	if !ok || !slices.Equal(res.Argv, []string{"fallback", "(unmatched)"}) {
		t.Errorf("catchAll = (%+v, %v), want [fallback (unmatched)]", res, ok)
	}
}

func parseCanonicalShowAddr(raw string) (start, end int, ok bool) {
	parsePos := func(s string) (int, bool) {
		if len(s) == 0 || s[0] < '1' || s[0] > '9' {
			return 0, false
		}
		for i := range len(s) {
			if s[i] < '0' || s[i] > '9' {
				return 0, false
			}
		}
		n, err := strconv.Atoi(s)
		return n, err == nil && n > 0
	}
	parseEp := func(s string) (line, col int, ok bool) {
		if l, c, has := strings.Cut(s, ":"); has {
			ln, ok1 := parsePos(l)
			cn, ok2 := parsePos(c)
			return ln, cn, ok1 && ok2
		}
		ln, ok := parsePos(s)
		return ln, 0, ok
	}
	if lhs, rhs, has := strings.Cut(raw, ","); has {
		al, ac, ok1 := parseEp(lhs)
		bl, bc, ok2 := parseEp(rhs)
		if !ok1 || !ok2 || bl < al || (bl == al && ac != 0 && bc != 0 && bc < ac) {
			return 0, 0, false
		}
		return al, bl, true
	}
	l, _, ok := parseEp(raw)
	return l, l, ok
}

func TestShowAddrGolden(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../../testdata/show_addr.txt")
	if err != nil {
		t.Fatalf("read golden table: %v", err)
	}
	rules, err := plumb.ParseRules(strings.NewReader("is file\naddr .\nrun hit $line $addr\n"))
	if err != nil {
		t.Fatalf("ParseRules: %v", err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	count := 0
	for i, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, "\t")
		count++
		addr := parts[0]
		if len(parts) == 2 && parts[1] == "!" {
			if res, ok := plumb.Match(rules, "main.go:"+addr, dir, "", ""); ok {
				emitted := res.Argv[2]
				if emitted == addr {
					t.Errorf("line %d: plumb emitted rejected show -l addr %q", i+1, addr)
				}
				if _, _, valid := parseCanonicalShowAddr(emitted); !valid {
					t.Errorf("line %d: plumb emitted non-canonical $addr %q for %q", i+1, emitted, addr)
				}
			}
			continue
		}
		if len(parts) != 3 {
			t.Fatalf("line %d: malformed row %q", i+1, line)
		}
		wantStart, err1 := strconv.Atoi(parts[1])
		wantEnd, err2 := strconv.Atoi(parts[2])
		if err1 != nil || err2 != nil {
			t.Fatalf("line %d: invalid bounds %q", i+1, line)
		}
		res, ok := plumb.Match(rules, "main.go:"+addr, dir, "", "")
		if !ok {
			t.Errorf("line %d: Match(main.go:%s) did not match", i+1, addr)
			continue
		}
		if res.Argv[1] != parts[1] {
			t.Errorf("line %d: $line for %q = %q, want %q", i+1, addr, res.Argv[1], parts[1])
		}
		gotStart, gotEnd, valid := parseCanonicalShowAddr(res.Argv[2])
		if !valid || gotStart != wantStart || gotEnd != wantEnd {
			t.Errorf("line %d: $addr %q for %q = (%d, %d, valid=%v), want (%d, %d)", i+1, res.Argv[2], addr, gotStart, gotEnd, valid, wantStart, wantEnd)
		}
	}
	if count == 0 {
		t.Fatal("show_addr golden table has no cases")
	}
}
