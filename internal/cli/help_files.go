package cli

const guideFiles = `Volumes, folder access, secrets and registry logins

Named volumes
  A volume belongs to a zone. Two apps in that zone can share it. The
  same name in another zone refers to separate data. In the .container
  file, mount a named volume with Volume=NAME:/data under [Container].
  With hive new, --volume /data defaults to APP-data. Use --volume-name
  to choose a different name. Removing an app keeps its volumes. Pruning
  its zone deletes them.

  hive storage --app APP          Check declared paths and other claims
  hive storage --app APP --live   Compare with Podman and mounted views
  hive storage --live             Find retained volumes after app removal

  The app filter includes declared volumes, those referenced by the
  same-named container and views under the app name. Use the full
  inventory for custom container names. Exited containers can still
  reference volumes. Mount flags alone cannot prove the source, rule
  out aliases or show open files. The inventory cannot verify image
  layers, file contents or backups.

  A retained volume can be reused on startup. See hive help rollout to
  require a fresh name on preview and apply. Avoid :U on a bind mount.
  It can recursively change ownership on the host.

Add a read-only folder
  The entire zone may read the view. Review the source and every app in
  the zone. Use a simple owner directory below /home/OWNER and a new
  top-level destination such as /NAME. Quote a path containing spaces.
  Check that it does not overlap another share, bind or the checkout.

  hive share --app APP SOURCE --at /NAME --dry-run

  The preview shows the additions without opening the source. Keep other
  writers out of the checkout. Remove --dry-run to edit both files. After
  an interruption restore the draft from version control or complete the
  matching entries before applying.

  In hive.conf, give the folder a name and its full source path.

    [folders]
    NAME = /home/OWNER/DIR

  In APP.container, require the mounted view at startup. Keep :ro on every
  mount of that view to keep it read-only. Use the app's numeric IDs.

    [Unit]
    AssertPathIsMountPoint=/var/lib/hive/folders/APP/NAME
    [Container]
    User=1000:1000
    Volume=/var/lib/hive/folders/APP/NAME:/NAME:ro

  hive validate                          Check the edited files
  hive apply --share APP/NAME --dry-run  Review the new mount and app

  Keep the same target and any --require-new-volume on apply.
  See hive help rollout for staging the mount before a new route.
  A systemd unit mounts the view before the zone starts, including at boot.
  Check that the source and read-only access agree with the declaration
  using hive check.

Change or revoke a share
  Review hive storage --app APP for the source and other declared users.
  To change the source, edit only its value under [folders]. Hive can
  stop and restart the app to remount the view. To revoke access, remove
  the entry, every Volume= for that view and its AssertPathIsMountPoint=
  together. Removing the Volume= line alone leaves zone access in place.

  Validate and review the whole plan with hive apply --all --dry-run.
  A share target only permits additions. After a reviewed full apply,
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
