# yo

Plan 9-style mesh for macOS, Linux, and Windows over a trusted network (Tailscale/WireGuard/LAN).

- `yo`: remote shell (`-s` persistent), `/n/<peer>`, `cp`, `fwd`, `open`, `clip`, `wake`
- `plumb`: rule-based opener ([cmd/plumb/README.md](cmd/plumb/README.md))
- `to`: en <-> ko translator ([cmd/to/README.md](cmd/to/README.md))
- `show`, `glass`: macOS output window & action menu ([show/README.md](show/README.md))
- `examples/`: configs and forwarding scripts ([examples/README.md](examples/README.md))

## Install

Requires Go 1.27.3+. Installs into `~/.local/bin` (and `~/Applications/glass.app` on macOS).

```sh
make install SIGN_ID=<SHA1>   # macOS (or set SIGN_ID in config.mk)
make install                  # Linux
```

## Setup

```sh
yo peer add mac 100.64.0.1
yo peer add box 100.64.0.2
yo daemon
```

Peers live in `~/.local/state/yo/peers` (`%LOCALAPPDATA%\yo\peers` on Windows). Only listed IPs can connect; transport encryption is left to the VPN/LAN.

Service templates are in `init/` (`yod.plist`, `yod.service`, `yod.ps1`).

On macOS, create `/n` once before starting `yo daemon`:

```sh
sudo mkdir -p /System/Volumes/Data/n && sudo chown "$USER" /System/Volumes/Data/n
printf 'n\tSystem/Volumes/Data/n\n' | sudo tee -a /etc/synthetic.conf
sudo /System/Library/Filesystems/apfs.fs/Contents/Resources/apfs.util -t
```

## Usage

```sh
yo [-C] [-T] [-s name] <peer> [cmd...]   # shell or direct exec (~. detach)
yo ps [peer]                             # list or kill sessions
yo cp <src> <dst>                        # single file or '-' stdin/stdout
yo fwd <peer> <spec...>                  # TCP / unix / named-pipe forward
yo open [-R] [peer] <target>             # open or reveal (-R)
yo clip [-w] [peer]                      # read or write clipboard
yo wake <peer>                           # Wake-on-LAN
```

Peer shorthands: `self` (local), `.` (cwd under `/n/<peer>`), `:` (`$YO_CALLER`).
In a macOS PTY targeting a remote peer, dragging a local file stages it onto the peer and cleans up on exit.
Run `yo help [cmd]` for details.
