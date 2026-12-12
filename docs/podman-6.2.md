# Revisit automatic updates on Podman 6.2

Hive uses one named systemd user unit per [release](recovery.md). This works
with Debian 13's Podman 5.4.2. Podman stores and runs the images. Quadlet
defines the unit and systemd waits for startup. Hive decides which build is
eligible and requests the restart. On a confirmed automatic startup failure,
Hive cancels any queued restart, selects the verified build and asks systemd
to start it. The operator decides what to do after an interruption.

## What could get simpler

[Podman 6.2.1's auto-update command](https://docs.podman.io/en/v6.2.1/markdown/podman-auto-update.1.html)
can filter containers by name. When the base system has this capability,
try delegating **the automatic restart and its startup fallback** to
Podman. Keep one implementation in the release build.

1. For automatic units, try `AutoUpdate=local` with a separate local image
   name per app. After Hive has selected and retained the eligible images,
   run `podman auto-update --filter 'name=^notes$'` as the zone user. Require
   a result for exactly the requested container. Test failure and rollback
   as well as a successful restart.
2. Keep the startup health gate. Adapt the one-use start permission so
   Podman can also start the verified fallback for this automatic attempt.
   Once the writer has gone away, neither image may get a fresh trial.
3. Keep explicit owner updates on the named path. They must be able to
   stop after a failed migration without starting older code. Manual apps
   must stay out of automatic checks.
4. Only remove the automatic stop, restore and start sequence once the
   filtered path passes the same tests. Keep the release record, exact
   image checks, rejection list, holds and explicit interruption recovery.

Filtering by name solves only part of the problem. A registry tag belongs
to the whole rootless image store. In a guest with two apps using the same
source, a filtered registry update restarted only the named app, but its
sibling picked up the new image on a later restart. Separate local boot
names kept both apps independent. On 5.4.2 the unfiltered local update
also encountered an unfinished automatic sibling. A preview cannot keep
another operation from changing the store afterward.

## Evidence to repeat on the target package

These are observations from disposable Debian 13 amd64 guests on
2026-12-12. The comparison used small prototypes, a private test registry,
two HTTP apps and synthetic data. It did not upgrade an installed Hive host.

* Both the named path on 5.4.2 and 6.2.1 and the filtered path on 6.2.1
  handled startup timeouts, an immediate crash, a missing executable, a
  delayed exit, exact offline retry, manual startup failure and an
  interrupted sibling. The first named prototype let a queued systemd
  restart consume the fallback permission. Stopping before selecting the
  fallback fixed it. The prototypes shared almost all policy and verification
  code. The benefit of filtering is delegating that restart ordering.
* The third-party 6.2.1 package set tested with APT overlapped the installed
  configuration package at `/etc/containers/policy.json`. A simulated
  upgrade missed the conflict. The new defaults also selected unwritable
  system storage for rootless users. Verify the actual packages and
  per-user storage paths on a copy. Debian packaging may change.
* With those issues accounted for, private routes, named volumes, zone
  networking, 38 Hive checks, normal reboot and a subsequent update worked.
  Check `hive apply --all --dry-run` too. The new `libpod-healthcheck-…` units
  appeared as unexpected drift. Recognize only the generated units that
  belong to the managed containers.
* Two upgraded 5.x stores showed damaged layers after abrupt guest resets
  during deployment. A working old app concealed a failed subsequent pull.
  A 5.4.2 control and a fresh 6.2.1 store passed. The cause was unresolved.
  Re-fetching exact images preserved the test volume and passed a repeat
  reset. Rehearse on representative copies, verify independent data backups,
  and test the next pull and launch after a reset before migrating a host.
* A single-platform OCI archive worked offline in a fresh store. With a
  multi-platform index, transfer preserved the platform image ID and
  manifest, but the running container reported the platform digest instead
  of the original index. A later pull of that index did not restore the
  observed digest in the populated store. Test both `hive wait --app APP --digest DIGEST`
  and `hive wait --app APP --release-digest DIGEST`. Do not equate an image ID with proof
  of which registry index was published.

Rerun the [VM tests](development.md) for shared tags, interrupted trials,
double resets, indexed images, rights, signals, the timer and retention.
Exercise the [manual migration example](../examples/recovery-policy/README.md)
and the [binary transition](../test/recovery/README.md) with the actual
client, service, package versions and an isolated copy of the old store.
