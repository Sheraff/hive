# The caller supplies four trusted constants from one approved backup
# policy. Read *one* inventory with jq -se, either for the whole host or
# from --zone for the approved zone. An --app inventory is refused because
# it drops other consumers. Any ambiguity produces no manifest and a
# nonzero exit.
def single: select(type == "array" and length == 1) | .[0];
def expected:
  .container == $app and .target == $target and .access == "rw";

single
| select(.source == "podman" and .complete == true and .app == null
         and (.zone == null or .zone == $zone) and .problem == null
         and (.time | type == "string" and length > 0))
| .time as $time
| [.zones[] | select(.zone == $zone)] | single
| select(.problem == null)
| [.volumes[] | select(.name == $name)] | single
| select(.present == true and .comparison == "matching")
| select((.claims | single | expected) and (.references | single | expected))
| .references[0].state as $state
| select($state == "running" or $state == "exited")
| {schema: 1, observedAt: $time, zone: $zone, volume: $name,
   app: $app, target: $target, state: $state}
