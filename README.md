# yo

Control macOS, Linux, and Windows machines like one Plan 9 workstation over a trusted network.

This repository ships the mesh daemon and its companion Unix tools:

- `yo` (`cmd/yo`): single-binary peer daemon (`yod`) and CLI for `/n/<peer>` files, persistent remote shells, copy, port/socket forwarding, clipboard, open, and Wake-on-LAN.
- `plumb` ([cmd/plumb/README.md](cmd/plumb/README.md)): stateless rule-table router for URLs, files, `file:line:col` addresses, and man/doc symbols.
- `to` ([cmd/to/README.md](cmd/to/README.md)): streaming Korean <-> English developer translator for pipes and editors.
- `show` & `glass` ([show/README.md](show/README.md)): macOS floating output panel and cursor-local action strip (pure Swift).
- `examples/` ([examples/README.md](examples/README.md)): sample rules, actions, `B` editor opener, OSC 7 prompt hooks, and optional Linux forwarding shims.

## Install

Requires Go 1.27.3+ (`CGO_ENABLED=0` on Linux/Windows; Xcode CLT on macOS 14+). Put `~/.local/bin` on `PATH`.

```sh
# Build and install everything (macOS: pass a local Code Signing cert SHA1, or save
# SIGN_ID=<SHA1> in config.mk so TCC grants survive rebuilds; see show/README.md)
make install SIGN_ID=<SHA1>

# Or install only the Go tools (no codesigning cert or Swift build required)
make install-go

# Or install Go binaries directly (plumb is macOS/Linux only)
GOBIN="$HOME/.local/bin" go install github.com/Hojun-Cho/yo/cmd/yo@latest
GOBIN="$HOME/.local/bin" go install github.com/Hojun-Cho/yo/cmd/to@latest
GOBIN="$HOME/.local/bin" go install github.com/Hojun-Cho/yo/cmd/plumb@latest
```

Register peers and start the daemon:

```sh
yo peer add mac 100.64.0.1
yo peer add box 100.64.0.2
yo peer
yo daemon
```

State and config paths (honoring `XDG_STATE_HOME` / `XDG_CONFIG_HOME` on Unix):

- `yo` peers and state: `~/.local/state/yo/peers` (`%LOCALAPPDATA%\yo\peers` on Windows; optional 3rd column for WoL MACs)
- `plumb` rules: `~/.config/plumb/rules` (`-f` override)
- `to` config: `~/.config/to/config` (`TO_CONFIG` override)
- `glass` actions: `~/.config/glass/actions`

## Usage

```sh
yo [-C] [-s <name>] <peer> [cmd...]    # shell or cmd (-C require cwd map, -s persistent, ~. detach)
yo ps [peer]                           # list sessions (yo ps <peer> kill <name|@id>)
yo cp [-r] [-u] <src...> <dst>         # copy files or dirs ('-' stdin/stdout)
yo fwd <peer> <spec...>                # forward ports or sockets
yo open [-R] [peer] <target>           # open URL or path (-R reveal)
yo clip [-w] [peer]                    # read or write (-w) UTF-8 text clipboard
yo wake <peer>                         # send Wake-on-LAN packet
yo peer [add|rm] ...                   # list, add, or remove peers
yo daemon [-l <addr>]                  # run daemon in foreground
```

Examples:

```sh
ls /n/box/tmp                          # mounted peer tree (macOS/Linux)
cd /n/box/proj && yo . make            # run on cwd peer
yo -s work box                         # reattachable session
yo cp -r -u ./src box:src/             # diffed recursive copy
```

`self` = this host, `.` = cwd peer, `:` = caller host (`$YO_CALLER`). `-C` fails instead of falling back to the remote home directory when the local cwd cannot be mapped to `<peer>`. `cmd` is exec'd directly without a shell (use `sh -c '...'` for pipes, globs, or builtins). Run `yo help [cmd]` for details.

## Service

Templates in `init/` (default binary `~/.local/bin/yo`):

```sh
# macOS (launchd; grant Full Disk Access to ~/.local/bin/yo if serving ~/Desktop etc.)
mkdir -p ~/Library/LaunchAgents
perl -pe 's{/Users/YOU}{$ENV{HOME}}g' init/yod.plist > ~/Library/LaunchAgents/yod.plist
launchctl bootstrap "gui/$(id -u)" ~/Library/LaunchAgents/yod.plist

# Linux (systemd)
install -Dm644 init/yod.service ~/.config/systemd/user/yod.service
systemctl --user enable --now yod
loginctl enable-linger "$USER"

# Windows (from a repo checkout)
powershell -ExecutionPolicy Bypass -File .\init\yod.ps1
```

`yo daemon` prepends `~/.local/bin`, `~/go/bin`, and `~/bin` to `PATH` automatically (plus `/opt/homebrew/bin` and `/usr/local/bin` on macOS; `%USERPROFILE%\.local\bin` and `%USERPROFILE%\go\bin` on Windows); configure service-manager `PATH` only for additional tool directories.

## Mount (`/n`)

macOS and Linux (set up once, then restart `yo daemon`). Required for `/n/<peer>` access, `yo .` cwd mapping, and `yo open` on remote files. Windows peers are served at `/n/<win>/c/...` without a local mount driver.

```sh
# macOS (NFSv3)
sudo mkdir -p /System/Volumes/Data/n && sudo chown "$USER" /System/Volumes/Data/n
printf 'n\tSystem/Volumes/Data/n\n' | sudo tee -a /etc/synthetic.conf
sudo /System/Library/Filesystems/apfs.fs/Contents/Resources/apfs.util -t

# Linux (NFSv3; unprivileged `mount /n` requires setuid-root mount.nfs)
sudo mkdir -p /n && sudo chown "$USER" /n
# /etc/fstab:
# 127.0.0.1:/ /n nfs vers=3,proto=tcp,port=19490,mountport=19490,mountproto=tcp,nolock,local_lock=all,rsize=524288,wsize=524288,soft,timeo=350,retrans=2,noauto,user 0 0
```

## Security

No encryption or authentication; only IPs listed in `peers` can connect. Run over a trusted network (VPN or isolated LAN) on single-user machines.

- Any listed peer can run commands, access exported files, and read or write the clipboard. On macOS, `yo clip` uses `pbpaste` and does not skip concealed pasteboard entries, unlike `glass`.
- Linux `/n` checks loopback TCP source port `< 1024`; lowering `net.ipv4.ip_unprivileged_port_start` weakens that local guard.
- On Windows, local named pipes do not support TCP half-close, so half-closed `yo fwd` streams drain for 2s before closing.
