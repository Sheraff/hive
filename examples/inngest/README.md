# Background jobs in a Hive zone

Everything needed for a job lives in one zone. This example runs in a disposable guest.

| App | How it connects | Persistent state |
|---|---|---|
| [automation-worker](worker/README.md) | Submits to `http://inngest:8288` and opens an outbound [Connect](https://www.inngest.com/docs/durable-execution/deploying-functions/connect) connection. Its demo page and API listen on port 3000 inside the zone. | Job progress and receipts in `/data/jobs.sqlite` |
| [automation-inngest](zones/automation/automation-inngest/automation-inngest.container) | On `zone.network` with the alias `inngest`. Only HTTP maps to the host, at `127.0.0.1:20400`. Caddy serves the whole HTTP service under a private hostname. | SQLite metadata in `/data/main.db` |
| [automation-redis](zones/automation/automation-redis/automation-redis.container) | No network. Inngest accesses `/socket/redis.sock` through a shared volume. | Run state and queues in Redis with an append-only file in `/data` |

Each app owns a separate data volume. All three run as UID 1000 inside their containers with read-only roots and all capabilities dropped. The Redis socket volume mounts read-only in Inngest. Inngest and Redis use pinned image digests for [Inngest v1.53.0](https://github.com/inngest/inngest/releases/tag/v1.53.0) and Redis 8.12.2 Alpine. The worker uses Node 26 Alpine pinned by digest and the Inngest SDK 4.27.0 locked in npm. The worker image follows a registry tag so Hive can deploy and roll it back.

## See the three services together

Use `hive list --zone automation` to see the declarations. Check `hive status`
for the running state, health and installed Quadlets of all three apps.
For a closer look, use `hive status --app automation-redis` or the name of
another app. Test a real job to verify the whole path.

On a configured host, review the full `hive apply --zone automation --dry-run`
plan when setting up the zone, bridge and secrets or editing several apps at
once. For a later change to the worker alone, replace `--zone automation` with
`--app automation-worker` on both preview and apply. To review registry updates across this zone, use
`hive release update --zone automation --dry-run`. Only the worker opts into automatic updates. Inngest and Redis use fixed images. Use `hive release update --app automation-worker` for an explicit owner trial. Review [recovery after a failed startup](../../docs/recovery.md#if-a-promotion-is-interrupted) before updating.

## Run the integration test

Use Linux with KVM access, QEMU (`qemu-system-x86` and `qemu-utils` on Debian), Go and a Hive checkout. From the Hive checkout run

```sh
examples/inngest/test-vm.sh
```

By default the script builds this checkout. Set `HIVE_SRC` to an absolute path for another checkout. The first run builds Hive's cached Debian 13 base image. Allow several minutes and outbound access for image and npm downloads. The harness uses QEMU user networking, which can reach the development machine's loopback through the guest gateway. Run only trusted builds.

The script creates a fresh VM, test registry, local CA, keys and a second zone. It uses a test hostname under `home.example.com` and simulated peers. It discards the guest on exit. The scripts under `vm/` run as root **inside that guest only**. Never run them on the host. For fast local tests and the CLI, see the [worker instructions](worker/README.md).

The test covers the following cases.

1. Apply the zone and check private HTTPS from a simulated tailnet peer. Check the same hostname from LAN and outside peers, a routed LAN connection to the tailnet address, direct ports and access from another zone.
2. Deploy a new revision during a job, then publish a failing image and verify that Hive restores the working revision.
3. Kill the worker after a receipt commits and before Inngest sees the step finish. Wait for redelivery. Two attempts must leave one receipt.
4. Stop Redis while the worker is connected. Restore Redis and wait for the job to complete without intervening in Inngest or the worker.
5. Stop the worker during a sleep and submit another job while it is away. Restart Redis and Inngest, bring back the worker and check both jobs. Repeat with a full VM reboot. Check the boot ID, receipts, network boundaries, `hive check` and an empty dry run.

## Adapt the example

1. Pick a zone whose members trust each other. Every member on the bridge can reach Inngest directly, including its administrative endpoints. The [private Caddy route](zones/automation/automation-inngest/proxy.caddy) also serves those APIs to tailnet clients. Treat it as administrative access. The worker needs no public callback.
2. Build the [worker image](worker/Containerfile) with `worker/` as its build context and publish it to your registry. Replace `registry.example.com/automation-worker:main` in the [worker unit](zones/automation/automation-worker/automation-worker.container). For an existing app, use its own image, health check, event names and storage.
3. Copy the [zone template](zones/automation) into the Hive configuration. Give each additional instance unique app and volume names, a free loopback port and its own private hostname. Match the names in service dependencies, secret references and proxy settings. The alias `inngest` can stay the same in different zones.
4. Have the owner provision two independent random values per zone, each 32 bytes encoded as hex. Place the same pair in the root-only Hive secret directories for the Inngest and worker apps, as `event-key` and `signing-key`. Keep them out of source control and build contexts. Redis needs neither key.
5. Verify the private suffix, wildcard certificate, Caddy snippet and host firewall first. Review `hive apply --zone automation --dry-run` before applying with the same target. Run `hive check`, submit a job, and verify access from real peers. Confirm a LAN client cannot reach the private site even with a route to the tailnet address through the server.

### What survives a failure

The queue and timers depend on Redis. With [AOF set to every second](https://redis.io/docs/latest/operate/oss_and_stack/management/persistence/), a sudden power loss can still cost roughly the last second of writes. These tests cover process restarts and an orderly reboot. Keep backups of application data as well as Inngest and Redis state.

An acknowledged side effect and a finished Inngest step are separate events. Use a stable job ID and enforce uniqueness where the effect happens. The example does that with a SQLite primary key. For an external service, reuse the same idempotency key on retry.
