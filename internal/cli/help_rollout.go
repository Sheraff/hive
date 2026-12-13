package cli

const guideRollout = `Roll out a change

Review the complete change since the last deployment, including new files.
Keep the checkout fixed between preview and apply. A preview is a fresh
comparison each time. It does not reserve anything or save a plan to run.

Prepare the files on the target
  For an unchanged draft, repeat the original hive new command in the
  configured checkout. For an edited draft, inspect the zone's port block
  before copying. Use a free host port in that block.

  hive ports --zone ZONE           See assigned ports and the block
  hive ports --zone ZONE --next    Get the next free port as a number

  Change the host port on both lines together. Keep the port inside the
  container and the health check unchanged. For example, with 20401 free
  and an app listening on 8080, the two files should agree.

    PublishPort=127.0.0.1:20401:8080
    reverse_proxy 127.0.0.1:20401

  Review the proxy destination even if validation passes. For a private
  site also check the firewall, DNS and TLS described in hive help routes.

Choose the smallest target that covers the intended change
  hive validate                    Check the files and Caddy routes
  hive apply --app APP --dry-run   Compare one app's changes with the host

  Each guard checks the entire plan on preview and again on apply. An
  outside action blocks the request. Stop and review unexpected changes.
  Shared reloads and startup dependencies can still affect other apps.

  --app APP allows the app's unit and site files, its start or restart and
  required reloads. --share APP/NAME allows one new read-only mount, its
  app and required reloads. Stage a new proxy.caddy separately after
  checking the mount, storage and startup. See hive help files.

  hive apply --zone ZONE --dry-run   Review actions for one zone

  Use --zone to create a zone on a configured host, add a zone network,
  mount a writable folder or deploy several apps together. Review all the
  apps in that zone. A change to a sibling there can run too.

  Host setup, global settings, rights and cleanup that Hive cannot link
  to the target need a separate host-wide review. Use --all only when
  you intend to install the entire plan. Removing a zone folder leaves
  its apps running. Only hive prune deletes the zone and its data.

Require fresh storage
  Podman can reuse a retained volume. Before a first start, review volumes
  and claims across the host using hive storage --live. With --app or
  --share, repeat --require-new-volume for each name that must be fresh.
  Each must be declared by this app, unclaimed by other apps in the
  same zone and absent from Podman. Keep every flag on both calls.

  hive apply --app APP --require-new-volume NAME --dry-run
  hive apply --app APP --require-new-volume NAME

  This check needs the installed service and an app or share target.
  It cannot reserve the name. For a new zone, review hive storage --live
  for retained data before applying.
  After a failed attempt the volume may already exist. Check its origin
  and contents before deciding whether it is safe to reuse.

Apply the reviewed change
  A preview of the configured folder checks files with nft, Quadlet and
  Caddy. A comparison with --config DIR skips those checks. Always repeat
  the preview against the configured folder before applying. Neither
  preview tests DNS, downloads images, starts apps or checks live routes.

  After a successful preview remove only --dry-run. Keep every other
  protection. For a simple app change without a new volume, use

  hive apply --app APP             Install and run the reviewed change
  hive diagnose --app APP          Check the running app and installed files

  A failure can leave partial changes live. Even a successful startup
  does not prove that the app behaves correctly. Test a real operation.

Verify the expected build
  hive wait --app APP --revision SHA           Check a Git commit
  hive wait --app APP --digest DIGEST          Check a published image
  hive wait --app APP --release-digest DIGEST  Check a saved release

  Use the full 40- or 64-digit commit from org.opencontainers.image.revision.
  This trusts the builder's label. Two builds can share a commit. For a
  published image, take the digest from the registry push. Copying it from
  status only proves it stayed the same. Podman may report an older digest
  for reused content. A mismatch leaves the publication unverified.

  A registry index can point to several platform images. Hive can save a
  different digest than the one Podman reports. A release wait verifies the
  saved digest and the running local image ID. A broken declaration can
  prevent updates while a matching installed build still passes the wait.

After an interruption
  Inspect live state and storage before repeating the same preview. A
  managed app with an unfinished deployment needs an explicit decision.
  See hive help releases before trying another start.

  Matching files do not prove a running process loaded the new settings.
  If the ordinary preview is empty or only starts this app, review

  hive apply --app APP --refresh --dry-run

  This asks systemd to reread every unit in the zone and restarts the
  named app even if healthy. Review dependencies before removing --dry-run.
  A refresh requires the installed configuration and service. Check the
  result separately. A pending Caddy reload requires a host-wide review
  described in hive help routes.
`

