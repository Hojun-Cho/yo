# to

Korean <-> English translator CLI for pipes and editors.

## Install

```sh
GOBIN="$HOME/.local/bin" go install github.com/Hojun-Cho/yo/cmd/to@latest
```

## Config

`$TO_CONFIG` or `~/.config/to/config` (any OpenAI-compatible `/chat/completions` endpoint):

```text
url    http://localhost:8000/v1
model  qwen3-32b
# key  sk-...
# param temperature null
```

## Usage

```sh
to "fix: handle nil"          # en -> ko
to "설정을 읽습니다"            # ko -> en
to -p "I has a apple"         # proofread
git diff | to -e [-t en]      # explain
```

In Vim: `:'<,'>!to`. Put flags before text (`--` for `-...`, `-` to read stdin from a TTY).
