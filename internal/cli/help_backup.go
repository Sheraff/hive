package cli

const helpBackup = `hive backup ACTION [options]

  plan      Show what a backup copies, stops and leaves to your backup tool
  prepare   Copy data and images into a new private generation
  verify    Check a generation offline, and optionally a config
  restore   Import a generation into a fresh, held recovery target

A named volume needs no backup line: Hive copies it cold, while its zone
is stopped. Declare files or disposable under [backup] in hive.conf only
for exceptions. Hive runs no backup scripts. Your backup program
schedules prepare, copies generations and host paths off the host, and
gives a restore its receipt.

Use hive backup ACTION --help for requirements and examples.
Use hive help backups for policies, generations and recovery.
Use hive recovery --help to end a recovery hold.
`

const helpBackupPlan = `hive backup plan [--app APP | --zone ZONE | --all] [--json]

Check, without changing anything, what a backup of this host needs. Hive
reads the installed configuration and asks the service for live volumes,
views and containers. Without a target, the plan covers the whole host.

The plan lists each distinct store once, with its policy, the apps a
backup stops, and the image of each app. A cold store is copied while
every active app of its zone is stopped, including apps outside the
target. A mount Hive cannot classify, an unknown volume or a changing
release is a problem. Problems exit with 1.

See what a backup of one app stops and copies.
  hive backup plan --app APP

Check a whole zone.
  hive backup plan --zone ZONE

The plan names stores, host paths, image IDs, the config's SHA-256 and
its Git commit so that a restore can be checked against them. It never
reads app data or secret values. See hive help backups.
`

const helpBackupPrepare = `hive backup prepare (--app APP | --zone ZONE | --all) [--allow-stop]
                    --output DIR [--json]

Copy the plan's data and every running image into a new generation under
DIR, as the configured owner, never with sudo. When the plan has cold
stores, the service stops the active apps of each such zone together,
copies, and starts them again, also after a failure. Without
--allow-stop, a plan that stops apps is refused and nothing stops.

  --allow-stop  Allow the stops the plan shows
  --output DIR  A folder you own, outside the config and all app storage

Back up the whole host from a scheduled job.
  hive backup prepare --all --allow-stop --output DIR

The plan is read again before publishing: only the containers that this
backup restarted may differ. A change, failure, Ctrl-C or SIGTERM before
that publishes nothing. Earlier generations are always kept. If only
moving LATEST fails, the complete generation stays and the error names
it: inspect it, but treat the run as failed.

Each generation holds manifest.json, manifest.sha256 and one archive per
store or image under data/. Host paths under files policies are not in
it: the result lists them as external inputs for your backup tool to
capture in the same run. Pin the generation folder it prints, not
LATEST. Hive never deletes generations: rotate them yourself.
`

const helpBackupVerify = `hive backup verify --input DIR [--config CONFIG] [--json]

Check a generation's manifest and every archive: size, SHA-256 and
contents, images included. Give a generation or the --output folder of
hive backup prepare. For a folder, Hive checks the one generation its
LATEST names, and says which. This needs no service, no settings and no
root, and runs nothing.

  --config CONFIG  Also compare a config folder with the recorded digest

Check a generation copied to another machine.
  hive backup verify --input DIR

Before a restore, check that a config checkout is the one backed up.
  hive backup verify --input DIR --config CONFIG

With --config, Hive only reads the folder, as hive validate does for a
draft: its files and policies must match byte for byte. A difference or
a folder Hive cannot load fails. Links inside it are refused.

External inputs, secrets and host settings are not in a generation and
are not checked. Checksums detect damage, not tampering. Protect copies
separately.
`

const helpBackupRestore = `hive backup restore --input GENERATION --receipt FILE [--dry-run] [--json]

Import one generation into a fresh machine that hive setup --recovery
holds: no app starts until hive recovery release. Run it as the owner,
after your recovery restored the configuration, secrets and each
external input. Hive verifies the generation and the receipt first,
then the service checks them against the installed configuration.

  --input GENERATION  The exact generation folder, not an output root
  --receipt FILE      Your recovery's receipt for that generation
  --dry-run           Verify the inputs and check the target without importing

Check what a restore would import and what is missing.
  hive backup restore --input DIR --receipt FILE --dry-run

The receipt is JSON: schema 2, the generation, its manifest SHA-256, and
the IDs of the external inputs it restored, exactly the generation's.

Hive creates new volumes and leaves disposable volumes empty. Provide
an empty source for each disposable shared folder or bind mount. Cold
shared folders must be absent or empty. Hive never imports over data.
The hold survives reboots. Check hive status for the current phase.
After a partial import, start again with a fresh, empty target.
`

const helpRecovery = `hive recovery ACTION [options]

  release   Allow the apps of a restored machine to start

A machine set up with sudo hive setup --recovery keeps its apps stopped
until release. See hive status for the current phase. The update timer
skips runs until release succeeds.

Use hive backup restore --help to import a generation first.
`

const helpRecoveryRelease = `hive recovery release [--json]

End the recovery hold, as the owner, after hive backup restore imported
every store. The service applies the configuration and the apps start
with their usual health checks. Without a complete restore, the hold
stays.

Release a checked restore.
  hive recovery release

Keep user traffic out until you have tested your data. Use hive status
to check the apps. Run hive check once outbound networking is available.
`

const guideBackup = `Backup policies, generations and recovery

Hive copies app data and images into generations. Your own backup
program schedules hive backup prepare, copies generations and host paths
off the host, and keeps them. Hive runs no backup scripts.

Defaults
  A named volume needs no line: it is cold. Hive stops every active app
  of its zone together, copies each store once, and starts them again.
  The Hive socket at /run/hive is runtime state and needs no line.

Exceptions, in zones/ZONE/APP/hive.conf
  One line per mount of the app. A named volume is keyed by its exact
  name, a shared folder by folder:NAME, a plain bind by bind: and its
  target in the container.

    [backup]
    app-media = files
    folder:vault = cold
    folder:music = files
    bind:/cache = disposable

  cold        Copied while the zone is stopped. A shared folder must
              say it. Not for a bind mount.
  files       A named volume is archived while its app runs. A shared
              folder or bind is captured at its host path by your
              backup program. Never for a live database.
  disposable  Skipped. Hive recreates volumes empty. Provide empty host
              paths before importing.

Retained volumes, in zones/ZONE/backup.conf
  A named volume that the zone keeps but no app mounts needs a policy.

    [retained]
    old-db = cold

Generations
  Each run of hive backup prepare writes DIR/<time>-<id> with
  manifest.json, manifest.sha256 and one archive per store and image.
  LATEST names the newest of any scope: pin the generation folder and
  check its scope. The result names its manifest SHA-256 and the
  external inputs your backup program must capture in the same run.

Recovery
  On an isolated machine, restore the OS, configuration, secrets and
  external inputs, then set Hive up held. Your recovery writes a receipt
  for the generation and the inputs it restored.

  sudo hive setup --recovery        Hold every app before first start

  hive backup plan                  See stores, stops and images
  hive backup prepare --all --allow-stop --output DIR  Back up
  hive backup verify --input DIR    Check the generation LATEST names
  hive backup verify --input DIR --config CONFIG  Compare a config too
  hive backup restore --input DIR --receipt FILE --dry-run  Check it
  hive backup restore --input DIR --receipt FILE  Import it
  hive recovery release             Let the restored apps start
`