const guideUpdates = `How apps get new images

Choose a policy
  automatic   Check the tag every half hour and on deployment requests.
              A confirmed startup failure triggers an attempt to restore
              the verified image. A failed deployment still exits with 1.
  manual      Only an owner can request a new build. Use this when old
              code could be unsafe after a data migration.
  No policy   Hive skips the app. A pin keeps one immutable image.

  An app can serve traffic and change data before its startup check
  succeeds. A rollback preserves those writes. Keep migrations compatible,
  check backups and gate writes on readiness. Use a maintenance window
  when starting either version could cause damage.

Use an owner-built image
  Build a tagged localhost/NAME:TAG image as the configured owner.
  With hive new, --local-image localhost/NAME:TAG writes Image= with that tag
  and policy = manual. A localhost:PORT address names a registry instead.
  Without a policy, a native Quadlet uses the zone's store directly.

  First apply copies the build to the zone. Rebuild under the same tag,
  then run hive release update --app APP to install another build. A
  restart or a configuration edit alone keeps the verified image.
  Compare image IDs across stores. For hive wait --release-digest use
  the saved zone digest from hive release status --app APP.

Inspect the policy
  hive release update --all --dry-run   List configured automatic apps
  hive release status --app APP         See pauses and rejected images
  hive status --app APP                 Compare with the running build

  A single-app preview also reads the owner's image ID for a local build.
  The update checks the running app and saved state. Registry images need
  registry access. Each check has a 20-minute limit. Hive makes one change
  at a time in each zone.
  A disconnect does not cancel an accepted update. See hive help releases
  for lost replies.

Update one app or run automatic checks
  hive release update --app APP     Try this tag now, even while paused
  hive release update --zone ZONE   Check automatic apps in one zone
  hive release update --all         Run the same checks as the timer

  A successful owner update preserves any pause. If startup fails after
  an owner request for one app, you choose what to start next. Automatic
  checks skip paused and manual apps. Following a successful automatic
  restoration, a different image can still be deployed on a later check.
  Only --all also removes dangling images after successful checks in idle
  managed zones. Verified and previous images remain tagged.

  Hive recognizes a rejected image by local image ID or digest. Republishing
  it in a different index does not clear the rejection. Only a successful
  explicit retry does. Resuming automatic updates leaves rejections intact.

  hive release hold --app APP     Pause future automatic checks
  hive release resume --app APP   Check the app and allow future checks
  hive release retry --help       Learn how to try a rejected image once

  A verified app still boots while paused. Hold and resume require an
  automatic policy. Changing the policy to manual and back preserves a
  saved pause. See hive help rights for requests from a receiver.

Enroll an app
  New registry tags default to automatic updates. With hive new you can
  choose --updates manual. A digest pin takes no policy.

  For an existing registry app, keep the fully qualified Image= tag.
  Keep ContainerName=, HealthCmd= and both startup checks described
  in hive help quadlet. Remove AutoUpdate=, Notify= and Pull=.
  AutoUpdate= alone does not enroll an app. Disable separate native update
  timers. Avoid mixing managed and unmanaged apps that use the same tag in
  one zone. Add the following to hive.conf, choosing manual if appropriate.

    [updates]
    policy = automatic

  For an existing digest pin, choose a tag in the same repository. Hive
  verifies and adopts the running pin on hold. For a running tagged app,
  Hive adopts the running build even if the cached tag moved. A new
  registry app pulls its first image even on manual. The first successful
  update creates the first rollback target.

  hive validate                         Check the declaration
  hive apply --app APP --dry-run        Review the replacement and downtime
  hive apply --app APP                  Apply only after a successful review
  hive release status --app APP         Check the image and policy
  hive diagnose --app APP               Verify the running app

  Automatic checks can start immediately unless paused. To choose the
  enrollment time, start with manual and review a switch to automatic
  later. See hive help releases to return to a pin.
`

