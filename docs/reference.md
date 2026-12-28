# Operator reference

[Quick start](../README.md) · [Automation](automation.md) · [Development](development.md)

The supported target is a single Debian 13 server with systemd, rootless Podman, nftables and Caddy. Review `hive setup --help` on the intended host before installing. The owner controls the entire machine through the configuration. Back up the current setup, app data and custom Caddy configuration before the first apply.

- [Config layout](#the-config-folder) and [settings](#the-settings-file)
- [Service interface](#the-service) and [delegated updates](#a-right-on-hive-for-an-app)
- [Caddy](#the-web-proxy) and [private sites](#private-hostnames)
- [Secrets](#secrets-and-the-registry-login), [shared folders](#shared-folders-a-prototype) and [zone networks](#zone-networks)
- [Startup checks](#when-an-app-counts-as-started) and [updates and rollback](recovery.md)

## Run

Run Hive as the configured owner without sudo. Replace `web` and `apps`
with your app and zone. Use `hive --help` for the [command list](cli.md).

```sh
hive version --service                    # Compare the CLI with the service
hive list --zone apps                     # Apps declared in this zone
hive ports --zone apps --next             # Next available configured port
hive status                               # Live state of every app
hive status --app web --watch             # Refresh one app's details
hive diagnose --app web                   # Check files, runtime and health
hive diagnose --app web --path /          # Also require HTTP 200 on a safe GET
hive logs --app web -n 50 -f              # Follow output across restarts
hive storage --app web                    # Declared mounts and shared paths
hive release status --app web             # Saved images and update policy
hive history --app web                    # Recent deployment results
hive wait --app web --revision "$APP_SHA"  # Verify the running build
hive check                                # Test the host, zones and apps
```

For an app change, review the complete plan with the app guard in place.

```sh
hive validate
hive apply --app web --dry-run
```

After review, use `hive apply --app web` and verify the result with
`hive diagnose --app web`. On a configured host, review a new zone, bridge
or writable folder with [`hive apply --zone apps --dry-run`](automation.md#restrict-a-change-to-a-zone).
Keep the same target on apply. Reserve `hive apply --all` for a reviewed
host-wide change, such as first installation or a change to the firewall. To deploy an image under the
existing settings, see [release commands](recovery.md). Removing a zone
folder can leave apps and storage running. Review [retained data](storage.md)
and `hive prune --help` before deleting any zone.

For a single-app rollout, use a clean checkout based on the deployed config. Compare the **entire** candidate diff with that baseline and check `git status --porcelain --untracked-files=all` in the configured folder. A path-limited diff can hide other staged changes. Keep the checkout unchanged during review and apply. Use [the same scope on both commands](automation.md#restrict-a-change-to-an-app). If a run fails partway, inspect the machine and preview again. Earlier changes can remain in place.

## First installation

Use a Debian 13 host with systemd. The [native preflight](../internal/execute/real.go) expects these packages.

```sh
sudo apt-get install --no-install-recommends podman uidmap passt crun aardvark-dns catatonit dbus-user-session nftables
```

Install Caddy separately with the modules you need. Enable and start `caddy.service`, check that it can listen on ports 80 and 443, and review its existing configuration. Hive takes ownership of the installed Caddyfile and sites directory on apply. Migrate any existing routes into the owner’s config before the first apply.

From the repository root, build the binary and create a fresh config as the intended owner. The following stops if the Hive config directory already exists. The starter file includes a catch-all refusal and no apps.

```sh
(
  set -eu
  go build -o hive .
  config="$HOME/.config/hive"
  mkdir -p "$HOME/.config"
  mkdir -m 700 "$config"
  mkdir "$config/zones"
  cp testdata/basic/Caddyfile "$config/"
  ./hive validate --config "$config"
)
```

The [starter Caddyfile](../testdata/basic/Caddyfile) allows the example LAN
`192.168.1.0/24` to reach [internal paths](#internal-paths-on-public-sites).
Replace that subnet with your own trusted LAN or remove it. Validate the
edited config again, then install the service and review the plan.

```sh
sudo ./hive setup --owner "$(id -un)" --config "$HOME/.config/hive"
hive apply --all --dry-run
```

Review DNS, firewall and Caddy changes before running `hive apply --all`. For an **upgrade** of an existing installation, [migrate public sites](#internal-paths-on-public-sites) before running `sudo ./hive setup` with no replacement settings. See the [rollback checklist](../test/recovery/README.md#upgrade-and-rollback-checklist).

Plan [enrollment](recovery.md#enable-it) before upgrading. An existing
`AutoUpdate=registry` line alone leaves the app outside Hive's checks.
Setup keeps the app files as they are. Review `hive release update --all --dry-run`
and verify the installed policies with `hive status --json` after applying.

`hive setup` installs the program as `/usr/local/bin/hive`, writes `/etc/hive/hive.conf` (`config = ...`, `owner = ...`, `dns = ...`, `memory = ...`, see "The settings file"), and installs `hive.socket` (enabled), `hive.service`, and `hive-update.timer` (enabled) with the `hive-update.service` that it starts, in `/etc/systemd/system`. It touches no zone, no app and no firewall. Run with answers that differ from what the machine has, it refuses unless `--change` is given.

Before setup, use an explicit config folder. You can run `new`, `share`,
`validate`, `ports`, `list`, `storage` and `release update --all --dry-run` locally.
A comparison with the host needs root. To work away from the target,
see [isolated draft checks](development.md#draft-a-config-offline).

```sh
sudo ./hive apply --all --dry-run --config "$HOME/.config/hive"
./hive ports --config "$HOME/.config/hive"
./hive list --config "$HOME/.config/hive"
```

`hive ports` and `hive list` never ask the service, set up or not: they read the config folder and the machine's list of users, and need no sudo. `hive list` shows what the config folder says, which can be ahead of the machine until the changes are applied. `hive status` shows what is running. Its hostnames are the ones of `hive status`, so it has Caddy read a copy of the proxy's files; where Caddy cannot be run, it shows the list without them and says so.

The direct dry run needs sudo because the firewall tables, the zones' homes and `/etc/hive/secrets` can be read by root only. It has no settings to read, so for the zones' DNS servers and for the default zone memory limit it assumes what `hive setup` would write, and says so in two notes. A real apply and `hive prune` always require the running service or its activation socket, even for root. They use the folder named by `/etc/hive/hive.conf`. Guarded previews with `--refresh` or `--require-new-volume` also require the service.

## The config folder

```
<config folder>/
  Caddyfile                 Caddy settings every site shares; must hold "import sites/*.caddy"
  zones/
    <zone>/                 one folder per zone; becomes the user hive-<zone>
      zone.network          optional bridge for apps of this zone
      zone.conf             optional memory limit and shell policy for this zone
      <app>/                one folder per app; app names are unique on the machine
        <app>.container     what Podman runs (a Quadlet file)
        proxy.caddy         optional: the app's hostname block
        hive.conf           optional shared folders, rights and update policy
```

**`hive.conf`** holds an app’s settings for Hive. Each section is optional and appears at most once. See [application updates and recovery](recovery.md) for the `[updates]` section.

```ini
# zones/media/tunes/hive.conf

[folders]
# Folders of the machine's owner that the app works in: a name, and the
# full path of the folder. See "Shared folders".
music = /home/ada/Music

[updates]
# automatic checks the tag on notification and every half hour.
# manual reserves image changes for explicit owner requests.
policy = manual
```

**Local images.** `hive new --local-image localhost/notes:dev` writes
`Image=localhost/notes:dev` in the Quadlet and `policy = manual` in
`[updates]`. Reserve `localhost/hive-recovery` for Hive. A name with a port
such as `localhost:5000/notes:dev` is a registry reference. See
[local builds](recovery.md#local-builds) for the owner and zone stores.

**Related services.** Each app has its own files. [The feed and indexer](../examples/catalog/README.md) use a shared zone network for connectivity and systemd for startup order.

Lines that start with `#` and empty lines are skipped. Everything else that hive does not know is refused with the number of its line: another section, a section that is there twice, a line before the first section, a setting other than `may` under `[rights]`, `may` twice, `may =` with nothing after it, a word after `may =` other than `update`. hive reads no other file in an app's folder than the three above: any other is refused, as a file that would install nothing.

Outside it, for root only and made by hand: `/etc/hive/secrets/<app>/<file>` and `/etc/hive/registry/<zone>.json`.

**An app's data** is on Podman volumes that its `.container` file names, by habit with the app's name first (`Volume=web-data:/data`); hive makes no rule of it. hive reads `Volume=` lines to show them, and refuses none that Podman accepts, a volume that two apps share and a folder of the machine (`Volume=/srv/music:/music:ro`) included, with two exceptions: the place of the views of shared folders, `/var/lib/hive/folders` (see "Shared folders"), and the folder of hive's socket, `/run/hive`, which is mounted by one line, in an app with a right (see "A right on hive, for an app"). A folder of the machine that is mounted this plain way is only of use when the zone's user can reach it and when its files suit the user of the container; a folder of the owner's is shared through a view. `hive status --app APP` lists what the file mounts, each volume with where the app sees it and where its files are on the machine (`/var/lib/hive/zones/<zone>/.local/share/containers/storage/volumes/<name>/_data`, worked out from the zone's home, so it is there for a zone that is stopped too), each folder of the machine with its options, and a `Mount=` line as written. Removing an app from the config keeps its volumes; `hive prune` of its zone deletes them with the zone's home.

`testdata/basic/` is a small one, used by the tests. `testdata/vm/` is the one the virtual machine is given.

## The settings file

What hive must know about one machine is in `/etc/hive/hive.conf`, and nowhere in the program:

```
config = /srv/hive
owner = ada
dns = 192.0.2.53 2001:db8::53
memory = 4G
```

- **`config`** is the config folder, as a full path.
- **`owner`** is the user who runs hive without sudo.
- **`dns`** names the DNS servers that zones may ask: IP addresses separated by spaces, IPv4 and IPv6 in any order. A name, a range, a port or an address written twice is refused, with the line.
- **`memory`** sets the [default memory limit per zone](#zone-memory). The owner can raise or lower the limit for one zone in `zones/<zone>/zone.conf`.
- **`private`** is optional. Write one or more lowercase DNS suffixes on one line, separated by spaces, as in `private = home.example.org lab.example.net`. Each needs at least two labels. Omit wildcards and leading or trailing dots. Hive rejects duplicates, nested suffixes and a blank value. Omit the line to have no private hostnames. Edit this setting by hand as root. `hive setup` preserves it. See [Private hostnames](#private-hostnames).

**Why `dns`.** The zones' firewall table (`inet hive_zones`, installed as `/etc/hive/zones.nft`) refuses a zone everything that is not the internet: this machine, the private ranges, the tailnet. It has one exception, for every zone: port 53 of the servers of `dns`, and nothing else of them. A zone's user reads the machine's `/etc/resolv.conf` like every user and must resolve names to pull an image, so `dns` should name the servers of that file: a home router, or Tailscale's resolver (`100.100.100.100`, `fd7a:115c:a1e0::53`). Containers do not use them: they are given public resolvers. `hive apply --all` writes the table's two rules for DNS from the setting, one for IPv4 and one for IPv6, each only when it has an address, with the addresses sorted; the rest of the table is the same on every machine.

**Who writes it.** `hive setup --dns "<addresses>"` does. Without `--dns`, a first setup takes the nameservers of `/etc/resolv.conf` and says which it took. It leaves out those on the machine's own loopback, which no zone can reach; on a machine with systemd-resolved that is the only one, the line is then written empty, the setup says that zones resolve no name until it is set, and what to write there is for the owner to find. That case is open.

**Editing it by hand** with sudo is fine too. Every command reads the file again, the service included, so the edit counts from the next command on and nothing is restarted: `hive apply --all --dry-run` shows the firewall file as changed, and `hive apply --all` installs it and loads the table again. `hive setup`, run again, keeps what the lines say and writes the file anew; a comment other than its own header is lost.

An empty `dns =` means no exception. The line itself must be there: a settings file without it is refused, like one without `config` or `owner`.

### Zone memory

Each zone has its own limit. All its apps and their helper processes
share that limit. A limit reserves no RAM. Hive sets `MemoryMax=` and
`MemorySwapMax=0` on the zone's systemd user manager. The kernel can
kill processes when the zone reaches its limit. An app can set a lower
`MemoryMax=` in the `[Service]` section of its `.container` file.

On first setup, Hive writes `memory = 4G` to `/etc/hive/hive.conf` unless
you specify `--memory`. The owner can override that default in the
configuration folder without sudo. For example, give the photos zone
8 GiB by creating `zones/photos/zone.conf` with this line.

```ini
memory = 8G
```

Use a positive whole number followed by `M`, `G` or `T` for MiB, GiB or
TiB. The file accepts one `memory` line, one [`shell` line](#zone-shell-access),
blank lines and lines beginning with `#`. Use a regular file of at most 1 MiB,
with no write access for others. Omit `memory` to inherit the current default.

Preview the change and check which apps will restart. Apply the same
target once you have reviewed the plan.

```sh
hive apply --zone photos --dry-run
hive apply --zone photos
hive check
```

Changing a zone's limit restarts its user manager and all its apps.
Other zones keep running. To change the machine default, run
`sudo hive setup --memory AMOUNT --change` and review
`hive apply --all --dry-run` before applying. Only zones that inherit the
default pick up that change. `hive check` compares the kernel's
`memory.max` and `memory.swap.max` with each zone's configuration.
`hive status --app APP` shows the live limit alongside the app's usage.
When inspecting a generated unit, read `MemoryMax=`. Hive retains the
original comment about the shared default to avoid restarting unchanged
zones on upgrade.

**Upgrading.** Older versions warned about `zone.conf` and ignored it.
Review any existing files before upgrading. Run `./hive validate` with
the new build.

## Zone shell access

The configured owner and root can normally run `hive shell`. To require
root for every app in a zone, add this line to its `zone.conf`.

```ini
shell = root-only
```

For example, edit `zones/webmail/zone.conf`, review the plan with
`hive apply --zone webmail --dry-run` and run `hive apply --zone webmail`.
Changing this setting alone leaves the apps running. The service checks
the installed rule before opening a terminal or running a single command.
An unfinished edit or missing checkout leaves the installed rule in force.

`hive list` shows which zones declare the restriction. `hive status` shows
where Hive enforces it now. Both summarize the affected zones below the
table. `hive status --app APP` shows the rule in the app's runtime details.

The owner can explicitly authorize a command with
`sudo hive shell --app webmail -- id`. It still runs as the container's
configured user. To restore ordinary owner access, remove the line and
have root preview and apply the change.

This prevents accidental shell access by callers working as the owner.
It leaves logs, deployment rights and existing root access unchanged.

## The service

`hive.socket` is a systemd socket unit: systemd makes `/run/hive/hive.sock` at boot and keeps it, and starts `hive.service` (`hive serve`, as root) when the first command connects. The service then stays. Restarting or upgrading it does not touch the socket or its folder.

**Who may ask.** The socket is open to every user (mode 0666), and the service decides by the user ID that the kernel gives for the other end of each connection (`SO_PEERCRED`). It reads that ID once, when the connection is accepted. Root and the owner named in `/etc/hive/hive.conf` may request every action. Only root can enter a [protected zone](#zone-shell-access) with `hive shell` or remove its shell restriction. Every other user is refused with a sentence. A zone is refused too, for everything but what the config gives it (see "A right on hive, for an app"): a caller whose ID is a zone's user or in a zone's block of sub-IDs is named as that zone, in the refusal and in the service's journal. Zones do not see the socket at all, apart from a zone that is given it: their view of `/run` is empty. The rule is one small function, `rights.May`, and the table of what each zone may ask, which `hive apply --all` installs.

Hive authorizes each request using the socket peer and the requested action.
The service caches the list of users from `getent passwd` for five seconds.
It drops the cache during apply and prune, so it sees zone account changes
immediately. A manual account change can take up to five seconds to appear.

**The protocol** is HTTP with JSON on the socket (`internal/wire`):

| Request | For | Answer |
|---|---|---|
| `GET /v1/version` | `hive version --service` | SHA-256 of the running executable and optional build metadata |
| `GET /v2/recovery?app=` | `hive release status --app APP` | owner and root can inspect a saved release |
| `GET /v2/recovery?zone=` | `hive release status --zone ZONE` | saved release state for each installed app, owner or root |
| `POST /v2/recovery?app=&action=` | `hive release ACTION --app APP` | Owner or root. Use `hold`, `resume`, `retry`, `rollback`, `restore`, `replace` or `retire`. The actions `rollback-to` and `retry-to` also require a saved `digest`. |
| `GET /v1/history?app=&lines=` | `hive history --app APP` | latest per-app deployment observations |
| `GET /v1/history/zone?zone=&lines=` | `hive history --zone ZONE` | latest deployments recorded for this zone |
| `POST /v1/restart/result?app=` | `hive restart --app APP --json` | event stream with a structured result |
| `POST /v1/restart/result?zone=` | `hive restart --zone ZONE --json` | event stream with one result for the zone and its apps |
| `POST /v2/update/app?app=` | `hive release update --app APP` | [release result](recovery.md), owner or root |
| `POST /v2/update/zone?zone=` | `hive release update --zone ZONE` | one zone, owner or root |
| `POST /v2/update/all` | `hive release update --all` | automatic checks across zones, owner or root |
| `POST /v2/update/signal?app=` | `hive release update --signal --app APP` | automatic check of one named app by a receiver |
| `POST /v2/update/{zone,all,signal}/result` | the corresponding command with `--json` | same selector, event stream with a structured result |
| `GET /v1/storage` | `hive storage --live` | installed volume and folder inventory |
| `GET /v1/status[?app=][&watch=1][&interval=][&stats=0][&recent=0]` | `hive status` | One JSON document, or one per line with `watch`. Use `stats=0` to skip resource samples and `recent=0` to skip recent journal lines for an app. |
| `GET /v1/status?zone=[&watch=1][&interval=][&stats=0]` | `hive status --zone ZONE` | selected zone only, with the zone name echoed on each sample |
| `GET /v1/logs/zone?zone=[&lines=][&since=][&follow=1]` | `hive logs --zone ZONE` | interleaved stream labelled by app |
| `GET /v1/logs?app=[&lines=][&since=][&follow=1]` | `hive logs --app APP` | a stream of events |
| `GET /v1/check` | `hive check` | one JSON document |
| `POST /v1/restart?app=` | `hive restart --app APP` | a stream of events |
| `POST /v1/restart?zone=` | `hive restart --zone ZONE` | a stream of events for all installed apps in the zone |
| `POST /v1/shell?app=[&arg=...][&tty=1&rows=&cols=]` | `hive shell --app APP [-- COMMAND ...]` with one `arg` per word | `101`, then frames in both directions |
| `POST /v2/preview?intent=` | `hive apply TARGET --dry-run` | preview event stream, accepts an absolute `config` path |
| `POST /v2/apply?intent=` | `hive apply TARGET` | apply event stream, accepts `no-dns-check=1` |
| `GET /v1/prune` | `hive prune`, the question | the zones whose folder is gone |
| `POST /v1/prune?zone=[&zone=...]` | `hive prune --zone ZONE` with a separate flag per zone | a stream of events |

Both apply routes require an explicit `intent` and accept `json=1`.
Only `new-volume` may repeat. Choose one `TARGET` for both requests.

| CLI target | Socket query |
| --- | --- |
| `--app APP` | `intent=scoped&scope=APP` |
| `--share APP/NAME` | `intent=scoped&scope=share:APP/NAME` |
| `--zone ZONE` | `intent=scoped&scope=zone:ZONE` |
| `--all` | `intent=all` |

For an app or share with `--require-new-volume NAME`, use `intent=fresh`
with its `scope` and one `new-volume=NAME` per required volume. The names
must be distinct. The service refuses invalid or duplicate names before
applying. Earlier services refuse multiple `new-volume` parameters.
For `--app APP --refresh`, use
`intent=refresh&scope=APP`. Refresh uses the installed config and accepts
neither `config` nor `no-dns-check`.

Upgrade the CLI and service together. The former `/v1/apply` routes are retired. Pairing this build with the earlier v1 apply service or client returns HTTP 404. Verify with `hive version --service` before applying.

The service tests reject old routes, invalid or repeated selectors, request
bodies and attempts from delegated callers before any changes. Direct
socket users must update their paths and include the intent explicitly.

A stream of events is one JSON object per line: `{"out":"..."}` for the command's standard output, `{"err":"..."}` for its error output, and `{"exit":N}` last. A refusal is an HTTP status other than 200 with `{"error":"a sentence"}`.

**What one caller may take.** The limits are made for a zone that is given a right (see "A right on hive, for an app"): a container that the internet reaches. The owner's commands are far below them.

- *Time.* A request has ten seconds to arrive, and a connection with no request on it is closed after a minute. Commands have their own time limits.
- *Request bodies.* All authorized requests with a body receive `This request of hive's service has no body.` (status 400). The body is not read and not waited for, and the connection is closed after the answer.
- *Connections.* One caller has 16 connections open at most when it is a zone, and 256 when it is anyone else (root and the owner, with their commands and agents). A zone's user and the users inside its containers are one caller. One more is closed at once, without an answer and without a line in the journal. A request waits on its connection until it is answered, so the same number is the most that one caller has waiting: a zone has 16 asks for an update that wait for another update to end, at most, and they are answered by one run.
- *The journal.* Hive records the caller and up to 200 bytes of the request method and URI. For accepted and refused shell requests, the request log keeps only the method, path and a valid app name. It omits the command and its arguments.

**When a caller disconnects.** Shells and log readers are cancelled.
Hive uses dedicated systemd units to stop the processes it started for
the request. An apply finishes the changes already under way and starts no
others. A queued check is withdrawn when the last waiting caller leaves.
A release operation that has started can finish even after the command
loses its reply. Inspect live status, the release record and history
before repeating any request.

**What a zone prints is read up to a limit.** The service is root and runs for months, and a process of a zone can print without end into anything that the service runs there. So every reader of such output keeps so much and no more:

- *An answer of a zone* (the questions of `hive status` and `hive check`, the restart of an app, what Podman prints in an update) is read to 1 MiB. The command that printed more is stopped there, and what asked fails with `the zone printed more than hive reads of an answer (1048576 bytes), and its command was stopped there`. What it printed as errors is kept to 64 KiB, and the rest is dropped.
- *A line* is kept to 64 KiB wherever the service reads line by line (`hive logs`); the rest of a longer line is dropped, and the line after it is read as usual.
- *A program that hive runs in a zone for a change, or to compare the machine with the config* (the zone's `systemctl`, `podman secret`, `podman login`) is read to 4 MiB of output and 4 MiB of errors. One that prints more is stopped, and the change fails with `... printed more than hive reads of a program (4194304 bytes) and was stopped`. A program that ended and left something behind that holds its output open is waited for 5 seconds, not for ever.
- *`hive logs` and `hive shell`* keep nothing: bytes are passed on as they come, for as long as the caller reads them.

**`hive shell`** does not hand the caller's terminal to the zone. The service opens a terminal of its own (or pipes, when the caller has no terminal), runs `podman exec` on it inside the zone, and copies bytes between that and the connection; the command's exit status comes back in the last frame, and a new window size is sent as a frame. A file descriptor of the owner's terminal in the hands of a process of the zone would let that process read and write the owner's terminal for as long as it lives; bytes over the connection cannot. It also means the same mechanism stops a shell as stops a followed log.

**Release selection.** Every managed app has one [update policy](recovery.md).
The owner can explicitly check one app, even while held. The timer, the
receiver and owner requests for a zone or all zones use the automatic
policy. Manual apps, pins and unconverted native `AutoUpdate=` declarations
stay out of automatic checks. A tick of `hive-update.timer` starts
`hive-update.service`, which runs `hive release update --all`. Only that machine-wide
operation may also remove dangling images after a successful zone check.
It skips cleanup during a conflicting operation or an unresolved release.

**One change per zone.** The rootless image store belongs to the zone.
An owner release operation refuses a busy zone. Automatic checks queue
behind an active operation. Requests waiting for the same app may share
a check. A new signal never gets the result of a check that was already
running. The service rechecks the target and policy under the change gate.
Different zones can progress concurrently. An apply or prune can wait
for active operations while refusing new ones. Restart checks the installed
release and cannot implicitly resolve an interrupted deployment.

**Temporary units during a preview.** A concurrent `hive status` or
`hive logs` request can create a temporary `hive-call-ID.service` in a zone.
Hive excludes the exact file of a running request from its warning about
unexpected units. If a name appears in the warning, check whether it
persists after the request ends. The prefix alone cannot establish who
created the file.

**What happens during a deployment.** Podman pulls into the zone's local
store. Hive checks the image identity against the saved decision, retains
verified images, records the trial and asks systemd to restart the named
unit. A managed unit uses a dedicated local boot tag and `Pull=never`.
The selector admits a trial start once. A verified start requires a
successful unit, health check, expected image ID and local name.
These checks cannot establish whether the application behaves correctly.

Only a confirmed automatic startup failure requests immediate fallback.
Hive stops the failed unit, selects the verified build and checks it after
startup. Future checks skip rejected builds. An unconfirmed deployment
requires [explicit recovery](recovery.md#if-a-promotion-is-interrupted).
Existing processes can keep serving. The next boot leaves that app down.

**Observed results.** `hive history --app APP` reads deployment attempts
and outcomes from the service journal. `hive status` reports the live container alongside
its installed release state, even during many config errors. `hive wait --app APP --revision SHA`
checks the specified identity and health. See [automation](automation.md)
for fields and exit behavior.

**An apply changes the zones side by side.** The firewall comes first and the proxy's files last, each alone, as before. Between them, what each zone begins with on the machine itself (its user, its sub-IDs, its files under `/etc`, the reload of systemd) is done zone after zone. From a zone's first change inside the zone on (the start of its user manager, its login to a registry, its secrets, its apps), the zones go on at the same time, and no zone waits for another's apps. A change of the machine's own systemd that comes later in a zone's list (a reload, a view of a shared folder that is mounted, a new user) is still made alone, with nothing else going on beside it. Inside a zone the order is the one `hive apply --all --dry-run` shows, except that the apps of a zone that are to be started one after the other are started together, as the zone's user manager starts them at boot. The lines an apply prints are in the order of the dry run too, a zone's lines together, whichever zone was faster: the lines of the first zone that still works are shown as they happen, the lines of a later one when its turn comes. When a change fails that the rest builds on, no zone begins another change; what a zone was doing at that moment is finished, every failure is reported, and what was not tried is listed as before. Measured in the virtual machine (2 processors): the first apply of two zones with three apps took 5.8 s where it took 8.4 s, and one of four zones with six apps 7.3 s where it took 12.8 s.

**`hive check`** tries, from inside each zone, to reach what the zone must not reach (the machine's own services on the loopback and on its addresses, the home network's router, hive's socket) and what it must (a name, and the registry its images come from). For a zone with an app that asks hive, the folder of the socket is in the second list instead of the first: it must be there. The probe is the hive program itself, run in the zone as the zone's user and again under one of its sub-IDs, so it needs no tool of any image. "Cannot reach" must be the firewall's own answer, at once; a port where nothing happens to listen proves nothing and fails the check. It also says whether the machine's timer runs (`hive-update.timer`, active and enabled): nothing else looks for an image that nobody announced. For every zone that runs it reads what the kernel holds the zone to in memory and swap (see "The settings file"). It also tries, in every zone that runs, that a listener on a port that is not the zone's gets no connection (see "A zone answers from its own ports"). An app that is starting when the checks look (an automatic update restarted it a moment ago) is looked at again every second, for up to 90 seconds, and fails its check only if it is starting still after that; `hive status` shows `starting` at once.

## A right on hive, for an app

An app such as a webhook receiver can ask Hive to check for a new build. The receiver's `hive.conf` grants its whole zone permission to request automatic checks. Its `.container` file supplies the socket.

```ini
# zones/hooks/receiver/hive.conf
[rights]
may = update
```

```ini
# zones/hooks/receiver/receiver.container
[Container]
Volume=/run/hive:/run/hive:ro
```

A receiver with the Hive CLI can run `hive release update --signal --app web` or send a bodyless request
over the socket. Use `POST /v2/update/signal?app=web` for text or
`POST /v2/update/signal/result?app=web` for JSON with `app`, `ok` and
`outcome`. The event stream ends with exit 0 only for a successful
automatic check of web.
The owner uses separate endpoints.

- **Scope.** Each request can check one automatic app on the host. A receiver
  can send successive requests for different apps. It cannot grant itself
  a manual update, lift a hold, retry a rejection or request a rollback.
  A failed automatic startup still triggers the usual fallback. No signal
  runs a zone pass or image cleanup.
- **Trust.** All apps in a zone share the same kernel identity range. Treat
  every member as trusted with this right. Separate the receiver from
  less trusted apps. Verify the installed service version and the policy
  of each target before enabling notifications. Older versions could
  update the entire zone of a named app.
- **What counts is what is installed.** `hive apply --all` writes what each zone may ask to `/etc/hive/zone-rights`, one line per zone (`hooks = update`), and the service reads that file again for every request of a zone. A line that is edited in the config folder counts from the next apply on. A right that leaves the config is taken away early in the apply, before the firewall and the zones, and is gone from then on, for connections that were open too. A table that cannot be read gives no zone anything, and the service's journal says so.
- **Why a zone does not see the socket, and what gives it to one.** The socket is open to every user and its folder can be entered by all; what hides it is the view: a zone's user manager has `TemporaryFileSystem=/run:ro`, an empty `/run`, and no container mounts anything of the machine's. A zone with an app that mounts the socket gets three more lines at the end of its manager's settings (`/etc/systemd/system/user@<ID>.service.d/hive-zone.conf`): `BindReadOnlyPaths=/run/hive`, which puts that one folder in the zone's `/run`, read-only, and `Wants=hive.socket` with `After=hive.socket`, so that the folder is there before the zone starts, at boot too. The `Volume=` line then gives the folder to the container. The settings of every other zone stay the same, byte for byte.
- **The folder, never the socket file.** systemd makes the socket again when its unit is restarted, and a container that had the file itself would keep the old one, where nobody answers. The folder stays, so the container sees the new socket: it goes on asking after `hive setup` installed a newer hive, after a restart of the service or of its socket, without a restart of its own.
- **What the container sees:** a folder `/run/hive`, read-only (`ro,nosuid,nodev,noexec`), with one entry, the socket `hive.sock`, both shown as owned by `nobody`. Nothing else of the machine's `/run` is there, and nothing else of the machine at all. It works for an app that is root in its container and for one with `User=1000:1000`, with no capability and a read-only root: connecting to a socket whose mode is 0666 needs nothing.
- **The line is written one way.** `Volume=/run/hive:<path in the container>` with `:ro` or nothing after it, in the file of an app whose `hive.conf` has a line `may`. The path in the container is the app's to choose; `/run/hive` is where the hive command looks. Refused, each with its sentence: the line in an app without `may`; other options (`z`, `Z`, `U` would relabel or give away hive's own folder); the folder not written as it is (`/run/hive/`, `/run/user/../hive`); the socket file alone; the folder named in a `Mount=` line or in `PodmanArgs=`, where hive would not see it. An app with `may` and no line for the socket is a note: its container cannot ask. hive reads which containers are given the socket, and gives the folder to their zone; it does not keep an app of that zone from reaching the folder another way (a mount of the machine's `/run`, the processes of another container), because every app of the zone has the right.
- **Taking the right away.** Remove the `[rights]` lines from the `hive.conf` of every app of the zone and the `Volume=/run/hive...` line from their `.container` files, and apply. The table loses the zone's line first: the service refuses the zone from its next request on, on connections that were open too, whatever the rest of that apply does. The zone's settings lose the socket's folder, so the zone's user manager is restarted, once, and its apps with it. A `may` line names at least one action: `may =` with nothing after it is refused when the config is read (`"may" names nothing. Write what the app may ask of hive after it ("may = update"), or remove the line: an app without it has no right on hive.`).
- **Taking it away in a hurry.** An apply is accepted or refused as a whole: when the config folder has a problem anywhere, in another zone too, nothing of it is applied, and so the right stays. A right is not taken away by an edit to a config that is refused for another reason. The config is a folder under version control: go back to the last config that was applied (`git stash` for work that is not committed, or check out the commit of the last apply), remove the right there, and apply. Then go on with the work that was in progress.
- **What an apply restarts.** Giving a zone the socket, or taking it out, changes the settings of that zone's user manager and the file of the app, and each needs the other: a container with the `Volume=` line does not start in a zone that does not have the folder. The apply installs the file first and restarts the user manager last (`restart its user manager, and with it its containers, for the new settings`, the last line of the zone in the dry run). The restart starts every app of the zone once, from its new file, in both directions; no app is started a second time, and none from its old file. No other zone is restarted. A right alone, given or taken away with nothing mounted for it, is one change, the table, and restarts nothing. On a machine where no app asks hive, the table is installed all the same, with no zone in it, and no zone's settings have a line about the socket.
- **Response.** A receiver gets the named result only. It has no access to
  sibling lists, image identities or recovery records through this right.
  A held, rejected, unmanaged or manual target cannot return a successful
  deployment. Owners can inspect the release with `hive release status --app web`.
- **`hive check`** checks that the installed table is the config's, and tries from inside the zone that its settings show the folder of the socket, and in every other zone that they do not.

## The web proxy

The config folder's `Caddyfile` is installed as `/etc/caddy/Caddyfile`, and every app's `proxy.caddy` as `/etc/caddy/sites/<app>.caddy`. hive owns `/etc/caddy/sites` in full. Caddy itself is the owner's: hive neither installs, starts nor enables it. hive does not manage fail2ban or any other ban tool: jails that read the proxy's log are the owner's own files.

- **Caddy reads the files before any is installed.** The whole set is written to a temporary folder and given to `caddy adapt` and `caddy validate`. A set that Caddy refuses changes nothing.
- **Hive reloads Caddy when files change or a previous reload is unconfirmed.** A reload failure triggers a file restore. A crash can leave different routes on disk and in memory. Review the [interrupted reload procedure](automation.md#interrupted-caddy-reload) before applying again. With Caddy stopped, Hive installs the files and reports that nothing is served. Hive leaves Caddy stopped and preserves any pending reload until the service runs again.
- **Hostnames are read from Caddy, not from its syntax.** hive asks `caddy adapt` for the JSON of the `Caddyfile` alone, of the `Caddyfile` with each app's file alone, and of everything together. The routes that appear with an app's file are that app's. So each `proxy.caddy` must be accepted next to the `Caddyfile` alone.
- **One hostname, one owner.** A hostname in two files is refused, and both are named.
- **The block that refuses unknown hostnames must be there.** On every server of the http and https ports, the first route without a hostname must answer with a status from 400 on.
- **A new public hostname must resolve** to an address used by the existing sites before Caddy requests a public certificate. Private names and sites using other certificate sources skip this check. Verify DNS independently before using `--no-dns-check`. Keep the same apply target on preview and apply.
- **Every hostname is asked after a change**, on the machine itself, by its name: the certificate must be valid for the name (`crypto/tls`, against the authorities the machine trusts) and an HTTP answer must come, other than 502, 503 or 504. A hostname that is new gets a minute. A private hostname is asked on its Tailscale addresses, and once more on the loopback, where no answer must come.
- **An app is started before its site is announced, and its site is taken away before it is stopped.**

### Internal paths on public sites

On public sites, Caddy closes connections from outside the allowed networks
for `/internal` and everything under `/internal/`. Other paths, including
`/internal-tools`, keep their usual routing. The container's health check
still calls `127.0.0.1` inside the container and bypasses Caddy.

**Before upgrading**, add `order abort first` to the global options at the
top of the config folder's `Caddyfile`. Define this snippet before
`import sites/*.caddy`. Merge it into the existing file, keeping any other
options and snippets.

```caddyfile
{
	order abort first
}

(hive_internal) {
	@outside_internal {
		path /internal /internal/*
		not remote_ip 127.0.0.0/8 ::1/128 192.168.1.0/24 100.64.0.0/10 fd7a:115c:a1e0::/48
	}
	abort @outside_internal
}
```

Replace `192.168.1.0/24` with your trusted LAN subnet or omit it. The
other entries allow loopback and Tailscale. Hive accepts specific LAN
subnets strictly inside the RFC 1918 ranges or `fd00::/8`. It rejects
whole private address blocks, `private_ranges` and public addresses. Only
the operator can confirm which networks belong here.

Put `import hive_internal` first in **each existing public app site** in
`proxy.caddy`, including every hostname and port. If sites already start
with a shared snippet such as `import site`, add `import hive_internal`
once at the start of that snippet. Avoid duplicate imports.
`hive new --host` adds the import directly for new public sites. Keep
[private sites](#private-hostnames) in separate blocks with `import private`
alone. Their stricter restriction applies to the whole site.

```caddyfile
notes.example.org {
	import hive_internal
	reverse_proxy 127.0.0.1:20000
}
```

Run `./hive validate` with the new binary before installing it. Hive checks
the first effective rule in Caddy's adapted routes. Sites that only refuse
requests need no extra guard. Review `hive apply --all --dry-run` because
the shared Caddyfile affects the whole host. Once the plan is approved,
run `hive apply --all`. Installing Hive alone leaves live routes unchanged.
Test a known internal endpoint from an allowed client and an outside
client, then check an ordinary public path.

**Check the network path.** Caddy's [remote_ip matcher](https://caddyserver.com/docs/caddyfile/matchers)
uses its immediate peer by default. Forwarded HTTP headers have no effect.
An allowed proxy or gateway that hides client addresses can pass public
traffic through. Enforce the restriction there too. Directly published
ports and connections over a zone network bypass Caddy. Review any
separate routes in the main Caddyfile and any rewrites to internal paths.

### Private hostnames

For one private namespace, set `private = home.example.org` in `/etc/hive/hive.conf`. To add a second, extend the same line.

```ini
private = home.example.org lab.example.net
```

Hive treats each suffix itself and every descendant as private. For example, `notes.lab.example.net` is private and `notes.notlab.example.net` is public. Configure tailnet DNS for both private namespaces to return this machine’s Tailscale addresses. Install a version of Hive that supports this setting before extending the line. The CLI and service reread it on each command.

Choose one label under a suffix for a wildcard certificate. On the configured host, `hive new` adds the guard automatically for `--host notes.lab.example.net`. Include `--private` to catch a typo that would otherwise create a public site. Offline drafts require the explicit flag to generate the guard.

**Before publishing a private site**, restrict incoming traffic for those addresses to Tailscale and local loopback in the host firewall, for both IPv4 and IPv6. The Caddy guard checks the destination address. A routed LAN connection to that same destination must be denied by the host. Hive manages zone isolation separately. It does not install this host rule. `hive check` probes local addresses and cannot verify external ingress. Verify from a real tailnet client and a separate LAN client before relying on the restriction.

The following private-only Caddyfile uses example addresses and a local CA for a disposable guest. Supply your actual Tailscale addresses and a trusted wildcard certificate configuration on the target. For a mix of public and private apps, keep the `(hive_internal)` snippet above in the same file.

```
{
	order abort first
}

# A private site answers only a connection that arrived on a Tailscale address of this machine.
(private) {
	@private_elsewhere not vars {http.request.local.host} 100.64.0.2 fd7a:115c:a1e0::2
	abort @private_elsewhere
}

# Each wildcard supplies a certificate and refuses names with no app.
*.home.example.org {
	tls internal
	abort
}

*.lab.example.net {
	tls internal
	abort
}

import sites/*.caddy

http://, https:// {
	log
	respond 403
}
```

Put `import private` first in every private site block. An app can share one guarded block across both suffixes in its `proxy.caddy`.

```
notes.home.example.org, notes.lab.example.net {
	import private
	reverse_proxy 127.0.0.1:20000
}
```

- **`order abort first`** makes Caddy run the snippet's `abort` before handlers such as `redir`, `handle` and `route`. Without it those handlers can answer first even if the import appears at the top.
- **The snippet** checks the local destination address against the machine’s Tailscale addresses (`tailscale ip`). It closes other connections without an HTTP answer.
- **Each wildcard** needs an HTTPS site in the top-level Caddyfile. Configure the appropriate certificate source for each domain. A public CA requires DNS validation for a wildcard. The fallback `abort` refuses unknown names. A wildcard covers one label. The suffix itself and deeper names need their own certificate configuration.

**Validation before apply** uses Caddy’s adapted routes. For every private hostname, Hive checks that the first effective route aborts connections arriving outside the listed destinations and that every address belongs to `100.64.0.0/10` or `fd7a:115c:a1e0::/48`. It also checks for an HTTPS wildcard in the Caddyfile for each suffix in use. The top-level wildcard sites themselves are exempt from the guard check. This checks for configuration mistakes. Verify the actual certificate and access from clients separately.

**Adding a suffix** can be staged. Set it in the host settings first, then add its wildcard site. Run `hive validate` and review `hive apply --all --dry-run` because changing the Caddyfile affects the host. Apply the reviewed plan and verify wildcard TLS before adding the new alias. If only one app’s site changes next, review `hive apply --app notes --dry-run` and keep that scope on apply. Hive excludes private names under every configured suffix from public DNS checks, including when it looks up existing sites for comparison.

**What `hive check` asks**, two lines per private hostname in place of one: an HTTPS request by its name on each Tailscale address that its site lists and the machine has, which must be answered as for every hostname (with none of those addresses on the machine, Tailscale down or a wrong address in the snippet, the line fails); and the same request on `127.0.0.1`, where the TLS handshake must end well and no HTTP answer must come. `hive list` and `hive status` mark the name, `notes.home.example.org (private)`, and their JSON lists it once more under `privateHostnames`.

## Secrets and the registry login

Two things are not in the config folder. Both are files for root only, made by the owner by hand, and hive reads them and never writes them.

- **`/etc/hive/secrets/<app>/<file>`** is stored as the Podman secret `<app>:<file>` in the app's zone when a line `Secret=<app>:<file>,target=<path>[,uid=,gid=,mode=]` of the app's `.container` file names it. The content goes to Podman on its standard input, written by the zone's own user inside the zone. hive is the only writer of a zone's store: a secret that no line names is removed. A changed file is found without a copy and without a state file: each stored secret carries a label, a random salt and the HMAC-SHA256 of its content with that salt as the key, and hive compares the file with the label. The app whose secret changed is restarted, and no other. A zone that is stopped cannot be asked what its store holds: its secrets are stored again when it is started.
- **`/etc/hive/registry/<zone>.json`** is a login file as `podman login --authfile` writes it, for any registries. hive installs it as the zone user's `~/.config/containers/auth.json`, mode 600, when it differs. Without that file the zone's login is left alone.

hive never prints, logs or stores the content of either, in error messages and `--json` included; `hive status --app APP` lists the names of an app's secret files. Tests look for a known secret in everything the commands print and the service logs, and the virtual machine's set looks for it in the journal and on the disk.

## Shared folders (a prototype)

An app and the owner can work in the same folder. Run `hive help folders`
or [preview the edits](storage.md#share-an-existing-owner-folder) with
`hive share`. The default is read-only. Add `--writable` only if you trust
the entire zone to change and delete the owner's files.

For a writable music library, the app declares the source in `hive.conf`
and mounts the view in its `.container` file.

```ini
# zones/media/tunes/hive.conf
[folders]
music = /home/ada/Music
```

```ini
# zones/media/tunes/tunes.container
[Unit]
AssertPathIsMountPoint=/var/lib/hive/folders/tunes/music

[Container]
User=1000:1000
Volume=/var/lib/hive/folders/tunes/music:/music:rw
```

- **A view, not the folder.** A zone cannot reach a home (`InaccessiblePaths=` of its manager), and its processes are other users than the owner. So hive mounts the folder a second time, at `/var/lib/hive/folders/<app>/<name>`, with a translation of owners (an ID-mapped bind mount): in the view the owner's user is the app's user and the owner's own group is the app's group, and what the app creates there is stored as the owner's. Nothing is copied, no file changes its owner or mode on the disk, and a file is the same file on both sides (the same inode, so a watcher in the container hears what the owner does). The folder `/var/lib/hive/folders/<app>` is `root:hive-<zone>` with mode 750: no other zone enters it.
- **The mount is a systemd unit**, `var-lib-hive-folders-<app>-<name>.mount` in `/etc/systemd/system`, written and enabled when you apply the share, ordered before the user manager of the zone: at boot the view is there before the zone starts its apps. Its options are always `nosuid,nodev,noexec`, and `ro` when every `Volume=` line of the view says `:ro`: then nothing of the zone writes through it, in a container or out of one. The unit names the folder with `AssertPathIsDirectory=`: systemd makes no folder where one is missing. The translation is in its `Options=` line, one field per run of numbers (`u:` for users, `g:` for groups, then the first ID on the disk, the first ID in the view, and how many in a row). For an owner who is `1000:1000` and an app with `User=1000:1000` in the zone 2000: `X-mount.idmap=u:1000:131072999:1 g:0:0:1000 g:1000:131072999:1 g:1001:1001:999 g:2001:2001:63535`.
- **The app does not start without its view.** The line `AssertPathIsMountPoint=<view>` under `[Unit]` is required, and a file without it is refused: without it, an app would start with an empty folder where the library should be, and an app that tidies its library would then tidy an empty one.
- **Who the app is, is read from its file.** The owner's user and group are shown as the user and group of the app's process on the machine: with no `User=` line that is root of the container, which is the zone's own user; with `User=1000:1000` (or `User=1000` and `Group=1000`) it is the zone's sub-ID for 1000. A name (`User=app`) and a user without a group are refused, because the image decides what they mean, and so is every line that changes Podman's numbering of users (`UserNS=`, `UIDMap=`, `--userns`, ...). An image whose own `USER` line names a user, with no `User=` line in the file, is not seen by hive: the app would run as that user and have no access. Write the `User=` line.
- **Every other group stays what it is on the disk.** In the view, the owner's user is the app's user and the owner's own group is the app's group; every other group is left as it is on the disk, the app sees it as `nobody` and cannot give it to a file. So the owner's files are the app's to use whatever their group: a library whose files have the group `users`, or a group that a family shares, is the app's as a whole, to read, change, rename and remove. What the app creates is stored as the owner's, with the owner's own group; in a setgid folder it has the folder's group, as it would for the owner. The one group that the app can give a file (`chgrp`) is the owner's own, whatever capabilities its container has, and it sets no setgid bit on a file whose group is another.
- **Two kinds of group have no number in the view.** The groups that are left as they are have the numbers 0 to 65535, but one: the group of the app's zone (`hive-<zone>`). It is group 0 inside every container of the zone, and with it in the view a container of the zone could leave files of the owner's with the zone's group on the disk, setgid included. So it is left out, and so is every number above 65535. A file of the owner's with such a group can be read by the app, and is changed, renamed or removed by it once the owner or the app gave it the owner's own group.
- **No other user is translated.** A file of another user is read by the app if its mode lets the owner's own group or everybody read it, and is never changed, renamed or removed by it, although the folder is the owner's (`Value too large for defined data type`). hive does not look through a folder for such files.
- **Source directory.** The folder must exist and belong to the configured owner. Hive refuses homes, their parents, the configuration folder and paths inside or around it, `/etc/hive` and `/var/lib/hive`. No part of the path may be hidden or a symlink. The directory cannot contain `.ssh`, `.gnupg`, `.config`, `.profile` or `.bashrc`.
- **Mount options.** A `Volume=` line under `/var/lib/hive/folders` must use a view declared by that app. Use `:ro` for read-only access. Both `:rw` and an omitted suffix allow writes. Hive refuses other options and mounts of directories containing the views (`/var/lib/hive`, `/var`, `/`).
- **It is said every time.** Like a port that is open to the network, a shared folder is a note on every apply and dry run (`tunes reads and writes /home/ada/Music, a folder of this machine outside its zone.`), `hive status --app APP` shows the folder, its owner and the view, and `hive check` looks at every view on the machine: mounted, showing the folder that is at the path now, with the owner's files as the app's user and group, with its options, by a unit that has the options of the config. A folder that no `Volume=` line uses is a note, and its view is mounted read-only.
- **Changes.** A view that is not what the config says (another folder, another user or group for the app, read-only or not) is mounted again with its app stopped first, and the app is started again; no other app is touched. The kernel does not say what translation a mount has, and the folder shows one user and one group of it, so hive also goes by the unit: a view whose unit on the machine has other options than the config gives is mounted again. For the two to stay together, a view that is mounted again is unmounted before its unit is written: an apply that ends in between leaves a view that is not mounted, which the next one mounts. A view follows the folder, not its name: when the owner renames the folder, the app keeps it, `hive check` fails, and any apply refuses until the line names a folder that is there. A line, an app or a zone that leaves the config takes its views with it (for a zone: at `hive prune`): the app is stopped or started without the folder first, then the view is unmounted and its unit and its empty mount point are removed. hive removes nothing of the folder itself, ever.
- **Apps in different zones can share one folder.** Each app has its own view with its own ID mapping and read-only or writable access.

## Three rules of the config

What hive refuses in a file of the config is there for mistakes: a line written by accident, or pasted with a `.container` file from another project. It reads the plain spelling of a line that would open a wall, the key itself and the usual long and short option in `PodmanArgs=`, each line by itself. It does not go after a line that is written to get around it: only the machine's owner writes the config folder, and what holds whatever a file says is the zone's user, the zones' firewall table and the settings of the zone in systemd.

- **A zone's ID comes from its ports.** Every ID has a block of 100 ports (ID 2000: 20000-20099, ID 2001: 20100-20199, ...). All the ports a zone publishes must be in one block, and that block gives the zone its ID, so the same config makes the same machine anywhere. A zone whose user exists keeps its ID, and a port outside its block is refused. A zone that publishes nothing gets the first free ID.
- **A container starts on its own by default.** Omit `Network=` to keep that behaviour. `Network=none` runs offline. `Network=zone.network` joins the [zone network](#zone-networks). Hive refuses other networks, network options in `PodmanArgs=` and joining a pod.
- **A port is published on one of two addresses, written in full.** One function decides (`mayPublishOn` in `internal/config`).
  - `PublishPort=127.0.0.1:20000:3000`: only this machine reaches the port. That is where the web proxy finds an app, and what almost every port is.
  - `PublishPort=0.0.0.0:20001:2222`: the port is **open to the network**. It answers on every address of the machine, without the web proxy in front: for what is not a website (SSH, git), which a router passes on to the machine directly.

  No other address, no IPv6 address, and none of Podman's shorter forms, which mean every address without saying so. The port on the machine is in the zone's block either way.

  **`0.0.0.0` is every address, IPv6 included.** Podman reads the `0.0.0.0` of a publish line as "no address", and its helper (pasta) then opens one socket for IPv4 and IPv6 together, which the kernel lists as `::`. So a port that is open to the network also answers on the machine's IPv6 addresses (Podman 5.4.2, seen in the virtual machine, whose set checks it). Only a container that started before the machine had an IPv6 address, which can happen at boot, listens for IPv4 alone, until it is started again. hive's messages say "every address of the machine, IPv4 and IPv6" for that reason, and `hive check` accepts the socket under either name. Nothing in hive makes such a port IPv4 only.

  **The file is the declaration.** No setting and no second list says which ports may be open: the line in the app's own `.container` file is all it takes. In exchange hive says each such port wherever it shows ports:
  - Every apply and preview prints a note for each one, at every run for as long as the line is in the config, not only when it is new;
  - `hive ports` marks it (`open to the network (0.0.0.0)`);
  - `hive status` names it in the app's row, after the word `open:` (`20000 open:20001,20002`), and `hive status --app APP` lists every port with where it is open; `hive list` has the same cell, made by the same code;
  - `hive check` checks that it listens as its file says, by one socket on every address of the machine, and that a connection from the machine itself is accepted on the loopback and on each of the machine's own IPv4 addresses. The zone's check, "nothing of the zone listens on an address that the home network can reach", then names the ports it leaves out, and still fails for everything else: another port, a socket on one address of the network, UDP, or a port whose file says `127.0.0.1`.

  A port that is open to the network is not open to the zones: the zones' firewall table refuses a zone every address of the machine, so an app does not reach its neighbour's open port, nor its own, and `hive check` tries exactly that from inside the zone. The table needs no change for such a port: it refuses only the connections that a zone begins, and the answers to a visitor leave. hive changes no other firewall and no router: whether the port is reached from outside the machine is theirs.

## Zone networks

Give cooperating apps in a zone a way to call one another by name, without allocating host ports. Existing apps keep their own networking until they opt in. A zone can have one bridge.

For example, to let a worker call a service as `http://jobs:8288`, create `zones/automation/zone.network` with this single line.

```ini
[Network]
```

Add these settings to the existing `[Container]` sections of the two Quadlets.

```ini
# zones/automation/automation-jobs/automation-jobs.container
ContainerName=automation-jobs
Network=zone.network
NetworkAlias=jobs
```

```ini
# zones/automation/worker/worker.container
ContainerName=worker
Network=zone.network
```

The service must listen on its network interface. The worker can use either `automation-jobs` or `jobs`, with the port inside the container. A separate zone may reuse the alias `jobs`. Only publish a port when something outside the network needs it, such as Caddy. Apps still need to handle a peer being down or changing address on a restart.

**Who can reach what.** Members can reach every port that another member listens on at its network address. These calls go directly to the app, bypassing Caddy and any sign-in it enforces. Group mutually trusted services together. On Podman 5.4.2 the forwarder can hide the original caller's address on published ports. Keep standalone networking where the app needs that address. The zone's firewall rules are unchanged. This feature grants no access to the host, LAN, tailnet or another zone.

**What Hive accepts.** The network file contains one `[Network]` section, optionally `Driver=bridge`, blank lines and comments. Each member needs `ContainerName=` equal to its app name. Write one optional `NetworkAlias=` per line. Member names and aliases must be distinct within the network, each a DNS label of 1–63 lowercase letters, digits and dashes with no leading or trailing dash. Quadlet reserves `zone-network.service` in that zone. Each zone user has its own Podman network named `systemd-zone`.

**Apply and verify.** Preview with `hive apply --zone automation --dry-run`. Review the whole plan before running `hive apply --zone automation`. Both list the members. The NETWORK column of `hive list` and `hive status` shows the declaration when present. In JSON, `network` and `networkAliases` come from the config. `hive status --app APP` also shows the live named networks from Podman (`container.networks` in JSON, omitted when empty). `hive check` compares the bridge, DNS setting, attached containers and declared aliases with Podman's answer. It does not send application traffic. If a member was disconnected, inspect its status and restart it with `hive restart --app APP`.

**Leave.** Remove the member's `Network=` and `NetworkAlias=` lines. Remove `zone.network` in the same edit when the last member leaves. This cleanup needs a full review with `hive apply --all --dry-run` before applying. Hive stops the generated service and removes the Podman network without forcing deletion of containers. A failed removal leaves the network file installed for a retry.

## A zone answers from its own ports

The zones' firewall table has a second wall, next to the one that keeps zones off this machine and the home network. It is for a process that has left its container: it runs on the machine's own network, as the zone's user or under one of its sub-IDs, and can open a socket on a port that is not its zone's. (An app in its container cannot: on the machine it has the ports of its `PublishPort=` lines and no other, and hive refuses such a line outside the zone's block.)

- **What always holds: the table.** What a socket of a zone sends in answer to someone who came to it leaves from a port of the zone's own block, or is dropped.
  - **TCP, on every port number:** the packet that accepts a connection is dropped. So nobody gets a connection to a socket of a zone on a port that is not the zone's. The web proxy does not, on the port of another zone's app: it answers 502 for that app's hostnames, and never passes a request to the process that holds the port. No other machine does either.
  - **UDP, on every port number but 32768 to 60999:** every answer is dropped. The exception is the range of ports that Linux gives a socket which begins a flow itself. For UDP, "an answer" is the kernel's memory of who spoke first, and that memory ends after 30 seconds of silence: without the exception, a flow that a zone began was cut when the far side spoke first after a silence. So from a port of that range, a process that has left its container can answer a UDP packet that came to it.
  - **SCTP, UDP-Lite and DCCP, on every port number:** every answer is dropped, since no app is published over them.
  - The rules are the same for every zone there can be. A zone's IDs and its block of ports follow from its number, so the table holds every zone's from the start: nothing is loaded again when a zone is added, and no zone runs without the table.
- **What the table does not do: refuse a bind.** Nothing on the machine refuses a zone's process a port that is free: the socket exists and holds its port. What is sent to it arrives (a UDP packet, the first packet of a TCP connection); nothing comes back. So a process that has left its container can occupy a port of another zone while that zone's app is stopped, or in the moment of its restart, and keep the app from starting. `hive status` shows the app as `failed`, `hive status --app APP` has the reason in the last lines about its unit (`Failed to bind port 20100 (Address already in use)`), and `hive check` fails for the app and for its hostnames. The process gets no connection. And over UDP, from a port of 32768 to 60999, it answers whoever sends it a packet.

`hive check` tries the table's wall in every zone that runs: the zone's user listens for a moment on a port of the machine's loopback that is not the zone's (61000 and up, a port for each zone), and hive's service knocks there. No connection may be made, and the knock must end with no answer at all, which is what the table does; "refused" would mean that nothing listened, proves nothing and fails.

## When an app counts as started

A managed unit must finish startup only after its container becomes healthy. Apply, restart and release checks rely on this gate. Keep the two startup checks in the order generated by `hive new`.

Check whether the running app can do its job. A worker can report readiness
through a command or a local endpoint. A file on persistent storage can
outlive the process that wrote it. After deployment, exercise a real operation
and verify the worker reconnects if a dependency restarts.

```ini
[Container]
ContainerName=<app>       # the file's name, so that %N below is the container
HealthCmd=...
HealthInterval=30s
HealthTimeout=5s
# no Notify= line

[Service]
Restart=on-failure
TimeoutStartSec=60
ExecStartPost=/usr/bin/podman wait --condition=healthy %N
ExecStartPost=/usr/bin/sleep 5
```

systemd runs the wait itself. The unit is "activating (start-post)" until the container is healthy and has stayed up five more seconds, or until `TimeoutStartSec`. `hive status` shows that as `starting`, for the last five seconds with `healthy` next to it.

**Why not `Notify=healthy`,** Podman's own setting for this: it has a defect. With it, Podman tells systemd "ready" and exits at once; when systemd is busy for a few milliseconds, the process is gone before systemd reads the message, and systemd drops it. The container runs and is healthy, but its unit stays "activating" until `TimeoutStartSec`; then systemd stops the container and, with `Restart=on-failure`, starts it again. It shows when a whole zone starts (a boot, a restart of the zone's user manager), with Podman 5.4.2 and systemd 257.

**The numbers,** measured in the virtual machine (2 processors, a zone with two apps). With `Notify=healthy`, 26 of 146 starts of the zone lost one app's message. With the lines above, none of 250 did, real reboots included. The wait reports a start about 0.1 s later than the message did; the five seconds come after that. An app that never becomes healthy, one that exits at once and one that becomes healthy and then stops all end as they did before, `podman auto-update` putting the previous image back included.

**Current behavior.** Hive handles [automatic fallback](recovery.md) itself.
Managed apps require the two startup checks above and reject `Notify=`.
For an unmanaged app with `Notify=healthy`, `hive apply --all --dry-run` explains
how to replace it. A wait without `HealthCmd=`, or with `%N` and a mismatched
`ContainerName=`, is refused because it would fail at every start.

**One gap remains.** Systemd can count an exit with status 0 within the
five seconds as a good start. A managed deployment also requires Hive to
verify the active unit, running image and health after startup.

**The real fix belongs in Podman.** The lines above go around the defect and repair nothing: `Notify=healthy` loses its message as before.
