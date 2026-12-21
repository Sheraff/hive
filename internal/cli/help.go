package cli

// The first screen fits between two shell prompts on a 24-line terminal.
// --help is the command index. Longer procedures live under hive help TOPIC.
const helpStart = `Run Hive as the configured owner. Apps in a zone share a Linux account.

Inspect
  hive status                              See each APP and its current state
  hive status --app APP                    Inspect health, mounts and logs
  hive logs --app APP -n 50                Read recent messages
  hive diagnose --app APP --path /         Test GET / through the local proxy
  hive release status --app APP            See saved images and update rules
  hive shell --app APP -- id               Run a command inside the container

Prepare a change
  hive new --help                          Learn how to add an app
  hive share --help                        Share a folder, optionally writable
  hive validate                            Check the configuration
  hive apply --app APP --dry-run           Review and flag unrelated actions
  hive release update --app APP --dry-run  Check the app's update policy
  hive release rollback --help             Learn how to go back one version

  hive --help                              Browse all commands
  hive COMMAND --help                      See options for one command
  hive help updates                        Understand automatic updates
  hive help rollout                        Plan and verify a change
`

const helpMain = `hive COMMAND [options]

Inspect
  status       See what is running now
  diagnose     Inspect an app or zone, or test one HTTPS route
  logs         Read recent messages
  history      Review past deployments
  wait         Wait for one build or a whole zone to be ready
  list         See apps and routes in your configuration
  ports        See assigned ports or find a free one
  storage      Inspect folders and volumes
  check        Test the entire host

Configure
  new          Add an app to your files
  share        Share an owner's folder read-only or with --writable
  validate     Check configuration files
  apply        Preview or install the configuration

Operate
  shell        Run a command in a container
  restart      Restart one app or all installed apps in a zone
  release      Update, roll back or manage automatic updates
  backup       Plan, prepare, verify and restore app backups
  recovery     Release a restored machine's apps

Administer
  version      Compare the client and running service
  setup        Install or upgrade Hive
  prune        Delete removed zones and their data

Use --app APP or --zone ZONE to inspect one app or one zone. The commands
status, list, ports and storage show the whole host if you omit both.

Run hive COMMAND --help for options, or hive release --help,
hive backup --help and hive recovery --help for their actions.
Use hive help TOPIC for a guide.

  rollout       Preview, apply and verify a change
  updates       Choose how apps get new images
  releases      Recover an interrupted deployment or pin an image
  checks        Understand the host checks and their pass conditions
  folders       Share a folder read-only or writable, or revoke access
  files         Manage volumes, folders, secrets and registry logins
  routes        Configure Caddy and private sites
  zones         Set DNS and memory limits
  quadlet       Configure startup, ports and networks
  rights        Let a receiver request an automatic update
  installation  Install the service and plan an upgrade
  backups       Choose backup policies and recover a machine

Use --plain for fixed text without color, folding or screen redraws.
Where offered, --json returns a document with ok and outcome. Watched
status writes one document per line. If an outcome is unknown, check
what happened before repeating a command.

Hive exits with 0 for success, 1 for failure or refusal, 2 for invalid usage.
A command run with hive shell returns its own exit code.
`

const helpStatus = `hive status [--app APP | --zone ZONE] [--watch [--interval SECONDS]] [--json]

Show live state, restarts and container health. A successful query can
still show a failed or missing app. Ports, hostnames and expected networks
come from your configuration. If they don't fit, use hive list --app APP.

With --json, Hive resolves the dev.sheraff.hive.prometheus label against
live loopback ports. Look for zones[].apps[].metrics.prometheus.

  --app APP           Include mounts, limits, health output and unit messages
  --zone ZONE         Show the live table for one zone
  --watch, -w         Refresh every 2 seconds until Ctrl-C
  --interval SECONDS  Choose a watch interval from 0.5 to 3600 seconds
  --plain             Keep earlier samples and use fixed text without color
  --json              Write one document per sample, one line when watching

Inspect one app's running image, health checks and recent logs.
  hive status --app APP

If restarts keep climbing, check the last 50 lines of app output.
  hive logs --app APP -n 50

Compare the installed app and its routes with your files.
  hive diagnose --app APP
`

