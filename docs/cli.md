# Hive command guide

Run `hive` as the configured owner to see common tasks. Use `hive --help`
for the full list and `hive release --help` for image operations.
`hive help release rollback` and `hive release rollback --help` open the
same page. See `hive help rollout` for a deployment walkthrough.

## Terminal output

On an interactive terminal, start with the outcome and the app or zone
it concerns. Cyan marks section headings and commands. Green marks a
confirmed success, amber calls for attention and red flags a failure or
refusal. The words carry the same meaning without color. **Next steps**
explains what each suggested command will tell you or change.

To keep one row per app in a narrow window, `status` gives live data
priority and `list` can shorten image names and show extra hostnames as
`+N`. `hive list --app notes` shows the same configuration row with the
full image reference and all declared hostnames. `history` puts extra
fields beneath each row.

Use `hive status --app notes` to inspect the running image, health checks
and recent logs. **Runtime** shows the live networks Podman reports.
**Configuration** lists the declared networks, ports, hostnames and mounts.

Only `status --watch` redraws the screen. Set `NO_COLOR` to any nonempty
value to turn off styling while keeping that layout and redraw. Use `--plain`
on any command for fixed text without styling or redraw, even in a
pseudo-terminal.

Hive checks standard output and standard error separately. Redirecting
one leaves the other interactive. Hive uses plain text for redirected
output, an unset or empty `TERM`,
`TERM=dumb`, or a nonempty `CODEX_THREAD_ID`. It also uses plain text if
any of `CODEX_CI`, `GEMINI_CLI`, `CLAUDECODE`, `CI`, `GITHUB_ACTIONS`,
`GITLAB_CI`, `BUILDKITE`, `TF_BUILD` or `CIRCLECI` is `1` or `true`.
These hints do not change JSON, shell sessions or log streams.

`new` and `share` show file paths and added lines in both previews and
successful writes. The diff omits existing lines, which can contain secrets.
Check the first line to distinguish a preview from a completed edit.

## Inspect an app or zone

Replace `notes` with an app name and `shared` with its zone. App names
are unique on the host. A zone can have the same name as an app.
Choose either `--app notes` or `--zone shared` for inspection. Omit both
on `status`, `list`, `ports` or `storage` for a host-wide view.

| Question | Command |
| --- | --- |
| Which apps and routes are declared in the zone? | `hive list --zone shared` |
| Which ports does the app declare? | `hive ports --app notes` |
| Which port can I declare next? | `hive ports --zone shared --next` |
| What is running across the host? | `hive status` |
| Is the app restarting? | `hive status --app notes --watch` |
| Does the app match the configuration and pass its health check? | `hive diagnose --app notes` |
| Does a safe HTTPS path return 200 locally? | `hive diagnose --app notes --path /ready` |
| What did the app log? | `hive logs --app notes -n 50` |
| What did Hive deploy? | `hive history --app notes` |
| What images and decisions did Hive save? | `hive release status --app notes` |
| Is the expected commit healthy now? | `hive wait --app notes --revision "$APP_SHA"` |
| Do the host, zones and routes pass their checks? | `hive check` |
| Which host checks failed, and why? | `hive check --failures` |

For several apps in the same zone, choose the view that fits the question.

| Question | Command |
| --- | --- |
| Which apps and stray containers are running? | `hive status --zone shared --watch` |
| What did the installed apps log in the last 15 minutes? | `hive logs --zone shared --since=-15m` |
| Which releases did Hive try in this zone? | `hive history --zone shared` |
| What release state is saved for each installed app? | `hive release status --zone shared` |
| Is any volume left behind in this zone? | `hive storage --zone shared --live` |
| What would a backup of this zone copy and stop? | [`hive backup plan --zone shared`](backup.md) |
| Do the apps pass their individual checks? | `hive diagnose --zone shared` |
| Are all declared apps ready in the same observation? | `hive wait --zone shared --timeout 2m` |

Zone logs mark each line with the app name. The line limit applies to
the combined journal. History can include past deployments of apps that
have since moved or been removed. Diagnosis inspects each app in turn.
Select an individual app to test a specific HTTPS path or wait for a build.

A successful status query can show a failed app. Check the app’s actual
response separately, especially when testing private routes or data recovery.

## Change configuration

