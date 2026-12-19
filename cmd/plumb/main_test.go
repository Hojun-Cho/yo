//go:build darwin || linux

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

type probeReport struct {
	Args  []string `json:"args"`
	Cwd   string   `json:"cwd"`
	PWD   string   `json:"pwd"`
	Stdin string   `json:"stdin"`
}

func TestHelperProcess(t *testing.T) {
	if idx := slices.Index(os.Args, "--plumb-main"); idx >= 0 {
		os.Args = append([]string{"plumb"}, os.Args[idx+1:]...)
		main()
		os.Exit(0)
	}
	if idx := slices.Index(os.Args, "--plumb-probe"); idx >= 0 {
		args := os.Args[idx+1:]
		if len(args) > 0 {
			switch args[0] {
			case "fail7":
				_, _ = io.WriteString(os.Stderr, "child failed\n")
				os.Exit(7)
			case "check-sigign":
				if signal.Ignored(os.Interrupt) {
					_, _ = io.WriteString(os.Stdout, "ignored\n")
					os.Exit(0)
				}
				_, _ = io.WriteString(os.Stdout, "not-ignored\n")
				os.Exit(1)
			}
		}
		in, _ := io.ReadAll(os.Stdin)
		cwd, _ := os.Getwd()
		_ = json.NewEncoder(os.Stdout).Encode(probeReport{
			Args:  args,
			Cwd:   cwd,
			PWD:   os.Getenv("PWD"),
			Stdin: string(in),
		})
		os.Exit(0)
	}
	t.Parallel()
}

func runPlumb(t *testing.T, stdin string, env []string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmdArgs := append([]string{"-test.run=^TestHelperProcess$", "--", "--plumb-main"}, args...)
	cmd := exec.CommandContext(t.Context(), exe, cmdArgs...)
	cmd.Stdin = strings.NewReader(stdin)
	if env != nil {
		cmd.Env = env
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err = cmd.Run()
	if err != nil {
		if ee, ok := errors.AsType[*exec.ExitError](err); ok {
			code = ee.ExitCode()
		} else {
			t.Fatalf("run plumb: %v", err)
		}
	}
	return outBuf.String(), errBuf.String(), code
}

func helperRuleCmd(t *testing.T, args string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	if strings.ContainsRune(exe, '\'') {
		t.Fatalf("test executable path contains single quote: %q", exe)
	}
	return "'" + exe + "' '-test.run=^TestHelperProcess$' -- --plumb-probe " + args
}

func writeTempRules(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "rules")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write rules: %v", err)
	}
	return p
}

func TestHelpAndUsageErrors(t *testing.T) {
	t.Parallel()

	for _, flagArg := range []string{"-h", "-help", "--help"} {
		var out bytes.Buffer
		plan, err := prepare([]string{flagArg}, strings.NewReader(""), false, &out)
		if err != nil || plan != nil || !strings.Contains(out.String(), "usage: plumb") {
			t.Errorf("%s: plan=%+v err=%v out=%q", flagArg, plan, err, out.String())
		}
	}

	rulesFile := writeTempRules(t, "run echo $data\n")
	for _, tc := range []struct {
		name     string
		args     []string
		stdin    string
		stdinTTY bool
	}{
		{"tty_no_target", []string{"-f", rulesFile}, "", true},
		{"too_many_pos", []string{"-f", rulesFile, "a", "b"}, "", false},
		{"unknown_flag", []string{"-z", "a"}, "", false},
		{"missing_f_arg", []string{"-f"}, "", false},
		{"missing_w_arg", []string{"-w"}, "", false},
		{"empty_f_arg", []string{"-f", "", "a"}, "", false},
		{"empty_w_arg", []string{"-w", "", "a"}, "", false},
		{"empty_pos", []string{"-f", rulesFile, ""}, "", false},
		{"blank_pos", []string{"-f", rulesFile, "   "}, "", false},
		{"stdin_empty", []string{"-f", rulesFile}, "", false},
		{"stdin_only_ws", []string{"-f", rulesFile}, " \t\r\n\n", false},
		{"stdin_nul", []string{"-f", rulesFile}, "a\x00b\n", false},
		{"stdin_oversized", []string{"-f", rulesFile}, strings.Repeat("a", (64<<10)+1), false},
	} {
		var out bytes.Buffer
		_, err := prepare(tc.args, strings.NewReader(tc.stdin), tc.stdinTTY, &out)
		if _, ok := errors.AsType[usageError](err); !ok {
			t.Errorf("%s: err=%v, want usageError", tc.name, err)
		}
	}
}