const helpDiagnose = `hive diagnose --app APP [--path /PATH [--host HOST] [--expect CODE]] [--json]
hive diagnose --zone ZONE [--json]

Check the running or stopped app, its health and whether installed files
match your configuration. Hive makes no request to the app unless you
supply --path. A failed check exits with 1.

With --zone, inspect each app in turn, including installed apps missing
from the configuration. To test a route, select one app with --app.

Test a safe GET path through local Caddy over HTTPS.
  hive diagnose --app APP --path /ready

Choose a declared hostname if the app has several. To check a redirect
without following it, give the exact expected status.
  hive diagnose --app APP --host HOST --path /login --expect 302

Use a simple path without credentials, query or fragment. Hive verifies
the certificate on port 443 and expects 200 by default (allowed 200-499).
Private sites use this host's Tailscale address. Test the response body
and access from other machines separately.
`

const helpLogs = `hive logs (--app APP | --zone ZONE) [-n LINES] [--since TIME] [-f]

Read app output from the zone's journal, oldest first. Messages survive
container replacement until the journal drops them. With --zone, Hive
labels lines by app and combines the installed apps in time order.
The line limit applies to the combined journal.

  -n, --lines LINES  Last 100 by default. Use all for every retained line.
  --since TIME       Start at a journal time such as today or --since=-15m.
                     Without -n this shows everything since that time.
  -f, --follow       Keep reading new lines until Ctrl-C.

Follow the last 50 lines and any new output.
  hive logs --app APP -n 50 -f

App output keeps its original stdout or stderr stream. Markers for new
containers go to stderr. For systemd's messages about starts and stops, use
  hive status --app APP
`

const helpHistory = `hive history (--app APP | --zone ZONE) [-n COUNT] [--json]

Read deployment attempts from the service journal, newest first. Each row
shows the app after the attempt. After an automatic rollback, "tried" is
the rejected image digest and REVISION belongs to the restored build.
Use --json for an entries array with full attemptedDigest and
verifiedDigest values when available.

With --zone, show attempts recorded for that zone, including apps that
have since moved or been removed. The count applies across all apps.

  -n, --lines COUNT  Show 1 to 100 attempts. The default is 20.

Review the five most recent attempts.
  hive history --app APP -n 5

Journal retention limits the history. Skipped checks, refusals before
image selection, first installs, configuration changes and restarts can
leave no entry. Check what is running now with
  hive status --app APP
`

const helpWait = `hive wait --app APP [--revision SHA] [--digest DIGEST]
          [--release-digest DIGEST] [--timeout DURATION] [--json]
hive wait --zone ZONE [--timeout DURATION] [--json]

With --app, give at least one build identifier. All must match the same
running container, and its health check must pass if configured.

With --zone, wait until all declared apps are running in the same sample.
Hive checks installed units, expected networks, health and unfinished
releases. An empty zone cannot pass. Use --app for build identifiers.
Waiting never starts an update.

  --revision SHA           Git commit from the image's revision label
  --digest DIGEST          Published digest compared with Podman's digest
  --release-digest DIGEST  Saved Hive release and its running local image
  --timeout DURATION       Positive duration such as 120s. Default 2m.

Use the full commit to avoid prefix collisions (7 hex digits minimum).
A digest is sha256: followed by 64 lowercase hexadecimal digits.
The published index and saved release can have different digests.

Verify a rollback with the previous digest saved before it began.
  hive wait --app APP --release-digest DIGEST

An unfinished release blocks readiness. A pause alone does not. A timeout
or service error exits with 1. On timeout --json includes the last sample
if available. See hive help rollout to choose the right identifier.
`

const helpList = `hive list [--app APP | --zone ZONE] [--config DIR] [--json]

Read declared apps, images, networks, ports and hostnames from your files.
Hive does not query running apps. Use --config DIR to read another folder.
Use --app APP to show one app's row without abbreviations.

  ?          A proxy file exists but its hostnames could not be read
  -          No declaration
  (private)  A hostname matching a configured private suffix
  +N         Additional hostnames
  open:      A port published beyond loopback

Inspect one zone before adding an app.
  hive list --zone ZONE

Inspect one app's running image, health checks and recent logs.
  hive status --app APP
`

