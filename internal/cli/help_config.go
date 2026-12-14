package cli

import (
	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/settings"
	"github.com/Sheraff/hive/internal/wire"
)

const guideRights = `Let a receiver request an automatic update

A receiver can tell Hive that a build is available. To request
one automatic check with the same rules as the timer, run

  hive release update --signal --app APP

The receiver's zone needs the update permission. Every app in that
zone shares it. A request can name any app on the host.

Hive leaves the app alone if you paused updates or chose to
update it by hand. It skips images that failed to start or
that you rolled back.

The receiver gets a result for the app it named. The permission
does not grant access to status or let it override these rules.

See the options available to the owner.
  hive release update --help

Grant access
  Put the receiver in its own zone. Hive identifies a zone by user ID.
  Every app there must declare the same rights in its hive.conf.

    [rights]
    may = update

  Give the receiver access to the socket directory in its .container file.

    [Container]
    ` + config.SocketLine + `

  Mount the directory, never just the socket file. The default path inside
  the container is ` + wire.Socket + `. The socket mount requires a grant.
  A read-only filesystem mount still allows requests on the socket.

  Hive reports grants on every preview and apply. Adding or removing
  socket access changes the zone user manager and restarts the zone's
  apps. Review the whole host plan before applying.
    hive apply --all --dry-run

Request a check
  Send an HTTP POST with an empty body over the socket.
    ` + wire.Signal + `?app=APP          Stream the result for this app
    ` + wire.SignalResult + `?app=APP   Stream JSON with app, ok and outcome

  The receiver can also request JSON by adding --json to the command
  above. Requests are live. Each zone has a limit of 16 connections and
  10 seconds for a request to arrive. Check the running image separately
  as the owner.

Revoke access
  Remove the may line and the socket Volume= line throughout the zone.
  A blank may line is invalid. Validate, preview the full change and
  apply it. A refusal leaves the previous grant in place. If other edits
  prevent validation, make this change on the last applied revision.
`

const guideQuadlet = `Configure an app's .container file

Ports
  Publish ports with PublishPort=. Write the address and both ports.
  Using PodmanArgs= for publication, omitting the address or choosing a
  different address is refused.

    PublishPort=127.0.0.1:20001:8080
      Only this host can connect. Use this form for a Caddy route.

    PublishPort=0.0.0.0:20002:8080
      The network can reach the app directly, bypassing the proxy.
      Podman listens on all addresses including IPv6.

  Each zone gets 100 host ports. Ports 20000-20099 belong to UID 2000,
  20100-20199 to UID 2001 and so on. Published ports determine the zone's
  block. An existing zone keeps its block. A new zone with no published
  ports gets a free block. A port can only be published once.

  hive ports --zone ZONE --next   Find the next free port in the block
  hive list --zone ZONE           Check which ports are open to the network

Network
  Omit Network= for a standalone container or use Network=none to disable
  networking. To connect trusted apps in one zone by name, create a file
  named zone.network in its folder. Give it a [Network] section. The only
  optional setting is Driver=bridge. Each member needs

    [Container]
    ContainerName=APP
    Network=zone.network

  Add NetworkAlias=NAME once per alias. Names must be distinct lowercase
  DNS labels in the zone. Peers can reach every port listening on the
  network interface, including unpublished ports. Caddy is bypassed.
  Published ports can hide the caller's address. Remove zone.network with
  the last member. Other networks, network options in PodmanArgs= and
  joining a pod through Pod= or --pod are refused.

Startup
  For a health check, provide ContainerName=APP and HealthCmd=COMMAND
  under [Container]. Probe a running process, such as a worker's ready
  command or a service's readiness URL. A marker on a persistent volume
  can still exist when the worker is disconnected. Test what happens
  when its dependency restarts. Wait for health and five more seconds.

    [Service]
    ExecStartPost=/usr/bin/podman wait --condition=healthy %N
    ExecStartPost=/usr/bin/sleep 5

  Managed apps require both waits. Omit Notify=, Pull= and AutoUpdate=.
  For other apps, Notify=healthy can lose its notification to systemd.
  Hive warns when it sees that setting.

  With hive new, --after APP adds Wants and After for another app with
  this startup check in the same zone. Even if that app fails to start,
  its dependent can still start. Have it retry failed connections.
  See hive help files for volumes, shared folders and secrets.
`

