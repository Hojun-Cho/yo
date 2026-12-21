package to

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
)

const (
	maxSSELineBytes   = 1 << 20
	maxErrorBodySize  = 16 << 10
	maxErrorSnippet   = 200
	dialTimeout       = 10 * time.Second
	streamIdleTimeout = 60 * time.Second
)

var errStreamTimeout = errors.New("stream timed out")

// Request describes one translation, proofreading, or explanation call.
// A zero Target auto-detects the target language for Mode and Text.
type Request struct {
	Mode   Mode
	Target Lang
	Text   string
}

// Client streams completions from an OpenAI-compatible /chat/completions endpoint.
type Client struct {
	httpClient *http.Client
	endpoint   string
	model      string
	key        string
	params     map[string]json.RawMessage
}

// NewClient validates cfg and returns a streaming Client.
func NewClient(cfg Config) (*Client, error) {
	endpoint, err := endpointURL(cfg.URL)
	if err != nil {
		return nil, err
	}
	model := strings.Trim(cfg.Model, " \t")
	if model == "" {
		return nil, errors.New("missing model")
	}
	if !ValidToken(model) {
		return nil, errors.New("model cannot contain whitespace or control characters")
	}
	key := strings.Trim(cfg.Key, " \t")
	if key != "" && !ValidToken(key) {
		return nil, errors.New("key cannot contain whitespace or control characters")
	}
	tr := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout: dialTimeout,
		IdleConnTimeout:     90 * time.Second,
	}
	return &Client{
		httpClient: &http.Client{
			Transport: tr,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		endpoint: endpoint,
		model:    model,
		key:      key,
		params:   maps.Clone(cfg.Params),
	}, nil
}

func endpointURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return "", errors.New("server URL must use http:// or https:// with a host")
	}
	p := strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(p, "/chat/completions") {
		p += "/chat/completions"
	}
	u.Path = p
	u.RawPath = ""
	return u.String(), nil
}

// Stream sends req to the configured endpoint and writes streamed text chunks to dst.
func (c *Client) Stream(ctx context.Context, req Request, dst io.Writer) error {
	if strings.TrimSpace(req.Text) == "" {
		return errors.New("empty request text")
	}
	req.Target = targetLang(req.Mode, req.Text, req.Target)

	payload := map[string]any{"temperature": 0}
	for k, v := range c.params {
		if v == nil {
			delete(payload, k)
		} else {
			payload[k] = v
		}
	}
	payload["model"] = c.model
	payload["stream"] = true
	payload["messages"] = buildMessages(req)

	rawBody, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode request: %w", err)
	}

	streamCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	httpReq, err := http.NewRequestWithContext(streamCtx, http.MethodPost, c.endpoint, bytes.NewReader(rawBody))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if c.key != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.key)
	}

	idle := time.AfterFunc(streamIdleTimeout, func() { cancel(errStreamTimeout) })
	defer idle.Stop()

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		if errors.Is(context.Cause(streamCtx), errStreamTimeout) {
			return errStreamTimeout
		}
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		if loc := sanitizeErrorText(resp.Header.Get("Location")); loc != "" {
			return fmt.Errorf("HTTP %d redirect to %s (update url in config)", resp.StatusCode, loc)
		}
		return fmt.Errorf("HTTP %d redirect (update url in config)", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodySize))
		return formatHTTPError(resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		mt, _, err := mime.ParseMediaType(ct)
		if err != nil {
			return fmt.Errorf("invalid content-type %q", sanitizeErrorText(ct))
		}
		if mt != "text/event-stream" && mt != "text/plain" {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodySize))
			if msg := extractErrorMessage(body); msg != "" {
				return errors.New(msg)
			}
			if mt == "application/json" {
				return errors.New("invalid stream response")
			}
			return fmt.Errorf("unexpected content-type %q", sanitizeErrorText(ct))
		}
	}

	idle.Reset(streamIdleTimeout)
	err = parseSSE(resp.Body, func() { idle.Reset(streamIdleTimeout) }, func(chunk string) error {
		_, err := io.WriteString(dst, chunk)
		return err
	})
	if err != nil && errors.Is(context.Cause(streamCtx), errStreamTimeout) {
		return errStreamTimeout
	}
	return err
}

type sseState uint8

const (
	sseInit sseState = iota
	sseOpen
	sseContent
)

