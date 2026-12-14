package cli

const helpBackup = `hive backup ACTION [options]

  plan      Check that every volume and folder has a backup policy
  prepare   Run the export scripts into a new private generation
  verify    Check a generation's checksums, and optionally a config

Declare policies in an app's hive.conf under [backup]. A files policy is
captured by your own backup tool, never copied by Hive. A script policy is
exported by backup.sh. A generation holds those exports and a manifest of
the plan, images and storage, nothing else.
Hive never schedules, copies off the host, rotates or restores backups.

Use hive backup ACTION --help for requirements and examples.
Use hive help backups to write policies, backup.sh and verify.sh.
Use hive help files to declare volumes and folders.
`

const helpBackupPlan = `hive backup plan [--app APP | --zone ZONE | --all] [--json]

Check, without changing anything, what a backup of this host needs. Hive
reads the installed configuration and asks the service for live volumes,
views and containers. Without a target, the plan covers the whole host.

Each mount shows its policy: files (your backup tool captures the path),
script (backup.sh exports it) or disposable. A mount without a policy, an
unknown volume or a changing release is a problem. Problems exit with 1.
A volume that a zone keeps under [retained] shows as mounted by no app.

Find what is missing for one app.
  hive backup plan --app APP

Check a zone whose apps share one backup.sh.
  hive backup plan --zone ZONE

The plan names paths, image IDs, the config's SHA-256 and its Git commit
so a restore can be checked against them. An image known only by a tag,
such as a local build, is marked: save it as an archive yourself. The
plan never reads app data or secret values. See hive help backups for
the file formats.
`

const helpBackupPrepare = `hive backup prepare (--app APP | --zone ZONE | --all) --output DIR [--json]

Run each backup.sh of the plan as the owner, then its verify.sh, and
publish a new generation under DIR. The plan is read again before
publishing. A change, failure, Ctrl-C or SIGTERM before that publishes
nothing. Earlier generations are always kept. If only moving LATEST
fails, the complete generation stays and the error names it: inspect it,
but treat the run as failed. Run it as the configured owner, never with
sudo.

  --output DIR  A folder you own, outside the config and all app storage

Export one app's data.
  hive backup prepare --app APP --output DIR

A scope without backup.sh still gets a generation: its manifest records
the plan, images and storage, with no exported data. Data under files
policies is never copied: your backup tool must capture those paths.

Each generation holds manifest.json, manifest.sha256 and data/ZONE/APP
or data/ZONE for each export. Hive writes DIR/LATEST with the newest
generation of any scope. Pin the generation folder it prints, which never
changes, not LATEST, and check its scope in the manifest's .plan.scope.
Hive never deletes generations: rotate them yourself.
`

const helpBackupVerify = `hive backup verify --input DIR [--config CONFIG] [--json]

Check a generation's manifest, file sizes and SHA-256 checksums. Give a
generation or the --output folder of hive backup prepare. For a folder,
Hive checks the one generation its LATEST names, and says which. This
needs no service, no settings and no root, and runs no script.

  --config CONFIG  Also compare a config folder with the recorded digest

Check a generation copied to another machine.
  hive backup verify --input DIR

Before a restore, check that a config checkout is the one backed up.
  hive backup verify --input DIR --config CONFIG

With --config, Hive only reads the folder, as hive validate does for a
draft: its files, policies and backup scripts must match byte for byte.
A difference or a folder Hive cannot load fails. Links inside it are
refused.

Only the generation itself is checked: its manifest and its exports. Data
under files policies, images, secrets and host settings are not in it.
Checksums detect damage, not tampering. Protect copies separately.
`

const guideBackup = `Backup policies, export scripts and generations

Hive classifies storage and runs your export scripts. Your own backup
tool copies files off the host, on its schedule. Nothing here restores.

Policies, in zones/ZONE/APP/hive.conf
  One line per mount of the app. A named volume is keyed by its exact
  name, a shared folder by folder:NAME, a plain bind by bind: and its
  target in the container.

    [backup]
    app-db = script
    app-media = files
    folder:music = files
    bind:/cache = disposable

  files       Your backup tool captures the source path the plan shows.
  script      backup.sh exports it. Hive does not copy the volume.
  disposable  Left out on purpose. A restore starts it empty.

  An app without [backup] still deploys. Its plan lists what is missing.
  The Hive socket at /run/hive is runtime state and needs no line.

Retained volumes, in zones/ZONE/backup.conf
  A named volume that the zone keeps but no app mounts needs a policy.

    [retained]
    old-db = files

Export scripts
  zones/ZONE/APP/backup.sh exports the app's script data. A
  zones/ZONE/backup.sh instead exports all script data of the zone at
  once. Back up such a zone with --zone. An optional verify.sh, next to
  its backup.sh, checks the export before it is published.

  Hive runs them with /bin/sh, as you, never as root, in an empty
  private folder. They get your PATH, HOME and USER, and these:

    HIVE_BACKUP_DIR   Write the export here: a new, empty folder
    HIVE_BACKUP_ZONE  The zone
    HIVE_BACKUP_APP   The app, empty for a zone's script

  Exit 0 only when the export is complete, write at least one file, and
  wait for everything you start: never daemonize or setsid. Hive stops
  what is left in the script's process group and fails the run, but it
  cannot find a process that left it. Write regular files and folders only.
  During verify.sh the export is read-only. For example:

    #!/bin/sh
    set -eu
    hive shell --app APP -- pg_dump -Fc DB > "$HIVE_BACKUP_DIR/db.dump"

Generations
  Each run of hive backup prepare writes DIR/<time>-<id> with
  manifest.json, manifest.sha256, and data/ZONE/APP for an app's export
  or data/ZONE for a zone's. A scope with no backup.sh gets the manifest
  only. LATEST names the newest of any scope: pin the generation folder
  and check its .plan.scope. Hive never copies files-policy data, images,
  secrets or host settings into one. Save local images yourself.

  hive backup plan                  Check every policy of the host
  hive backup prepare --all --output DIR  Export into a new generation
  hive backup verify --input DIR    Check the generation LATEST names
  hive backup verify --input DIR --config CONFIG  Compare a config too
`
