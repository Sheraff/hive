package cli

const helpRelease = `hive release ACTION [options]

  status      See saved images, update rules and unfinished attempts
  update      Install one image or check for automatic updates
  rollback    Restore the previous image and pause updates
  retry       Try a skipped or interrupted image once

Control automatic updates
  hold        Pause automatic updates
  resume      Allow future checks without deploying anything now

Resolve an interrupted deployment
  restore     Start the saved recovery image
  replace     Try a corrected build

Leave release management
  retire      Archive the record after pinning the verified image

Use hive release ACTION --help for requirements and examples.
Use hive status --app APP to see what is running now.
`

const helpReleaseStatus = `hive release status (--app APP | --zone ZONE) [--json]

Read Hive's saved release record. Check the last verified image, the
previous one, skipped images, update policy and any unfinished deployment.
With --zone, review all installed apps, including those without a Hive
update policy. This command does not change apps or test their health.

Compare the saved release with the running container.
  hive status --app APP

Check how recent deployments ended.
  hive history --app APP

A deployment can continue after a disconnect. Wait for any active attempt
to finish. If it was interrupted, see hive help releases before choosing
what to start.
`

const helpReleaseUpdate = `hive release update --app APP [--dry-run [--config DIR]] [--json]
hive release update --zone ZONE [--dry-run [--config DIR]] [--json]
hive release update --all [--dry-run [--config DIR]] [--json]

One app
  Try the latest image for the configured tag, even if you paused updates
  or chose to update by hand. A pause stays in place. If startup fails,
  you decide what to run next. For a local image, rebuild the same tag
  in the owner's Podman store first. A preview shows the local image ID.
  The update reads the tag again.

One zone or the whole host
  Check apps set to update automatically. Hive leaves paused apps alone.
  After a confirmed startup failure, Hive tries to restore the last
  verified image. The update exits with 1 even after a successful
  restoration. After successful checks, --all also removes unused,
  untagged images in idle managed zones.

--dry-run lists the apps selected by your configuration. Use --config DIR
to preview a different folder. A preview does not check the registry,
installed units, pauses or rejected images.

Hive skips images that failed to start or that you rolled back.
  hive release retry --help       Learn how to try a skipped image once
  hive release status --app APP   Check the saved result before retrying
`

const helpReleaseHold = `hive release hold --app APP [--json]

Pause automatic updates for this app. The verified image still starts
normally. You can still update it by hand. Only apps configured for
automatic updates can be paused.

Confirm the pause and check the saved image.
  hive release status --app APP

See what happens when you lift the pause.
  hive release resume --help
`

const helpReleaseResume = `hive release resume --app APP [--json]

Allow automatic updates again. This command checks the running image
and lifts the pause. It does not install an image now.

Hive continues to skip images that failed to start or that you
rolled back. The next automatic check can install a different image.

The app must be healthy and configured for automatic updates.
If an earlier deployment is unfinished, inspect it first.
  hive release status --app APP

Learn how to try a skipped image once.
  hive release retry --help
`

const helpReleaseRetry = `hive release retry --app APP [--release-digest DIGEST] [--json]

Try the most recently rejected image once, even while paused. To choose
an older rejection, give its full sha256: digest. Hive uses the exact local
image or pulls a registry image by digest. For a local build the exact
image must still be available. Retry never follows a moving tag.

Check the saved images and resolve the cause of the failure first.
  hive release status --app APP

Try a specific image. This can interrupt the app and change data.
  hive release retry --app APP --release-digest DIGEST

Only a successful retry clears that rejection. Any pause stays in place.
Verify the release and its health.
  hive wait --app APP --release-digest DIGEST

During recovery only the unfinished candidate can be retried. After an
interrupted rollback or restoration, see hive help releases instead.
`

const helpReleaseRollback = `hive release rollback --app APP [--release-digest DIGEST] [--json]

Start the previous verified image from local storage. Hive pauses
automatic updates and skips the image you just left. A second
rollback cannot bring that image back.

Check data compatibility first. Changing the image cannot undo
writes or database migrations.

Find the previous release and save its full digest.
  hive release status --app APP

Restore that specific release.
  hive release rollback --app APP --release-digest DIGEST

If the reply is lost, check the saved state and wait for any active
attempt to finish. Repeating the same digest is safe if the release
is already restored and held.

Verify that release is running and healthy.
  hive wait --app APP --release-digest DIGEST
`

const helpReleaseRestore = `hive release restore --app APP [--json]

Resolve an interrupted deployment by starting the saved recovery image
from local storage. For an interrupted rollback, this is the intended
rollback target. A first installation has no verified image to restore.

Check the recovery target and save its digest. Wait for any active
attempt to finish. Confirm that the old code can read the current data.
  hive release status --app APP

Restoration keeps automatic updates paused. Writes and migrations remain.
Verify the restored image and test the app's behavior separately.
  hive wait --app APP --release-digest DIGEST

If the old code is unsafe, see hive release replace --help.
`

const helpReleaseReplace = `hive release replace --app APP [--json]

Resolve an interrupted deployment by trying a corrected image from the
configured tag. Hive can do this without starting older code first.
The new build must differ from the recovery target and any rejected image.

Confirm the interruption and review which images Hive will skip.
  hive release status --app APP

For a local build, rebuild the fix under the same tag as the owner.
Check its image ID before replacing. The command reads the tag again.
  hive release update --app APP --dry-run

After replacement, compare the saved pin with that image ID and verify
the zone's saved release digest. Copy currentDigest from release status.
  hive release status --app APP --json
  hive wait --app APP --release-digest DIGEST

For a registry image, confirm the tag points to the fix before replacing.
Verify the publisher's image digest afterward. Automatic updates stay paused.
  hive wait --app APP --digest DIGEST

To try the same failed build again, see hive release retry --help.
`

const helpReleaseRetire = `hive release retire --app APP [--json]

Leave release management after pinning the app to its verified image.
Hive checks the running pin and archives the release record. Local images
and volumes remain. Earlier rollback targets and rejections will no longer
apply if you enroll the app again.

Before retiring, copy the exact pin from the saved record.
  hive release status --app APP --json

Set Image= to that pin. For a local build the pin is the 64-character
image ID and you must also set Pull=never in [Container].
Remove [updates] and leave AutoUpdate= absent.
Review and apply the change, then verify the app before retiring.
  hive help releases   Follow the steps for pinning and retirement
`