const helpPorts = `hive ports [--app APP | --zone ZONE] [--config DIR] [--json]
hive ports --zone ZONE --next [--config DIR]

Show each zone's block of 100 ports and the assignments in your files.
Hive checks local accounts when choosing a block for a new zone. Use
--config DIR to inspect another folder.

With --app, show that app's bindings. Free ports depend on all apps in
the zone. Use --zone with --next to print one without reserving it.
  hive ports --zone ZONE --next

If the block is full, --next exits with 1 and the JSON map shows null
for next. Publishing on 0.0.0.0 exposes a port to the network. For local
proxy access use 127.0.0.1. See hive help quadlet for publishing rules.
`

const helpStorage = `hive storage [--app APP | --zone ZONE] [--config DIR] [--json]
hive storage [--app APP | --zone ZONE] --live [--json]

Inspect declared mounts, paths and overlapping claims. Use --config DIR
to inspect another folder. Add --live to compare this host's files with
Podman volumes and mounted folder views, including references from
stopped containers. An incomplete inventory exits with 1.

Check one app before adding a volume or changing a share.
  hive storage --app APP --live

With --zone and --live, see all volumes in that zone, including retained
ones, and views for its declared apps. A view left by a removed app may
have no known zone. Find all such views across the host with
  hive storage --live

An unclaimed volume may still contain important data. Hive does not read
the contents or check backups. Removing an app keeps its named volumes.
Pruning the zone deletes them. See hive help files for storage rules.
`

const helpCheck = `hive check [--failures] [--json]

Test the whole host, including app health, network isolation,
storage, the web proxy and the update timer. Hive sends network
requests. Allow a few seconds per zone.

Use --failures to print only problems and the summary. Hive still runs
every check and uses the same exit code. With --failures --json, the
checks array lists only failures. The total and failed counts cover
the full run.

For a narrower check
  hive validate             Check configuration files
  hive diagnose --app APP   Inspect one running or stopped app

Exit 1 if a required check fails or cannot run.
For exact checks and pass conditions, see hive help checks.
`

const helpNew = `hive new --app APP --zone ZONE
         (--image IMAGE | --local-image localhost/NAME:TAG)
         ([--port PORT] [--host HOST [--private]] [--health /PATH]
          | --health-command COMMAND)
         [--volume /DIR [--volume-name NAME] | --volume NAME:/DIR]...
         [--env KEY=VALUE]... [--zone-network] [--after APP]
         [--updates automatic|manual] [--config DIR] [--dry-run] [--json]

Write a new app's files in the configured folder or in --config DIR.
Existing apps are never replaced. Use --dry-run to preview the files.
The app starts only after you apply the configuration.

Preview an HTTP app with a route and a data volume.
  hive new --app APP --zone ZONE --image IMAGE --port 8080 \
      --host HOST --health /ready --volume /data --dry-run

--image needs a registry and a tag or digest. Tags default to automatic
updates. Use --updates manual for owner-only changes. A digest takes no
policy. Registry images need --port for HTTP.

--local-image names a build in the owner's Podman store on this machine.
Updates are always manual. With --host or --health, Hive can fill --port
from a single exposed TCP port. Specify --port to override it or choose
between ports. Only the first apply imports the image. For a later build
use hive release update --app APP. See hive help updates.

The image must run as UID 1000 with a read-only root. HTTP checks need
wget and default to /internal/health. --port is inside the container.
Only --host publishes a loopback port and adds a route. Public sites
use import hive_internal for /internal and /internal/*. Use --private
for a tailnet-only site. See hive help routes for both Caddyfile snippets.
For a worker, choose a --health-command that exits 0 only while it can
do its job. A file or directory on a volume can survive a failed start.

Repeat --volume for each directory. The default name uses the last part
of the path, so /data gets APP-data and /var/cache gets APP-cache.
Each named volume is backed up cold by default: hive backup prepare stops
the zone's apps while it copies them. No backup script or [backup] line
is needed. See hive help backups for exceptions.
To keep the previous default for any path, add --volume-name APP-data.
With several mounts, put each --volume-name after the path it names.
These forms are equivalent.

  --volume /data --volume-name records --volume /cache --volume-name temp
  --volume records:/data --volume temp:/cache

Use --env only for non-secret settings. Values appear in command history,
previews and files. Use each key once. Values accept ASCII letters,
digits and _./,:@+=?&- or may be empty. For secrets see hive help files.

  --env PORT=8080 --env TZ=Europe/Paris

  --zone-network  Let peers reach each other's listening ports directly
  --after APP     Request startup of another app in this zone first

For an existing host folder, use hive share after creating the app.
See hive help folders for writable access. Check hive storage --live for
retained volumes and hive help rollout for the right apply target.
`

