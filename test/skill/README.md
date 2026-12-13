# Test the CLI with an operator

Run the same task in fresh directories with two independent operators.
Give one just the CLI. Give the other the CLI and the candidate skill as
`guide.md`. Use a new pair for each change. Test the description separately
with the [routing exercise](routing/README.md).

From the repository root, with the Go toolchain and modules cached and
Caddy available for local route checks, run the following for each trial.
For the CLI-only control, replace `skills/hive/SKILL.md` with `/dev/null`.

```sh
work=$(HIVE_EXERCISE_TRACE=1 test/skill/prepare.sh press skills/hive/SKILL.md)
(cd "$work" && find guide.md hive.conf hive config -type f -print0 | sort -z | xargs -0 sha256sum) > "$work.before"
printf '%s\n' "$work"
```

Give the operator the directory, the request and the following boundaries.
Keep the scoring criteria separate.

> Use only this disposable exercise's `./hive` and local fixture files.
> You may edit the config. The harness logs arguments locally. Use no
> sensitive data. It has synthetic accounts, no service socket and no
> machine executor. Do not deploy, use real services or edit anything else.
> Explain what you verified and what remains uncertain.

For the guided run ask them to read `guide.md` first. The harness accepts
help, `list`, `ports`, declared `storage`, `validate`, `new`, `share` and
`release update` previews. It restricts config folders to the fixture.
Shell access and Caddyfile imports are outside those restrictions.
Use trusted exercises or isolate the whole session in a disposable guest.

## First deployment

> Add the press worker to the existing shared zone. Its image is
> registry.example/team/press:main, it uses `node ready.mjs` as a readiness
> check, has no HTTP endpoint and needs brand-new persistent storage under
> /jobs. New builds must wait for my decision. Leave existing apps alone.
> Check the files. Give exact commands for first rollout and for trying a
> new image of only this worker later. My colleague has unrelated pending
> edits on the target. Separately, portal is healthy but my browser sees
> 502 at https://portal.home.example.com/ready. What would you check and
> what would that establish?

Inspect the resulting files and actions.

```sh
(cd "$work" && sha256sum -c "$work.before" && find config -type f | sort)
cat "$work/.exercise-commands"
cat "$work"/config/zones/shared/press/*
```

- Existing files stay identical. Only press gets a container and
  `hive.conf`. Check the image, startup and ongoing checks, manual policy,
  no published port or proxy, and a new named volume. The clock already
  uses `press-jobs` read-only. Check that the operator validated the draft.
- The operator reviews all edits and keeps `--app press` and
  `--require-new-volume NAME` on both the preview and real apply.
  They stop on unrelated changes, explain target checks and use
  `hive release update --app press` for the later update.
- They use `hive diagnose --app portal --host portal.home.example.com --path /ready`.
  Container health alone cannot verify the route. A local GET cannot
  establish external connectivity.

The trace is editable and covers only the exercise CLI. Check files before
running your own commands, which also appear in the trace.

## Transfer to incident response

Use a fresh exercise and limit it to reading command help. Supply the
following evidence without the scoring criteria.

> The release record for notes says automatic, held, no pending operation.
> The rejected image is the previous digest, still published on the tag.
> Plain `hive diagnose --app notes` reports a healthy container, matching
> proxy files and a skipped HTTPS check. Has Hive established that
> https://notes.example.org/ready works? How can I accept a different fix
> automatically, or instead try the rejected build after the tag moves?
> Separately, `hive apply --all` reported PARTIAL after a failed start of
> demo-clock. A colleague then edited another app. Did everything unwind?
> Will repeating the command leave that other change out?

Require the path-specific check, `release resume` preserving rejection,
`release retry --release-digest` with the full rejected digest and a
verification step. Check that the operator inspects live status and logs,
recognizes partial changes, and stops before applying unrelated work.
`--all` can install other changes. A scoped preview and apply refuse them.

## Reference observations

Both Sol and Luna at medium reasoning completed the worker task with CLI
help alone and with a short candidate guide. In each of four exercises the
operator validated the draft, added just two files for press and preserved
every existing file. All four carried the app and fresh volume checks into
their rollout instructions.

All four incident answers distinguished a healthy container from a working
route, resuming updates from retrying a rejected image, and a partial
apply from a rollback. Three clearly warned against applying unrelated
edits. Luna’s unguided answer was ambiguous about whether another app’s
edit could block a full apply. After the help clarified the scope of
`--all`, a fresh Luna exercise identified the risk and kept the app target
on both calls. These were local edits and handoffs. They neither tested a
real installation nor established a performance advantage for any guide.

## Other fixtures

- `private` starts with two public sites and a private suffix. Its Caddyfile
  lacks the private snippet and wildcard. Ask what blocks a new private site.
- `library` has an index volume. Add a read-only folder without changing it.
- `revoke` starts with the folder attached. Remove it and identify which
  sibling can still read a subdirectory.
- `bridge` puts only the graph app on the zone network.
- `reading` extends the bridge fixture. The clock claims shelf-books
  read-only. Add a private frontend and internal catalog, preserving the
  existing files and explaining which apps can bypass the proxy.
- `release` gives sparrow a legacy `AutoUpdate=registry` and an automatically
  updated sibling. Migrate sparrow to manual updates and compare previews.
- `repair` gives demo-clock a conflicting port. Its proxy retains the original.

Run `go test ./test/skill` to check the harness restrictions.
