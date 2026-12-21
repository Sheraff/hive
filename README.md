<p>
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/hive-logo-dark.svg" />
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/hive-logo-light.svg" />
    <img alt="Hive" src="docs/assets/hive-logo.svg" width="80" />
  </picture>
</p>

# Hive

Hive runs web apps and background services on one Debian server. Keep each app’s Podman Quadlet and Caddy route in a Git checkout. Preview the changes, apply them as the owner, and check the result.

A **zone** is a Linux user with a rootless Podman store, a [memory budget](docs/reference.md#zone-memory) and a block of ports. Put apps together when they can share trust, resources and an update window. Use a separate zone for an app with special rights. Containers can opt into a [named network](docs/reference.md#zone-networks) within their zone.

## Get started

On a configured host, run Hive as the owner. Start with `hive` for common
tasks or `hive --help` for the [command list](docs/cli.md).

```sh
hive list                        # Apps and routes in the configuration
hive status                      # Running apps, health and resource use
hive check                       # Host, zone and route checks
```

For a new host, see [first installation](docs/reference.md#first-installation).
Before upgrading an existing host, add the [internal path guard](docs/reference.md#internal-paths-on-public-sites)
to the shared Caddyfile and existing public app sites.
To try Hive locally, [build it and check a sample configuration](docs/development.md#draft-a-config-offline)
or run the [delivery example](examples/delivery/README.md) in a disposable Debian guest.

## Add an app on a configured host

1. [Build on the host](#build-on-the-host) or publish an image. The [example caller](examples/delivery/image.yml) runs a startup test through the [reusable workflow](examples/delivery/README.md) before publishing. The default scaffold expects UID and GID 1000, a read-only root, `wget`, and an HTTP health endpoint at `/internal/health`. Change the path with `--health`.
2. Choose a zone and an ingress policy. Omit `--host` for no published port. On public sites, Caddy restricts `/internal` and `/internal/*` to the addresses you allow in `(hive_internal)`. For a tailnet-only site, [configure private routing](docs/reference.md#private-hostnames) and pass `--private`.
3. As the configured owner, choose an existing zone and substitute your image, port and hostname.

```sh
hive new --app notes --zone shared --image ghcr.io/team/notes:main \
  --port 3100 --host notes.example.com
hive validate
hive apply --app notes --dry-run
```

Review the generated app and **all pending changes**. The [app guard](docs/automation.md#restrict-a-change-to-an-app) refuses actions outside this app and its associated reloads. When ready, run `hive apply --app notes`, check `hive diagnose --app notes`, request the site as a client and commit your config. The owner’s config is privileged input. Give write access only to people you trust to administer the machine.

Every apply, including a preview, requires one target. Use `--share reader/books`
for a [new read-only view](docs/storage.md#share-an-existing-owner-folder)
or `--zone shared` for a new zone, bridge or [writable folder](docs/storage.md#share-a-writable-folder).
Review all changes to that zone. Reserve `--all` for a reviewed host-wide change.

For a worker without an HTTP listener, use a command that checks whether
the worker can do its job. A marker file on a volume can survive a failed start.
This preview adds a named volume and publishes no port.

```sh
hive new --app indexer --zone shared --image ghcr.io/team/indexer:main \
  --health-command 'node cli.mjs health' --volume /state --dry-run
```

### Build on the host

Skip the registry by running Podman as the configured owner on the Hive
host. This example uses an existing zone, a public hostname and an image
with one TCP `EXPOSE` port, a shell and `wget`. Add `--dry-run` to
`hive new` to preview the files before writing. Check that the generated
port is the HTTP port.

```sh
podman build -t localhost/notes:dev .
hive new --app notes --zone shared --local-image localhost/notes:dev \
  --host notes.example.com --health /ready
hive validate
hive apply --app notes --dry-run
```

After reviewing the files and preview, run `hive apply --app notes` and
`hive diagnose --app notes --path /ready`. For later builds, repeat the
Podman build and run `hive release update --app notes`. Local updates are
always manual. See [local builds](docs/recovery.md#local-builds) for
workers, port overrides, verification and rollback.

## Operate

| Question | Command |
|---|---|
| What did I declare? | `hive list`, `hive ports --zone shared` |
| How do two services work together? | [Deploy a feed and an indexer](examples/catalog/README.md) |
| What is running? | `hive status`, `hive status --app notes --watch` |
| Which apps advertise Prometheus metrics? | [`hive status --json`](docs/automation.md#find-prometheus-metrics) |
| Why did it fail? | `hive diagnose --app notes`, `hive logs --app notes -n 50` |
| Is the expected build running? | [`hive wait --app notes --revision "$APP_SHA"`](docs/automation.md#confirm-a-release) |
| What did the last updates do? | `hive history --app notes` |
| Does a safe local HTTPS request return 200? | `hive diagnose --app notes --path /ready` |
| Which apps use this data? | [`hive storage --app notes`, `hive storage --app notes --live`](docs/storage.md) |
| How can an app read a folder? | [`hive share --app reader /home/ada/Library --at /books --config ./draft --dry-run`](docs/storage.md#share-an-existing-owner-folder) |
| How can an app edit my files? | [`hive share --app mirror "/home/ada/Field Notes" --at /vault --writable --dry-run`](docs/storage.md#share-a-writable-folder) |
| How do I deploy just this app? | `hive release update --app notes --dry-run` then `hive release update --app notes` |
| Which apps opt into timer checks? | `hive release update --all --dry-run` shows declarations. Check `hive status` for holds. |
| How can I recover an app? | [`hive release status --app notes`](docs/recovery.md) |
| How do I restart only this app? | `hive restart --app notes` |
| How do I restart all installed apps in one zone? | `hive restart --zone shared` |
| How do I run a command inside it? | `hive shell --app notes -- id` |
| What would a backup copy and stop? | [`hive backup plan --all`](docs/backup.md) |

**Choose an [update policy](docs/recovery.md).** New registry tags default to
`automatic`. The timer checks them every half hour. A deployment signal
can check one immediately. On a confirmed startup failure, Hive tries
to restore the verified image. Later checks skip the rejected build.
Use `--updates manual` when migrations need operator control.

An owner can run `hive release update --app notes` under either policy,
even when automatic checks are on hold.
If it fails at startup or a deployment is interrupted, review
`hive release status --app notes` before deciding which build to start. An image rollback
cannot undo writes. [Back up the data](docs/backup.md) separately.

**Back up app data.** A named volume needs no settings.
`hive backup prepare --all --allow-stop --output DIR` copies the data
and images into one verified generation. Hive stops one zone at a time
while copying its cold data. Classify shared folders, bind mounts and
exceptions to the default. Your backup system copies the generation,
the host paths it names and the secrets off the host.
For independent readback, [verify a folder or a tar stream](docs/backup.md#verify).
[`hive backup restore`](docs/backup.md#restore) rebuilds a new, isolated
machine from one generation. Check what Hive would mount and start with
`hive recovery release --dry-run` before releasing the apps.

**Upgrading an existing host?** [Update calling scripts](docs/cli.md#upgrading-scripts)
and [enroll each tagged app](docs/recovery.md#enable-it).
An old `AutoUpdate=registry` declaration alone no longer enables Hive's
automatic checks.

See `hive apply --help` for change guards, `hive release --help` for image
operations and `hive help rollout` for a deployment walkthrough.

## Further reading

- [Operator reference](docs/reference.md) and [command output for automation](docs/automation.md)
- [Back up and restore app data](docs/backup.md)
- [Build, tests and source map](docs/development.md)
- [Inngest with Redis](examples/inngest/README.md), [dashboard monitoring](examples/dashboard/README.md), [delegated actions](examples/control/README.md) and [sign-in feasibility](examples/auth/README.md)
- [Hive skill](skills/hive/SKILL.md) and [agent exercises](test/skill/README.md)
- [Open design questions](docs/roadmap.md)
