# Write the receipt for `hive backup restore --receipt` from the handoff
# that handoff.jq printed and the backup kept with the selected point,
# read with jq -se, once the recovery has authenticated that point and
# restored each external path.
#
#   --argjson restored ARRAY  the store IDs the recovery restored and checked
#
# Anything else prints nothing, so jq -e exits nonzero: not exactly one
# handoff, a whole prepare or verify output or another receipt instead of
# the handoff, or a list that misses, repeats or adds an ID.
def hex64: type == "string" and test("\\A[0-9a-f]{64}\\z");
def generation: type == "string" and test("\\A[0-9]{8}T[0-9]{6}Z-[0-9a-f]{8}\\z");
def clean: type == "string" and test("\\A(/[^/[:cntrl:]]+)+\\z")
  and (split("/")[1:] | all(. != "." and . != ".."));
# ZONE/shared/NAME or ZONE/bind/APP/TARGET, as checked by handoff.jq.
def name: type == "string" and test("\\A[A-Za-z0-9][A-Za-z0-9_.-]{0,254}\\z");
def external_id: type == "string" and (split("/") |
  (.[0] | name) and (.[2] | name) and
  ((.[1] == "shared" and length == 3)
    or (.[1] == "bind" and ("/" + (.[3:] | join("/")) | clean))));

select(type == "array" and length == 1) | .[0]
| select(type == "object"
    and keys == ["configSHA256", "directory", "external", "generation", "manifestSHA256"]
    and (.generation | generation) and (.manifestSHA256 | hex64) and (.configSHA256 | hex64)
    and (.directory | clean) and (.directory | split("/")[-1]) == .generation
    and (.external | type == "array")
    and all(.external[]; type == "object" and keys == ["id", "path"]
      and (.id | external_id) and (.path | clean)))
| (.external | map(.id)) as $ids
| select($ids == ($ids | unique) and ($restored | type == "array")
    and ($restored | sort) == $ids)
| {schema: 2, generation, manifestSHA256, external: $ids}
