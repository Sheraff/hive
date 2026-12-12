# Delegating actions from a Hive container

Assume someone controls the dashboard process and can send **any** request it can send. What can they actually change?

The test gives the [dashboard](../dashboard/README.md) real authority inside a disposable Debian VM. It runs the [caller](vm/caller.py) inside the container as its normal UID, using Hive's shell to start it. The caller has no owner credentials. A second container in its zone and a third in another zone try the same requests. The browser has no action routes.

## What to grant

| Needed action | Recommendation | Remaining authority if the caller is compromised |
|---|---|---|
| Restart a specific Hive app | Extend Hive's existing rights with an exact operation and target zone/app | Can interrupt that app repeatedly and bring it back during maintenance |
| Operate one non-Hive service | A dedicated Unix socket whose unprivileged handler has only the required host permission | Can trigger the permitted operation. An unavailable or busy handler can delay legitimate requests |
| Reach a device with its own adequately scoped API | Grant a destination only if all operations reachable with the caller's credentials are acceptable | Can exercise every accessible operation on that endpoint and keep an established connection open |

**The principal is the zone.** Both dashboard and peer used the same mapped UID. The kernel cannot identify the app from this UID. A socket mount limits normal reachability. A read-only mount still permits sending requests. Put the control-capable process in its own zone if its neighbors should have no authority. The deliberately over-permitted peer in this test demonstrates the consequence of sharing a zone.

## Run the experiment

From the Hive checkout, with the [VM prerequisites](../inngest/README.md#run-the-integration-test) and GNU patch installed, run

```sh
CHECK_NATIVE=1 examples/control/test-vm.sh
```

[The build script](native/build.sh) copies the current Hive sources into a temporary directory, applies [the experimental patch](native/restart.patch), runs optional [tests](native/restart_test.go.in) and builds a binary only for this VM. To check the patch and build without starting a guest, run `tmp=$(mktemp -d)` and `CHECK_NATIVE=1 bash examples/control/native/build.sh "$PWD" "$tmp/hive"` from the checkout root. The patch is tied to this source tree. Review it after changes to Hive’s rights, service routing or restart logic. Only the VM runs the [fixture setup](vm/prepare.sh), service installation and firewall experiment. The VM is discarded afterwards.

### Three experiments on 2026-12-12

1. **Network grant.** A simulated light accepts two operations on one TCP port. Both callers in the permitted zone could operate it. The other zone could not. The test switched the light on, withdrew the rule, and switched it off over the open connection. New connections were blocked. A port grant alone cannot express “may switch it on only”.
2. **Host socket.** The [broker](host/broker.py) gets the caller UID from the kernel, maps it to the monitoring zone and checks the host policy after receiving the request. It accepts exactly one message on a Unix sequenced-packet socket. Even the other zone receives the mount in this test. It was denied. Removing the permission after connection and before sending the message also denied the action. The service runs under a dedicated account. A [polkit rule](host/49-demo-control.rules) let that account restart the harmless `demo-target.service`. Direct attempts by the account to stop it or restart its neighbor failed. The first restart changed the unit's systemd invocation ID. Immediate repeats returned `busy` and left that ID unchanged.
3. **Hive socket.** The experimental build accepts the following declaration for all members of the calling zone, with the usual socket directory mount. It deliberately keeps the owner's normal restart path separate.

```ini
[rights]
may = restart:visitor/web
```

The test calls `POST /v1/restart?app=web`. Hive checks the installed right and actual target zone under the same gate used for configuration changes. It returns an empty 204 on verified success. The invocation ID of `web.service` changed and the neighboring unit's ID stayed the same. A different target, duplicate app query, update, status, logs, shell and apply were denied. Replacing the grant with the same app name in a different zone denied the old action on the **same open HTTP connection** after apply. The unit test also removes the right entirely. A failed operation gives the caller no owner log stream. The service journal records the requesting zone and result.

The first version serialized requests, yet two consecutive requests by the dashboard and its peer both restarted the app. The revised patch returns 409 for overlapping delegated requests and 429 for a repeat within 15 seconds of completion, shared across callers of that target. The test checks the peer's 429 and the unchanged invocation ID. The host broker uses a separate 15-second cooldown from dispatch. Both limits are in memory. Those intervals make the test practical and need tuning for a real service.

After reboot, the same-zone peer exercises both actions and the other zone remains denied. The [VM checks](vm/check.py) finish with `hive check` and an empty dry run.

## Where the risk remains

- In a separate VM check, **both restart paths started a stopped service**. If an operator needs to keep it down, withdraw authority before maintenance or design an operation that refuses an inactive target. A service's own dependencies and startup hooks also run with its normal privileges.
- Revocation prevents new decisions. Already dispatched work can finish. A lost reply leaves the result uncertain. Check the target before retrying. Cooldowns slow repeated disruption but do not prevent it.
- The prototype accepts a syntactically valid grant to an absent app. It takes effect if that name appears in the specified zone. For real use, reject unresolved targets at apply time and review grants when reusing names. The prototype serializes all delegated restarts. It reserves the target zone against competing updates. An ordinary owner restart can still overlap.
- The broker uses Hive's current UID ranges and a root-owned policy file. It handles one request at a time. A slow client can delay others. The test deliberately exposes the socket to additional callers. Restrict its visibility in a real installation. A production policy must also cover zone removal and UID reuse.
- Authorizing a container says nothing about the human at the browser. If automatic or malicious use of an action is unacceptable, keep it out of the dashboard's standing permissions. A separate authority must verify the human and the specific action and target, with confirmation where warranted. A confirmation button implemented only inside a compromised dashboard offers no such guarantee.

The experiment proves feasibility. Only the temporary test build accepts scoped restarts. No new user-facing control endpoint, sign-in flow or general-purpose privilege broker is part of this change.