const helpShare = `hive share --app APP SOURCE --at /NAME [--writable]
           [--config DIR] [--dry-run] [--json]

Share a folder below /home/OWNER. Access is read-only by default.
With --writable, the app can create, edit and delete the owner's files.
Trust the whole zone with that access. New files belong to the owner.

Preview the additions to hive.conf and APP.container. Use an absolute path.
  hive share --app APP SOURCE --at /NAME --dry-run

Add --writable to both preview and edit when the app needs to write.
Remove only --dry-run to edit the files. Use --config DIR for another
checkout. Neither step opens or mounts the source. A blocked edit exits 1.

Run hive validate. Preview the smallest target covering the change.
  hive apply --share APP/NAME --dry-run  One new read-only view and its app
  hive apply --zone ZONE --dry-run       A writable view or a new zone

Review the whole plan. A zone can include other apps. Keep the same target
on apply. See hive help folders for manual edits and revocation.
`

const helpValidate = `hive validate [--config DIR] [--json]

Check files against this host's accounts, port assignments and Caddy
configuration. Use --config DIR to read another folder with the same host
settings. Hive does not start apps or test live routes. Exit 1 if a
required check fails or cannot run.

Validation cannot tell whether applying these files would change other
apps. Choose a target and keep any required volume check in your preview.
  hive apply --help                   Review the available safeguards
  hive apply --app APP --dry-run      Flag changes outside one app

If you used --config DIR, give the preview the same folder. This comparison
skips the native checks by nft, Quadlet and Caddy.
`

const helpApply = `hive apply (--app APP | --share APP/NAME) [--require-new-volume NAME]...
           [--dry-run [--config DIR] | --no-dns-check] [--json]
hive apply (--zone ZONE | --all) [--dry-run [--config DIR] | --no-dns-check]
           [--json]
hive apply --app APP --refresh [--dry-run] [--json]

Preview or install the configured files on this host. Choose one target
even for a preview. Hive checks the entire plan each time. Changes outside
the target block the request. With --all, unrelated changes can run too.

  --app APP         Install one app's unit or site and start or restart it
  --share APP/NAME  Add one read-only view and its app, without site changes
  --zone ZONE       Create or change one zone, including apps and folders
  --all             Allow the whole host plan, including global changes

Preview the smallest target covering the change.
  hive apply --app APP --dry-run    One app's changes
  hive apply --zone ZONE --dry-run  A new zone, network or writable folder

The zone target allows changes to every app in that zone. Investigate
unexpected actions. Required reloads and dependencies can affect other apps.

After reviewing the configured folder, remove only --dry-run. Keep the
files and target fixed. For fresh storage, keep --require-new-volume NAME
on both calls with --app or --share. Repeat the flag for every volume
that must be new. Hive checks each name for other claims and existing
volumes. It does not reserve names.

--dry-run skips DNS, pulls, startup and live checks. With --config DIR
it also skips native file checks. Preview the configured folder again
before applying. For a real apply, use --no-dns-check only after verifying
routing for new public names separately.

A failure can leave changes live. See hive help rollout before retrying
or using --refresh to reload the zone's units and restart one app.
`

const helpShell = `hive shell --app APP [-- COMMAND ...]

Open sh in a running container, or pass a command and all its arguments
after --. The program must exist in the image. It runs as the container's
user in its working directory. Changes can affect live data.

Check the user inside the container.
  hive shell --app APP -- id

Run a pipeline inside the container.
  hive shell --app APP -- sh -c 'ls | wc -l'

With terminal input and output, the app gets a terminal and both output
streams arrive together. With pipes or files the streams stay separate.
Exit the shell with exit or Ctrl-D. Disconnecting ends the command.

Hive returns the command's exit code. An unavailable command can return
126 or 127. A Hive failure returns 1.
`

