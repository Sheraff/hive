# Check the output of one `hive backup prepare --all --allow-stop
# --expect-plan-sha256 HEX --output ROOT --json`, read with jq -se, against what the backup
# operator reviewed. Print its handoff: the exact generation directory,
# its manifest and config SHA-256 and the external paths to capture in the
# same run.
#
#   --arg root ROOT            the absolute, clean --output the job passed
#   --argjson reviewed OBJECT  {"STORE-ID": "/original/path", ...}, from the
#                              operator's own reviewed configuration
#   --arg plan HEX             the SHA-256 of the plan this run approved
#   --arg config HEX           that plan's config SHA-256
#
# Anything unexpected prints nothing, so jq -e exits nonzero: not exactly
# one document, a refused or failed run, another scope, a generation that
# is not a plain name in ROOT, digests that disagree, another plan or
# config than the approved one, or an external path
# that was added, removed, moved or is not a shared folder or bind mount.
def hex64: type == "string" and test("\\A[0-9a-f]{64}\\z");
def generation: type == "string" and test("\\A[0-9]{8}T[0-9]{6}Z-[0-9a-f]{8}\\z");
# Absolute, no empty, . or .. component, no control character.
def clean: type == "string" and test("\\A(/[^/[:cntrl:]]+)+\\z")
  and (split("/")[1:] | all(. != "." and . != ".."));
# ZONE/shared/NAME or ZONE/bind/APP/TARGET: only these can be external.
def name: type == "string" and test("\\A[A-Za-z0-9][A-Za-z0-9_.-]{0,254}\\z");
def external_id: type == "string" and (split("/") |
  (.[0] | name) and (.[2] | name) and
  ((.[1] == "shared" and length == 3)
    or (.[1] == "bind" and ("/" + (.[3:] | join("/")) | clean))));

select(type == "array" and length == 1) | .[0]
| select(($root | clean) and ($reviewed | type == "object"))
| select(type == "object" and .ok == true and .outcome == "prepared" and .scope == {})
| .result as $r | .handoff as $h
| select(($h | type == "object")
    and ($h | keys) == ["configSHA256", "directory", "external", "generation", "manifestSHA256"]
    and ($r.generation | generation) and $r.scope == {}
    and $r.directory == $root + "/" + $r.generation
    and ($r.manifestSHA256 | hex64) and ($r.configSHA256 | hex64)
    and .planSHA256 == $plan and .configSHA256 == $r.configSHA256 and $r.configSHA256 == $config
    and ($h | del(.external)) == ($r | {configSHA256, directory, generation, manifestSHA256}))
| select(($h.external | type == "array") and ($r.external | type == "array")
    and all($h.external[]; type == "object" and keys == ["id", "path"]
      and (.id | external_id) and (.path | clean)))
| ($h.external | map(.id)) as $ids
| select($ids == $r.external and $ids == ($ids | unique)
    and ($reviewed | keys) == $ids
    and all($h.external[]; .path == $reviewed[.id]))
| $h
