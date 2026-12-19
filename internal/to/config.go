// Package to translates, proofreads, and explains developer text via an
// OpenAI-compatible streaming endpoint.
package to

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Hojun-Cho/yo/internal/sys"
)

const maxConfigBytes = 1 << 20

// Config holds the endpoint, model, optional API key, and extra request parameters.
// A nil Params entry removes a default request field such as temperature.
type Config struct {
	URL    string
	Model  string
	Key    string
	Params map[string]json.RawMessage
}

func resolveConfigPath() string {
	if p := strings.TrimSpace(os.Getenv("TO_CONFIG")); p != "" {
		return sys.ExpandHome(p)
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" && filepath.IsAbs(xdg) {
		return filepath.Join(xdg, "to", "config")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".config", "to", "config")
	}
	return ""
}

// ParseConfig parses line-oriented "key value" config data.
func ParseConfig(r io.Reader) (Config, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxConfigBytes+1))
	if err != nil {
		return Config{}, err
	}
	if len(data) > maxConfigBytes {
		return Config{}, fmt.Errorf("config exceeds %d MiB limit", maxConfigBytes>>20)
	}
	if !ValidText(string(data)) {
		return Config{}, errors.New("config must be valid UTF-8 text")
	}
	var cfg Config
	lineNo := 0
	for raw := range strings.Lines(strings.TrimPrefix(string(data), "\xef\xbb\xbf")) {
		lineNo++
		line := strings.TrimSpace(raw)
		if line == "" || line[0] == '#' {
			continue
		}
		k, v := cutField(line)
		if v == "" {
			return Config{}, fmt.Errorf("line %d: missing value for %q", lineNo, k)
		}
		switch k {
		case "url", "model", "key":
			if !ValidToken(v) {
				return Config{}, fmt.Errorf("line %d: %s cannot contain whitespace or control characters", lineNo, k)
			}
			switch k {
			case "url":
				cfg.URL = v
			case "model":
				cfg.Model = v
			case "key":
				cfg.Key = v
			}
		case "param":
			pk, pv := cutField(v)
			if pv == "" {
				return Config{}, fmt.Errorf("line %d: param %q requires a JSON value", lineNo, pk)
			}
			if !ValidToken(pk) {
				return Config{}, fmt.Errorf("line %d: param key cannot contain whitespace or control characters", lineNo)
			}
			switch pk {
			case "model", "stream", "messages":
				return Config{}, fmt.Errorf("line %d: param cannot override %q", lineNo, pk)
			}
			if !json.Valid([]byte(pv)) {
				return Config{}, fmt.Errorf("line %d: param %q: invalid JSON value", lineNo, pk)
			}
			if cfg.Params == nil {
				cfg.Params = make(map[string]json.RawMessage)
			}
			if pv == "null" {
				cfg.Params[pk] = nil
			} else {
				cfg.Params[pk] = json.RawMessage(pv)
			}
		default:
			return Config{}, fmt.Errorf("line %d: unknown key %q", lineNo, k)
		}
	}
	return cfg, nil
}

func cutField(s string) (string, string) {
	i := strings.IndexAny(s, " \t")
	if i < 0 {
		return s, ""
	}
	return s[:i], strings.TrimSpace(s[i+1:])
}

// LoadConfig resolves and parses Config from TO_CONFIG, XDG_CONFIG_HOME, or
// ~/.config/to/config. It also returns the resolved path for diagnostics.
func LoadConfig() (Config, string, error) {
	cfgPath := resolveConfigPath()
	if cfgPath == "" {
		return Config{}, "~/.config/to/config", errors.New("cannot determine config path (set TO_CONFIG)")
	}
	f, err := os.Open(cfgPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Config{}, cfgPath, fmt.Errorf("missing config %s (set url and model)", cfgPath)
		}
		return Config{}, cfgPath, fmt.Errorf("read config %s: %w", cfgPath, err)
	}
	defer f.Close()

	cfg, err := ParseConfig(f)
	if err != nil {
		return Config{}, cfgPath, fmt.Errorf("parse config %s: %w", cfgPath, err)
	}
	return cfg, cfgPath, nil
}
