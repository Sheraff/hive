# Developing Hive

## Build and test

Use Go 1.27.5 as specified in [go.mod](../go.mod). The module uses the standard library, `golang.org/x/sys` and `golang.org/x/term`. The basic tests need local Unix sockets. They use synthetic accounts and files.

```sh
go build -o hive .
go vet -tags vm ./...
go test ./...
go test -race ./...      # before a commit that touches the service: it does several things at once
```

Golden files hold every file hive would install (`internal/plan/testdata/golden/`) and what the dry run prints (`internal/cli/testdata/`, `internal/diff/testdata/`). After a change that is meant to alter them:

```sh
go test ./internal/plan ./internal/diff ./internal/cli ./internal/look ./internal/service -update    # then read the diff before committing it
```

Only these packages have the flag, so it cannot be given to `./...`. `internal/proxy` has it too, for what Caddy answered about the tests' files (`internal/proxy/testdata/caddy/`): there it asks the installed Caddy again.

The tests above change nothing and need no rights. The tests that change a machine run in a throwaway virtual machine, see "The virtual machine" below.

The CLI and the socket service share [typed host operations](../internal/reconcile/). Command-line parsing stays in the client. A preview emits a summary of the planned changes. The executor alone runs native validation and writes config or host state. The service authenticates callers and serializes changes. Changes to the host plan must preserve those boundaries.

## Terminal rendering

Use the [shared renderers](../internal/look/terminal.go) for headings,
outcomes, fields, warnings and suggestions. Keep facts and exit codes
independent of layout. Test a narrow terminal with and without color
as well as the plain output.

The CLI selects the layout for each writer. When the service renders
progress for an operation, the CLI sends that choice in optional
[terminal headers](../internal/wire/wire.go). Without a hint, a stream
uses plain text. JSON results, deployment signals, logs and shell
sessions ignore these hints. Keep commands and raw output intact.

## Draft a config offline

Build the CLI from the repository root with `go build -o hive .`. For
isolated development, use `--offline --config DIR` on **every** command.
Hive reads no installed settings or accounts and skips Caddy and the
service. This mode supports `list`, `ports`, `storage`, `new`, `share` and
`validate`. For release operations it supports only previews, such as
`hive release update --all --dry-run --offline --config DIR`. Even an apply
preview requires a target host.

Try the bundled fixture without writing to it.

```sh
./hive --offline --help
./hive validate --offline --config testdata/basic
./hive ports --zone shared --offline --config testdata/basic
./hive new --app notes --zone shared --image ghcr.io/team/notes:main \
  --port 3100 --host notes.example.com --offline --config testdata/basic --dry-run
```

To edit a draft, point `--config` at a **copy** of the whole folder
containing `Caddyfile` and `zones/`. Paths may be absolute or relative.
The following example assumes a copy at `./config`.

```sh
./hive ports --zone shared --offline --config ./config --next
./hive new --app notes --zone shared --offline --config ./config \
  --image ghcr.io/team/notes:main --port 3100 --host notes.home.example.com --private
./hive validate --offline --config ./config --json
./hive list --zone shared --offline --config ./config
./hive storage --app notes --offline --config ./config
./hive release update --zone shared --dry-run --offline --config ./config
```