Use `hive new --app notes --zone shared --image ghcr.io/team/notes:main --port 3100`
to create the app files. Choose [health and route settings](../README.md#add-an-app-on-a-configured-host)
for your image. Repeat [`--volume` and `--env`](storage.md#mount-several-volumes)
for multiple mounts and non-secret settings. For a read-only folder use
`hive share --app notes /home/ada/Library --at /books`.
Add [`--writable`](storage.md#share-a-writable-folder) only if you trust
the whole zone to edit and delete the owner's files. See `hive help folders`.
Both `new` and `share` edit the checkout. Add `--dry-run` to preview the files.

`hive validate` checks the configuration and Caddy routes. **Every apply
checks the entire plan and requires one target**, even with `--dry-run`.

| Intended change | Preview |
| --- | --- |
| One app and its required reloads | `hive apply --app notes --dry-run` |
| One new read-only view and its app | `hive apply --share notes/books --dry-run` |
| One zone, including a new zone, bridge or writable folder | `hive apply --zone shared --dry-run` |
| Whole host, including initial setup or changes to shared infrastructure | `hive apply --all --dry-run` |

Review every action. Any change outside the chosen app, share or zone
blocks the request. A zone can include several apps. Set aside unrelated
changes or review them separately. Never switch to `--all`
automatically. To proceed after a successful review, remove only
`--dry-run`. Hive computes the plan again under the change lock.

With `--app` or `--share`, keep [`--require-new-volume NAME`](storage.md#require-an-unused-name-on-first-deploy)
on both requests for each volume that must be new. For an [interrupted apply](automation.md#recovering-an-interrupted-apply),
review `hive apply --app notes --refresh --dry-run` before restarting
the app with reloaded settings.

## Operate a running app

`hive restart --app notes` restarts one installed service.
`hive restart --zone shared` asks systemd to restart all installed apps
in `shared` together, including stopped apps. It uses their loaded units
and dependency ordering. The zone's user manager, network and mounts
stay in place. Neither form applies edits. A unit with `Pull=always`
can fetch a new image.

Check `hive status --zone shared` first. Installed apps still count if
you removed their declarations. New drafts are skipped. Hive checks the
installed units and release records before interrupting the zone. A
managed unit that differs from its draft or an unfinished deployment
blocks the whole request. An automatic update hold alone is fine.

Hive checks the restarted apps together and reports each result.
If startup fails, some apps may already have restarted. Inspect
`hive status --zone shared` before retrying, including after a disconnect.
Repeated restarts can hit systemd's start limit. If one app failed,
fix its startup problem and use `--app` to retry just that app.

Use `hive shell --app notes` for a shell or `hive shell --app notes -- id -u`
for one command. Arguments after `--` go to the container.

To check a configured image tag, choose the intended update policy.
Add `--dry-run` to see which declarations qualify. A preview skips
registry access and live checks of installed files, holds and rejections.

| Command | Effect |
| --- | --- |
| `hive release update --app notes` | Owner trial for one managed app, including a manual or held app |
| `hive release update --zone shared` | Check automatic apps in one zone |
| `hive release update --all` | Run the same automatic checks and eligible image cleanup as the timer |

Use `hive release hold --app notes` to pause automatic updates and
`hive release resume --app notes` to allow future checks. A successful
rollback restores the previous image and holds automatic updates.
**Image changes leave data writes in place.** Check [data compatibility
and the saved digest](recovery.md#rollback-resume-and-retry) first.

If the deployment lost its reply, inspect the saved release and live app.
Wait for any active attempt to finish. For an interrupted attempt, see
[when to restore, replace or retry](recovery.md#if-a-promotion-is-interrupted).

## Remove a zone

Removing a zone folder leaves its account, apps and volumes in place.
Review `hive storage --live`, revoke shares and verify backups first.
`hive prune` prompts for each removed zone. Supplying `--zone ZONE`
**deletes without prompting**. Repeat the flag for each zone in a batch.
Read `hive prune --help` before deleting anything.

## Upgrading scripts

Check both hashes in `hive version --service --json` against the intended
build. Update the CLI, service, timer and calling scripts together.
Positional app and zone names, implicit full applies and the former
top-level release commands are no longer accepted.

Switch the [backup job](backup.md#feed-your-backup-system) and app
config together. Hive refuses legacy `backup.sh`, `verify.sh` and
`script` policies when loading the config. Prepare now needs
`--allow-stop` for any planned interruption. Only schema 2 generations
can be verified and restored with this version.

For scripts that generate `proxy.caddy`, include the
[internal path guard](reference.md#internal-paths-on-public-sites) first in
each public site. Migrate existing sites and the Caddyfile before updating
Hive. Private sites keep their whole-site guard.

Check scripts that generate app files with `hive new --volume`. A path
such as `/state` now defaults to `APP-state`. To keep the old name for
`indexer`, use `--volume /state --volume-name indexer-data`. Hive leaves
existing files and volumes in place. [Check the volume names](storage.md#mount-several-volumes)
in your preview and in any `--require-new-volume` flags.

Use the [automation reference](automation.md) for result fields. Check
the exit code before reading a response. Hive uses 0 for success, 1 for
a refusal, failure, timeout or unknown result, and 2 for invalid usage.
A command run through `hive shell` returns the child’s exit code.
The [receiver integration](reference.md#a-right-on-hive-for-an-app)
continues to use its existing socket routes and automatic update policy.