func TestDryRunAndStdin(t *testing.T) {
	t.Parallel()

	work := t.TempDir()
	sub := filepath.Join(work, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(sub, "hello world.go")
	if err := os.WriteFile(file, []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	rulesFile := writeTempRules(t, "is file\nrun edit -- $file $line $col\n\nrun echo $data\n")

	var out bytes.Buffer
	plan, err := prepare([]string{"-n", "-f=" + rulesFile, "-w=" + sub, "hello world.go:42:7"}, strings.NewReader(""), false, &out)
	want := `line 1: "edit" "--" ` + strconv.Quote(file) + ` "42" "7"` + "\n"
	if err != nil || plan != nil || out.String() != want {
		t.Fatalf("dry-run: plan=%+v err=%v out=%q, want %q", plan, err, out.String(), want)
	}

	// -- passes literal "-flag" and literal "-" without treating them as flags or stdin.
	out.Reset()
	plan, err = prepare([]string{"-n", "-f", rulesFile, "--", "-flag"}, strings.NewReader(""), false, &out)
	if err != nil || plan != nil || out.String() != "line 4: \"echo\" \"-flag\"\n" {
		t.Errorf("-- -flag: plan=%+v err=%v out=%q", plan, err, out.String())
	}
	out.Reset()
	plan, err = prepare([]string{"-n", "-f", rulesFile, "--", "-"}, strings.NewReader("ignored\n"), false, &out)
	if err != nil || plan != nil || out.String() != "line 4: \"echo\" \"-\"\n" {
		t.Errorf("-- -: plan=%+v err=%v out=%q", plan, err, out.String())
	}

	// Explicit unquoted "-" reads stdin even when stdin is a TTY.
	out.Reset()
	plan, err = prepare([]string{"-n", "-f", rulesFile, "-"}, strings.NewReader("from-tty-dash\n"), true, &out)
	if err != nil || plan != nil || out.String() != "line 4: \"echo\" \"from-tty-dash\"\n" {
		t.Errorf("explicit - on tty: plan=%+v err=%v out=%q", plan, err, out.String())
	}

	// Stdin trims outer whitespace and normalizes \r\n.
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"hello\r\n", "line 4: \"echo\" \"hello\"\n"},
		{"  \thello\r\n\r\n", "line 4: \"echo\" \"hello\"\n"},
		{"line 1\r\nline 2\r\n", "line 4: \"echo\" \"line 1\\nline 2\"\n"},
	} {
		out.Reset()
		plan, err = prepare([]string{"-n", "-f", rulesFile}, strings.NewReader(tc.in), false, &out)
		if err != nil || plan != nil || out.String() != tc.want {
			t.Errorf("stdin %q: plan=%+v err=%v out=%q, want %q", tc.in, plan, err, out.String(), tc.want)
		}
	}

	// Missing rules, invalid -w in dry-run, and no-match return runtime errors (not usageError).
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	_, err = prepare([]string{"-f", missing, "x"}, strings.NewReader(""), false, &out)
	if err == nil || !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing rules: err=%v, want os.ErrNotExist", err)
	}

	_, err = prepare([]string{"-n", "-f", rulesFile, "-w", missing, "x"}, strings.NewReader(""), false, &out)
	if err == nil || !errors.Is(err, os.ErrNotExist) {
		t.Errorf("bad -w dry-run: err=%v, want os.ErrNotExist", err)
	}

	noMatch := writeTempRules(t, "match ^never$\nrun echo $data\n")
	_, err = prepare([]string{"-f", noMatch, "other"}, strings.NewReader(""), false, &out)
	if err == nil {
		t.Error("no match: err=nil, want runtime error")
	} else if _, isUsage := errors.AsType[usageError](err); isUsage {
		t.Errorf("no match: err=%v, want non-usage error", err)
	}
}