`new` and `share` write to the named folder. Add `--dry-run` to print the proposed files instead. Offline, `new --host` adds `import hive_internal` unless you explicitly request `--private`. Hive can flag missing snippet declarations in the draft. Only the target can check [Caddy's interpretation](reference.md#internal-paths-on-public-sites) and private suffixes.

Hive checks file structure, declarations and port conflicts. Published ports imply the zone's block. A zone without published ports gets a provisional ID in name order. Existing accounts on the target can change or prevent these assignments.

### Move a draft to the target

For an untouched scaffold, rerun the same `hive new` command on the
target with the app options, including `--private`. Omit `--offline` and
`--config`. Try `--dry-run` first. Hive can then select a host port using
the target accounts, and check the target declarations for conflicts.

For a customized draft, run `hive ports --zone shared` on the **unchanged**
target before copying. A lower `--next` number is fine if your draft's
port is still free in the right block. If the port is taken or outside
the block, use the number from `hive ports --zone shared --next` in both files.
With host port 20401 and container port 3100, the relevant lines are

```text
notes.container    PublishPort=127.0.0.1:20401:3100
proxy.caddy        reverse_proxy 127.0.0.1:20401
```

Leave both health probes at 3100. Avoid global replacements. Review the
whole change, including the private guard, zone membership and storage
claims. Copy only the reviewed additions. If you already copied a broken
draft, move just those additions aside before asking for a free port.

Check validation notes. Hive can flag inconsistent ports on simple
generated routes. A successful check alone cannot tell you that a route
reaches the intended app. Confirm the response through its actual URL.

Offline success leaves Caddy routes and private hostnames unchecked. Once the draft is in the target's configured folder, run `hive validate` and `hive apply --app notes --dry-run` there. For a new zone or bridge use `hive apply --zone shared --dry-run`. Review host-wide changes separately. An explicit `--config` alone still uses the local machine's settings and accounts. A real apply always uses the installed config path.

## Focused integration tests

Start with the affected package. For changes to CLI help and usage messages, check the examples and argument handling without starting a guest.

```sh
go test ./internal/cli -run 'Help|Usage|ShellPreservesFlags'
```

For changes to host behavior, pick a matching workflow on a development machine with the [VM prerequisites](#vm-prerequisites-and-test-data). For example, check recovery decisions locally before exercising startup failures in a disposable Debian guest.

```sh
go test -count=1 ./internal/recovery
go test -tags vm -count=1 -v -run '^TestReleaseStartupFailures$' ./test/vm
```

For a failure like `TestRegistry/a_good_image_and_a_broken_one,_in_both_orders`, copy the name before the first slash. Each step depends on earlier steps on the same guest. A subtest filter can skip its setup. Anchor the name at both ends to exclude `TestRegistryMeanwhile`. Keep any opt-in settings and timeout from the original command.

```sh
go test -tags vm -count=1 -v -run '^TestRegistry$' ./test/vm
```

To check diagnosis and live storage together, select both scenarios. They run in parallel when two guest slots are available.

```sh
go test -tags vm -count=1 -v -run '^(TestDiagnosis|TestLiveStorage)$' ./test/vm
```

For backup changes, pick the tests that cover the affected formats, policy,
protocol or service. Use the [backup and restore drill](../test/recovery/inputs.md)
for changes to recovery and the [streamed capture drill](../test/recovery/stream-capture/README.md)
for changes to the receiver protocol or buffering.

For Podman image exports, run the focused scratch test in a guest with
enough memory for the RAM path. It shrinks the private tmpfs to force a
disk retry for large OCI and Docker images while a small image still fits.
It also tests low memory and a hidden mount, then verifies each generation
offline.

```sh
HIVE_VM_MEMORY_MB=4096 go test -tags vm -count=1 -v -timeout 30m -run '^TestImageScratch$' ./test/vm
```

The ordinary tests include the [schema 2 compatibility check](../internal/backup/compatibility_test.go).
It uses a fixed synthetic manifest, receipt and configuration from the
format in `e95c983`. No images or app data are stored. Keep the fixture
unchanged when editing Hive. If the check fails, check the
[stored types](../internal/backup/schema2.go), config digest and store
IDs before publishing. See the [compatibility commitment](backup.md#compatibility).
To exercise the CLI with a local Restic dump, run the optional
[stream test](../test/recovery/stream-verify/README.md#reproduce).

```sh
go test ./internal/backup ./internal/portable ./internal/imagearchive ./internal/zonevol \
  ./internal/config ./internal/cli ./internal/wire ./internal/client ./internal/service ./internal/execute
bash examples/backup-inventory/test.sh
go test -tags vm -count=1 -v -timeout 45m -run '^(TestBackup|TestBackupDrills)$' ./test/vm
```

For a quick check of broken config, missing config and rejected native preflight, use `-run '^TestDiagnosis$'`. With a cached base image this took about 24 seconds once a guest slot was available on the test host. `TestNewApp` creates a real HTTP app, exercises a zone update and verifies rollback.

## Short integration run

For a change that spans the CLI and service, use eight complete scenarios. With a cached base image and eight slots on the test host, this command took about 87 seconds including guest startup and cleanup.

```sh
HIVE_VM_MACHINES=8 go test -tags vm -short -v -count=1 -timeout 30m -parallel 8 ./test/vm
```

Lower both limits together on a smaller host, or omit both to use the defaults based on available memory and CPU. The short run covers setup, diagnosis, live storage, interruption before the first reload, the deploy receiver, manual releases, shared tags and failed startups. It keeps the regular health and isolation checks. Omit `-short` to select other scenarios with `-run`.

## Full integration runs

```sh
HIVE_VM_MACHINES=2 go test -tags vm -parallel 2 -count=1 -v -timeout 90m ./test/vm
test/recovery/inputs.sh
test/recovery/run.sh
test/recovery/run.sh postgres
test/recovery/guarded.sh
```

Match `-parallel` to `HIVE_VM_MACHINES` so Go excludes the wait for a slot from each test's duration. Otherwise that wait can add minutes to a short test. The verbose `VM` line separates time queued at both limits from time running, including startup and cleanup. Both limits apply per invocation. Concurrent runs compete for the same host resources.

Allow roughly half an hour for the regular VM suite with two concurrent guests on the test host. Use a longer timeout on a slower machine. Regular runs skip the opt-in load, release and previous-binary drills. Use the workload commands below for the first two. The [recovery drill](../test/recovery/README.md) covers upgrade, downgrade, replacement and reboot. For the last three commands use a full clone or supply a compatible baseline via `HIVE_TEST_PREVIOUS`. Each [example](../examples/) has its own instructions. Keep real data and credentials out of every guest.

## Before release

Count the tests already run during development. Compare the candidate with
the tested code and rerun only the checks affected by later edits. A commit
or a release build from the same source does not by itself warrant another
VM run. Use the full suite when changes span the system or coverage is
unclear. Choose separate recovery drills for risks the earlier runs missed.

At deployment, [verify the build and service](automation.md#verify-an-upgrade),
review the host preview and check app health after the switch.

## The virtual machine

hive is tested for real in a fresh Debian 13 machine under QEMU, started for the test and thrown away after it. Needed on the machine that runs the tests: `qemu-system-x86`, `qemu-utils`, and membership of the group `kvm`.

```sh
go test -tags vm -list . ./test/vm
go test -tags vm -v -count=1 -run 'TestReboot$' ./test/vm
test/vm/vm.sh    # manual guest commands
python3 test/vm/check_stop.py    # stop an unreaped test child without booting a guest
```

Every scenario runs on a separate guest. A failure ends its own sequence. A guest defaults to two virtual CPUs and 2 GiB of RAM. Use `HIVE_VM_MACHINES` to cap concurrent guests. See [the harness documentation](../test/vm/doc.go) for tracing and keeping a failed guest.

| Focus | Tests |
|---|---|
| Setup, edits, memory and boot | `TestHive`, `TestChange`, `TestReboot` |
| Networking, proxy and private sites | `TestNetwork`, `TestZoneNetwork`, `TestPrivateDraft`, `TestPrivateSuffixes` |
| Related services and zone restarts | `TestZoneRestart`, `TestCatalog`, `TestReadingRollout`, `TestGuardedCatalog` |
| Interrupted work | `TestInterruptedApply`, `TestInterruptedProxy`, `TestGuardedInterruption`, `TestInterruptedFirstRelease` |
| Release identity and lifecycle | `TestGuardedIndex`, `TestGuardedRecovery`, `TestGuardedTagAdoption`, `TestGuardedExitToNative` |
| Data and retention | `TestLiveStorage`, `TestVolumeContract`, `TestPruneIdentity`, `TestSharePreview` |
| Backup, interruption and recovery on fresh guests | `TestBackup`, `TestBackupDrills` |
| Podman image saves in RAM and disk retries | `TestImageScratch` (set `HIVE_VM_MEMORY_MB=4096`) |
| Streamed backup, receiver failures and offline recovery | [`TestBackupStream`](../test/recovery/stream-capture/README.md) (opt-in) |
| New app and broken config | `TestNewApp`, `TestDiagnosis` |
| Shared folders | `TestFolders`, `TestFoldersChange`, `TestFoldersReboot` |
| Rights | `TestRights`, `TestRightsReboot` |
| Registry and concurrent updates | `TestRegistry`, `TestRegistryMeanwhile` |
| Failed startup and scoped updates | `TestReleaseStartupFailures`, `TestGuardedUpdateOnly` |
| Owner intervention and interrupted releases | `TestManualRelease`, `TestReleaseDoubleReset`, `TestReleaseRecordFull` |
| Release identity and retention | `TestReleaseIndexAdoption`, `TestGuardedIndex`, `TestReleaseSharedTag`, `TestReleaseChurn` |
| Timer interactions | `TestTimer`, `TestTimerApply`, `TestTimerBrokenAskFirst`, `TestTimerBrokenTickFirst` |

To measure an operator session while another zone changes, use the
opt-in workload. Each five-minute round samples a healthy app over HTTPS
every second. It runs overlapping status, diagnosis, inventory, history
and logs commands, and changes an unrelated route and container. It checks
that the app keeps its start time, all requests succeed and Hive's service
process stays up. The guest reports command latency including process
startup and status sampling, plus memory and open file counts. Check these
numbers against the same workload on the same host. They vary with load.

```sh
HIVE_VM_LOAD_ROUNDS=13 go test -tags vm -timeout 80m -count=1 -v -run '^TestOperatorLoad$' ./test/vm
```

Set `HIVE_VM_LOAD_ROUNDS=1 HIVE_VM_LOAD_SMOKE=1` for a 30-second round.
The test skips by default. It checks three synthetic containers, so a
pass says little about a much larger host or an external client.

## Repeat release and failure cycles

```sh
HIVE_VM_RELEASE_ROUNDS=120 go test -tags vm -timeout 105m -count=1 -v -run '^TestReleaseChurn$' ./test/vm
```

The optional test accepts 1 to 120 rounds. Six rounds exercise every
transition. A full guest run takes about an hour. It promotes good builds,
rejects broken ones, verifies automatic restoration and repeated-digest
suppression, and rolls back a passing build every third round. It checks
the digest, revision and HTTP response together. The test pauses the
guest's scheduled timer, runs its service directly between batches and
restarts Hive. It compares retained images and the latest 100 journal
entries with expected releases, including attempted and restored digests.
It checks that the sibling keeps running. Use the timer tests separately
for races with the actual scheduled job.

## VM prerequisites and test data

The first run downloads the official Debian image (checksum pinned in `test/vm/vm.sh`) and prepares a base image with Podman and Caddy (from Caddy's own package repository, one pinned version), a few minutes; both are kept in `~/.cache/hive-vm`. `TestRegistry` needs one more file, which the first run of it downloads the same way and keeps in the same place: the registry program of the distribution project, one release, with the checksum that the project publishes pinned in `test/vm/vm.sh` (`vm.sh registry` prints where it is). The test sends it to its machine; the images of its apps are built in the machine, from the public image that every test app runs. Every run works on a copy-on-write overlay of the base and deletes it. The machine has 2 processors and 2 GB, reaches the outside through QEMU's own user-mode network (`10.0.2.0/24`, where its only DNS server is QEMU's forwarder, `10.0.2.3`), and is reached over SSH on `127.0.0.1` only, with a key made for it. Its test sites have certificates from Caddy's own authority, which the base image is told to trust: hive checks them exactly as it checks any certificate, and no public authority is ever asked.

## How the code is split

"Work out what to do" is kept apart from "do it", so that almost everything is a unit test.

| Package | What it does |
|---|---|
| `internal/zone` | Names and numbers: the name rule, user IDs, sub-IDs, port blocks, which ID a new zone gets |
| `internal/config` | Reads and checks a config folder. Reads files only |
| `internal/assets` | The files that belong to the program, embedded: the zones' firewall table (with a blank where its rules for DNS go, and the block of ports of every zone there can be) and its unit, what every zone is given, the units of hive's service |
| `internal/plan` | From a config, the zones' IDs and the DNS servers of the settings: the desired state, with every file's path, owner, mode and content |
| `internal/state` | Reads the actual state of a machine through one small interface. `Real` reads the system; `Fake` is a machine in memory, for tests |
| `internal/diff` | Desired against actual: the ordered list of changes, the reasons to refuse, the notes |
| `internal/ports` | The port map |
| `internal/proxy` | What Caddy made of the proxy's files: every hostname with its app, the block that refuses, one owner per hostname, the DNS rule for new hostnames, what a private hostname's site must begin with. Reads Caddy's JSON; never Caddy's syntax. `proxytest` stands in for Caddy in tests |
| `internal/secret` | The label that says whether a stored secret is still the owner's file |
| `internal/settings` | `/etc/hive/hive.conf`: reading it, what `hive setup` writes or refuses to change, which nameservers of a `resolv.conf` it takes, how an amount of memory is written, and the optional list of private suffixes |
| `internal/reconcile` | Shared host model, preview, scope guards, apply and pruning operations |
| `internal/backup` | Backup plans from config and live storage, generations of archived stores and images, manifests, receipts and their verification, and the owner's side of a restore |
| `internal/portable` | Store archives, offline verification and import into an empty folder |
| `internal/zonevol` | Rootless namespace and Podman volume checks, helper commands and space estimates |
| `internal/imagearchive` | Offline checks of image archives, including image and layer identities |
| `internal/recovery` | Automatic and manual release records, local image verification, promotion, suppression and rollback |
| `internal/buildinfo` | Fingerprint of the executable in use, including a service still running after replacement |
| `internal/program` | Run short-lived programs with explicit environments, output limits and deadlines |
| `internal/cli` | The command line, the help and the wording of what is printed. Asks the service when there is one |
| `internal/inzone` | How a command is run inside a zone: a transient unit as the zone's user, under what the zone's manager is given |
| `internal/capped` | The writer that keeps what a zone prints up to a limit, for the service and for every program that hive runs to its end |
| `internal/execute` | Carries the changes out, and installs hive itself (`hive setup`). `Real` changes the system; the only package that does |
| `internal/rights` | Who may ask the service for what: one pure function, and the table of what each zone may ask, as an apply writes it and the service reads it |
| `internal/wire` | The protocol between the command and the service: paths, JSON, the frames of a shell |
| `internal/client` | The command's side of the protocol, and the caller's terminal |
| `internal/service` | The service: the socket from systemd, the caller's user ID, one handler per request, one update per zone at a time, exclusive access for apply and prune, and the limits of one caller. `Real` runs commands in zones and stops them; tests give it zones that answer from memory |
| `internal/look` | Reads what systemd and Podman answer (units, containers, measurements, the journal, updates, the kernel's list of sockets) and makes the status picture, the table and the check report. Also the table of `hive list`, whose cells are the status table's. Only reads text |
| `internal/probe` | `hive probe`: tries to reach an address, a name or a path and says how that went in one word, or listens on a port for a moment and says whether anybody reached it. `hive check` runs it inside zones. Also asks a site of the proxy by its name and checks its certificate |
| `internal/statetest` | Tests only: builds fake machines and carries a list of changes out on them |
| `internal/testkit` | Tests only: what the tests of several packages do in the same way (a golden file, two lists of lines, the parts of an output, a config folder of the test's own) |
| `test/vm` | The virtual machine and the tests that run hive for real in it |
