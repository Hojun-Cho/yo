# plumb

Plan 9-style rule matcher for pipes, editors, and shells (macOS/Linux).

## Install

```sh
GOBIN="$HOME/.local/bin" go install github.com/Hojun-Cho/yo/cmd/plumb@latest
```

## Rules

`~/.config/plumb/rules` (`-f` override). Blank-line-separated stanzas, `#` comments, Go RE2, first match execs directly without a shell:

```text
match <regex>          match input ($data), captures $1..$N
is    file|dir         existing file or dir ($file, $line, $col, $addr)
path  <regex>          match resolved path ($file)
addr  <regex>          match address L[:C][,M[:D]] (implies is file)
run   <cmd> [arg...]   exec target
```

Vars: `$data`, `$wdir`, `$file`, `$line`, `$col`, `$addr`, `$1..$N` (`$$` = `$`). Handles quotes, brackets, markdown links, `file://`, `~`, `file:line[:col]`, and `/n/<peer>`. See [examples/plumb.rules](../../examples/plumb.rules).

## Usage

```sh
plumb [-n] [-w dir] [-f rules] [--] [target|-]
```
