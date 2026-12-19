package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
)

type capturedReq struct {
	Model    string           `json:"model"`
	Messages []map[string]any `json:"messages"`
}

func writeConfigFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func startStubServer(t *testing.T) <-chan capturedReq {
	t.Helper()
	reqCh := make(chan capturedReq, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body capturedReq
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		reqCh <- body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"결과\"}}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	cfgPath := writeConfigFile(t, fmt.Sprintf("url %s/v1\nmodel base-model\n", srv.URL))
	t.Setenv("TO_CONFIG", cfgPath)
	return reqCh
}

func unexpectedStdin() io.Reader {
	return iotest.ErrReader(errors.New("unexpected stdin read"))
}

func TestRunCLI(t *testing.T) {
	ctx := context.Background()

	t.Run("positional_never_reads_stdin", func(t *testing.T) {
		reqCh := startStubServer(t)

		var out, errOut bytes.Buffer
		if code := run(ctx, []string{"hello", "world"}, unexpectedStdin(), true, &out, true, &errOut); code != 0 || out.String() != "결과\n" || errOut.Len() != 0 {
			t.Fatalf("code=%d out=%q err=%q", code, out.String(), errOut.String())
		}
		req := <-reqCh
		if user, _ := req.Messages[1]["content"].(string); user != "hello world" {
			t.Errorf("user content = %q, want %q", user, "hello world")
		}

		out.Reset()
		errOut.Reset()
		if code := run(ctx, []string{""}, unexpectedStdin(), false, &out, false, &errOut); code != 2 || errOut.Len() == 0 {
			t.Fatalf("empty positional arg: code=%d out=%q err=%q, want code 2", code, out.String(), errOut.String())
		}
		if len(reqCh) != 0 {
			t.Fatal("empty positional arg unexpectedly called server")
		}
	})

	t.Run("flags_before_positional", func(t *testing.T) {
		reqCh := startStubServer(t)

		var out, errOut bytes.Buffer
		args := []string{"-t", "ko", "-t=en", "-m", "first", "-m=override-m", "hello"}
		if code := run(ctx, args, unexpectedStdin(), false, &out, false, &errOut); code != 0 || out.String() != "결과\n" {
			t.Fatalf("code=%d out=%q err=%q", code, out.String(), errOut.String())
		}
		req := <-reqCh
		if req.Model != "override-m" {
			t.Errorf("model = %q, want override-m", req.Model)
		}
		if sys, _ := req.Messages[0]["content"].(string); !strings.Contains(sys, "into natural English") {
			t.Errorf("repeated flags did not pick last value: %q", sys)
		}

		for _, tc := range []struct {
			args     []string
			wantUser string
			wantSys  string
		}{
			{[]string{"hello", "-e", "-p", "-t", "en"}, "hello -e -p -t en", "translation"},
			{[]string{"-p", "I", "has", "-e"}, "I has -e", "proofreading"},
			{[]string{"-", "fix", "bug"}, "- fix bug", "translation"},
			{[]string{"--", "-"}, "-", "translation"},
			{[]string{"-t", "en", "--", "-"}, "-", "translation"},
		} {
			out.Reset()
			errOut.Reset()
			if code := run(ctx, tc.args, unexpectedStdin(), false, &out, false, &errOut); code != 0 || out.String() != "결과\n" {
				t.Fatalf("%v: code=%d out=%q err=%q", tc.args, code, out.String(), errOut.String())
			}
			req = <-reqCh
			if sys, _ := req.Messages[0]["content"].(string); !strings.Contains(sys, tc.wantSys) {
				t.Errorf("%v system = %q, want containing %q", tc.args, sys, tc.wantSys)
			}
			if user, _ := req.Messages[1]["content"].(string); user != tc.wantUser {
				t.Errorf("%v user = %q, want %q", tc.args, user, tc.wantUser)
			}
		}
	})

	t.Run("stdin_tty_and_double_dash", func(t *testing.T) {
		reqCh := startStubServer(t)

		var out, errOut bytes.Buffer
		if code := run(ctx, nil, unexpectedStdin(), true, &out, false, &errOut); code != 2 || errOut.Len() == 0 {
			t.Fatalf("bare TTY: code=%d out=%q err=%q, want code 2", code, out.String(), errOut.String())
		}
		if len(reqCh) != 0 {
			t.Fatal("bare TTY unexpectedly called server")
		}

		for _, tc := range []struct {
			args         []string
			stdinCharDev bool
		}{
			{[]string{"-"}, true},
			{[]string{"-"}, false},
			{[]string{"--"}, false},
		} {
			out.Reset()
			errOut.Reset()
			if code := run(ctx, tc.args, strings.NewReader("code()\n"), tc.stdinCharDev, &out, true, &errOut); code != 0 || out.String() != "결과\n" {
				t.Fatalf("%v (tty=%v): code=%d out=%q err=%q", tc.args, tc.stdinCharDev, code, out.String(), errOut.String())
			}
			req := <-reqCh
			if user, _ := req.Messages[1]["content"].(string); user != "code()" {
				t.Errorf("%v user = %q, want %q", tc.args, user, "code()")
			}
		}

		out.Reset()
		errOut.Reset()
		if code := run(ctx, []string{"--", "-e", "is", "a", "flag"}, unexpectedStdin(), false, &out, false, &errOut); code != 0 || out.String() != "결과\n" {
			t.Fatalf("-- -e: code=%d out=%q err=%q", code, out.String(), errOut.String())
		}
		req := <-reqCh
		if user, _ := req.Messages[1]["content"].(string); user != "-e is a flag" {
			t.Errorf("-- -e user = %q, want %q", user, "-e is a flag")
		}
	})

	t.Run("piped_formatting_and_explain_indent", func(t *testing.T) {
		reqCh := startStubServer(t)

		var out, errOut bytes.Buffer
		if code := run(ctx, nil, strings.NewReader("  hello"), false, &out, false, &errOut); code != 0 || out.String() != "  결과" {
			t.Fatalf("piped no-nl: code=%d out=%q err=%q", code, out.String(), errOut.String())
		}
		<-reqCh

		out.Reset()
		errOut.Reset()
		if code := run(ctx, []string{"-e"}, strings.NewReader("    if err != nil {\n        return err\n    }\n"), false, &out, false, &errOut); code != 0 || out.String() != "결과\n" {
			t.Fatalf("explain indented: code=%d out=%q err=%q, want %q", code, out.String(), errOut.String(), "결과\n")
		}
		<-reqCh
	})

	t.Run("usage_and_validation_errors", func(t *testing.T) {
		reqCh := startStubServer(t)

		for _, tc := range []struct {
			name  string
			args  []string
			stdin string
		}{
			{"empty_stdin", nil, "   \n"},
			{"invalid_utf8_stdin", nil, "\xff\xfehello"},
			{"nul_byte_stdin", nil, "hello\x00world"},
			{"oversize_stdin", nil, strings.Repeat("a", maxInputBytes+1)},
			{"whitespace_model", []string{"-m", "bad model", "hello"}, ""},
			{"blank_model", []string{"-m", "  ", "hi"}, ""},
			{"conflict_e_p", []string{"-e", "-p", "hi"}, ""},
			{"bad_lang", []string{"-t", "ja", "hi"}, ""},
			{"missing_flag_arg", []string{"-t"}, ""},
			{"unknown_flag", []string{"-z", "hi"}, ""},
		} {
			var out, errOut bytes.Buffer
			if code := run(ctx, tc.args, strings.NewReader(tc.stdin), false, &out, false, &errOut); code != 2 || errOut.Len() == 0 {
				t.Errorf("%s: code=%d stderr=%q, want code 2", tc.name, code, errOut.String())
			}
			if len(reqCh) != 0 {
				t.Fatalf("%s unexpectedly called server", tc.name)
			}
		}
	})

	t.Run("help", func(t *testing.T) {
		for _, flagArg := range []string{"-h", "-help", "--help"} {
			var out, errOut bytes.Buffer
			if code := run(ctx, []string{flagArg}, nil, false, &out, false, &errOut); code != 0 || !strings.Contains(out.String(), "usage: to") {
				t.Errorf("%s: code=%d out=%q", flagArg, code, out.String())
			}
		}
	})

	t.Run("abrupt_http_close_exits_1", func(t *testing.T) {
		dropSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "no hijack", http.StatusInternalServerError)
				return
			}
			conn, _, err := hj.Hijack()
			if err == nil {
				_ = conn.Close()
			}
		}))
		defer dropSrv.Close()
		t.Setenv("TO_CONFIG", writeConfigFile(t, fmt.Sprintf("url %s/v1\nmodel m\n", dropSrv.URL)))

		var out, errOut bytes.Buffer
		if code := run(ctx, []string{"hello"}, nil, false, &out, false, &errOut); code != 1 || errOut.Len() == 0 {
			t.Errorf("dropped http conn: code=%d stderr=%q, want (1, non-empty)", code, errOut.String())
		}
	})

	t.Run("mid_stream_error_newline_on_tty_and_pipe", func(t *testing.T) {
		partialSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"part\"}}]}\n\n")
		}))
		defer partialSrv.Close()
		t.Setenv("TO_CONFIG", writeConfigFile(t, fmt.Sprintf("url %s/v1\nmodel m\n", partialSrv.URL)))

		var ttyOut, ttyErr bytes.Buffer
		if code := run(ctx, []string{"hello"}, nil, false, &ttyOut, true, &ttyErr); code != 1 || ttyOut.String() != "part\n" || ttyErr.Len() == 0 {
			t.Errorf("tty mid-stream err: code=%d out=%q err=%q, want (1, %q, non-empty)", code, ttyOut.String(), ttyErr.String(), "part\n")
		}

		var pipeOut, pipeErr bytes.Buffer
		if code := run(ctx, nil, strings.NewReader("hello"), false, &pipeOut, false, &pipeErr); code != 1 || pipeOut.String() != "part\n" || pipeErr.Len() == 0 {
			t.Errorf("pipe mid-stream err: code=%d out=%q err=%q, want (1, %q, non-empty)", code, pipeOut.String(), pipeErr.String(), "part\n")
		}
	})

	t.Run("missing_config_fails_before_reading_stdin_and_reports_path", func(t *testing.T) {
		cfgFile := writeConfigFile(t, "model m\n")
		t.Setenv("TO_CONFIG", cfgFile)
		var out, errOut bytes.Buffer
		if code := run(ctx, nil, unexpectedStdin(), false, &out, false, &errOut); code != 1 || !strings.Contains(errOut.String(), cfgFile) {
			t.Errorf("missing url: code=%d stderr=%q, want (1, containing %q)", code, errOut.String(), cfgFile)
		}

		missingFile := filepath.Join(t.TempDir(), "missing.conf")
		t.Setenv("TO_CONFIG", missingFile)
		out.Reset()
		errOut.Reset()
		if code := run(ctx, nil, unexpectedStdin(), false, &out, false, &errOut); code != 1 || !strings.Contains(errOut.String(), missingFile) {
			t.Errorf("missing config: code=%d stderr=%q, want (1, containing %q)", code, errOut.String(), missingFile)
		}
	})
}