const guideRoutes = `Configure Caddy routes

Hive installs the main file at /etc/caddy/Caddyfile and copies each
zones/ZONE/APP/proxy.caddy to /etc/caddy/sites/APP.caddy. Hive owns the
sites directory and removes files no longer declared. Install Caddy,
plugins and certificates separately.

  Each hostname belongs to one app or the Caddyfile. Each site's file
  must work with just the Caddyfile. Hive validates the set with Caddy
  before installation. After the site import, include a block that refuses
  requests for unknown names.

    http://, https:// {
        log
        respond 403
    }

  Hive starts a new app before adding its site. It removes the site before
  stopping a removed app. Hive installs files even when Caddy is stopped.
  It never starts or enables Caddy.

Internal paths on public sites
  Before upgrading, add order abort first to the global options in your
  Caddyfile. Define this snippet before import sites/*.caddy. Replace LAN
  with your trusted subnet, such as 192.168.1.0/24, or omit it.

    (hive_internal) {
        @outside_internal {
            path /internal /internal/*
            not remote_ip 127.0.0.0/8 ::1 LAN 100.64.0.0/10 fd7a:115c:a1e0::/48
        }
        abort @outside_internal
    }

  Start every public app site with import hive_internal. Include all
  hostnames and ports, even on existing apps. If these sites already
  import a shared snippet first, put the guard at the start of that
  snippet once. Avoid duplicate imports. For new public sites, hive new
  writes the import directly. Private sites keep import private alone.

    notes.example.org {
        import hive_internal
        reverse_proxy 127.0.0.1:20000
    }

  Hive checks the first rule as Caddy interprets it. Allow only loopback,
  Tailscale and specific LAN subnets inside RFC 1918 or fd00::/8. Avoid
  private_ranges. Caddy checks its immediate peer. Forwarded headers have
  no effect. An allowed proxy can pass outside traffic through. Direct app
  ports bypass Caddy. In-container health checks still use loopback.

  Run ./hive validate with the new binary before installing it. Review the
  shared change with hive apply --all --dry-run. Once applied, test from
  allowed and denied clients.

Public certificates
  A new public name must resolve to an address used by the sites this host
  already serves. Caddy can request a certificate immediately, and repeated
  failures can hit issuance limits. Plain HTTP sites, tls internal sites
  and private names skip this check. Use --no-dns-check on a real apply
  only after confirming the routing separately.

Private sites
  In ` + settings.Path + `, list one or more lowercase suffixes
  on one line. Each must be distinct and outside the others.

    private = home.example.org lab.example.net

  Hive treats each suffix and all names below it as private. Choose
  one label under a suffix for wildcard TLS. On this host, hive new adds
  the guard automatically. Use --private to catch an incorrect suffix.
  Point private DNS at this host's Tailscale address.

  Add order abort first in Caddy's global options. Define the following
  snippet in the Caddyfile, replacing ADDRESSES with this host's Tailscale
  addresses from tailscale ip.

    (private) {
        @private_elsewhere not vars {http.request.local.host} ADDRESSES
        abort @private_elsewhere
    }

  Begin each private site block with import private. Hive checks Caddy's
  interpretation, including the first rule and address ranges. Only
  100.64.0.0/10 and fd7a:115c:a1e0::/48 qualify. For each suffix in use
  include an HTTPS wildcard site in the Caddyfile, e.g. *.lab.example.net.
  Configure its TLS certificate and use abort to refuse unknown names.
  An app can share one guarded block across suffixes.

    notes.home.example.org, notes.lab.example.net {
        import private
        reverse_proxy 127.0.0.1:20000
    }

  The guard checks the destination address. On the host firewall, restrict
  ingress to Tailscale addresses to traffic arriving via Tailscale or
  loopback for both IPv4 and IPv6. Hive does not install this rule.
  Test access from the tailnet and denial from the LAN separately.

  hive list                       Confirm the private marker
  hive validate                   Check local configuration and routes
  hive check                      Check live proxy responses and isolation

After a failed or interrupted reload
  Hive tries to restore prior files on a failed Caddy reload. Even if the
  files match, old routes may still be active. A pending reload affects the
  whole host and falls outside an app-only change. Review every action.

  hive apply --all --dry-run   Inspect the full host plan
  hive apply --all             Apply only after approving the entire change

  Verify the live routes again after the reload.
`
