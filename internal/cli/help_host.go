package cli

import (
	"github.com/Sheraff/hive/internal/execute"
	"github.com/Sheraff/hive/internal/settings"
	"github.com/Sheraff/hive/internal/wire"
)

var guides = map[string]string{
	"rollout":      guideRollout,
	"updates":      guideUpdates,
	"releases":     guideReleases,
	"checks":       guideChecks,
	"files":        guideFiles,
	"folders":      guideFolders,
	"routes":       guideRoutes,
	"zones":        guideZones,
	"quadlet":      guideQuadlet,
	"rights":       guideRights,
	"installation": guideInstallation,
}

const guideChecks = `What a host check verifies

Run hive check to test the whole host. A failed or unavailable check
exits with 1. Use hive check --json to read each check's part, description,
result and problem. The checks send network requests and briefly open
test listeners. They do not install changes.

Host configuration
  The configured folder must load. Installed accounts, settings, rights,
  registry logins, unit files, secrets and proxy files must agree with the
  plan. The firewall table must cover each zone's user ID and subordinate
  IDs. Both hive-zones-firewall.service and the half-hour update timer
  hive-update.timer must be active and enabled.

Apps and resources
  Each app must be running and pass its health check if it has one.
  Hive gives starting apps up to 90 seconds to finish. With zone.network,
  Podman must report a bridge with DNS, the expected members and aliases.
  The kernel's memory.max must match the configured zone limit and
  memory.swap.max must be zero.

  Shared folder views must be mounted, point to the current source, map
  the owner's files to the app user and be read-only where required.
  Check application data and backups separately.

Proxy and TLS
  caddy.service must be running and enabled. Hive checks that Caddy
  accepts the files, each hostname has a single owner and unknown names
  are refused. It requests each site through the local proxy and verifies
  HTTPS certificates for the hostname, validity and trust. HTTP answers
  other than 502, 503 and 504 count as a response, including 404.

  A private site must answer on each listed Tailscale address present
  here. At least one must be present. On 127.0.0.1, the TLS handshake
  must succeed and the connection must end without an HTTP answer.

  To check an exact HTTPS response code on a safe path, use
    hive diagnose --app APP --path /ready --expect 200

  Test access from outside the host and verify the response body separately.

Ports and isolation
  A loopback port must answer only on 127.0.0.1. A port opened to the
  network must listen on all addresses and accept connections on loopback
  and each IPv4 address. A zone must expose no other listeners to the LAN.

  Hive tests access as the zone user and a subordinate ID used inside
  containers. It checks that selected home network and local services
  are unreachable, including the zone's own published ports, and that
  name resolution and internet access work. The Hive socket directory
  must be available only in zones that request it. These tests run with
  Hive's own executable so app images need no diagnostic tools.

  To check the firewall in the other direction, the zone briefly listens
  on a loopback port outside its block, starting at 61000. The host tries
  to connect and the firewall must drop the reply.
`

const guideInstallation = `Install or upgrade Hive

The configured owner and root can operate Hive. Prepare an existing
configuration folder and choose a local account outside the zone accounts.
Run the executable you intend to install as root.

  sudo ./hive setup --owner USER --config DIR

Setup installs the program at ` + execute.Program + ` and writes settings
to ` + settings.Path + `. It installs four systemd units.

  hive.socket           Listen on ` + wire.Socket + ` from boot
  hive.service          Run the service as root on the first request
  hive-update.timer     Start a check every half hour
  hive-update.service   Run hive release update --all

Setup enables the socket and timer and checks that the service answers.
It does not install Caddy or apply changes to zones, apps or the firewall.
Review the configuration separately with hive help rollout.

Settings
  Hive reads the settings again on each command. The first four entries
  are required. Set private suffixes by hand as root on one line.

    config = DIR
    owner = USER
    dns = ADDRESSES
    memory = 4G
    private = home.example.org lab.example.net

  Setup preserves existing values and private suffixes. It rewrites
  comments. Use --change with setup to replace an existing value. A DNS
  or memory change needs a separate apply. See hive help zones to review
  its effects and hive help routes before enabling private sites.

Upgrade
  Review your scripts, timer, update policies and active work before
  switching versions. For existing public sites, add the hive_internal
  snippet and imports from hive help routes before upgrading. Check your
  files with ./hive validate. Review any zones/ZONE/zone.conf files.
  Older versions ignored them. Run setup without new settings.

  sudo ./hive setup                     Install Hive and restart the service
  hive version --service --json         Check both hashes against your build
  hive release update --all --dry-run   Review apps selected by the timer

  A service restart ends shells and log streams. An active update can
  delay shutdown. Matching hashes alone can still identify two old
  binaries. Check both against the intended build. AutoUpdate= alone
  leaves an app outside Hive's checks. See hive help updates to enroll it.

Before downgrading
  Every managed unit needs a compatible Hive executable on each start,
  even while paused. With the current version, pin each managed app to
  the exact verified image, apply the pin, verify the app and retire its
  release record. See hive help releases. Check that the older program
  accepts the resulting files before replacing the installed version.
`

const guideZones = `Zone resources and lifetime

Apps in one zone share a Linux user, rootless Podman, trust, permissions
and a memory budget. Use separate zones for apps that should not share
these. Check hive help quadlet for network and port rules.

DNS
  The firewall allows a zone to reach the internet and blocks access to
  the home network and host services. The DNS exception allows port 53
  on servers named in ` + settings.Path + `. Use space-separated
  IPv4 or IPv6 addresses without ports. On first setup, Hive takes the
  non-loopback nameservers from /etc/resolv.conf by default.

  Choose resolvers that match the host's configuration. The zone user
  needs name resolution to pull images. Containers use public resolvers.
  Use --dns "" to allow no DNS server through this exception.

  sudo hive setup --dns "ADDRESSES" --change

  Applying the change reloads the firewall without restarting apps.

Memory
  All processes in a zone share one limit with no swap. The machine
  default is 4G per zone. The owner can raise or lower the limit for
  one zone. For example, put this line in zones/photos/zone.conf.

    memory = 8G

  Use a positive whole number followed by M, G or T. Remove the line
  to inherit the machine default again. A change to the limit restarts
  the zone and its apps. Preview it before applying.

    hive apply --zone photos --dry-run
    hive apply --zone photos

  Change the default for zones without an override and preview it.

    sudo hive setup --memory AMOUNT --change
    hive apply --all --dry-run

  Review all changes before applying. Hive sets MemoryMax= and
  MemorySwapMax=0 on each zone's user manager. The kernel can kill
  processes at the limit. An app can set a lower MemoryMax= under
  [Service] in its .container file. Use hive check to verify the limits.

Shell access
  By default the owner and root can use hive shell. To require root
  for all apps in a zone, add this line to zones/ZONE/zone.conf.

    shell = root-only

  Preview and apply with hive apply --zone ZONE. This covers interactive
  shells and single commands. Changing it alone leaves apps running.
  To restore owner access, remove the line and have root apply the change.

Remove a zone
  Revoke shares while the zone is still declared. Check live storage,
  verify backups and confirm the zone account. Removing its folder from
  the checkout leaves the zone running. Only hive prune deletes it.

  Hive checks the account name, UID, primary GID, home and shell before
  deletion. Conflicts block the batch. A matching account can be deleted
  even if setup stopped before creating its home or units. Keep accounts
  unchanged during pruning. Hive waits for the login service to release
  the user ID before it can be reused. See hive prune --help.
`
