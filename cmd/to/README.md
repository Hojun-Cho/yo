# to

Korean <-> English developer translator for Unix pipes, editors, and shells.

## Install

Go 1.27.3+ (`CGO_ENABLED=0` on Linux/Windows).

```sh
GOBIN="$HOME/.local/bin" go install github.com/Hojun-Cho/yo/cmd/to@latest
```

## Config

`$TO_CONFIG`, `$XDG_CONFIG_HOME/to/config`, or `~/.config/to/config`:

```text
url    http://localhost:8000/v1
model  qwen3-32b
# key  sk-...
```

Any `http://` or `https://` OpenAI-compatible `/chat/completions` endpoint is accepted; `to` assumes a trusted personal network such as a VPN or `yo fwd`.

Extra JSON request fields can be passed per backend via `param` (`param <name> null` omits a default field such as `temperature`):

```text
# OpenRouter:   param reasoning {"enabled":false}
# llama.cpp:    param chat_template_kwargs {"enable_thinking":false}
# Open WebUI:   param params {"think":false,"keep_alive":-1}
```

## Usage

```sh
to "fix: handle nil in parseConfig"              # English -> Korean
to "이 함수는 설정을 읽습니다"                      # Korean -> English
to -p "I has a apple"                            # proofread
git diff | to -e                                 # explain in Korean
git diff | to -e -t en                           # explain in English
to -                                             # read from TTY stdin
out=$(yo clip | to) && printf '%s' "$out" | yo clip -w
```

Flags must precede text (use `--` before text starting with `-`). Positional text never reads stdin; piped stdin or `-` reads stdin, and bare `to` on a TTY exits with usage. In Vim/Neovim, `:'<,'>!to` translates a visual selection while preserving indentation, outer blank lines, and line endings. Non-UTF-8, NUL-containing, or >4 MiB input is rejected before calling the server. Output streams as it arrives; on non-zero exit, stdout may contain partial output.
