# Internal feed and indexer

Run the following command at the Hive repository root on a development
host with [the VM harness](../../test/vm/vm.sh) and KVM.

```sh
go test -tags vm -count=1 -v -run '^TestCatalog$' ./test/vm
```

The [test](../../test/vm/catalog_test.go) builds the
[worker](indexer) and a versioned BusyBox HTTP feed in a disposable
Debian guest. The feed image comes from the existing
[registry fixture](../../test/vm/registry). The guest registry is local
to the test. The first run may need public downloads for the VM, registry
binary and BusyBox.

The worker fetches `http://feed:8080/version`, retries on
failure and writes the most recently fetched version to a named volume.
Its health check compares the stored version with the live feed.
`/state/paused` simulates a stuck indexer.

The test deploys alongside two unrelated apps. It checks access from a
peer, denial by name and address from a standalone app and a second zone,
and the limited response seen by a real updater container. It rejects a
sibling edit between preview and apply. It then pauses and recovers the
worker, replaces the feed image and verifies the index changes without a
worker restart. After reboot it removes the pair, checks that the bridge
has gone and confirms the existing apps and worker volume remain.

## Deploy the pair

For a target with an existing `apps` zone, substitute your images for
the fixture names. Start with the feed. Its image needs `wget` for the
generated health check. Review the [zone network](../../docs/reference.md#zone-networks)
first. All participants can reach each other's listening ports directly,
including any other apps already on that bridge.

```sh
hive new --app feed --zone apps --zone-network \
  --image registry.example/feed:main --port 8080 --health /version
hive list --zone apps
hive validate
hive apply --zone apps --dry-run
```

Creating a shared bridge can affect other apps in the zone. Review every
action and stop on unrelated changes. Apply with `hive apply --zone apps`.
If the bridge was already installed, replace `--zone apps` with `--app feed` on both the
preview and apply instead. Confirm `hive status --app feed` reports healthy.

Add the indexer only after the feed is installed. Neither app publishes
a port on the host. `--after feed` adds systemd `Wants=` and `After=`.
The indexer waits for the feed's startup attempt, then can start even
if the attempt failed. The worker retries until the feed responds.

```sh
hive new --app indexer --zone apps --zone-network --after feed \
  --image registry.example/indexer:main --health-command 'sh /indexer check' \
  --volume /state
hive validate
hive storage --app indexer --live
hive apply --app indexer --dry-run --require-new-volume indexer-state
```

Check the whole plan and make sure the volume is absent. Keep the
reviewed checkout fixed. Use both guards for the first apply.

```sh
hive apply --app indexer --require-new-volume indexer-state
hive status --app indexer
hive shell --app feed -- wget -qO- http://127.0.0.1:8080/version
hive shell --app indexer -- cat /state/version
```

Compare both versions after the indexer catches up. For a later change
to either app, scope the apply to that app and omit the first-use volume
requirement. For simultaneous edits review the full plan. The apps can
run different versions during rollout. Keep their interface compatible.
