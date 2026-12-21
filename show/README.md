# show & glass

macOS 14+ Swift tools (Xcode CLT only):

- `show`: floating monospace window for stdin or command output.
- `glass.app`: cursor action menu piping selection or clipboard to `/bin/sh -c`.

## Install

```sh
make install SIGN_ID=<SHA1>   # glass.app needs a stable signing cert for TCC
```

Grant Accessibility to `glass` in System Settings.

## show

```sh
show [-q] [-t title] [-w dir] [-l addr] [--] [cmd [arg...]]
```

- `Esc` / `Cmd+W`: close and kill child.
- `Cmd+Return`: copy selection (or all) and close.
- Right-click: pipe selection/word to `$SHOW_CLICK` (default `plumb`; `Ctrl+Click` for context menu).

## glass

Config: `~/.config/glass/actions` (auto-reloads, see [examples/glass.actions](../examples/glass.actions)):

```text
palette opt+space
NAME=value
k  Label  sh command
```

Trigger with `Opt+Right-Click`, mouse Forward button, or `palette`. Short click keeps menu open; hold-drag-release runs immediately.
