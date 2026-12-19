package to_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Hojun-Cho/yo/internal/to"
)

func runWrap(t *testing.T, out string, wrap to.Wrap) string {
	t.Helper()
	var buf bytes.Buffer
	ws := to.NewWrapStream(&buf, wrap)
	if _, err := ws.Write([]byte(out)); err != nil {
		t.Fatalf("WrapStream.Write: %v", err)
	}
	if err := ws.Flush(); err != nil {
		t.Fatalf("WrapStream.Flush: %v", err)
	}
	if err := ws.Flush(); err != nil {
		t.Fatalf("WrapStream second Flush: %v", err)
	}
	return buf.String()
}

func TestDetectAndLang(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		in   string
		want to.Lang
	}{
		{"", to.LangEn},
		{"   \n\t", to.LangEn},
		{"123 456 -> 789", to.LangEn},
		{"hello world", to.LangEn},
		{"안녕하세요", to.LangKo},
		{"fix: handle nil in parseConfig", to.LangEn},
		{"worker pool mutex lock 경합 수정", to.LangKo},
		{"이 함수는 `parseConfig`를 호출합니다", to.LangKo},
		{"see https://example.com/한글/문서 for details", to.LangEn},
		{"[안녕하세요](https://example.com)", to.LangKo},
		{"[hello world](https://example.com/한글)", to.LangEn},
		{"https://example.com)참고", to.LangKo},
		{"```go\n// 한국어 주석입니다\n```", to.LangKo},
		{"```go\nfunc main() { println(\"hello\") }\n```", to.LangEn},
	} {
		if got := to.Detect(tc.in); got != tc.want {
			t.Errorf("Detect(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}

	for _, tc := range []struct {
		in   string
		want to.Lang
		ok   bool
	}{
		{"ko", to.LangKo, true},
		{" KO ", to.LangKo, true},
		{"en", to.LangEn, true},
		{"EN", to.LangEn, true},
		{"korean", to.LangNone, false},
		{"english", to.LangNone, false},
		{"ja", to.LangNone, false},
		{"", to.LangNone, false},
	} {
		got, err := to.ParseLang(tc.in)
		if (err == nil) != tc.ok || got != tc.want {
			t.Errorf("ParseLang(%q) = (%v, %v), want (%v, ok=%v)", tc.in, got, err, tc.want, tc.ok)
		}
	}
}

func TestCleanAndWrapStream(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		in      string
		cleaned string
		out     string
		want    string
	}{
		{"", "", "x", "x"},
		{"hello", "hello", "안녕", "안녕"},
		{"  hello", "hello", "안녕", "  안녕"},
		{"    a\n      b", "a\n  b", "x\n  y", "    x\n      y"},
		{"    a\n  b", "  a\nb", "  x\ny", "    x\n  y"},
		{"  a\nb\n", "  a\nb", "  a\nb", "  a\nb\n"},
		{"  - one\n  - two", "- one\n- two", "- 하나\n- 둘", "  - 하나\n  - 둘"},
		{"a\r\nb", "a\nb", "x\ny", "x\r\ny"},
		{"a\r\nb\r\n", "a\nb", "x\ny", "x\r\ny\r\n"},
		{"a\r\nb\nc", "a\nb\nc", "x\ny", "x\ny"},
		{"\nhello\n\n", "hello", "x", "\nx\n\n"},
		{"\n  a\n\n  b\n\n", "a\n\nb", "x\n\ny", "\n  x\n\n  y\n\n"},
		{"hello  \n", "hello", "x", "x\n"},
		{"a\n\nb", "a\n\nb", "x\n\ny", "x\n\ny"},
		{"  a\n\n  b", "a\n\nb", "x\n\ny", "  x\n\n  y"},
		{"  a", "a", "\n  x \n", "  x"},
		{"a", "a", "x   \ny", "x\ny"},
		{"a\u00A0b", "a b", "x", "x"},
		{"\u3000hello\u3000", "\u3000hello\u3000", "\u3000안녕\u3000", "\u3000안녕\u3000"},
		{"a\u200Bb\u00ADc\uFEFFd\u2060e", "abcde", "x", "x"},
		{"│ hello │", "│ hello │", "│ 안녕 │", "│ 안녕 │"},
		{"├── a\n└── b", "├── a\n└── b", "├── 가\n└── 나", "├── 가\n└── 나"},
	} {
		cleaned, wrap := to.Clean(tc.in)
		if cleaned != tc.cleaned {
			t.Errorf("Clean(%q).text = %q, want %q", tc.in, cleaned, tc.cleaned)
		}
		if got := runWrap(t, tc.out, wrap); got != tc.want {
			t.Errorf("WrapStream(%q, %q) = %q, want %q", tc.in, tc.out, got, tc.want)
		}

		var buf bytes.Buffer
		ws := to.NewWrapStream(&buf, wrap)
		for i := range len(tc.out) {
			if _, err := ws.Write([]byte{tc.out[i]}); err != nil {
				t.Fatalf("WrapStream byte write: %v", err)
			}
		}
		if err := ws.Flush(); err != nil {
			t.Fatalf("WrapStream flush: %v", err)
		}
		if err := ws.Flush(); err != nil {
			t.Fatalf("WrapStream second flush: %v", err)
		}
		if buf.String() != tc.want {
			t.Errorf("WrapStream 1-byte(%q, %q) = %q, want %q", tc.in, tc.out, buf.String(), tc.want)
		}
	}

	_, wrap := to.Clean("\r\n\r\n    if err != nil {\r\n        return err\r\n    }\r\n\r\n\r\n")
	if got, want := runWrap(t, "  hello\nworld\n", wrap.ForMode(to.ModeExplain, false)), "hello\r\nworld\r\n"; got != want {
		t.Errorf("ModeExplain wrap = %q, want %q", got, want)
	}

	pr, pw := io.Pipe()
	_ = pr.Close()
	ws := to.NewWrapStream(pw, wrap)
	if ws.Wrote() {
		t.Error("Wrote() = true before Write, want false")
	}
	if _, err := ws.Write([]byte("hello")); err == nil {
		t.Error("WrapStream.Write to closed pipe succeeded, want error")
	}
	if ws.Wrote() {
		t.Error("Wrote() = true after 0-byte failed Write, want false")
	}
}

func TestConfigAndClientValidation(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		raw string
		ok  bool
	}{
		{"https://openrouter.ai/api/v1", true},
		{"https://llm.example.com/v1/chat/completions", true},
		{"http://box:8000/v1", true},
		{"HTTP://box:8000/v1", true},
		{"http://box.tail1234.ts.net:8000/v1", true},
		{"http://127.0.0.1:8000/v1", true},
		{"http://[::1]:8000/v1", true},
		{"https://llm.example.com/v1?api-version=2024-06-01", true},
		{"http://[[::1]]:8000/v1", false},
		{"ftp://box:8000/v1", false},
		{"http:///v1", false},
		{"", false},
	} {
		_, err := to.NewClient(to.Config{URL: tc.raw, Model: "m"})
		if (err == nil) != tc.ok {
			t.Errorf("NewClient(%q) err = %v, want ok=%v", tc.raw, err, tc.ok)
		}
	}

	for _, tc := range []struct {
		name string
		cfg  to.Config
	}{
		{"blank_model", to.Config{URL: "http://127.0.0.1:8000/v1", Model: "   "}},
		{"invalid_utf8_model", to.Config{URL: "http://127.0.0.1:8000/v1", Model: "\xffbad"}},
		{"space_model", to.Config{URL: "http://127.0.0.1:8000/v1", Model: "a b"}},
		{"control_key", to.Config{URL: "http://127.0.0.1:8000/v1", Model: "m", Key: "k\r\n"}},
		{"nul_key", to.Config{URL: "http://127.0.0.1:8000/v1", Model: "m", Key: "k\x00"}},
	} {
		if _, err := to.NewClient(tc.cfg); err == nil {
			t.Errorf("NewClient(%s) succeeded, want error", tc.name)
		}
	}

	cfg, err := to.ParseConfig(strings.NewReader("\xef\xbb\xbfurl http://127.0.0.1:8000/v1\nmodel m\nparam seed 9007199254740993\n"))
	if err != nil {
		t.Fatalf("ParseConfig BOM/int64: %v", err)
	}
	encoded, err := json.Marshal(cfg.Params)
	if err != nil || !strings.Contains(string(encoded), "9007199254740993") {
		t.Errorf("int64 param lost precision: %s (%v)", encoded, err)
	}

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"unknown_key", "bogus value\n"},
		{"missing_value", "url\n"},
		{"param_no_val", "param temperature\n"},
		{"param_bad_json", "param reasoning {bad}\n"},
		{"param_trailing", "param temperature 0 1\n"},
		{"param_reserved_model", "param model \"x\"\n"},
		{"param_reserved_model_null", "param model null\n"},
		{"param_reserved_stream", "param stream false\n"},
		{"param_reserved_messages", "param messages []\n"},
		{"param_ctrl_key", "param bad\x1bkey 1\n"},
		{"oversized_config", strings.Repeat("#", (1<<20)+1)},
		{"invalid_utf8_config", "url http://box:8000/v1\nmodel \xff\n"},
		{"nul_byte_config", "url http://box:8000/v1\nmodel m\x00\n"},
		{"control_char_key", "url http://box:8000/v1\nmodel m\nkey sk-\x1b1\n"},
		{"url_inline_comment", "url http://box:8000/v1 # local\n"},
		{"model_extra_token", "model m extra\n"},
		{"key_extra_token", "key sk-1 extra\n"},
	} {
		if _, err := to.ParseConfig(strings.NewReader(tc.raw)); err == nil {
			t.Errorf("ParseConfig(%s) succeeded, want error", tc.name)
		}
	}
}

