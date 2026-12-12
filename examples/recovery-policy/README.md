# A failed update after a data migration

Run `examples/recovery-policy/test-vm.sh` with the
[VM prerequisites](../inngest/README.md#run-the-integration-test).
It builds Hive from this checkout and uses a disposable Debian guest, a
local TLS registry, private HTTPS routes, a simulated tailnet and a named
volume with a synthetic schema marker. It exercises the installed CLI,
service and timer without a second implementation of update policy.

The [guest scenario](scenario.sh) creates two apps in one zone.

* **Notes uses automatic updates.** A bad startup restores the first
  build. The next timer tick skips the rejected build and preserves the
  container ID. A new build succeeds. With the registry offline the
  operator rolls back to the first build. The hold survives a reboot.
  Resume permits a later build and skips the one the operator rejected.
* **Reader uses manual updates.** An available build stays out of the
  timer's checks. When the owner tries it, it writes a new schema marker
  before failing health. The first build cannot read the new marker.
  After reboot Reader stays down, even when a fixed build becomes available.
  The owner explicitly runs `hive release replace --app reader`. The corrected
  build verifies the migrated marker and serves the private client.

The test checks HTTPS, startup, data and zone isolation. It models an
incompatible schema with a file. Real migrations need application-specific
backups and recovery tests.

For the other failure points, run the focused integration tests from the
repository root.

```sh
go test -tags vm -timeout 20m -count=1 -run '^TestRelease(DoubleReset|RecordFull|SharedTag)$' ./test/vm
```

These cover interruption during rollback and restoration, a successful
startup with no space to commit, and distinct builds of a shared tag.
See [application updates and recovery](../../docs/recovery.md).
