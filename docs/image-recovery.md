# Recover an unmanaged app with a registry pin

For apps with an automatic or manual update policy, use
[local recovery and rollback](recovery.md). This procedure covers apps
that have no Hive release record.

Use this for a single image in an existing zone. If the app changed its schema, files or external state, first determine whether the old code can still use that state. Back up or restore data separately. Stop here if the compatibility question is unresolved. A container that passes its health check can still damage data.

## Find out what changed

```sh
hive status --app notes --json
hive history --app notes -n 10
hive logs --app notes --since=-30m
hive diagnose --app notes
```

Record the running image digest and the full revision, when available. Compare the digest with a trusted publishing job. History is an observation after each update. A rollback row identifies the restored build. Manual config changes, including pins, do not add history rows. An image ID in history cannot substitute for a registry digest. Capture the good digest **before** a rollout and retain the image in the registry.

An unmanaged app has no Hive startup fallback or retained release.
The Hive timer and notifications skip it. A tagged app can still start
from a stale local tag at its next restart.

## Pin a specific good build

1. Confirm the repository still serves the known-good digest and the zone can pull it. A successful machine-wide check can prune dangling images. This procedure needs registry access unless the exact image is already available locally.
2. Start from the deployed config and inspect the whole diff. In the app's `[Container]` section replace `Image=ghcr.io/team/notes:main` with `Image=ghcr.io/team/notes@sha256:…`, using the full digest. Remove `AutoUpdate=registry`. Check for custom update labels and pull directives. The example assumes a stock Hive scaffold.
3. Set `GOOD_DIGEST` to the complete `sha256:` value. Preview, review the plan, then apply as owner with the same guard.

```sh
hive validate
hive apply --app notes --dry-run
# After review
hive apply --app notes
hive wait --app notes --digest "$GOOD_DIGEST" --timeout 120s
hive diagnose --app notes
```

Check the actual feature from a client. Commit the pin. The pinned app is no longer following registry changes. Other apps continue updating. A config apply can interrupt service. It has no automatic image fallback if the selected build fails to start.

## Resume automatic updates

**Restoring the old tag can serve the regression again.** In a guest, build B passed startup but needed reverting. We pinned A, published fixed C, and confirmed a timer tick left A alone. Simply restoring `:main` then started the cached B even though the registry served C. An unmanaged tag receives no Hive checks to correct this.

Allow a maintenance window and drain traffic if an unverified start would put users at risk. For the tested two-stage recovery, keep publishers paused and verify the tag points to the reviewed fixed digest before proceeding. Check registry availability first. Keep the known-good pin ready. If the tag cannot be held steady, stay pinned or move to the fixed digest directly.

1. Restore the normal tagged `Image=` line. Leave automatic updates off. Add `Pull=always` in `[Container]` for this change only. The next start now depends on registry availability. Preview and apply as above, then run `hive wait --app notes --digest "$FIXED_DIGEST"` with the reviewed digest. Verify the app from a client. If the digest differs or startup fails, stop and reapply the known-good pin with the same guard. A concurrent push could serve an unintended image before verification.
2. After verifying the fixed build, remove `Pull=always` and keep `AutoUpdate=` absent. To enable Hive checks, [enroll the app](recovery.md#enable-it) with `policy = automatic`. To keep the tag unmanaged, omit `[updates]`. Repeat the scoped preview, review, apply and exact verification. This can cause a second restart. Commit the final config, then allow publishing again.

Leaving a forced pull in place makes restarts depend on the registry and can undermine startup rollback. An interruption can leave the temporary policy installed. Inspect the machine and preview again before retrying.

If you intend to use Hive's release management, you can also
[enroll an existing pin](recovery.md#enable-it) and review the new build
while the pin is held. This avoids starting the cached mutable tag.