func TestLoadConfig(t *testing.T) {
	t.Run("xdg_absolute", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "to", "config")
		if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
			t.Fatal(err)
		}
		cfgText := "# comment\n\nurl    https://openrouter.ai/api/v1\nmodel  m1\nkey    sk-secret\nparam  temperature null\nparam  reasoning {\"enabled\":false}\n"
		if err := os.WriteFile(cfgPath, []byte(cfgText), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TO_CONFIG", "")
		t.Setenv("XDG_CONFIG_HOME", dir)
		t.Setenv("HOME", t.TempDir())

		cfg, gotPath, err := to.LoadConfig()
		if err != nil {
			t.Fatalf("LoadConfig XDG: %v", err)
		}
		if gotPath != cfgPath {
			t.Errorf("path = %q, want %q", gotPath, cfgPath)
		}
		if cfg.URL != "https://openrouter.ai/api/v1" || cfg.Model != "m1" || cfg.Key != "sk-secret" {
			t.Errorf("cfg = %+v", cfg)
		}
		if v, ok := cfg.Params["temperature"]; !ok || v != nil {
			t.Errorf("Params[temperature] = (%v, %v), want (nil, true)", v, ok)
		}
		if cfg.Params["reasoning"] == nil {
			t.Errorf("Params[reasoning] missing: %+v", cfg.Params)
		}
	})

	t.Run("relative_xdg_falls_back_to_home", func(t *testing.T) {
		homeDir := t.TempDir()
		homeCfg := filepath.Join(homeDir, ".config", "to", "config")
		if err := os.MkdirAll(filepath.Dir(homeCfg), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(homeCfg, []byte("url http://127.0.0.1:9000/v1\nmodel home-m\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TO_CONFIG", "")
		t.Setenv("XDG_CONFIG_HOME", "relative/dir")
		t.Setenv("HOME", homeDir)
		t.Setenv("USERPROFILE", homeDir)

		cfg, gotPath, err := to.LoadConfig()
		if err != nil || cfg.Model != "home-m" || gotPath != homeCfg {
			t.Errorf("relative XDG fallback = (%+v, %q, %v)", cfg, gotPath, err)
		}
	})

	t.Run("tilde_to_config", func(t *testing.T) {
		homeDir := t.TempDir()
		customCfg := filepath.Join(homeDir, ".config", "to", "local")
		if err := os.MkdirAll(filepath.Dir(customCfg), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(customCfg, []byte("url http://box:8000/v1\nmodel local-m\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TO_CONFIG", "~/.config/to/local")
		t.Setenv("HOME", homeDir)
		t.Setenv("USERPROFILE", homeDir)

		cfg, gotPath, err := to.LoadConfig()
		if err != nil || cfg.Model != "local-m" || gotPath != customCfg {
			t.Errorf("tilde TO_CONFIG = (%+v, %q, %v)", cfg, gotPath, err)
		}
	})

	t.Run("missing_config_fails", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "missing")
		t.Setenv("TO_CONFIG", missing)
		if _, gotPath, err := to.LoadConfig(); err == nil || gotPath != missing {
			t.Errorf("missing TO_CONFIG = (%q, %v), want error with path %q", gotPath, err, missing)
		}
	})
}

func TestStreamClient(t *testing.T) {
	t.Parallel()

	t.Run("streaming_params_auth_and_path_normalization", func(t *testing.T) {
		t.Parallel()
		for _, pathCase := range []struct {
			base string
			want string
		}{
			{"/api/v1", "/api/v1/chat/completions"},
			{"/api/", "/api/chat/completions"},
			{"/v1/chat/completions", "/v1/chat/completions"},
		} {
			var gotPath, gotAuth string
			var gotBody map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				gotAuth = r.Header.Get("Authorization")
				if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
				fl, _ := w.(http.Flusher)
				chunks := []string{
					": keepalive\n\n",
					"data: {\"choices\":[{\"delta\":{\"content\":\"안녕\u2028\"}}]}\n\n",
					"data: {\"choices\":[{\"delta\":{\"content\":\"세계\"},\"finish_reason\":\"stop\"}]}\n\n",
					"data: {\"choices\":[],\"usage\":{\"total_tokens\":10}}\n\n",
					"data: [DONE]\n\n",
				}
				for _, c := range chunks {
					_, _ = w.Write([]byte(c))
					if fl != nil {
						fl.Flush()
					}
				}
			}))
			c, err := to.NewClient(to.Config{
				URL:   srv.URL + pathCase.base,
				Model: "test-model",
				Key:   "  secret-key  ",
				Params: map[string]json.RawMessage{
					"temperature": nil,
					"reasoning":   json.RawMessage(`{"enabled":false}`),
				},
			})
			if err != nil {
				srv.Close()
				t.Fatalf("NewClient: %v", err)
			}

			var out bytes.Buffer
			err = c.Stream(t.Context(), to.Request{Text: "hello"}, &out)
			srv.Close()
			if err != nil {
				t.Fatalf("Stream(%s): %v", pathCase.base, err)
			}
			if gotPath != pathCase.want {
				t.Errorf("path = %q, want %q", gotPath, pathCase.want)
			}
			if out.String() != "안녕\u2028세계" {
				t.Errorf("output = %q, want %q", out.String(), "안녕\u2028세계")
			}
			if gotAuth != "Bearer secret-key" {
				t.Errorf("Authorization = %q, want Bearer secret-key", gotAuth)
			}
			if _, hasTemp := gotBody["temperature"]; hasTemp {
				t.Errorf("temperature was not deleted by null param: %v", gotBody)
			}
			if gotBody["reasoning"] == nil {
				t.Errorf("reasoning param missing: %v", gotBody)
			}
			msgs, _ := gotBody["messages"].([]any)
			if len(msgs) != 2 {
				t.Fatalf("messages len = %d, want 2", len(msgs))
			}
			sysMsg, _ := msgs[0].(map[string]any)
			if sys, _ := sysMsg["content"].(string); !strings.Contains(sys, "into natural Korean") {
				t.Errorf("system prompt missing Korean target: %q", sys)
			}
			userMsg, _ := msgs[1].(map[string]any)
			if content, _ := userMsg["content"].(string); content != "hello" {
				t.Errorf("user content = %q, want %q", content, "hello")
			}
		}
	})

	t.Run("modes_and_empty_text_guard", func(t *testing.T) {
		t.Parallel()
		var gotBody struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
		}))
		defer srv.Close()

		c, err := to.NewClient(to.Config{URL: srv.URL, Model: "m"})
		if err != nil {
			t.Fatal(err)
		}

		for _, tc := range []struct {
			mode       to.Mode
			text       string
			wantTarget to.Lang
		}{
			{to.ModeTranslate, "안녕하세요", to.LangEn},
			{to.ModeTranslate, "hello", to.LangKo},
			{to.ModeProofread, "안녕하세요", to.LangKo},
			{to.ModeProofread, "I has a apple", to.LangEn},
			{to.ModeExplain, "hello", to.LangKo},
		} {
			if err := c.Stream(t.Context(), to.Request{Mode: tc.mode, Text: tc.text}, &bytes.Buffer{}); err != nil {
				t.Fatalf("Stream auto(%v, %q): %v", tc.mode, tc.text, err)
			}
			autoSys := gotBody.Messages[0].Content
			if err := c.Stream(t.Context(), to.Request{Mode: tc.mode, Target: tc.wantTarget, Text: tc.text}, &bytes.Buffer{}); err != nil {
				t.Fatalf("Stream explicit(%v, %v, %q): %v", tc.mode, tc.wantTarget, tc.text, err)
			}
			if autoSys != gotBody.Messages[0].Content {
				t.Errorf("mode=%v text=%q auto prompt != explicit %v prompt", tc.mode, tc.text, tc.wantTarget)
			}
		}

		if err := c.Stream(t.Context(), to.Request{Mode: to.ModeExplain, Text: "hello"}, &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
		explainKo := gotBody.Messages[0].Content
		if err := c.Stream(t.Context(), to.Request{Mode: to.ModeExplain, Target: to.LangEn, Text: "hello"}, &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
		if gotBody.Messages[0].Content == explainKo {
			t.Error("ModeExplain with Target=LangEn matched default Korean prompt")
		}

		if err := c.Stream(t.Context(), to.Request{Text: "   "}, &bytes.Buffer{}); err == nil {
			t.Error("Stream with empty Text succeeded, want error")
		}
	})

	t.Run("sse_edge_cases_valid", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			body string
			want string
		}{
			{"extra_spaces", "data:  {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata:  [DONE]\n\n", "hi"},
			{"named_ping_event", "event: ping\ndata: keepalive\n\ndata: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\n", "hi"},
			{"false_error_field", "data: {\"error\":false,\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\n", "hi"},
			{"empty_string_error_field", "data: {\"error\":\"\",\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\n", "hi"},
			{"empty_object_error_field", "data: {\"error\":{},\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\n", "hi"},
			{"trailing_usage_after_stop", "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: {\"choices\":[],\"usage\":{\"total_tokens\":5}}\n\ndata: [DONE]\n\n", "hi"},
			{"multi_choice_ignores_index_1", "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}},{\"index\":1,\"delta\":{\"content\":\"other\"}}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", "hi"},
			{"proxy_finish_reason_end_turn", "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"end_turn\"}]}\n\n", "hi"},
		} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(tc.body))
			}))
			c, err := to.NewClient(to.Config{URL: srv.URL, Model: "m"})
			if err != nil {
				srv.Close()
				t.Fatal(err)
			}
			var out bytes.Buffer
			err = c.Stream(t.Context(), to.Request{Text: "hi"}, &out)
			srv.Close()
			if err != nil || out.String() != tc.want {
				t.Errorf("%s: got (%q, %v), want (%q, nil)", tc.name, out.String(), err, tc.want)
			}
		}
	})

	t.Run("redirect_rejected_without_following", func(t *testing.T) {
		t.Parallel()
		var targetHit bool
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetHit = true
			w.WriteHeader(http.StatusOK)
		}))
		defer target.Close()

		redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/v1/chat/completions", http.StatusMovedPermanently)
		}))
		defer redir.Close()

		c, err := to.NewClient(to.Config{URL: redir.URL + "/v1", Model: "m", Key: "sk-secret"})
		if err != nil {
			t.Fatal(err)
		}
		err = c.Stream(t.Context(), to.Request{Text: "hi"}, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "HTTP 301") {
			t.Errorf("redirect err = %v, want HTTP 301 redirect error", err)
		}
		if targetHit {
			t.Error("client followed redirect target, want fail-closed")
		}
	})

	t.Run("http_and_stream_errors", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name   string
			status int
			ct     string
			body   string
		}{
			{"http_404_string_error", 404, "application/json", `{"error":"model 'x' not found"}`},
			{"http_401_object_error", 401, "application/json", `{"error":{"message":"bad key"}}`},
			{"http_401_top_message", 401, "application/json", `{"message":"Unauthorized"}`},
			{"http_200_json_error", 200, "application/json", `{"error":{"message":"overloaded"}}`},
			{"sse_mid_error", 200, "text/event-stream", "data: {\"error\":{\"message\":\"rate limit\"}}\n\n"},
			{"sse_opaque_error", 200, "text/event-stream", "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\ndata: {\"error\":{\"code\":500,\"type\":\"server_error\"}}\n\ndata: [DONE]\n\n"},
			{"sse_event_error", 200, "text/event-stream", "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\nevent: error\ndata: {\"message\":\"upstream timeout\"}\n\ndata: [DONE]\n\n"},
			{"plain_text_502", 502, "text/plain", "upstream gateway down\nsecond line"},
			{"http_200_html", 200, "text/html", "<html><body>login</body></html>"},
			{"malformed_ct", 200, "text/event-stream; bad=", "data: [DONE]\n\n"},
			{"non_json_data_event", 200, "text/event-stream", "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\ndata: \"rate limit\"\n\ndata: [DONE]\n\n"},
			{"finish_length", 200, "text/event-stream", "data: {\"choices\":[{\"delta\":{\"content\":\"a\"},\"finish_reason\":\"length\"}]}\n\n"},
			{"finish_filter", 200, "text/event-stream", "data: {\"choices\":[{\"finish_reason\":\"content_filter\"}]}\n\n"},
			{"finish_error", 200, "text/event-stream", "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"error\"}]}\n\n"},
			{"empty_done", 200, "text/event-stream", "data: [DONE]\n\n"},
			{"empty_stop", 200, "text/event-stream", "data: {\"choices\":[{\"delta\":{\"content\":\"\"},\"finish_reason\":\"stop\"}]}\n\n"},
			{"whitespace_only", 200, "text/event-stream", "data: {\"choices\":[{\"delta\":{\"content\":\"   \\n\"}}]}\n\ndata: [DONE]\n\n"},
			{"unicode_whitespace_only", 200, "text/event-stream", "data: {\"choices\":[{\"delta\":{\"content\":\"\\u3000\\u200b\"}}]}\n\ndata: [DONE]\n\n"},
			{"truncated_stream", 200, "text/event-stream", "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n"},
			{"invalid_stream", 200, "text/event-stream", "not sse at all\n"},
		} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.ct)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			c, err := to.NewClient(to.Config{URL: srv.URL, Model: "m"})
			if err != nil {
				srv.Close()
				t.Fatal(err)
			}
			err = c.Stream(t.Context(), to.Request{Text: "hi"}, &bytes.Buffer{})
			srv.Close()
			if err == nil {
				t.Errorf("%s: succeeded, want error", tc.name)
			}
		}

		// ANSI / control characters and extra lines in JSON error messages are sanitized.
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"bad\u001b[2Jkey\nline2"}`))
		}))
		defer srv.Close()
		c, err := to.NewClient(to.Config{URL: srv.URL, Model: "m"})
		if err != nil {
			t.Fatal(err)
		}
		err = c.Stream(t.Context(), to.Request{Text: "hi"}, &bytes.Buffer{})
		if err == nil || strings.ContainsRune(err.Error(), '\x1b') || strings.Contains(err.Error(), "line2") {
			t.Errorf("ANSI/multiline error not sanitized: %q", err)
		}
	})

	t.Run("stop_returns_without_waiting_for_done", func(t *testing.T) {
		t.Parallel()
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\n"))
			if fl != nil {
				fl.Flush()
			}
			<-release
		}))
		defer func() {
			close(release)
			srv.Close()
		}()

		c, err := to.NewClient(to.Config{URL: srv.URL, Model: "m"})
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := c.Stream(t.Context(), to.Request{Text: "hi"}, &out); err != nil {
			t.Fatalf("Stream stop without [DONE]: %v", err)
		}
		if out.String() != "hi" {
			t.Errorf("out = %q, want %q", out.String(), "hi")
		}
	})

	t.Run("truncated_http_error_keeps_status", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("bad gateway"))
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
		}))
		defer srv.Close()

		c, err := to.NewClient(to.Config{URL: srv.URL, Model: "m"})
		if err != nil {
			t.Fatal(err)
		}
		err = c.Stream(t.Context(), to.Request{Text: "hi"}, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "HTTP 502") {
			t.Errorf("truncated 502 err = %v, want containing HTTP 502", err)
		}
	})

	t.Run("stalled_server_respects_context_deadline", func(t *testing.T) {
		t.Parallel()
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}))
		defer func() {
			close(release)
			srv.Close()
		}()

		c, err := to.NewClient(to.Config{URL: srv.URL, Model: "m"})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		if err := c.Stream(ctx, to.Request{Text: "hi"}, &bytes.Buffer{}); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("stalled Stream err = %v, want DeadlineExceeded", err)
		}
	})
}
