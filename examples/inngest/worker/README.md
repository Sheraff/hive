# Connect worker

A small Node.js application for the [automation zone](../zones/automation/automation-worker/automation-worker.container). The worker opens an outbound [Inngest Connect](https://www.inngest.com/docs/durable-execution/deploying-functions/connect) connection. Its own HTTP server only serves a demo page and a local API. The example publishes no worker port on the host.

## Try a job

Run these commands where the example is installed. Use a fresh ID for each experiment.

```sh
hive shell --app automation-worker -- node cli.mjs health
hive shell --app automation-worker -- node cli.mjs submit first-job 10
hive shell --app automation-worker -- node cli.mjs status first-job
```

A job normally passes through `queued`, `retrying`, `sleeping`, `applying` and `completed`. Some states are brief. The first preparation attempt deliberately requests a two-second retry. The workflow then sleeps for the requested duration, writes a receipt and finishes. A completed job looks like this.

```json
{"id":"first-job","seconds":10,"mode":"normal","status":"completed","attempts":2,"applications":1,"effects":1}
```

- `attempts` counts preparation attempts.
- `applications` counts attempts to apply the effect.
- `effects` counts durable receipts. The job ID is the primary key in the receipts table.

For a replay experiment, pass `interrupt` after the duration. This holds the first write step open for 30 seconds **after** committing the receipt. The disposable VM test interrupts the worker in that window. The worker can be healthy again for a couple of minutes while the job still shows `applying`. Wait for Inngest to retry the step. Repeating it increments `applications` and keeps `effects` at one. A graceful SIGTERM drains in-flight work, so a normal restart may complete without replay.

A job ID identifies a single request. Repeating a submission with that ID and identical input is safe. If delivery is unconfirmed, retry with the same ID. The example keeps the SQLite rows for the lifetime of the data volume. For external effects, such as a payment or notification, the receiving system must enforce the same idempotency guarantee.

## HTTP and events

From a trusted member of the same network the page is at `http://automation-worker:3000/`. All members can submit jobs and see results. The example has no independent access control. Keep it internal.

| Method | Path | Purpose |
| --- | --- | --- |
| GET | `/internal/health` | Returns 200 only while Connect reports ACTIVE |
| GET | `/jobs` | Most recent 25 jobs |
| GET | `/jobs/ID` | One job |
| POST | `/jobs` | Submit JSON with `id`, `seconds` and `mode` |

An external producer can send this event to the zone's Inngest instance while the worker is down. Its progress row appears when the worker takes the job.

```json
{"name":"hive/job.requested","id":"queued-job","data":{"id":"queued-job","seconds":5,"mode":"normal"}}
```

IDs contain 1–64 ASCII letters, digits, underscores or dashes. Seconds must be an integer from 1 through 86400. Modes are `normal` and `interrupt`.

## Development

Use Node 26 and the locked dependencies. The local tests cover registration, retry scheduling with a test step runner and replay against a reopened SQLite database. They need no network after installation.

```sh
npm ci --ignore-scripts --no-audit --no-fund
npm test
```

The container runs as UID and GID 1000, with `/data` writable and `/run/secrets/event-key` and `/run/secrets/signing-key` readable. Both secret values must match the zone's Inngest instance. Its address comes from `INNGEST_BASE_URL`. SQLite stores progress and receipts in `/data/jobs.sqlite`. Inngest handles retries and timers in its own storage.
