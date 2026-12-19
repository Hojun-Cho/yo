# show & glass

Two macOS 14+ GUI tools in Swift (Xcode CLT `swiftc`, no external dependencies):

- `show` (`~/.local/bin/show`): floating monospace `NSPanel` for piped stdin or direct command output, one process per window.
- `glass.app` (`~/Applications/glass.app`): resident `LSUIElement` cursor-local Plan 9 action strip piping macOS selections or clipboard (`snarf`) into `/bin/sh -c` commands.

## Install

From the repository root (`make install SIGN_ID=<SHA1>`), or standalone from `show/`:

```sh
make test
make install-show

# Find or create a local codesigning identity once so macOS TCC grants survive rebuilds:
# Keychain Access -> Certificate Assistant -> Create a Certificate -> Code Signing
security find-identity -v -p codesigning
make install SIGN_ID=<SHA1>
```

`install-glass` (and `install`) requires `SIGN_ID` on the command line or in untracked `config.mk` (repo root or `show/`).

Grant **System Settings -> Privacy & Security -> Accessibility -> glass** once. On first clipboard (`snarf`) use, set **Privacy & Security -> Paste from Other Apps -> glass -> Always Allow**. Add `~/Applications/glass.app` to **Login Items** to start automatically.

## show

```text
usage: show [-q] [-t title] [-w dir] [-l line] [--] [cmd [arg...]]
  display command output or piped stdin in a floating panel
  -q         wait for output or non-zero exit before showing
  -t title   window title override
  -w dir     working directory
  -l line    scroll to 1-based line number at EOF

flags must precede command (use -- before a command starting with -); reads stdin when no command (or -) is given.
```

Keys and mouse:
- `Esc`, `Cmd+W`, or close box hides the window, terminates the child process group (`SIGTERM`, then `SIGKILL` after 200ms) if still running, and exits.
- `Cmd+Return` copies the selection (or full buffer) and closes.
- `Cmd+C`, `Cmd+A`, `Cmd+F`/`G`/`Shift+G`, and `Space`/`Shift+Space` work natively.
- Plain right-click sends the selection (or whitespace-delimited token under cursor) on stdin to `$SHOW_CLICK` (default `plumb`; set `SHOW_CLICK=""` to disable) via `/bin/sh -c`. `Control+Click` keeps the system context menu.
- Status (`[reading]`, `[running]`, `[pipe open]`, `[exit N]`, `[truncated]` at 4 MiB) stays in the tag bar.
- Exit codes: `0` ok (or pipe dismissed), child exit code (dismissed after exit), `1` runtime error, `2` usage error, `130` interrupted or cancelled while running.

## glass

Configure `$XDG_CONFIG_HOME/glass/actions` or `~/.config/glass/actions` (reloaded automatically on change; see [examples/glass.actions](../examples/glass.actions)):

- `palette <mods+key>`: optional global hotkey to open the action strip without mouse (e.g. `palette opt+space`).
- `NAME=value`: optional environment variables injected into spawned actions.
- `<key> <Title> <sh command>`: 1-key mnemonic, label, and `/bin/sh -c` command receiving selected or snarfed text on stdin.

Gestures (mouse and trackpad; plain right-click, middle-click, and Back side button stay untouched):
- **Trigger**: `Option + right-click` (`Opt + two-finger click` on trackpad) or mouse Forward side button (`buttonNumber == 4`, no modifiers). Reads the focused `AXUIElement` selection, falling back to clipboard (`snarf`, skipping concealed password-manager entries), and opens the strip once non-blank input resolves (staying idle if blank or in a secure field).
- **Short click** (or releasing inside the header): leaves the strip open; click a row, use `Up`/`Down`+`Return`, press a 1-key mnemonic, or `Esc` / outside click / trigger again to dismiss.
- **Press-drag-release**: hold the trigger, drag onto any action, and release to run immediately; drag outside the strip and release to cancel.

## Examples

```sh
cd /n/box/proj && show -q yo . go test ./...
git diff | show -t diff
pbpaste | show -t Explain to -e
```
