# Open design questions

These are ideas to revisit when a workload needs them. For the features
available today, see the [operator reference](reference.md).

## Deployments

- **Local images.** For a registry-free deployment, try importing a prebuilt
  OCI archive into one zone's rootless Podman store. Test identity, isolation,
  retention and rollback. Keep the build and development server outside Hive.
- **Related services.** Start with [a zone and explicit dependencies](../examples/catalog/README.md).
  Revisit groups when different subsets of one zone need repeated joint
  operations. A pod also shares a network namespace and port space.
- **Less repetition.** Can image labels suggest a port or health path for
  `hive new`? Compare overridable zone defaults with Quadlet drop-ins.
  Make inherited settings and their precedence visible before applying them.
- **Image trust.** Test a restricted registry and signed images with Podman's
  signature policy, including refusal of unsigned updates. Decide where to
  provision build secrets separately from runtime credentials.
- **Health and continuity.** Revisit [Podman support](podman-6.2.md), native
  image health checks and app readiness notifications on upgrades. Test
  restarts after a later health failure separately from startup rollback.
  For visible downtime, measure graceful shutdown, safe Caddy retries and
  systemd socket activation before considering parallel old and new builds.
  A candidate can receive traffic and write data before it passes startup.
- **Delivery.** Check [workflow access](automation.md) for private and public
  callers. When changing the registry polling interval measure rate limits and
  verify the fallback still works without a deployment signal.

## Access and networking

- **Sign-in.** [The Caddy verifier example](../examples/auth/README.md)
  works with the existing interfaces. The identity provider owns sessions,
  login groups and per-client roles. Decide how an OpenID Connect client
  reaches its issuer if they live in different zones.
- **New permissions.** Use [read-only monitoring](../examples/dashboard/README.md)
  and [delegated actions](../examples/control/README.md) to identify real
  requests. Prefer narrowly authorized actions. Consider a shared Unix
  socket or an explicit address and port grant only where needed. Account
  for other apps in the same zone and test revocation.
- **Routing.** If the host shares Caddy with other tools, consider letting
  Hive manage just the site imports. Weigh generated host blocks against
  native Caddy syntax. Revisit per-machine tailnet subdomains and narrower
  DNS challenge delegation if wildcard management becomes costly.
- **Transport.** Test IPv6 destinations, DNS replacement, an internal bridge
  without internet access, UDP publication and HTTP/3 independently. Verify
  isolation after reloads and reboots and test ingress from a routed LAN.
- **Storage and devices.** Check the [existing folder model](storage.md)
  against any new sharing or revocation need. Before granting a GPU or
  serial device, evaluate zone-wide permissions and driver requirements.

## Operations

- **Visibility.** Compare direct cgroup readings with Podman stats. Consider
  short CPU and memory history, per-app limits and a scheduled isolation
  check if the host needs them. Measure their cost on an idle system.
- **Operator feedback.** Show file paths and unified diffs for edits. Test
  indentation and optional terminal colors with redirected output too.
- **Maintenance.** Keep CLI, service and timer upgrades together. Rehearse
  [backup and recovery](../test/recovery/README.md) before changing retention,
  volume cleanup or upgrade automation.
