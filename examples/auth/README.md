# Sign-in feasibility

**Hive can already protect whole sites through Caddy.** This experiment uses an isolated identity zone, stock Caddy and existing Hive folder mounts. It needs no new right, firewall grant or public callback port. Keep sign-in policy in the auth project. **Never deploy this synthetic verifier.**

## Run

From the Hive checkout, with the [VM prerequisites](../inngest/README.md#run-the-integration-test), run

```sh
examples/auth/test-vm.sh
```

[The harness](../vm/harness.sh) builds the current checkout and discards the Debian 13 guest on exit. The test uses rootless Podman, a private registry, a pinned Python image, Caddy's local CA and simulated network peers. It needs no external identity account, DNS record or credential. The files under [vm/](vm/) run as root in the guest only.

## One identity, distinct sessions and roles

[The fixture](server.py) starts **after** identity proof. Curl begins with a synthetic sign-in cookie at `signin.home.example.com` and follows real HTTPS redirects through Caddy. The verifier binds a short-lived single-use code and the resulting session to the requesting site. Each site gets a [host-only cookie](https://developer.mozilla.org/en-US/docs/Web/HTTP/Reference/Headers/Set-Cookie#cookie_prefixes).

| Sign-in scope | Atlas | Notes |
|---|---|---|
| None | Sign-in required | Sign-in required |
| Atlas only | Editor | Sign-in required |
| Notes only | Sign-in required | Reader |
| Team | Editor | Reader |

The same identity can write on Atlas and gets 403 on a Notes write. [The tests](vm/check.py) reject replayed codes, codes presented to the wrong host and sessions copied to another site. The fixture uses predictable sign-in inputs and volatile sessions. Credential checks, account lifecycle, request correlation, CSRF defenses, real session management and logout remain work for the auth project.

## Caddy policy

[Atlas](zones/apps/atlas/proxy.caddy) protects the whole app. [Notes](zones/apps/notes/proxy.caddy) allows one anonymous GET path, still tailnet-only. A POST there, a subpath and new routes require sign-in. Keep the existing private hostname guard first. Put [shared snippets](auth.caddy) in the top-level Caddyfile so Hive can validate each application site in isolation.

Inside a literal route, Caddy strips incoming identity and authorization headers before any branch. [forward_auth](https://caddyserver.com/docs/caddyfile/directives/forward_auth) makes a GET check for the configured site. The original POST body reaches Atlas. Duplicate client headers cannot change the user or role. A 2xx with either required header missing fails closed. Caddy strips cookies before proxying to either app. An app with its own cookies needs an explicit cookie policy.

Stopping the verifier produced 502 on both protected sites. The anonymous exception remained usable. Stopping Atlas left its sign-in redirect working while signed-in requests got 502. Keep both an internal health probe and an end-to-end auth test. The VM checks recovery, reboot, `hive check` and an empty dry run.

## Who can reach the backend?

A zone bridge lets every member reach the listening ports of its peers. The test briefly starts a TCP listener on Notes with the same handler. Atlas can then send a write with its own identity headers directly to it, despite Caddy policy. Removing the listener leaves TCP refusing connections. Give any header-trusting handler a channel that excludes untrusted callers.

The verifier uses `Network=none`. Caddy reaches it and both app backends through separate Unix sockets. [Guest setup](vm/setup.sh) pre-creates dedicated directories as the Hive owner, group `caddy`, mode `2710`. Hive's ID-mapped folder view lets UID 1000 in each container write its own socket. Setgid gives new sockets group `caddy`. [Linux socket permissions](https://man7.org/linux/man-pages/man7/unix.7.html) let Caddy connect with mode `0660`. Tests check ownership and another zone's lack of access.

Keep mutually untrusted workloads in separate zones. These two test apps share one for the bridge comparison. The owner, Caddy and each zone's administrator are trusted. A writable socket directory lets the app replace the path Caddy dials. For untrusted images, investigate a host-owned listener before adopting this pattern. If it becomes common, Hive could manage per-app socket directories and cleanup.

## Where OpenID Connect fits

The [authorization code flow](https://openid.net/specs/openid-connect-core-1_0.html#CodeFlowAuth) needs browser redirects and a client-to-issuer exchange. Zones here cannot connect to the host's private HTTPS address. An in-zone OIDC client would need a route to its token endpoint and any discovery or key endpoints it uses. A proxy-side client could keep that traffic outside app zones. Test the chosen client's transport and issuer validation before adding a network grant. Allocate separate clients and roles per app and decide session sharing at the issuer. This experiment implements no OIDC flow.
