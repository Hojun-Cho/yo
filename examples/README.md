# examples

Sample configuration files and optional glue scripts for composing `yo`, `plumb`, `to`, and `show`/`glass`.

- `B`: open `file [line [col]]` in `$VISUAL`/`$EDITOR` on a TTY, forward to `$YO_CALLER` over `yo -C` when non-TTY in a remote session, or open locally in `$VISUAL_GUI` (default `code`).
- `plumb.rules`: rule table for `~/.config/plumb/rules` (`$XDG_CONFIG_HOME/plumb/rules`).
- `glass.actions`: action strip config for `~/.config/glass/actions` (`$XDG_CONFIG_HOME/glass/actions`).
- `osc7.sh`, `osc7.ps1`: OSC 7 `file://` URI (RFC 8089) prompt hooks for bash and PowerShell 5.1/7 so `yo` tracks remote working directories (source from `~/.bashrc` / `$PROFILE`; under tmux, enable `set -as terminal-features '*:osc7'`).
- `linux/plumb`, `linux/show`: optional POSIX `sh` forwarding shims for headless Linux peers controlled from macOS via `$YO_CALLER`. Both use `yo -C`, so the caller must have `/n` mounted and the working directory mappable under `/n/<peer>`. Note that `plumb -f` names a rules file on the caller host.
