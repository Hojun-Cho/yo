# plumb

Stateless Plan 9-style rule-table router for Unix pipes, editors, and shells.

## Install

Go 1.27.3+ on macOS or Linux (`CGO_ENABLED=0` on Linux).

```sh
GOBIN="$HOME/.local/bin" go install github.com/Hojun-Cho/yo/cmd/plumb@latest
```

## Rules

Default rules path: `$XDG_CONFIG_HOME/plumb/rules` or `~/.config/plumb/rules` (override: `-f`).

Blank lines separate stanzas; whole-line `#` comments are ignored. Rules are evaluated top to bottom and the first match runs via `exec`. All regexes are Go RE2.

Single whitespace-free tokens may be unwrapped when surrounded by quotes, paired `*` delimiters, brackets, Markdown `[label](target)` links, or trailing prose punctuation:

- `match`-only rules try the unwrapped token first, then the raw input.
- `is`/`path` rules try the raw input first (skipping unwrapping if it names an existing literal file), then the unwrapped token.
- Predicate-less fallback rules match the raw input directly.

```text
match <regex>          RE2 match on target ($data), capturing $1..$N
is    file|dir         existing regular file or directory ($file, optional $line, $col)
path  <regex>          RE2 match on resolved path ($file; implies existing file or dir)
run   <cmd> [arg...]   argv to exec directly (no shell)
```

Path resolution order:

| Input | Handling |
| :--- | :--- |
| `file://` URI | Local/loopback/peer host only; rejects `%2F` and `//`; supports `#L<line>[-L<end>]`, `#L<line>C<col>[-L<end>C<endCol>]`, `#L<line>:<col>`, or colon addresses |
| macOS firmlink | Normalizes `/System/Volumes/Data/n` (and `/N` on macOS) to `/n` |
| Literal path | Expands `~` against `$HOME` (disabled under `/n/<peer>`) |
| Colon address | Regular files only: `:line`, `:line:col`, `:line-end`, `:line:col-end[:endCol]`, and `:line[:col]:...` compiler/`grep -n` tails |
| Under `/n/<peer>` | Confines non-`/n/` absolute paths, Windows drives (`C:\...`, `C:/...`), and relative/backslash paths inside `/n/<peer>` (explicit `/n/<other>/...` remains reachable; `..` cannot escape) |

In `run`, spaces and tabs split arguments and `'...'` is a raw literal. Adjacent pieces join into one argument, such as `'man '$1'('$2')'`.

Placeholders are checked at parse time (`$$` produces a literal `$`):

- `$data`, `$wdir`: always available.
- `$file`: requires `is` or `path`.
- `$line`, `$col`: require `is file` or `path`; standalone `$line` or `$col` arguments are omitted when empty.
- `$1..$N`: capture groups from `match`.

See [examples/plumb.rules](../../examples/plumb.rules) for a complete rule table integrated with `yo`, `show`, and `B`.

Commands run via `exec` in the working directory. They inherit the environment, exit status, and `SIGHUP`/`SIGINT` disposition.

## Usage

```sh
plumb main.go:42:10
plumb main.go:33-99
plumb -n main.go:42:10            # dry-run: print matched line and argv
plumb -w ~/proj main.go:42        # override working directory (~ expanded)
plumb -f ./test.rules https://go.dev
pbpaste | plumb                   # route piped stdin (reattaches /dev/tty on stdout TTY)
plumb -                           # route stdin explicitly (even on a TTY)
```

Flags must precede the target (use `--` before a target starting with `-`). Both `-f` and `-w` expand a leading `~` or `~/` against `$HOME`.

Positional targets pass stdin through to the executed command. Piped stdin (or explicit `-`) is limited to 64 KiB, normalized from `\r\n` to `\n`, and trimmed. Pre-`exec` exit codes are `1` (runtime error or no match) and `2` (usage or invalid target).
