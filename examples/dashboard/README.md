# Read-only service dashboard

A container can display the health of Hive apps and host services without access to the Hive socket. The [control experiment](../control/README.md) separately tests what a container can change. This monitoring example uses a timer, two small JSON files and Hive's existing shared folders. It runs in a disposable VM.

## Try it

From the Hive checkout, with Python 3 and the same [VM prerequisites](../inngest/README.md#run-the-integration-test) as the Inngest example, run

```sh
(cd examples/dashboard && python3 -B -m unittest -v)
examples/dashboard/test-vm.sh
```

The integration test builds Hive from this checkout, starts a fresh Debian 13 VM, creates a local registry and CA, and builds the Python 3.13 viewer there. It installs the collector, viewer and a second zone and runs the checks. The VM reboots during the test and is discarded on exit. Scripts in `vm/` run as root **inside the guest only**. The shared [VM harness](../vm/harness.sh) uses simulated peers and a test hostname under `home.example.com`.

## Who can do what

1. A trusted [host timer](host/hive-status.timer) runs [the collector](host/collect.py) 15 seconds after each collection ends. It starts without an interactive login. Two fixed commands run with ten-second timeouts. Neither one takes arguments from a browser or a container.
   - `hive status --json` provides the app name, zone, state, health, restart count and memory. The collector omits config paths, image names, private hostnames, raw errors and detail fields. A stopped app is a valid observation.
   - `systemctl show` provides just the unit name, active state and substate for Caddy, SSH and the Hive update timer. These are sample units. Change the fixed list in [snapshot.py](snapshot.py) for another machine.
2. The [oneshot service](host/hive-status.service) runs as the configured Hive owner. **That account can issue every Hive command.** The collection code and unit files are trusted host code. Keep them root-owned, outside the shared directory. The service has a private network namespace, access to Unix sockets, a protected home and a single writable output directory under `/srv`.
3. The owner has a dedicated `0700` directory at `/srv/hive-status`. Each source gets its own file. Only projected data reaches a temporary file, mode `0600`, renamed atomically into place. Nothing else belongs in this directory. The [folder declaration](zones/monitoring/dashboard/hive.conf) and [container](zones/monitoring/dashboard/dashboard.container) give the viewer a read-only view of the directory, so replacing a file is visible without restarting the viewer. Keep the dashboard in a separate zone. Apps in a zone share a trust boundary.
4. The [viewer](viewer/server.py) serves three static assets and `GET /api/snapshot`. It validates the fields again and computes the age on every read. A request never starts a probe. No metrics, logs, query language, credentials or control API are exposed. The health check runs inside the container and stays healthy through missing data. Only the loopback port goes to [Caddy's private site](zones/monitoring/dashboard/proxy.caddy). Anyone allowed to reach that private site can read the service names and status.

The API and page distinguish the health of a service from the freshness of the observation. Each source can change independently.

| Observation | Display |
|---|---|
| Successful and under 40 seconds old | Fresh, with the current service states |
| Latest attempt failed, or at least 40 seconds since success | Stale, with last known values and age |
| At least 90 seconds since success | Expired, with rows hidden |
| Missing, malformed, too large or future-dated | Unavailable |

The page polls every five seconds. On a connection failure it marks prior observations stale immediately and keeps aging them locally. Restarting a viewer never refreshes the timestamps.

## Why keep the Hive socket out of the viewer?

Hive currently grants only `update`. A dry run with `may = status` in the VM was refused. The existing owner endpoint also accepts single-app queries with recent journal lines, mount paths and secret filenames, and watch requests measuring every zone as often as twice a second. A read-only socket **mount** would still allow requests to the service. A new right for monitoring would need a narrower endpoint, a bounded response, caching and revocation tests. It would also leave the host services to collect.

In a VM with two zones and two apps, five sequential owner requests to `/v1/status` over the Unix socket took 554–583 ms each. Five local HTTP reads of the snapshot took 5–7 ms each. Both include starting curl and exclude Caddy. Hive measures current usage on demand. The snapshot trades up to a collection interval plus poll time for cheaper reads and a fixed collection schedule, even with multiple viewers. These figures describe a small test machine.

## What to add later

- **History.** Keep VictoriaMetrics, its credentials and scrape endpoints outside the viewer. A host probe could export numeric samples and last-success timestamps for a textfile collector. Omit expired values to leave gaps. Start with fixed time windows exported as files. If arbitrary zoom becomes necessary, consider a separate query service with fixed series IDs and bounded time ranges.
- **Other machines.** Prefer a collector near the service that already has the needed access. Give the dashboard only its output. Revisit network grants for a specific remaining device and protocol.
- **Actions.** The [control experiment](../control/README.md) exercises a target-specific Hive right, a Unix socket with a narrowly privileged host service, and a network grant. The monitoring viewer here retains no control rights. Never turn its snapshot files into a command queue.

This is an access prototype using the Python standard library and static HTML. A full dashboard, historical storage, sign-in, device probes and actions are separate work. The sample hostname, registry and service owner need adapting before a real deployment.