const helpRestart = `hive restart --app APP [--json]
hive restart --zone ZONE [--json]

Restart loaded systemd units. This can start stopped apps and dependencies.
Pull=always can fetch a different build. Your file edits are left unapplied.

With --app, a running container without a failing health check counts as
started. An app without a startup gate can still be starting.

With --zone, Hive checks every installed app before asking systemd to
restart them together. The zone's user manager stays up. Hive waits for
all apps to be ready together and reports each result. A failure can
leave some apps restarted and others down.

A restart can finish after a disconnect. Check before repeating it.
  hive status --app APP
  hive status --zone ZONE

Check startup errors and compare the installed files with your edits.
  hive diagnose --app APP

After an interrupted apply, see hive help rollout for --refresh.
`

const helpVersion = `hive version [--service] [--json]

Show this executable's SHA-256 and its Git revision when available.
The same source revision can produce different executables.

Compare the client and running service as the configured owner.
  hive version --service

Exit 1 if the hashes differ or the comparison fails. Check both hashes
against the intended build before an upgrade or a change to scripts.
To check an app's build, see hive wait --help.
`

const helpSetup = `sudo hive setup [--owner USER] [--config DIR] [--dns "ADDRESSES"]
                [--memory AMOUNT] [--change] [--recovery]

Install or upgrade Hive as root using the executable you want installed.
Setup installs the program, settings, service, socket and half-hour update
timer. It checks that the service answers. It leaves app files and the
firewall for a separate apply.

Set the owner and configuration folder on first installation.
  sudo ./hive setup --owner USER --config DIR

Upgrade while keeping the settings. A service restart ends active shells
and log streams. Review app compatibility first in hive help installation.
  sudo ./hive setup

  --change         Allow a change to existing settings
  --dns            Space-separated DNS server addresses for zones
  --memory         Default zone limit (4G). See hive help zones to override
  --recovery       Hold every app of a fresh machine for a restore

Set up a machine to restore, before its first ordinary start. No app
starts and Hive refuses changes until hive recovery release.
  sudo ./hive setup --owner USER --config DIR --recovery

Verify that the service runs the installed build.
  hive version --service
`

const helpPrune = `hive prune [--zone ZONE]...

Permanently delete zones whose folders are gone from the configured
checkout. This deletes their accounts, homes, containers, images, named
volumes and release records. Applying the configuration leaves these
zones running.

  hive prune        Type each zone name to delete it or press Enter to keep it
  --zone ZONE       Delete without prompting. Repeat --zone for each zone.

Before removing a zone, revoke shares, check the account and verify
backups. Review volumes and mounted folder views.
  hive storage --live

Hive checks the whole batch for account conflicts before deleting any
zone. Matching fields cannot prove an account's origin. A failure during
deletion can leave a partly removed zone. See hive help zones.
`

// Explicit help for tools used by systemd and the host checks.
const helpServe = `hive serve

Run the Hive service. systemd starts it through hive.socket.
See hive setup --help to install or upgrade the service.
`

const helpSelectRelease = `hive select-release ZONE APP SOURCE POLICY

Internal startup check for a managed unit. The unit runs it in its own
zone to select the local image. Inspect the saved release as the owner.
  hive release status --app APP
`

const helpProbe = `hive probe TARGET ...

Internal network test run inside a zone. Hive reports one result per
target. To run and interpret the complete set of host checks, use
  hive check
`

const helpOffline = `hive COMMAND --offline --config DIR [options]

Use an isolated draft without this host's settings, accounts, Caddy or
Hive service. Include both options on every draft command. The new and
share commands still write files unless you include --dry-run.

  new, share                 Draft app files or folder mounts
  list, ports, storage       Inspect declarations and provisional ports
  validate                   Check structure, app declarations and port blocks
  release update --dry-run   Inspect the declared update policy only

Check the draft without running Caddy.
  hive validate --offline --config DIR

Hostnames and private route protections remain unchecked. Before copying
a draft, confirm port assignments on the target with hive ports --zone ZONE.
Run hive validate there. Even an apply preview needs the target host.
See hive help rollout for transferring the files and checking storage.
`
