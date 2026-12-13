package cli

const guideFiles = `Volumes, folder access, secrets and registry logins

Use a volume for app data. For editable folders use hive share --writable.
See hive help folders for the steps and access rules.

Named volumes
  A volume belongs to a zone. Two apps in that zone can share it. The
  same name in another zone refers to separate data. In the .container
  file, mount a named volume with Volume=NAME:/data under [Container].
  With hive new, repeat --volume /DIR to get APP plus a dash and the last
  part of each path. Use --volume /data --volume-name records or the
  equivalent --volume records:/data to choose a name. Removing an app
  keeps its volumes. Pruning its zone deletes them.

  hive storage --app APP          Check declared paths and other claims
  hive storage --app APP --live   Compare with Podman and mounted views
  hive storage --zone ZONE --live  Include unclaimed volumes in one zone
  hive storage --live             Find views left by removed apps

  The app filter includes declared volumes, those referenced by the
  same-named container and views under the app name. Use the full
  inventory for custom container names. Exited containers can still
  reference volumes. Mount flags alone cannot prove the source, rule
  out aliases or show open files. The inventory cannot verify image
  layers, file contents or backups.

  A retained volume can be reused on startup. See hive help rollout to
  require a fresh name on preview and apply. Avoid :U on a bind mount.
  It can recursively change ownership on the host.

` + guideFolders + `
Secrets
  Place each secret in /etc/hive/secrets/APP/FILE and reference it under
  [Container] with Secret=APP:FILE,target=/PATH. Optional uid, gid and
  mode control access inside the container. Apply stores the secret in
  the zone's Podman store. A content change updates it and restarts the
  app. Apply removes secrets once no app in the zone references them.
  Hive does not print their contents.

Private registries
  As root, prepare a Podman login file for each zone that needs it.

    sudo podman login --authfile /etc/hive/registry/ZONE.json REGISTRY
    sudo chmod 600 /etc/hive/registry/ZONE.json

  Apply copies a changed login to the zone's ~/.config/containers/auth.json.
  Removing the source file leaves an existing login in place.
`

const guideFolders = `Share an owner's folder

  Read-only is the default. With --writable the app can create, edit and
  delete files in the original folder. Changes are visible to the owner
  immediately. Trust every app in the zone with the selected access.
  Use an absolute SOURCE below /home/OWNER and a new top-level /NAME.
  Quote paths containing spaces. Avoid overlaps with other shares, bind
  mounts or the configuration folder.

Preview one of these edits
  hive share --app APP SOURCE --at /NAME --dry-run             Read-only
  hive share --app APP SOURCE --at /NAME --writable --dry-run  Read-write

  Review both files and the listed apps. Hive leaves the source unopened.
  Omit only --dry-run to edit the files. Keep other writers out of the
  checkout. If interrupted, restore the draft from version control or
  complete the matching entries before applying.

Review the rollout
  hive validate                          Check the edited files
  hive apply --share APP/NAME --dry-run  One new read-only view and its app
  hive apply --zone ZONE --dry-run       A writable view or a new zone

  Choose one apply target. A zone includes all its apps. Stop on unrelated
  changes. After review, omit only --dry-run. Verify the app can do its
  job with a disposable file.

  hive check                     Test mounts and other host settings
  hive storage --app APP --live  Compare declared and mounted access

Manual configuration
  The helper leaves units with Secret= or PodmanArgs= for manual review.
  Check for overlapping mount paths. For a new app, you can draft the
  share first, then add secrets at separate paths before validation.

  In hive.conf, give the folder a name and its full source path.

    [folders]
    NAME = /home/OWNER/DIR

  In APP.container, require the mounted view at startup. Use the app's
  numeric IDs. For read-only access keep :ro on every mount of the view.

    [Unit]
    AssertPathIsMountPoint=/var/lib/hive/folders/APP/NAME
    [Container]
    User=1000:1000
    Volume=/var/lib/hive/folders/APP/NAME:/NAME:ro

  For writable access, replace :ro with :rw. Omitting the suffix also
  permits writes. A systemd unit mounts the view before the zone starts,
  including at boot. See hive help rollout for fresh storage and routes.

Change or revoke a share
  Review hive storage --app APP for the source and other declared users.
  To change the source, edit only its value under [folders]. Hive can
  stop and restart the app to remount the view. To revoke access, remove
  the entry, every Volume= for that view and its AssertPathIsMountPoint=
  together. Removing the Volume= line alone leaves zone access in place.

  Preview a source change with --zone. Revocation needs a full review
  with hive apply --all --dry-run. After the reviewed apply,
  use hive check for a changed source or hive storage --app APP --live
  to look for a mount left after revocation. Original files stay in place.
  Removing the entire zone folder retains views. Revoke shares first.

Source and identity rules
  Use a folder owned by the configured owner. Avoid homes and their
  parents, hidden folders, symbolic links, /etc/hive, /var/lib/hive and
  folders containing .ssh, .gnupg, .config, .profile or .bashrc.
  The share helper needs an explicit numeric user and group. Avoid
  UserNS=, UIDMap=, GIDMap= and other options that remap IDs.

  The view maps the owner and primary group to the app's user and group.
  It copies no data and leaves ownership on disk intact. With a writable
  view, new files belong to the owner and usually the primary group.
  Setgid folders can supply their group. The app can assign only the
  owner's primary group. Groups above 65535 and the zone's own group are
  unmapped. Owner files with those groups need the owner's primary group
  before writing. Other users' files can be read when group or public
  permissions allow it. The app cannot change, rename or remove them.
`