const guideReleases = `Recover or retire a managed release

After a lost reply or interrupted deployment
  hive release status --app APP     Inspect saved images and pending work
  hive status --app APP             Check what is actually running
  hive history --app APP            Review recent attempts and their results
  hive logs --app APP --since=-30m  Read the last half hour of app output

  A disconnected request can still be running. Wait for any active
  operation to finish. A pending image can still serve traffic and migrate
  data. After an interruption a new start, even at boot, is blocked.
  Restarting, reapplying or resuming cannot settle the release.

  Check traffic, backups, data compatibility and the recovery target.
  Choose one action only after deciding which code can safely run.

  hive release restore --app APP
    Start the saved recovery target locally. After a failed update this is
    the last verified image. An interrupted rollback still targets the
    image you chose for that rollback, even if restoration was interrupted.

  hive release replace --app APP
    Try a different, corrected image from the configured tag. This can
    avoid starting older code that cannot read the data.

  hive release retry --app APP
    Try the exact unfinished candidate once after fixing the cause.
    This is unavailable during an interrupted rollback or restoration.

  A failed first installation has no verified image to restore. Choose
  replace or retry. If installation stopped before recording any attempt,
  see hive help rollout for checking the installed files and --refresh.

  Recovery keeps automatic updates paused. Check the saved release, verify
  health and test the app's behavior before lifting the pause.

After a regression in a verified build
  Pause competing deployments. Check that the old build can read today's
  data. Hive keeps one previous verified image. Save previousDigest first.
  Use the same full sha256: digest for rollback and verification.

  hive release status --app APP --json   Find the previous digest

  Once you have verified compatibility, restore and check that release.
  hive release rollback --app APP --release-digest DIGEST
  hive wait --app APP --release-digest DIGEST

  If you lost the reply, check the saved record, history and live state.
  When the original target is already verified and held, repeating that
  exact rollback verifies it without restarting. Never substitute a new
  previousDigest after the rollback.

  Rollback pauses automatic checks and rejects the image you left. A
  second rollback cannot restore it. Use hive release retry --help to
  choose an exact rejected build or hive release resume --help to let
  automatic checks install a different one. Test the failed feature first.

After a regression in an unmanaged app
  Stop competing publishers. Pin Image= to the good repository and digest
  and remove AutoUpdate=. Use the reviewed app rollout in hive help rollout
  for each change. Verify the good digest. When the registry tag is fixed,
  return to the tag with Pull=always and AutoUpdate= absent. Otherwise a
  cached bad image can return. Verify the fixed digest. On failure return
  to the good pin. On success remove Pull=always and choose an update
  policy in hive.conf. Verify again before resuming publication.

If an image cannot be verified after a pull
  A healthy app may still be using its last verified image. Inspect the
  release and check for pending work first. If the running app is verified,
  pause automatic updates and keep it running. Check free space, storage
  errors, backups and other apps in the same zone. Preserve the release
  record and local images. Rehearse recovery on a disposable replacement
  before attempting repairs. A volume inventory cannot verify image layers.

Leave release management
  Pause an automatic app. Copy the full pin field from the saved record.

  hive release status --app APP --json

  Set Image= to that exact pin. For an owner-built image use the full
  image ID and add Pull=never in [Container]. The zone must still have
  the image. For registry images, apply can fetch a missing pin by digest.
  Remove [updates], leave AutoUpdate= absent and keep the startup checks.

  hive apply --app APP --dry-run   Review the pin transition
  hive apply --app APP             Install the pin after review
  hive diagnose --app APP          Verify the app and test it separately
  hive release retire --app APP    Check the running pin and archive the record

  Images and volumes remain. A retired record cannot restore old targets
  or rejections. To return to the same registry from a digest pin, restore
  the tag and policy together. The verified pin starts on hold.

  To switch from a local ID to a registry, first set the registry tag
  and Pull=always without [updates]. Apply and verify that build. Then
  remove Pull=always, set the policy and apply again to adopt it.

  Removing an app alone keeps its record. Reusing the same zone, app and
  source reuses its decisions. Retire before changing the source. Restore
  a removed app's original declaration if needed to retire it.
`
