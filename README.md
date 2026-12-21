# satmux-flight

One command to make airplane Wi-Fi usable. It starts a throwaway [satmux](https://github.com/Th0rgal/satmux) relay on
[Fly.io](https://fly.io) near the plane's internet exit, routes your Mac through it, and deletes the relay after you land. (If you opt into a
[kept node](#the-kept-node), it reuses that one instead, and it stays until it expires or you drop it.)

```
satmux-flight up        # on or before your flight
satmux-flight off       # after you land (or let the 5 h timer do it)
```

Satellite Wi-Fi is slow mostly because every web request pays a long round trip. satmux keeps a few warm connections to
a relay on the ground, fetches pages there, and sends them back compressed. satmux-flight is the part around it: it
creates and deletes the relay, checks your Fly login, points your Mac, git and `gh` at it, and puts everything back.

## What it does, and what it does not

It does:

- create one small Fly Machine for you (one shared CPU, 256 MB, one dedicated IPv4) and delete it after you land,
  unless you chose a kept node, which stays until its expiry (a week by default, extendable) or `node drop`;
- run satmux's relay on it and its client on your Mac, over TLS 1.3 with a pinned key;
- turn on the macOS proxies for every network service except Tailscale, plus git and `gh`, only after a test fetch
  through the relay works, and restore every value exactly when you turn it off;
- turn itself off after a time limit (5 h by default), so a forgotten flight does not keep you proxied;
- tell you what is wrong, and how to fix it, with `satmux-flight doctor`.

It does not:

- log in to Fly without your say-so: with no terminal it prints the login command and exits; in a terminal it offers to
  run `fly auth login` and runs it only if you answer yes;
- hide your traffic from the relay or from Fly. The relay sees what a VPN provider would see; see [Privacy](#privacy);
- speed up streaming video or large downloads. A satellite link limits those, not the relay;
- run on Windows (v0.1: macOS and Linux). On Linux it starts the client and prints `export` lines; it does not change
  system settings. On a Mac, `up --env` does the same without touching settings.

## Measured gains

We have not measured the link ourselves yet. The numbers below are from the
[voska/satmux](https://github.com/voska/satmux#readme) README, whose relay and client this program uses: one Panasonic
flight, median of 4 cold fetches, alternating the original relay and voska's.

| Page | Original relay | voska's relay |
| --- | --- | --- |
| pypi.org JSON, 193 KB | 1.27 s | 0.79 s |
| Wikipedia article, 433 KB | 1.96 s | 0.99 s |
| 200 KB JSON POST | request body dropped | about 1 s |

Command-line tools work too: git, curl, pip, npm and `gh` go through the same relay. Your results will differ by airline
and by the day.

## Install

You need a [Fly.io](https://fly.io) account with a payment method, and `flyctl` (`brew install flyctl`).

Pick one:

```
brew install alexg0/tap/satmux-flight                                                       # Homebrew (also installs flyctl)
npm i -g satmux-flight                                                                      # npm; or try it first: npx satmux-flight doctor
curl -fsSL https://raw.githubusercontent.com/alexg0/satmux-flight/master/install.sh | sh    # no Node or Homebrew needed
```

| Channel | What you get | Needs |
| --- | --- | --- |
| Homebrew | the release binary | Homebrew |
| npm | a small Node launcher and the binaries for macOS and Linux (arm64, x64); it runs no install scripts | Node 18 or later |
| curl | the release binary linked at `~/.local/bin/satmux-flight`; it checks the download's SHA-256 against the release's `checksums.txt`, never uses `sudo`, and tells you how to get `flyctl` if it is missing | `curl` or `wget` |

`install.sh` reads `SATMUX_FLIGHT_VERSION` (a version such as `0.1.0`, default the latest release) and
`SATMUX_FLIGHT_BIN_DIR` (default `~/.local/bin`). It puts the binary in `~/.local/share/satmux-flight/<version>/`. To
remove it, delete that folder and the link.

Install before you board. `npx` checks the npm registry every time it runs, and cabin Wi-Fi is the wrong place for that.
A channel works only once its release step has run: Homebrew after the tap formula is merged, npm after the first
publish.

## Before you board

```
satmux-flight doctor
```

An example run:

```
ok    satmux-flight: 0.1.1
ok    flyctl: fly v0.5.31
ok    config: no config file: built-in defaults
ok    key file: not made yet; the first `up` creates it with mode 0600
ok    fly backend: ready
ok    Wi-Fi sign-in page: passed (direct internet works)
ok    internet exit: AS7922 Comcast, Boston, US -> Fly region iad
ok    node: node: none
ok    client: not running (start it with `satmux-flight up`)
ok    Mac proxies: off on all services
warn  Tailscale: on: UDP VPNs slow the relay; pause it in flight
      -> tailscale down
0 problems, 1 warning
```

Each problem comes with the fix. `--json` is for scripts and agents, `--report` prints a copy (also with `--json`) with IP
addresses, app names, emails, keys and your home folder name removed and the raw output of backends left out, for pasting
into an issue, `--offline` skips every network check, including `--fetch`,
`--fix` offers each safe fix and asks before running it, and `--fetch` also fetches a page through a running client.

Log in to Fly once, on the ground: `fly auth login`. `FLY_API_TOKEN` works too, for scripts. If you run `up` in a
terminal while logged out, it offers to run that command for you; any other answer than yes exits with code 3.

On macOS, changing the system proxies uses `networksetup`, which can ask for your password or Touch ID on a managed or
locked-down Mac. If it cannot change them, or you would rather not, use `satmux-flight up --env` (it starts the client
and prints `HTTPS_PROXY` export lines for the shell) or `--no-route`. A network service whose proxy has a password
cannot be saved and restored exactly, so `up` refuses to route that Mac and says which service; use `--env` there.
Routing is undone exactly. For `gh`, which cannot tell an unset setting from an empty one, `up` keeps a copy of its
config file by its absolute path and `off` puts that file back byte for byte (or removes a file, and any directory, that
`up` created), so an unset `http_unix_socket` stays unset, wherever `off` runs from. `up` writes the file itself, as one
atomic replacement whose staging file's name and identity are recorded first, so an interruption is recoverable (the one exception is a stop in the instant between creating that file and recording it: `off` then leaves the file alone, says so, and asks you to remove it by hand); `up` and `off` read that file and its identity from one open file, and check again just before replacing or removing it that it is still the same regular file with the same contents, refusing if not, so an edit, a swapped-in copy or a link put there meanwhile is left alone (a change in the instant between that last check and the rename cannot be excluded or detected; a staged file whose contents or mode are not the ones written is refused before it replaces anything, a first write is linked into place so it cannot replace a file that appeared meanwhile, and a directory removal that fails keeps the record for a retry, and after the replacement the published file is read back and reported if it is not exactly what was staged; a change made to the staged file in place after its last check cannot be prevented, only reported); `up` writes only over the file as it was saved (same contents, identity and mode) and records every directory it makes and removes only those, while each is still empty and the same; `off` puts the whole file back (or removes the one `up` created) only while it is still the very file `up` published, by identity as well as contents, and otherwise changes only a socket setting that `up` wrote, recognizing it by its value even if it was reformatted, when the file's socket key appears in a form it cannot edit unambiguously (a quoted or escaped key, flow style, a duplicate, or a block, anchored or multi-line value), asks `gh` itself what the setting now is: if it is no longer routing's socket it is left alone, and if it still is (or `gh` cannot read the file) `off` refuses and keeps its record so you can fix it and retry, and before it writes the one-key restore, offers the edited text to `gh` through a named pipe (no copy of your config is written to disk; every `gh` call is stopped after ten seconds, plus up to one second to collect its output when a child it started holds that output open; such a timeout changes nothing and is reported as retryable, so run `off` again, and the check counts only if `gh` read the whole text) and refuses unless `gh` reads the original setting from it (so an escaped spelling of the key beside the plain line is caught); keeps a permission change you made during the session; when `up` is refused that way, its rollback leaves the `gh` setting as the other program left it; if you edited that file during the session, only the one key goes back and your edit stays. If `gh`'s `config.yml` is a symbolic link inside a user-owned, writable config directory pointing to a readable regular file (including read-only targets such as a Nix store or dotfiles checkout), `up` temporarily replaces the link with a regular-file copy (leaving the target untouched) and `off` atomically restores the original symbolic link while the copy is unchanged (if you edited the copy during the session, only the socket line goes back so your edits are kept); if the link cannot be replaced or read safely (for example a dangling link, loop, non-regular target, or read-only config directory), `up` skips `gh` routing with a warning instead of failing. `doctor` warns when `gh`'s `config.yml` is a symbolic link (unless `route.gh = false`), and `up` checks `gh`'s config before acquiring a relay node. `launchctl`
tells an empty variable from a missing one, and each comes back as it was. If `gh` and its file disagree, or the file
holds the setting twice, `up` refuses before acquiring a node or changing anything; use `--no-route` or set `route.gh = false`.

## In the air

```
satmux-flight up           # auto-off after 5 h
satmux-flight up 90m       # or any length: 90m, 3h, 2h30m, 45s
```

`up` runs these steps and stops at the first that fails:

1. check the Fly login (`fly auth whoami`); with no terminal it prints the login command and exits, and in a terminal it
   offers to run `fly auth login` and runs it only if you answer yes;
2. find the relay node, or create it (about 20 s to a minute);
3. start the client with 4 carriers (parallel connections) to the relay;
4. fetch `example.com` through it, up to three times, and require a successful answer;
5. arm the auto-off deadline;
6. only then change the Mac's settings, saving the old ones first (the `gh` socket is started only when routing `gh`).

A client that is already running with other settings (relay, key, ports or carriers) is not replaced in place: `up`
asks you to run `off` first, so a failed replacement can never leave the Mac pointing at nothing. A Fly node that was set
up with a different relay key is left untouched; `up` says so and tells you to restore the key file, or to end that app yourself with `fly apps destroy <app>` and run `off --release`, because the app is held and `off --now` will not end it.

Before the Mac is routed, `up` checks that the client it started holds the proxy ports (using `lsof`); where `lsof` is
missing it still starts the client for `--env` and `--no-route`, but refuses to route the Mac. Without `lsof`, `status` (main line `UNVERIFIED`) and `doctor` show that an answer on the client port could not be confirmed as this tool's client (neither down nor ready), `bench` and `doctor --fetch` fetch nothing through it, and the background supervisor neither counts it as a restart nor turns the session off because of it. A Fly app or address
request whose result is not yet visible stays pending: later `up` runs wait instead of making a second one, and
only `nodes --delete` forgets an unconfirmed create, of a throwaway node or of the kept node, after ten minutes and on its own yes/no question (`--yes` answers it); an interrupted `node keep` is tracked separately and never holds throwaway nodes. A kept create that Fly later confirms is settled by the next `node keep`; an app that appears under a proposed name without this tool's recorded id is never adopted or deleted automatically. Fly apps are deleted only while they still have the
id recorded when this tool created them (the [leftover collector](#the-leftover-collector) instead checks the id Fly just listed).

Join the Wi-Fi and pass its sign-in page first. Running `up` again in the air reuses the node; for a throwaway node it also cancels a pending
delete (the kept node has none, and reusing it leaves a throwaway node's schedule as it was). `satmux-flight status` shows the client, the node, the proxies and the time left.

```
satmux-flight off          # restore settings, stop the client, delete a throwaway node in 30 minutes
satmux-flight off 0        # ... or delete it now; a kept node is not deleted by off
```

`off` ends the session that `up` started, on the same backend, even if you changed the config or flags since. It restores
the Mac's settings before it stops the client, so the Mac is never pointed at a dead proxy; if the node cannot be ended
it says so, keeps what it needs, and running `off` again retries. The 30
minute delay lets you run `up` again without making a new node. If the laptop sleeps through the delete of a throwaway node, the next `up` that makes or reuses a throwaway node,
or `nodes --delete`, removes the old node (an `up` that reuses the kept node leaves that schedule alone). If an `up` fails after it confirmed making a node, it deletes that node again before
exiting; if it cannot, `off` finishes the job. A node `up` only found (a reused Fly app or relay), or one it cannot
confirm making, is held: the hold is written before `up` asks the backend for anything, it survives `off` (also a second
`off --now`), and no `off` or auto-off ends the node. A successful `up` lifts it. What to do depends on the backend: a
leftover Fly node appears in `satmux-flight nodes`, and `nodes --delete` ends the ones you confirm (it also releases a
create it could not confirm, after asking); the verified current throwaway Fly app is never offered there, so end it with
`fly apps destroy <app>` or keep using it with `up`; the kept node is ended only at its expiry, by the collector a day after its deadline, or with `node drop`, and an app whose identity Fly cannot confirm is never named for deleting; an ssh relay keeps running on its server until you stop it there;
a manual relay is never started or stopped by satmux-flight; a plugin node is reviewed with the plugin's own tools.
When you have dealt with the node, `satmux-flight off --release` clears the hold without ending anything.

## Commands

| Command | What it does |
| --- | --- |
| `up [duration]` | Get a node, start the client, test, route the Mac. `--env` prints export lines instead of changing settings; `--no-route` starts the client only. |
| `off [delay]` | Undo `up`. `--now` or a delay of `0` deletes a throwaway node at once; a kept node stays until its expiry. |
| `status [--json]` | Client carriers, node state, proxies, auto-off time. |
| `doctor` | Checks and fixes, as above. |
| `config [show\|init\|set\|unset\|path\|edit\|key]` | See below. |
| `nodes [--delete]` | Run the [leftover collector](#the-leftover-collector), then list satmux nodes on your Fly account, the kept node apart; `--delete` shows the leftovers and deletes exactly those you confirm. It never offers the kept node. |
| `node keep [--region r] [--for d]` | Create or adopt the kept node, which expires after `--for` (default `fly.kept_for`) (see [The kept node](#the-kept-node)). |
| `node extend [--for d]` | Give the kept node a fresh period (needs your Fly login); only on the computer that made it. |
| `node update` | Put this version's relay on the kept node and bring its sing-box machine to the pinned image; app, address, keys and expiry stay (needs your Fly login); only on the computer that made it. |
| `node drop [name] [--yes] [--forget]` | Delete the kept node, after asking; on a computer with no kept node recorded, it offers each kept node made on another computer (name one to use `--yes`). `--forget` only clears this computer's record. |
| `node export [path]` / `node import <path>` | Write or read a 0600 bundle (no private key) so a router or a second Mac connects to the kept node. |
| `router install\|up [duration]\|off\|status\|doctor\|uninstall` | Run satmux for a GL.iNet router's whole LAN (see [Router mode](#router-mode)). |
| `phone enable\|profile [--qr]\|status\|disable` | Serve an iPhone running Hiddify from the kept node (see [iPhone with Hiddify](#iphone-with-hiddify)). |
| `run --bundle <file>` | The client in the foreground from a `node export` bundle: what the router's client service runs. |
| `up --temp` | Make a throwaway node even when a kept node exists. |
| `off --release` | Clear the hold on a node a failed start kept for review, without ending it. |
| `bench` | Time a few URLs directly and through the client. |
| `--version` | Print the version. |

Exit codes: `0` ok, `2` usage, `3` needs a login, `4` network unreachable, `5` backend failed, `6` the client did not
connect. `doctor` exits `1` when a check fails.

## Config

satmux-flight works with no config file, on built-in defaults. It writes the file only when you ask:

```
satmux-flight config init                  # write every default, commented
satmux-flight config set fly.region lhr    # create the file if needed; record only what you changed
satmux-flight config show                  # every value, and whether it came from a flag, variable, file or default
satmux-flight config unset fly.region
```

`up`, `doctor`, `status`, `config edit` and the installers never create or change it; `config edit` opens a file that
already exists. `config set` and `config unset` change only the one key and leave the rest of the file, comments
included, as it was. The file is `~/.config/satmux-flight/config.toml`
(`XDG_CONFIG_HOME` and `SATMUX_FLIGHT_CONFIG` are honored). A flag beats a `SATMUX_*` variable (`fly.region` is
`SATMUX_FLY_REGION`), which beats the file, which beats the default.

```toml
backend      = "fly"   # fly | ssh | manual | a plugin name
client       = "satmux"  # satmux | hiddify (hiddify needs the fly backend)
duration     = "5h"    # auto-off
delete_after = "30m"   # after `off`
port         = 8443
carriers     = 4

[fly]
region    = "auto"     # nearest of iad sjc lhr fra sin nrt to the plane's internet exit
kept_region = "auto"   # region of a new kept node; used only when `node keep` creates it
kept_for = "168h"      # how long a kept node lives before it is deleted unless extended (at most 720h)
leftover_after = "24h" # a throwaway node is deleted by any computer this long after all its machines stopped (1h to 720h)
org       = "personal"
memory_mb = 256

[ssh]
host = "me@vps.example.com"

[manual]
host = "203.0.113.7"
port = 8443

[route]
system  = true         # macOS proxies on every service except Tailscale
git     = true         # git http.proxy while on
gh      = true         # gh through a local socket while on
launchd = false        # launchd proxy variables, for GUI apps

[hiddify]
mode = "app"           # app | core
path = ""              # where Hiddify is, if not in the usual place

[router]
host = "root@192.168.8.1"   # where `router` commands ssh
lan = "br-lan"              # the LAN interface on the router
direct_domains = "portal.example-air.com"  # extra names that skip the relay, comma separated
```

The relay key is `~/.config/satmux-flight/psk`, mode 0600, made on first `up`. State, pids and logs are in
`~/.local/state/satmux-flight`. Delete the key file and the next `up` makes a new one; a throwaway node is then re-keyed, never
duplicated. A kept node keeps its old key, so `up` makes a throwaway node instead until you `node import` the kept node's
bundle.

## Hiddify as the laptop's client

`client = hiddify` (or `--client hiddify`, or `SATMUX_CLIENT=hiddify`) uses [Hiddify](https://hiddify.com) on the laptop
in place of satmux's own client. It needs the fly backend; ssh, manual and plugin backends refuse it. Install Hiddify
yourself (macOS: Hiddify.app in /Applications or ~/Applications; Linux: `HiddifyCli` on the PATH). satmux-flight never
bundles it.

On the fly backend every node, throwaway or kept, also runs a second machine with sing-box (the upstream image, as in
"iPhone with Hiddify"): Shadowsocks 2022 with multiplexing on port 8444, stopped when idle and deleted with the app. The
key is the same 0600 key file `phone enable` uses. This happens whatever the client, so the node can speak both
protocols; a failure to add the machine fails `up` only when the client is hiddify.

`up` writes a 0600 profile (multiplex `smux`, `max_connections` 4, `min_streams` 4) into a 0700 folder under the state
folder, and then, by `hiddify.mode`:

- **app** (default): `up` serves the profile once on a 127.0.0.1 URL, hands Hiddify a `hiddify://install-config` link to
  it and opens the app. Press **Connect** in Hiddify. `up` waits for a connection on port 8444, then fetches a page
  through it. satmux-flight changes none of Hiddify's settings and sets no system proxy. At `off` or auto-off, press
  **Disconnect** in Hiddify; the node is deleted only after the connections end, so a connected app keeps a node (and
  its cost, about 14 cents a day) running.
- **core**: the supervisor runs Hiddify's own core (`Hiddify Core` inside the macOS app, `HiddifyCli` on Linux) with that
  profile, in a 0700 folder under umask 077, with an HTTP and SOCKS5 port on `http_port`. The test fetch, routing of
  system proxies, git and gh, auto-off and `off` work as with the satmux client. Quit the Hiddify app first: the core
  needs its fixed local ports 17078 and 16756.

`status` and `doctor` show the client, Hiddify's version and whether port 8444 on the node answers.

Limits: this was built against Hiddify 5.9.15. The core's web-panel download, its IP lookups and its local clash API
(127.0.0.1:16756) cannot be turned off by its settings in that version; satmux-flight turns off NTP and gives the
panel a random secret. The GUI app's handling of a second profile with the same name was not exercised.

## The kept node

By default every flight makes a throwaway Fly node and deletes it after you land. If you would rather have one node that
stays, for a router or a second Mac or just to skip the creation wait, make a kept node. It is opt-in: with none,
nothing changes.

```sh
satmux-flight node keep            # create it (or adopt the one this Mac already has)
satmux-flight node keep --region lhr   # pick the region; or set fly.kept_region. Only used at creation.
satmux-flight up                   # reuses it, read-only, while this Mac's relay key is the one it was set up with
satmux-flight up --temp            # a throwaway node anyway; the kept node is not touched
satmux-flight node keep --for 72h  # live 72 hours instead of the default 168
satmux-flight node extend --for 72h  # a fresh period from now (on the computer that made it)
satmux-flight node update          # after upgrading satmux-flight: the kept node gets this version's relay
satmux-flight node drop            # delete it now (asks first; --yes for scripts)
satmux-flight node drop satmux-kept-lhr-0a1b2c   # on another computer: delete the one made elsewhere
```

It is one Fly app named `satmux-kept-<region>-<6 hex>` running the same relay on port 8443: one `shared-cpu-1x` machine
with 256 MB (port 8443, whatever `port` says) that Fly stops when idle and starts again on the first connection, and one dedicated IPv4 address. `off`, the
delayed delete, the overdue-node reaper and `nodes --delete` never delete it; only `node drop` and its expiry do. If
`up` finds the kept node set up with another relay key, it makes a throwaway node and leaves the kept one alone.
Reuse never allocates an address or deploys a machine: if either is missing, `up` says so and `node keep` repairs it. A
client that is already running keeps its kind of node; `off` first to switch between kept and `--temp`.

**Expiry.** A kept node does not run for ever. It expires 168 hours after `node keep` unless `fly.kept_for` or `--for` says otherwise (at most 720 hours), and `node extend` starts a fresh period (it needs your Fly login, because it tells the node). Two things happen at the expiry:

1. **The node stops serving by itself.** The relay is given its deadline and exits at that time, whether or not the computer that made the node is on. After that no client can use the node, and `up` refuses it.
2. **The computer that ran `node keep` deletes the app.** A small background process there removes the app, its address and its machine, even while a flight is using it. That process does not survive a restart of the computer: until it runs again, the stopped app and its address still cost about $2 a month, and `node drop` deletes them at once. A day later any computer signed in to the same Fly account deletes it (see "Any computer deletes it a day after the deadline" below). The node cannot delete itself, because that would need your Fly credentials on the machine.

**Updating.** A kept node keeps the relay it was made with: upgrading satmux-flight does not change it, and `up` never redeploys it. `satmux-flight node update` (on the computer that made the node, with your Fly login) deploys `ghcr.io/alexg0/satmux-flight:v<this version>` as the relay and moves the sing-box machine to the image pinned in this version if it differs. The app, address, keys, secrets and expiry are not touched, and the sing-box machine keeps its config, port and metadata. A node already on this version is left alone and the command says so. A build without a version refuses unless `fly.image` names the relay image. `nodes` and `doctor` show the relay's image tag and say when it is older than this satmux-flight (a node made by an unversioned build runs `:latest`, which they also flag), pointing at `node update`.

This computer keeps one record of the node's deadlines. The deadline shown by `nodes`, `doctor`, `up` and an exported bundle is the one the node is confirmed to hold. While a new one has not been confirmed (Fly refused it, or this computer could not record it after Fly accepted it), deleting waits for the latest deadline the node may still hold, however many updates fail; running `node keep` or `node extend` again settles it. The deleting process starts before anything that bills is set up, so a half-finished `node keep` is still cleaned up. An app that Fly's list does not show is never assumed to be gone, since a different login or a narrower token can hide an app that still bills. The record is kept and the deletion is tried again for a day; clear it with `node drop --forget`, which deletes nothing. `nodes` and `doctor` show the expiry; `doctor` does not contact an expired node.

**Any computer deletes it a day after the deadline.** `node keep` and `node extend` also write the deadline onto the node's machine (machine metadata, key `satmux_expires`), where any computer signed in to the same Fly account can read it. The [leftover collector](#the-leftover-collector) deletes a kept node a day after that deadline, whichever computer made it, so the node does not keep billing when the computer that made it was restarted or is gone. `node extend` first writes the later of the old and the new deadline and lowers it only after the node confirmed the new one, so another computer never reads a deadline earlier than the node may still hold. A kept node with no readable deadline (made before this version, or the write failed: `node keep` again writes it) is listed by the collector and never deleted by it.

**Cost.** About $2.30 a month while idle: $2 for the IPv4 address plus the stopped machine's disk. Each hour the machine
runs adds about 0.3 cent. `satmux-flight node drop` ends all of it; `nodes` and `doctor` show whether one is still there.
`doctor` also opens a connection to the node's port, which wakes the machine for a few seconds, to show that it answers (not once the node has expired).

**Sharing it.** `node export` writes `satmux-kept.json` (mode 0600) with the address, port, relay token, pinned certificate, the app's Fly id
and the expiry. It holds no private key, so it lets a client connect but not set the node up. On a second Mac run `node import satmux-kept.json` in the same Fly account: it records the node and `up` there reuses the node until the expiry. That Mac keeps its own relay key for throwaway nodes and stores the node's client key beside it; it cannot `node keep`, `node extend` or `node update`, and needs a fresh bundle after an extension. The file is still a credential for the relay token; move it only over a channel you trust and delete it afterwards.
`import` refuses a file that other users can read, an app whose Fly id differs from the bundle's (a stale bundle), and a
Mac that already has a different kept node recorded; a failed import leaves the earlier records as they were. A client
that is running keeps its key: importing a different one needs `off` first. Importing on the computer that made the node
never changes its expiry.

**Deleting it from another computer.** If the computer that made the node is off, signed out of Fly or gone, run
`satmux-flight node drop` on any computer signed in to the same Fly account. With no kept node recorded there, it names
each kept node made elsewhere and deletes the ones you confirm, and only while Fly still lists the app it named; every
computer, router and phone using that node then stops reaching it. `--yes` skips the question only for a node you name
(`node drop satmux-kept-lhr-0a1b2c --yes`). The computer that made the node keeps its record until you run
`satmux-flight node drop --forget` there; until then `nodes` there says the app is not in its login's list.

## Router mode

Router mode puts a GL.iNet travel router between the plane's Wi-Fi and your devices, so a phone, a tablet and a second
laptop get the same speed-up with nothing installed on them. It is for a router on OpenWrt with the kept node (it
needs the node's fixed IPv4 address); it was built and tried on a Beryl AX (GL-MT3000, firmware 4.x on OpenWrt 21.02,
`fw3` and `iptables`). The commands run on a Mac over ssh; the router keeps no copy of your Fly login.

```sh
satmux-flight node keep                 # once: the node the router will use
satmux-flight router install            # on the ground, with the Mac on the router's Wi-Fi
satmux-flight router up 5h              # in the air, after the router has joined the plane's Wi-Fi
satmux-flight router status
satmux-flight router off                # or let the timer do it
satmux-flight router doctor             # checks a configured router
satmux-flight router uninstall          # takes everything back off the router
```

`--host user@host` picks another router; the default is `router.host`, `root@192.168.8.1`. Use a key, not a password,
because the commands never prompt.

### What it puts on the router

`install` detects the router's processor and copies:

- the Linux `satmux-flight` that matches this one (the release asset of the same version, whose SHA-256 it checks
  against the release's `checksums.txt`, or the file you pass with `--binary`), to `/usr/bin`;
- sing-box 1.14.10 from SagerNet's own OpenWrt package for the router's architecture, downloaded on the Mac with its
  SHA-256 checked against a digest compiled into this program. It takes only the `sing-box` program and its licence
  out of the package: the package depends on `firewall4`, which `fw3` firmware such as the Beryl AX's does not have, so
  `opkg install` would refuse it. sing-box is not bundled with satmux-flight: it is
  [GPL-3.0 with added terms](https://github.com/SagerNet/sing-box/blob/dev-next/LICENSE), and its licence is copied to
  `/etc/satmux-flight/sing-box-LICENSE`; it needs about 80 MB of the router's flash;
- the kept node's bundle (what `node export` writes, mode 0600, no private key) to `/etc/satmux-flight/node.json`,
  plus a small settings file;
- three procd services, `satmux-flight-client`, `satmux-flight-singbox` and `satmux-flight-timer`, **disabled at
  boot**.

It refuses to start if router mode is on, if the flash is too small, or if any download's checksum differs; nothing
is copied then. `--sing-box-ipk` uses a package you already downloaded (checked all the same), and `--bundle` uses a
bundle from `node export` instead of this Mac's own kept node. After a `node extend`, run `install` again so the router
gets the new expiry.

### What `up` does

On the router, `satmux-flight run` is the client in the foreground: SOCKS on `127.0.0.1:1080`, HTTP on `127.0.0.1:8118`,
4 carriers to the kept node. sing-box takes the LAN's connections: a redirect inbound with sniffing, fake-IP DNS for
the LAN, and a SOCKS outbound to that client. Private ranges and the airline sign-in names below go direct.

`router up [duration]` runs these steps and stops at the first that fails; if one fails after the first service
started, it turns everything off again:

1. check the bundle is not expired, the router has an upstream DNS server (from the plane's Wi-Fi), and `dnsmasq` reads
   extra files from `/tmp`;
2. start the client, wait for a carrier, and fetch `example.com` through it, up to three times;
3. start sing-box and check its DNS hands out fake IPs;
4. only then add the firewall rules: LAN TCP is redirected to sing-box except to the relay's own address and private
   space (`10/8`, `172.16/12`, `192.168/16`, `100.64/10`, link-local, loopback, multicast), and LAN UDP 443 is rejected
   so QUIC falls back to TCP; `fw3` routers get `iptables` rules in a chain named `SATMUX_FLIGHT`, `fw4` routers
   (OpenWrt 22.03 and later) get an `nftables` table named `satmux_flight`;
5. point `dnsmasq` at sing-box's DNS with one file in `/tmp/dnsmasq.d`, and start the timer (default 5 h).

`off`, and the timer when its time is up, do the opposite in the opposite order: **rules first** (the DNS file and a
`dnsmasq` restart, then the firewall), **then the services**. If a rule cannot be removed, the services are left running so
the LAN keeps working, and `off` says what failed.

**Nothing is saved.** The rules and the DNS file live in memory and in `/tmp`, no `uci commit` is run, and the services
are never enabled. Restarting the router returns it to stock. (A firewall reload, which some Wi-Fi reconnects cause,
also drops the rules; the router then simply works unproxied, `status` shows it, and `router up` puts them back.)
Measured on a Beryl AX (GL-MT3000, firmware 4.x, OpenWrt 21.02): both programs take about 44 MB of flash, and while on, the client
holds about 45 MB of RAM and sing-box about 34 MB, with about 60 MB of the 512 MB left free. The services cap their own
memory for that reason. sing-box's DNS listens on port 15353, because the firmware's own mDNS services hold 5353. The
router's side switch only runs the firmware's own functions (VPN, Wi-Fi and a few more), and 4.x takes no custom action
there, so use `router up` and `router off` from the Mac.

Fake IPs are handed out with a five-second lifetime (sing-box's own is ten minutes), so a device's DNS cache clears within seconds after `off`.

IPv6 is not redirected: names resolve to IPv4 only while router mode is on. The `nftables` rules are tested by
generating them and applying them to a stand-in, not on a router.

### Setting up for a flight

1. **On the ground**, join the Mac to the router's Wi-Fi and run `router install` and `router doctor`. The router needs
   normal internet for the downloads (the Mac does the downloading). Plug the router in to check `router up` at home
   if you like: it works against any internet.
2. **Repeater.** In the router's admin page (`http://192.168.8.1` on the Beryl AX), use its Repeater feature to join the
   plane's Wi-Fi network. The router is then a client of the plane's network and your devices join the router's own Wi-Fi.
   Menu names differ between firmware versions.
3. **The sign-in page.** Airline Wi-Fi shows a page to sign in or pay. Open it from a device on the router's Wi-Fi, or
   follow the router's own captive-portal prompt, and finish it before `router up`: `up` needs a working connection to
   the node and the router's upstream DNS, which only exist after sign-in. Sign-in addresses stay direct while router
   mode is on, so the portal keeps working. The built-in list covers a few common providers; add yours with
   `router install --direct portal.example-air.com` (repeat the flag) or `router.direct_domains`, then `install` again.
4. **MAC address.** Many airline portals tie a purchase or a free session to one device's MAC address. The router has
   its own, so after you sign in on a laptop, the router would not be recognised. Either sign in from a device behind the
   router (the portal then sees the router's address) or use the router's MAC clone setting to copy the laptop's MAC
   before joining. Cloning one device's address while it is also on the network can disconnect one of them.
5. **Power.** The Beryl AX is powered over USB-C. A seat's USB port may not supply enough current; use the plane's AC
   outlet with the router's charger, or a power bank, and check the router's label for what it needs.
6. **Then** run `satmux-flight router up`. Every device on the router's Wi-Fi now goes through the relay.

### Airline terms

Router mode makes every device on the router share one sign-in, and it sends all of their web traffic through a server
you run. Some airlines' terms limit sharing a purchased connection among several devices, or running proxy or VPN
software. Read your airline's terms first. This is not legal advice.

## iPhone with Hiddify

An iPhone can use the kept node through [Hiddify](https://hiddify.com), a free app, with no router. The phone server is a
second machine in the kept node's Fly app: the upstream [sing-box](https://github.com/SagerNet/sing-box) image at
v1.14.10, pinned by digest and never built into satmux-flight's image (sing-box is GPL-3.0 with added terms), with one
Shadowsocks 2022 inbound (`2022-blake3-aes-128-gcm`, multiplexing on) on port 8444 of the node's one IPv4 address. It is
opt-in, and it needs a kept node first.

```sh
satmux-flight node keep           # if you have no kept node yet
satmux-flight phone enable        # adds the machine; makes the key on this Mac if there is none
satmux-flight phone profile --qr  # shows the Hiddify profile as a QR code (a path writes it to a file as well)
satmux-flight phone status        # the machine's state and its established connections
satmux-flight phone disable       # removes the machine and the key file; the kept node stays
```

On the phone, before the flight, on any network:

1. Install Hiddify from the App Store and open it.
2. Add a profile and scan the QR code from `phone profile --qr`. If your Hiddify version does not take the QR code, run
   `phone profile profile.json`, send the file to the phone (AirDrop) or paste its text under Add profile, then delete the file.
3. In Hiddify's settings, turn on **fake DNS**. This is a Hiddify setting; the profile cannot set it. It lets the node
   resolve names, so the phone does not wait on a slow DNS answer.
4. Connect when you are in the air. The first connection starts the stopped machine, which takes a few seconds.

Why the profile looks the way it does:

- Hiddify's current core does not apply its own Mux setting, so the profile carries the multiplex block itself: protocol
  `smux`, `max_connections` 4 and `min_streams` 4. Several carriers share the connection to the node, so one slow or lost
  path does not stall a page.
- The profile refuses UDP port 443 with a route rule, so browsers fall back from QUIC to TCP, which the multiplexed
  connection carries well. If a Hiddify version drops the profile's route rules, QUIC is not refused and pages may load slowly; check
  Hiddify's settings for a way to block QUIC, or report it.
- The profile holds the key. The QR code and the file are secrets: do not photograph, share or leave the file around.
  `phone profile` never writes the key to a log.

Cost: no new address is needed; the stopped machine adds only its storage, a few cents a month. While connected, the
machine bills like the relay's (about $2.19 a month if it ran all month). `doctor` checks port 8444 once the phone server
is enabled; `node drop` deletes the app with the machine in it. The key is kept 0600 in the config folder beside the
relay key, and staged as a Fly secret on stdin.

## Backends

Every backend answers five verbs: `check`, `up` (prints `ENDPOINT <host> <port> <id>`), `status`, `down <delay>` and
`destroy`. The relay key goes to `up` on stdin, never in arguments or logs.

- **fly** (default): one `shared-cpu-1x` machine with 256 MB that stops when idle, one dedicated IPv4, an app named
  `satmux-temp-<region>-<6 hex>`, or a kept node (see above). At most one throwaway node and one kept node exist at a
  time. Throwaway apps are deleted automatically, by `off` or by the leftover collector once every machine has been stopped for `fly.leftover_after`; the kept node is deleted by `node drop`, at its expiry on the computer that made it, or by the collector on any computer a day after its deadline. `fly.region = "auto"` picks the nearest of Fly's provisionable regions to your internet exit. Fly's own
  error text is shown, with a hint when the account has no payment method.
- **ssh**: a Linux server you already have. It copies the relay and key over ssh, starts the relay with `nohup`, checks the
  port, and `off` only stops it. It never deletes or reboots the host. If your laptop is not Linux, set `ssh.binary` to a
  Linux build of satmux-flight (`make linux`).
- **manual**: a relay you run yourself at `manual.host` and `manual.port`. satmux-flight starts and stops nothing. Run
  `satmux-flight config key` to get the key and start your relay with `SATMUX_FLIGHT_KEY=<key> satmux-flight relay`.
- **plugins**: any executable named `satmux-flight-backend-<name>` on your PATH, selected with `backend = "<name>"`. It is
  run as `satmux-flight-backend-<name> <verb>`; `up` receives the key on stdin and must print a last line
  `ENDPOINT <host> <port> <id>`, with a final word `new` (`ENDPOINT <host> <port> <id> new`) when this call made the
  node, which lets a failed start end it; without `new` a failed start leaves the node for you to review. `down`
  receives a delay such as `1800s`. Exit `3` means the user must log in, `4` means unreachable, `2` a usage problem, `5` a failure, `6` the client did not connect; any other exit means failure (`5`).
  stderr is shown to the user, with the relay key removed from it. `up` is accepted only when the last line has all of
  host, port and id.

The relay itself is this same binary: `satmux-flight relay --listen :8443` with the key in `SATMUX_FLIGHT_KEY`. On Fly it
runs from an image built from the same release; set `fly.image = "build"` and `SATMUX_FLIGHT_LINUX_BINARY` to build one
from a local Linux binary instead.

## The leftover collector

Nodes left behind by a laptop that slept through its delete, a restart, another computer or a test run would keep
billing until someone ran `nodes --delete`. The collector deletes them by itself. It runs on `satmux-flight nodes` and
`doctor`, and on `up` and `off` (those two at most once an hour, so a flight is never delayed by it); it is not a
background job, so it runs only when you run satmux-flight. Each pass reads Fly's app list and then:

- deletes a throwaway node (`satmux-temp-*`) that is not this computer's current node when **every** machine in it,
  the sing-box machine included, has been stopped for longer than `fly.leftover_after` (default `24h`, at least `1h`),
  whichever computer made it;
- deletes a kept node a day after the deadline its machines carry (see [The kept node](#the-kept-node)).

Nothing is deleted when a machine is running, when flyctl cannot say since when a machine has been stopped (it reads the
time of the machine's last exit event), when a node has no machine, when a kept node has no readable deadline, or when
the app list fails. Every deletion keeps the checks `nodes --delete` has: the node's name must match this tool's
patterns, and Fly's id for the app must be the one just listed. `nodes` and `doctor` say what the collector left alone,
what it last deleted and when it last ran.

## Costs

Your own Fly account pays.

- The machine, about $2.19 a month while running, billed by the second: roughly 2 cents for a six-hour flight.
- A dedicated IPv4, $2 a month. Fly's shared IPv4 does not carry raw TCP on port 8443, so the node needs one. Deleting the
  node releases it.
- A stopped machine still costs for its disk (about $0.15 per GB-month). A node you forget costs at most about $4 a
  month if nothing deletes it; the [leftover collector](#the-leftover-collector) deletes one 24 hours after it stopped, and `nodes --delete` removes it at once.
- The kept node (above) is the one node that is meant to stay until its expiry: about $2.30 a month idle.
- New Fly accounts must add a payment method before machines start.

## Troubleshooting

Start with `satmux-flight doctor`. Common cases:

| You see | Cause and fix |
| --- | --- |
| Exit 3, "not logged in" or "rejected" | Run `fly auth login` yourself, then `up` again. |
| Exit 4, "Fly is unreachable" | Often a stale proxy pointing at a client that is not running: `satmux-flight off`. Or the Wi-Fi sign-in page has not been passed: open `http://captive.apple.com`. |
| Pages fail after the client crashed | `satmux-flight off` restores your settings. If the saved settings are gone, it switches off a proxy still pointing at this tool's own client ports (8118 and 1080 by default), but only when a recorded `up` session had routed this Mac and no client answers; a proxy on those ports with no such session is reported by `status` and `doctor` and left alone. |
| Exit 6 | The client could not reach the relay, or the test fetch failed. Check `~/.local/state/satmux-flight/client.log`. UDP VPNs such as Tailscale slow it; pause them. |
| An old node on your Fly account | The collector deletes it once its machines have been stopped for `fly.leftover_after` (24h); `satmux-flight nodes` runs it now, and `nodes --delete` removes the ones you confirm at once. |

## Privacy

- The relay can read plain HTTP traffic and see the host names of HTTPS traffic you send through it, as any proxy can.
  HTTPS contents stay encrypted end to end. The relay is yours, on your Fly account, and is deleted after your flight (a kept node stays until its expiry or `node drop`).
- The link to the relay is TLS 1.3 with the relay's key pinned in your key file.
- Region `auto` asks `ipinfo.io` which network and city your traffic leaves from, which tells that service your current
  public IP address. Pin a region (`config set fly.region lhr`) to skip it. `doctor` makes the same lookup, and also asks
  Apple's `captive.apple.com` whether the Wi-Fi sign-in page has been passed.
- With `client = hiddify`, Hiddify is a separate program with its own network behaviour. Its core downloads a web panel
  and looks up your public IP address from third-party services, and its settings in 5.9.15 cannot stop either; the app
  has its own settings and update checks. satmux-flight sets the core's NTP off and nothing in the app.
- satmux-flight sends nothing else and has no telemetry.

## Development

```
make build     # bin/satmux-flight
make test      # go test -race ./...
make linux     # a Linux build, for the ssh backend or a Fly image
scripts/test-install.sh                      # install.sh against a local fake release
scripts/stage-npm.sh build && node scripts/check-npm-pack.js   # the npm package's file list
```

The tests run against stand-ins for `fly`, `ssh`, `networksetup` and `gh`; none touches a real network setting or a real
Fly account. CI runs on Linux only.

### Releasing

1. Set `version` in `package.json` to the new version and merge it.
2. Push a tag `vX.Y.Z` that matches it. The `release` workflow then runs GoReleaser, which builds macOS and Linux
   binaries (arm64 and x64), creates the GitHub release with the archives and `checksums.txt`, and pushes the relay
   image `ghcr.io/alexg0/satmux-flight:vX.Y.Z`.
3. The same workflow builds `satmux-flight-X.Y.Z.tgz` from those binaries, attaches it and its SHA-256 to the release,
   and runs `npm publish --provenance` through npm trusted publishing. Until trusted publishing is on it prints a notice
   and skips the publish.

One-time setup: make the `ghcr.io/alexg0/satmux-flight` package public (Fly pulls it without a login); publish the
first npm release by hand with `npm publish satmux-flight-X.Y.Z.tgz`; then add this repository and `release.yml` as a
trusted publisher for the package on npmjs.com and set the repository variable `NPM_TRUSTED_PUBLISHING` to `true`.

## Credits and license

satmux is by [Th0rgal](https://github.com/Th0rgal/satmux); the Go relay and client this program runs are
[voska/satmux](https://github.com/voska/satmux), copied at a pinned commit (see [THIRD_PARTY.md](THIRD_PARTY.md)).
satmux-flight is MIT licensed; see [LICENSE](LICENSE).