type sseEvent struct {
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Content string `json:"content"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Error json.RawMessage `json:"error"`
}

func parseSSE(r io.Reader, onLine func(), emit func(string) error) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 8192), maxSSELineBytes)

	var (
		state     sseState
		eventName string
	)
	for sc.Scan() {
		if onLine != nil {
			onLine()
		}
		line := sc.Text()
		if line == "" {
			eventName = ""
			continue
		}
		if v, ok := strings.CutPrefix(line, "event:"); ok {
			eventName = strings.TrimSpace(v)
			continue
		}
		v, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue
		}
		payload := strings.TrimSpace(v)
		if payload == "" {
			continue
		}
		if eventName == "error" {
			if msg := extractErrorMessage([]byte(payload)); msg != "" {
				return errors.New(msg)
			}
			if msg := sanitizeErrorText(payload); msg != "" {
				return errors.New(msg)
			}
			return errors.New("stream error")
		}
		if eventName != "" && eventName != "message" {
			continue
		}
		if payload == "[DONE]" {
			if state != sseContent {
				return errors.New("model returned no text")
			}
			return nil
		}
		if payload[0] != '{' {
			return errors.New("invalid stream event")
		}
		if state == sseInit {
			state = sseOpen
		}

		var ev sseEvent
		if err := json.Unmarshal([]byte(payload), &ev); err != nil {
			return fmt.Errorf("decode stream event: %w", err)
		}
		if msg := streamError(ev.Error); msg != "" {
			return errors.New(msg)
		}

		for _, ch := range ev.Choices {
			if ch.Index != 0 {
				continue
			}
			if ch.Delta.Content != "" {
				if hasVisibleText(ch.Delta.Content) {
					state = sseContent
				}
				if err := emit(ch.Delta.Content); err != nil {
					return err
				}
			}
			switch ch.FinishReason {
			case "":
			case "length":
				return errors.New("reply hit output limit")
			case "content_filter":
				return errors.New("content filter stopped reply")
			case "error":
				return errors.New("model stream failed")
			default:
				if state != sseContent {
					return errors.New("model returned no text")
				}
				return nil
			}
			break
		}
	}
	if err := sc.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return errors.New("sse line exceeds limit")
		}
		return err
	}
	if state == sseOpen || state == sseContent {
		return errors.New("connection interrupted")
	}
	return errors.New("invalid stream response")
}

func formatHTTPError(status int, body []byte) error {
	if msg := extractErrorMessage(body); msg != "" {
		return fmt.Errorf("HTTP %d: %s", status, msg)
	}
	if s := strings.TrimSpace(string(body)); s != "" && s[0] != '<' {
		if msg := sanitizeErrorText(s); msg != "" {
			return fmt.Errorf("HTTP %d: %s", status, msg)
		}
	}
	return fmt.Errorf("HTTP %d: %s", status, http.StatusText(status))
}

func extractErrorMessage(body []byte) string {
	var env struct {
		Error   json.RawMessage `json:"error"`
		Message json.RawMessage `json:"message"`
		Detail  json.RawMessage `json:"detail"`
	}
	if json.Unmarshal(body, &env) != nil {
		return ""
	}
	for _, raw := range []json.RawMessage{env.Error, env.Message, env.Detail} {
		if msg := decodeErrorField(raw); msg != "" {
			return msg
		}
	}
	return ""
}

func decodeErrorField(raw json.RawMessage) string {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(b, &s) == nil {
		return sanitizeErrorText(s)
	}
	var obj struct {
		Message string `json:"message"`
		Detail  string `json:"detail"`
	}
	if json.Unmarshal(b, &obj) == nil {
		if msg := sanitizeErrorText(obj.Message); msg != "" {
			return msg
		}
		return sanitizeErrorText(obj.Detail)
	}
	return ""
}

func streamError(raw json.RawMessage) string {
	b := bytes.TrimSpace(raw)
	switch string(b) {
	case "", "null", "false", `""`, "{}":
		return ""
	}
	if msg := decodeErrorField(b); msg != "" {
		return msg
	}
	return sanitizeErrorText(string(b))
}

func sanitizeErrorText(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	var b strings.Builder
	for _, r := range strings.TrimSpace(s) {
		if b.Len() >= maxErrorSnippet {
			break
		}
		if unicode.IsControl(r) {
			b.WriteByte(' ')
		} else {
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}
