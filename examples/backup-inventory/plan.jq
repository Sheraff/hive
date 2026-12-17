# Check one `hive backup plan --all --json`, read with jq -se, against what
# the backup operator approved. Print the plan's own SHA-256, which the job
# passes to `hive backup prepare --expect-plan-sha256`, with what it covers.
#
#   --argjson zones ARRAY      zones whose apps this job may stop
#   --argjson reviewed OBJECT  {"STORE-ID": "/original/path", ...}
#
# Both come from the operator's own configuration. An approved zone may have
# no stop today, and its apps may change. Anything else unexpected prints
# nothing, so jq -e exits nonzero: not exactly one document, a refused plan
# or one with problems, another scope, a stop in another zone, a missing
# digest, or an external path that was added, removed or moved.
def hex64: type == "string" and test("\\A[0-9a-f]{64}\\z");
def clean: type == "string" and test("\\A(/[^/[:cntrl:]]+)+\\z")
  and (split("/")[1:] | all(. != "." and . != ".."));
# ZONE/shared/NAME or ZONE/bind/APP/TARGET, as checked by handoff.jq.
def name: type == "string" and test("\\A[A-Za-z0-9][A-Za-z0-9_.-]{0,254}\\z");
def external_id: type == "string" and (split("/") |
  (.[0] | name) and (.[2] | name) and
  ((.[1] == "shared" and length == 3)
    or (.[1] == "bind" and ("/" + (.[3:] | join("/")) | clean))));

select(type == "array" and length == 1) | .[0]
| select(($zones | type == "array" and all(.[]; name)) and ($reviewed | type == "object"))
| select(type == "object" and .ok == true and .outcome == "planned"
    and .scope == {} and .problems == []
    and (.planSHA256 | hex64) and (.configSHA256 | hex64))
| select((.stops | type == "array")
    and all(.stops[]; type == "object" and (.apps | type == "array" and length > 0 and all(.[]; name))))
| (.stops | map(.zone)) as $stopped
| select(($stopped | unique | length) == ($stopped | length)
    and all($stopped[]; . as $z | any($zones[]; . == $z)))
| select((.stores | type == "array") and all(.stores[]; type == "object"
    and (.external == null or (.external | type == "boolean"))))
| [.stores[] | select(.external == true) | {id, path}] as $external
| select(all($external[]; (.id | external_id) and (.path | clean))
    and ($external | map(.id)) == ($reviewed | keys)
    and all($external[]; .path == $reviewed[.id]))
| {planSHA256, configSHA256, stops, external: $external}