func TestDefaultHomeRules(t *testing.T) {
	home := t.TempDir()
	homeRules := filepath.Join(home, ".config", "plumb", "rules")
	if err := os.MkdirAll(filepath.Dir(homeRules), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(homeRules, []byte("is file\nrun open $file\n\nrun from-home $data\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	workSub := filepath.Join(home, "proj")
	if err := os.Mkdir(workSub, 0o755); err != nil {
		t.Fatal(err)
	}
	workFile := filepath.Join(workSub, "a.go")
	if err := os.WriteFile(workFile, []byte("package p\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")

	var out bytes.Buffer
	plan, err := prepare([]string{"-n", "x"}, strings.NewReader(""), false, &out)
	if err != nil || plan != nil || out.String() != "line 4: \"from-home\" \"x\"\n" {
		t.Errorf("default home rules: plan=%+v err=%v out=%q", plan, err, out.String())
	}

	// ~ expansion on -f and -w.
	out.Reset()
	plan, err = prepare([]string{"-n", "-f", "~/.config/plumb/rules", "-w", "~/proj", "a.go"}, strings.NewReader(""), false, &out)
	want := "line 1: \"open\" " + strconv.Quote(workFile) + "\n"
	if err != nil || plan != nil || out.String() != want {
		t.Errorf("~ flags: plan=%+v err=%v out=%q, want %q", plan, err, out.String(), want)
	}
}

func TestRealExecAndSignals(t *testing.T) {
	t.Parallel()

	work := t.TempDir()
	targetFile := filepath.Join(work, "a b; $wdir.txt")
	if err := os.WriteFile(targetFile, []byte("hi\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	rulesFile := writeTempRules(t,
		"match ^fail7$\nrun "+helperRuleCmd(t, "fail7")+"\n\n"+
			"match ^sigign$\nrun "+helperRuleCmd(t, "check-sigign")+"\n\n"+
			"is file\nrun "+helperRuleCmd(t, "file $file $line")+"\n\n"+
			"run "+helperRuleCmd(t, "raw $data")+"\n",
	)

	// Positional target passes stdin through, chdirs to -w, and sets PWD.
	out, errOut, code := runPlumb(t, "pass-through", nil, "-f", rulesFile, "-w", work, "a b; $wdir.txt:9-20")
	if code != 0 || errOut != "" {
		t.Fatalf("positional exec: code=%d out=%q err=%q", code, out, errOut)
	}
	var rep probeReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("decode probe: %v (raw=%q)", err, out)
	}
	if !slices.Equal(rep.Args, []string{"file", targetFile, "9"}) {
		t.Errorf("argv = %q, want %q", rep.Args, []string{"file", targetFile, "9"})
	}
	if rep.Stdin != "pass-through" {
		t.Errorf("stdin = %q, want %q", rep.Stdin, "pass-through")
	}
	wantCwd, _ := filepath.EvalSymlinks(work)
	gotCwd, _ := filepath.EvalSymlinks(rep.Cwd)
	if gotCwd != wantCwd || rep.PWD != work {
		t.Errorf("cwd/PWD = (%q, %q), want (%q, %q)", gotCwd, rep.PWD, wantCwd, work)
	}

	// Piped target leaves stdin at EOF for the exec'd child.
	out, errOut, code = runPlumb(t, "hello\n", nil, "-f", rulesFile, "-w", work)
	if code != 0 || errOut != "" {
		t.Fatalf("piped exec: code=%d out=%q err=%q", code, out, errOut)
	}
	rep = probeReport{}
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("decode piped probe: %v", err)
	}
	if !slices.Equal(rep.Args, []string{"raw", "hello"}) || rep.Stdin != "" {
		t.Errorf("piped probe = %+v, want [raw hello] empty stdin", rep)
	}

	// Exact child exit code is preserved via syscall.Exec.
	_, errOut, code = runPlumb(t, "", nil, "-f", rulesFile, "-w", work, "fail7")
	if code != 7 || errOut != "child failed\n" {
		t.Errorf("fail7: code=%d err=%q, want (7, %q)", code, errOut, "child failed\n")
	}

	// SIG_IGN is preserved across syscall.Exec.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "sh", "-c", `trap "" INT; exec "$@"`, "_", exe, "-test.run=^TestHelperProcess$", "--", "--plumb-main", "-f", rulesFile, "-w", work, "sigign")
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil || outBuf.String() != "ignored\n" || errBuf.Len() != 0 {
		t.Errorf("SIG_IGN: err=%v out=%q stderr=%q", err, outBuf.String(), errBuf.String())
	}

	// Default rules path honors absolute XDG_CONFIG_HOME.
	xdg := t.TempDir()
	xdgRulesDir := filepath.Join(xdg, "plumb")
	if err := os.MkdirAll(xdgRulesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(xdgRulesDir, "rules"), []byte("match ^xdg$\nrun echo ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(), "XDG_CONFIG_HOME="+xdg)
	out, errOut, code = runPlumb(t, "", env, "-n", "xdg")
	if code != 0 || errOut != "" || out != "line 1: \"echo\" \"ok\"\n" {
		t.Errorf("XDG_CONFIG_HOME default rules: code=%d out=%q err=%q", code, out, errOut)
	}
}
