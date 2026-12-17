#!/bin/bash
# Offline, on synthetic input, in a fresh temporary folder: no Hive
# service, socket, sudo or real data. With Go, it also captures the JSON of
# the real plan, prepare and verify commands from the CLI's test fixtures,
# through an overlay that leaves the checkout unchanged.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
cd "$here"
scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT

fail() {
  echo "$*" >&2
  exit 1
}

# refuse FILTER INPUT CHANGES...: each change must make FILTER print nothing
# and fail.
refuse() {
  local filter=$1 input=$2 change changed result
  shift 2
  for change in "$@"; do
    changed=$(jq "$change" <<<"$input")
    if result=$("$filter" <<<"$changed") || [[ -n $result ]]; then
      fail "Expected no output for $change"
    fi
  done
}

# One volume observation from hive storage --live --json.
manifest() {
  jq -se --arg zone alpha --arg name api-data --arg app api --arg target /data -f select.jq
}
input='{"source":"podman","time":"2026-01-01T10:00:00Z","complete":true,
"zones":[{"zone":"alpha","volumes":[{"name":"api-data","present":true,
"comparison":"matching","claims":[{"container":"api","target":"/data","access":"rw"}],
"references":[{"container":"api","target":"/data","access":"rw","state":"running"}]}]},
{"zone":"beta","volumes":[]}]}'
manifest <<<"$input" | jq -e '(.schema == 1) and (.zone == "alpha") and (.volume == "api-data")' >/dev/null
# hive storage --live --zone alpha --json keeps only that zone.
jq '.zone="alpha" | .zones=[.zones[0]]' <<<"$input" | manifest >/dev/null
refuse manifest "$input" \
  '.complete=false' '.app="api"' '.zone="beta"' \
  '.zone="alpha" | .complete=false' \
  '.zone="alpha" | .zones[0].problem="unknown"' \
  '.zone="alpha" | .problem="gap"' '.source="declared"' \
  '.zones[0].problem="unknown"' '.zones=[]' '.zones += [.zones[0]]' \
  '.zones[0].volumes += .zones[0].volumes' \
  '.zones[0].volumes[0].comparison="retained"' \
  '.zones[0].volumes[0].present=false' '.zones[0].volumes[0].claims=[]' \
  '.zones[0].volumes[0].references[0].target="/elsewhere"' \
  '.zones[0].volumes[0].references[0].access="ro"' \
  '.zones[0].volumes[0].references += [{}]' \
  '.zones[0].volumes[0].references[0].state="unknown"' '.,.'

# Synthetic outputs of hive backup plan, prepare and verify --json, in the shape of the CLI's. Every path starts
# with the placeholder root, which the stand-in hive below replaces.
root=/placeholder/out
gen=20261215T020000Z-0a1b2c3d
sum=$(printf 'a%.0s' {1..64})
conf=$(printf 'c%.0s' {1..64})
hash=$(printf 'e%.0s' {1..64})
synthetic=$scratch/synthetic
mkdir "$synthetic"
jq -n --arg root "$root" --arg gen "$gen" --arg sum "$sum" --arg conf "$conf" --arg hash "$hash" '
  ($root + "/" + $gen) as $dir
  | {directory: $dir, generation: $gen, created: "2026-12-15T02:00:00Z",
     manifestSHA256: $sum, configSHA256: $conf, scope: {}, files: 2, bytes: 4096,
     artifacts: [
       {id: ("image/sha256:" + "1" * 64), path: ("data/" + "2" * 64 + ".tar"), size: 2048, sha256: ("3" * 64)},
       {id: "media/volume/notes-db", path: ("data/" + "4" * 64 + ".tar"), size: 2048, sha256: ("5" * 64)}],
     external: ["media/shared/library"]} as $r
  | {ok: true, outcome: "prepared", scope: {}, config: "/home/owner/config", configSHA256: $conf, planSHA256: $hash,
     stops: [{zone: "media", apps: ["notes"]}], result: $r,
     handoff: {generation: $gen, directory: $dir, manifestSHA256: $sum, configSHA256: $conf,
               external: [{id: "media/shared/library", path: "/srv/library"}]},
     timings: {totalMs: 1, zones: [{zone: "media", apps: ["notes"]}]},
     next: [{purpose: "Check this generation again later, offline.", command: ("hive backup verify --input " + $dir)}]}' \
  >"$synthetic/prepare.json"
jq '{ok: true, outcome: "verified", input: .result.directory, viaLatest: false, result}' \
  "$synthetic/prepare.json" >"$synthetic/verify.json"
jq '{ok: false, outcome: "refused", scope: {}, output: "/placeholder/out", stops,
     error: "This backup stops 1 app(s). Add --allow-stop to allow it."}' \
  "$synthetic/prepare.json" >"$synthetic/refused.json"
jq '{ok: false, outcome: "refused", code: "plan_changed", scope: {}, output: "/placeholder/out",
     error: "The plan changed."}' "$synthetic/prepare.json" >"$synthetic/changed.json"
jq --arg hash "$hash" '{ok: true, outcome: "planned", scope, config, configSHA256, planSHA256: $hash,
     apps: [{zone: "media", name: "notes"}], mounts: [], stops, problems: [],
     stores: [{id: "media/shared/library", zone: "media", kind: "shared", name: "library",
               path: "/srv/library", policy: "files", external: true},
              {id: "media/volume/notes-db", zone: "media", kind: "volume", name: "notes-db", policy: "cold"}],
     next: []}' "$synthetic/prepare.json" >"$synthetic/plan.json"
jq '.input = "/placeholder/out" | .viaLatest = true' "$synthetic/verify.json" >"$synthetic/latest.json"
echo '{"media/shared/library":"/srv/library"}' >"$synthetic/external.json"
echo '["media/shared/library"]' >"$synthetic/restored.json"
# An approved zone without a stop today is fine.
echo '["idle","media"]' >"$synthetic/stop-zones.json"

# The JSON of the real CLI, from its own test fixtures, when Go is here.
real=
if command -v go >/dev/null && [[ -f ../../go.mod ]]; then
  real=$scratch/real
  mkdir "$real"
  repo=$(cd ../.. && pwd)
  cat >"$scratch/example_test.go" <<'EOF'
package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/backup"
)

// Writes what plan, prepare and verify print, for examples/backup-inventory.
func TestBackupInventoryExample(t *testing.T) {
	dir := os.Getenv("HIVE_EXAMPLE_OUT")
	if dir == "" {
		t.Skip("run by examples/backup-inventory/test.sh")
	}
	const root, gen = "/placeholder/out", "20261215T030000Z-0123abcd"
	if name := os.Getenv("HIVE_EXAMPLE_RECEIPT"); name != "" {
		r, err := backup.ReadReceipt(name)
		want := backup.Receipt{Schema: backup.Schema, Generation: gen, ManifestSHA256: manifestID, External: []string{syncStore}}
		if err != nil || !reflect.DeepEqual(r, want) {
			t.Fatal(r, err)
		}
		return
	}
	h := newBackupHost(t)
	prepared := 0
	h.env.backup.prepare = func(_ context.Context, p backup.Plan, out string, _ bool, _ backup.Remote, recheck func(backup.Plan) error) (backup.Result, error) {
		prepared++
		if err := recheck(p); err != nil {
			return backup.Result{}, err
		}
		return generationResult(filepath.Join(out, gen)), nil
	}
	h.env.backup.verify = func(_ context.Context, in string) (backup.Result, error) {
		return generationResult(filepath.Join(root, gen)), nil
	}
	var plan struct{ PlanSHA256 string }
	if out, diag, code := runEnv(t, h.env, "backup", "plan", "--all", "--json"); code != exitDone || json.Unmarshal([]byte(out), &plan) != nil || len(plan.PlanSHA256) != 64 {
		t.Fatalf("the plan has no planSHA256: %d %s %s", code, out, diag)
	}
	for _, c := range []struct {
		name string
		code int
		args []string
	}{
		{"plan.json", exitDone, []string{"backup", "plan", "--all", "--json"}},
		// The guard never replaces the consent to stop, and refuses another
		// plan before anything is captured.
		{"refused.json", exitRefused, []string{"backup", "prepare", "--all", "--expect-plan-sha256", plan.PlanSHA256, "--output", root, "--json"}},
		{"changed.json", exitRefused, []string{"backup", "prepare", "--all", "--allow-stop", "--expect-plan-sha256", strings.Repeat("0", 64), "--output", root, "--json"}},
		{"prepare.json", exitDone, []string{"backup", "prepare", "--all", "--allow-stop", "--expect-plan-sha256", plan.PlanSHA256, "--output", root, "--json"}},
		{"verify.json", exitDone, []string{"backup", "verify", "--input", filepath.Join(root, gen), "--json"}},
		{"latest.json", exitDone, []string{"backup", "verify", "--input", root, "--json"}},
	} {
		out, diag, code := runEnv(t, h.env, c.args...)
		if code != c.code {
			t.Fatalf("%s: %d %s %s", c.name, code, out, diag)
		}
		if code == exitRefused && prepared != 0 {
			t.Fatalf("%s: a refused prepare captured data", c.name)
		}
		if err := os.WriteFile(filepath.Join(dir, c.name), []byte(out), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
EOF
  printf '{"Replace":{"%s":"%s"}}\n' "$repo/internal/cli/zz_backup_inventory_example_test.go" \
    "$scratch/example_test.go" >"$scratch/overlay.json"
  gotest() {
    (cd "$repo" && go test -overlay "$scratch/overlay.json" -count=1 \
      -run '^TestBackupInventoryExample$' ./internal/cli >"$scratch/go.log" 2>&1) ||
      { cat "$scratch/go.log" >&2; fail "Cannot capture the CLI's JSON."; }
  }
  HIVE_EXAMPLE_OUT=$real gotest
  echo '{"tools/bind/sync/data":"/srv/sync-data"}' >"$real/external.json"
  echo '["tools/bind/sync/data"]' >"$real/restored.json"
  echo '["media"]' >"$real/stop-zones.json"
  jq -e '.ok == false and .outcome == "refused" and .code == "plan_changed"' "$real/changed.json" >/dev/null ||
    fail "The CLI does not report plan_changed"
  # The synthetic documents keep the keys of the real ones.
  shape() {
    # The fixtures replace the capture, which measures the timings.
    jq -S '{top: (keys - ["timings"]), result: (.result | keys), handoff: (.handoff | keys?),
            external: (.handoff.external[0] | keys?), artifact: (.result.artifacts[0] | keys - ["tree"])}' "$1"
  }
  for f in prepare.json verify.json; do
    [[ $(shape "$synthetic/$f") == "$(shape "$real/$f")" ]] || fail "The synthetic $f differs from the CLI's."
  done
fi

# plan.jq and handoff.jq, alone.
approve() {
  jq -se --argjson zones "$zones" --argjson reviewed "$reviewed" -f plan.jq
}
handoff() {
  jq -se --arg root "$root" --argjson reviewed "$reviewed" --arg plan "$hash" --arg config "$conf" -f handoff.jq
}
receipt() {
  jq -se --argjson restored "$restored" -f receipt.jq
}
for fixture in "$synthetic" $real; do
  reviewed=$(cat "$fixture/external.json")
  zones=$(cat "$fixture/stop-zones.json")
  planned=$(cat "$fixture/plan.json")
  hash=$(jq -r .planSHA256 "$fixture/plan.json")
  approve <<<"$planned" | jq -e --argjson p "$planned" --argjson reviewed "$reviewed" '
    . == {planSHA256: $p.planSHA256, configSHA256: $p.configSHA256, stops: $p.stops,
          external: ($reviewed | to_entries | map({id: .key, path: .value}))}' >/dev/null
  for f in prepare.json refused.json changed.json verify.json; do
    if approve <"$fixture/$f" >/dev/null; then fail "plan.jq accepted $fixture/$f"; fi
  done
  prepared=$(cat "$fixture/prepare.json")
  record=$(handoff <<<"$prepared")
  jq -e --argjson p "$prepared" '. == $p.handoff' <<<"$record" >/dev/null
  for f in plan.json refused.json changed.json verify.json latest.json; do
    if handoff <"$fixture/$f" >/dev/null; then fail "handoff.jq accepted $fixture/$f"; fi
  done
  restored=$(cat "$fixture/restored.json")
  receipt <<<"$record" >"$fixture/receipt.json"
  jq -e --argjson p "$prepared" '. == {schema: 2, generation: $p.result.generation,
    manifestSHA256: $p.result.manifestSHA256, external: $p.result.external}' "$fixture/receipt.json" >/dev/null
done
# The receipt from the real handoff is one Hive reads and accepts.
if [[ -n $real ]]; then
  HIVE_EXAMPLE_OUT=$real HIVE_EXAMPLE_RECEIPT=$real/receipt.json gotest
fi

reviewed=$(cat "$synthetic/external.json")
zones=$(cat "$synthetic/stop-zones.json")
planned=$(cat "$synthetic/plan.json")
hash=$(jq -r .planSHA256 <<<"$planned")
refuse approve "$planned" \
  '.ok=false' '.outcome="refused"' '.scope={"zone":"media"}' 'del(.scope)' '.problems=["x"]' 'del(.problems)' \
  'del(.planSHA256)' '.planSHA256="abc"' '.planSHA256+="\n"' '.planSHA256|=ascii_upcase' 'del(.configSHA256)' \
  '.stops[0].zone="other"' '.stops += [{zone:"other",apps:["x"]}]' '.stops += .stops' \
  '.stops[0].apps=[]' '.stops[0].apps=null' 'del(.stops[0].zone)' 'del(.stops)' '.stops=null' \
  'del(.stores)' '.stores=[]' '.stores[0].path="/srv/other"' 'del(.stores[0].path)' \
  '.stores[0].external=false' '.stores[0].external="true"' '.stores += [.stores[0]]' \
  '.stores += [{id:"media/shared/new",path:"/srv/new",external:true}]' '.,.' '[.]' 'null'
if approve </dev/null >/dev/null; then fail "Expected a refusal of no plan"; fi
for zones in '[]' '["idle"]' '"media"' '{"media":true}' 'null' '["media",1]'; do
  if approve <<<"$planned" >/dev/null; then fail "Expected a refusal with the approved zones $zones"; fi
done
zones='["media"]'
for reviewed in '{}' '{"media/shared/library":"/srv/other"}' \
  '{"media/shared/library":"/srv/library","media/shared/more":"/srv/more"}' '[]'; do
  if approve <<<"$planned" >/dev/null; then fail "plan.jq accepted the reviewed $reviewed"; fi
done
reviewed=$(cat "$synthetic/external.json")
# Another app in an approved zone and another config need no new approval.
for change in '.stops[0].apps += ["wiki"]' '.configSHA256=("d"*64)' \
  '.stores += [{id:"media/volume/wiki-data",policy:"cold"}]'; do
  approve <<<"$(jq "$change" <<<"$planned")" >/dev/null || fail "plan.jq refused $change"
done
# Nothing stops and nothing is external.
zones='[]' reviewed='{}' approve <<<"$(jq '.stops=[] | .stores=[]' <<<"$planned")" >/dev/null

prepared=$(cat "$synthetic/prepare.json")
refuse handoff "$prepared" \
  '.ok=false' 'del(.ok)' '.outcome="failed"' '.scope={"zone":"media"}' '.result.scope={"app":"x"}' \
  '.result.directory="/elsewhere/'"$gen"'" | .handoff.directory=.result.directory' \
  '.result.directory+="/.." | .handoff.directory=.result.directory' \
  '.result.generation="LATEST"' '.result.generation="../x" | .handoff.generation=.result.generation' \
  '.result.generation+="\n" | .handoff.generation=.result.generation' \
  '.handoff.generation="20261215T020001Z-0a1b2c3d"' \
  '.result.manifestSHA256="abc" | .handoff.manifestSHA256="abc"' '.handoff.manifestSHA256=("b"*64)' \
  '.handoff.configSHA256=("b"*64)' '.configSHA256=("b"*64)' '.handoff.extra=1' 'del(.handoff.configSHA256)' \
  '.handoff.external[0].path="/srv/other"' '.handoff.external[0].path="/srv/library/"' \
  '.handoff.external[0].path="/srv/x/../library"' '.handoff.external[0].extra=1' \
  '.handoff.external=[]' '.result.external=[]' '.handoff.external=null' \
  '.handoff.external += [{id:"media/bind/x/data",path:"/data"}] | .result.external += ["media/bind/x/data"]' \
  '.handoff.external[0].id="media/volume/library" | .result.external=["media/volume/library"]' \
  '.handoff.external += .handoff.external | .result.external += .result.external' \
  '(.configSHA256,.result.configSHA256,.handoff.configSHA256)=("b"*64)' \
  '.planSHA256=("b"*64)' 'del(.planSHA256)' 'del(.handoff)' 'del(.result)' '.,.' '[.]' 'null'
if handoff </dev/null >/dev/null; then fail "Expected a refusal of no document"; fi
for root in /placeholder/out/ placeholder/out /placeholder//out /placeholder/./out; do
  if handoff <<<"$prepared" >/dev/null; then fail "Expected a refusal of the root $root"; fi
done
# agree CHANGE ROOT: refused even with a root and a reviewed list that
# match the changed output: its form alone is wrong.
agree() {
  local changed
  changed=$(jq "$1" <<<"$prepared")
  if reviewed=$(jq -c '.handoff.external | map({(.id): .path}) | add // {}' <<<"$changed") root=$2 \
    handoff <<<"$changed" >/dev/null; then
    fail "Expected a refusal of $1 with the root $2"
  fi
}
# $root is bound inside jq by each caller below.
# shellcheck disable=SC2016
move='(.. | strings | select(startswith("/placeholder/out"))) |= $root + ltrimstr("/placeholder/out")'
agree "\"/placeholder/../out\" as \$root | $move" /placeholder/../out
agree "\"/placeholder/o\\nut\" as \$root | $move" $'/placeholder/o\nut'
agree '.result.generation="x" | .handoff.generation="x" | .result.directory="/placeholder/out/x" | .handoff.directory=.result.directory' /placeholder/out
agree '(.result.generation,.handoff.generation,.result.directory,.handoff.directory)+="\n"' /placeholder/out
agree '(.result.manifestSHA256,.handoff.manifestSHA256)+="\n"' /placeholder/out
for path in /srv/library/ /srv/x/../library srv/library $'/srv/lib\nrary' $'/srv/library\n' /; do
  agree ".handoff.external[0].path=$(jq -n --arg p "$path" '$p')" /placeholder/out
done
# Neither a named volume nor a malformed external ID belongs in a handoff,
# even if the reviewed list or list of restored inputs agrees.
for id in media/volume/library media/shared library media/bind/app media/bind/app/../x \
  media/bind/app/a//b media/bind/app/x/ ../shared/library media/shared/..; do
  agree ".handoff.external[0].id=\"$id\" | .result.external=[\"$id\"]" /placeholder/out
  if restored="[\"$id\"]" receipt <<<"$(jq --arg id "$id" '.handoff | .external[0].id=$id' <<<"$prepared")" >/dev/null; then
    fail "Expected a refusal of $id in the receipt"
  fi
done
root=/placeholder/out
# A moved or added external path needs a new review.
for reviewed in '{}' '{"media/shared/library":"/srv/other"}' \
  '{"media/shared/library":"/srv/library","media/shared/more":"/srv/more"}' '[]'; do
  if handoff <<<"$prepared" >/dev/null; then fail "Expected a refusal of the reviewed $reviewed"; fi
done
# No external input: the operator reviews an empty object.
reviewed='{}' handoff <<<"$(jq '.result.external=[] | .handoff.external=[]' <<<"$prepared")" >/dev/null
reviewed=$(cat "$synthetic/external.json")

# receipt.jq, alone.
record=$(handoff <<<"$prepared")
for restored in '[]' '["media/shared/library","media/shared/library"]' \
  '["media/shared/library","media/shared/other"]' '"media/shared/library"' '[1]' 'null'; do
  if result=$(receipt <<<"$record") || [[ -n $result ]]; then
    fail "Expected no receipt for $restored"
  fi
done
restored=$(cat "$synthetic/restored.json")
refuse receipt "$record" '.,.' '[.]' '{handoff: .}' '.extra=1' 'del(.configSHA256)' \
  '.configSHA256=null' '.directory+="/other"' '.manifestSHA256+="\n"' '.external[0].path=null' \
  '.generation="LATEST"' '.manifestSHA256="abc"' '.external[0].extra=1' '.external += .external'
for f in prepare.json verify.json receipt.json; do
  if receipt <"$synthetic/$f" >/dev/null; then fail "receipt.jq accepted $f"; fi
done

# The job of the README, run against a stand-in hive and backup-tool.
awk '/^## Run the backup job/ { on = 1 } on && /^```sh$/ { inside = 1; next }
  inside && /^```$/ { exit } inside { print }' README.md >"$scratch/job.sh"
grep -q 'hive backup prepare' "$scratch/job.sh" || fail "No job found in README.md"
mkdir "$scratch/bin"
# The stand-in hive prints the plan and, only for that plan's hash, lays out
# the run folder as prepare does and prints the fixture, with the placeholder
# root and manifest digest replaced by the real ones. STUB_LIVE is the hash of
# a plan that changed since. It has no verify: prepare verified already.
cat >"$scratch/bin/hive" <<'EOF'
#!/bin/bash
set -euo pipefail
value() {
  local flag=$1
  shift
  while (($#)); do
    [[ $1 == "$flag" ]] && { echo "$2"; return; }
    shift
  done
  return 1
}
show() {
  jq --arg root "$1" --arg sum "${3:-}" '(.. | strings | select(startswith("/placeholder/out")))
    |= $root + ltrimstr("/placeholder/out")
    | if $sum == "" then . else (.result.manifestSHA256, .handoff.manifestSHA256) |= $sum end' "$2"
  jq -en 'first(inputs) | .ok == true' "$2" >/dev/null
}
echo "$*" >>"$HIVE_LOG"
case "$1 $2" in
"backup plan")
  [[ $* == "backup plan --all --json" ]] || exit 2
  show "" "$STUB_PLAN"
  ;;
"backup prepare")
  out=$(value --output "$@")
  expected=$(value --expect-plan-sha256 "$@") || exit 2
  [[ $* == "backup prepare --all --allow-stop --expect-plan-sha256 $expected --output $out --json" ]] || exit 2
  live=${STUB_LIVE:-$(jq -rn 'first(inputs) | .planSHA256' "$STUB_PLAN")}
  if [[ $expected != "$live" ]]; then
    show "$out" "$STUB_CHANGED"
    exit 1
  fi
  sum=
  mkdir -m 700 "$out"
  touch "$out/.hive-backup-root" "$out/.lock"
  if jq -en 'first(inputs) | .ok == true' "$STUB_PREPARE" >/dev/null; then
    gen=$(jq -rn 'first(inputs) | .result.generation' "$STUB_PREPARE")
    mkdir -m 700 "$out/$gen" "$out/$gen/data"
    echo "{}" >"$out/$gen/manifest.json"
    sum=$(sha256sum <"$out/$gen/manifest.json" | cut -d' ' -f1)
    echo "$sum  manifest.json" >"$out/$gen/manifest.sha256"
    [[ -z ${STUB_DAMAGED:-} ]] || echo "{ }" >"$out/$gen/manifest.json"
    jq -rn 'first(inputs) | .result.artifacts[].path' "$STUB_PREPARE" |
      while read -r f; do touch "$out/$gen/$f"; done
    echo "${STUB_LATEST:-$gen}" >"$out/LATEST"
    [[ -z ${STUB_EXTRA:-} ]] || touch "$out/$STUB_EXTRA"
  fi
  if [[ $(jq -s length "$STUB_PREPARE") != 1 ]]; then sum=; fi
  show "$out" "$STUB_PREPARE" "$sum"
  ;;
*) exit 2 ;;
esac
EOF
# The stand-in backup system logs what it was given.
cat >"$scratch/bin/backup-tool" <<'EOF'
#!/bin/bash
set -euo pipefail
echo "$1 $(jq -c . "$2")" >>"$TOOL_LOG"
[[ $1 != check ]] || exit "${TOOL_CHECK:-0}"
EOF
chmod +x "$scratch/bin/hive" "$scratch/bin/backup-tool"

home=$scratch/home
mkdir -p "$home/.config/hive-backup" "$home/hive-backups/run.older/out"
cp plan.jq handoff.jq receipt.jq "$home/.config/hive-backup/"
echo older >"$home/hive-backups/run.older/out/LATEST"
echo keep >"$home/hive-backups/notes.txt"
base=$home/hive-backups
listing() {
  (cd "$base" && find . | LC_ALL=C sort)
}
before=$(listing)
# job FIXTURE [VAR=VALUE...]: run the README's job; prints its run folder.
job() {
  local fixture=$1
  shift
  cp "$fixture/external.json" "$fixture/stop-zones.json" "$home/.config/hive-backup/"
  : >"$scratch/tool.log"
  : >"$scratch/hive.log"
  env HOME="$home" PATH="$scratch/bin:$PATH" TOOL_LOG="$scratch/tool.log" HIVE_LOG="$scratch/hive.log" \
    STUB_PLAN="$fixture/plan.json" STUB_PREPARE="$fixture/prepare.json" STUB_CHANGED="$fixture/changed.json" "$@" \
    bash "$scratch/job.sh" >/dev/null 2>"$scratch/job.err"
}
# The newest run folder the job left.
left() {
  LC_ALL=C comm -13 <(echo "$before") <(listing) | grep -E '^\./run\.[^/]+$' | tail -n 1
}
for fixture in "$synthetic" $real; do
  job "$fixture" || { cat "$scratch/job.err" >&2; fail "The job failed on $fixture"; }
  [[ $(listing) == "$before" ]] || fail "The job left or removed something else: $(diff <(echo "$before") <(listing))"
  # It prepared the plan it had just checked, and nothing else.
  [[ $(cut -d' ' -f1-2 "$scratch/hive.log" | paste -sd,) == "backup plan,backup prepare" ]] || fail "The job ran other commands"
  grep -qF -- "--expect-plan-sha256 $(jq -r .planSHA256 "$fixture/plan.json") " "$scratch/hive.log" || fail "The job did not pin its plan"
  # It copied and checked the handoff of a fresh run folder.
  [[ $(cut -d' ' -f1 "$scratch/tool.log" | paste -sd' ') == "copy check" ]] || fail "The job did not copy, then check"
  jq -Rre 'sub("^[a-z]+ "; "") | fromjson | .directory' "$scratch/tool.log" |
    grep -qxE "$base/run\.[A-Za-z0-9]{10}/out/[0-9]{8}T[0-9]{6}Z-[0-9a-f]{8}" || fail "The job copied another directory"
done

# expect_kept FIXTURE STAGE VAR=VALUE...: the job must fail and keep its
# run folder. STAGE says how far it got: planned (prepare never ran),
# changed (prepare refused before writing), none (no copy), copied (its
# generation whole) or removing (stopped at the unexpected STUB_EXTRA).
expect_kept() {
  local fixture=$1 stage=$2 run
  shift 2
  if job "$fixture" "$@"; then fail "The job succeeded with $*"; fi
  run=$base/$(left)
  [[ -f $run/plan.json ]] || fail "The job did not keep its run with $*"
  case $stage in
  planned) [[ ! -s $scratch/tool.log && ! -e $run/out && ! -e $run/prepare.json ]] ||
    fail "The job went past a plan that was not approved" ;;
  changed) [[ ! -s $scratch/tool.log && ! -e $run/out ]] &&
    jq -e '.code == "plan_changed"' "$run/prepare.json" >/dev/null || fail "The job went past a changed plan" ;;
  none) [[ ! -s $scratch/tool.log ]] || fail "The job copied with $*" ;;
  copied) [[ -s $scratch/tool.log && -n $(find "$run/out" -name manifest.json) ]] ||
    fail "The job did not copy, or removed its generation, with $*" ;;
  removing) [[ -s $scratch/tool.log && -e $run/out/$STUB_EXTRA ]] || fail "The job removed $STUB_EXTRA" ;;
  esac
  before=$(listing)
}
bad=$scratch/bad
mkdir "$bad"
cp "$synthetic"/*.json "$bad/"
expect_kept "$synthetic" copied TOOL_CHECK=1
expect_kept "$synthetic" copied STUB_LATEST=20261215T020001Z-ffffffff
for STUB_EXTRA in "$gen/data/extra.tar" "$gen/other" .staging-1; do
  expect_kept "$synthetic" removing STUB_EXTRA="$STUB_EXTRA"
done
cp "$synthetic/refused.json" "$bad/prepare.json"
expect_kept "$bad" none
cat "$synthetic/prepare.json" "$synthetic/prepare.json" >"$bad/prepare.json"
expect_kept "$bad" none
cp "$synthetic/prepare.json" "$bad/prepare.json"
# Another external path, or a config other than the approved plan's.
echo '{"media/shared/library":"/srv/moved"}' >"$bad/external.json"
expect_kept "$bad" planned
cp "$synthetic/external.json" "$bad/external.json"
for change in '.planSHA256=("b"*64)' '(.configSHA256,.result.configSHA256,.handoff.configSHA256)=("b"*64)' \
  '.handoff.external[0].path="/srv/moved"' '.result.external=[] | .handoff.external=[]'; do
  jq "$change" "$synthetic/prepare.json" >"$bad/prepare.json"
  expect_kept "$bad" none
done
cp "$synthetic/prepare.json" "$bad/prepare.json"
expect_kept "$bad" none STUB_DAMAGED=1
# Only known archive names are ever removed.
jq '.result.artifacts[0].path="../../notes.txt"' "$synthetic/prepare.json" >"$bad/prepare.json"
expect_kept "$bad" copied
cp "$synthetic/prepare.json" "$bad/prepare.json"
# No stop without an approved plan.
echo '["idle"]' >"$bad/stop-zones.json"
expect_kept "$bad" planned
cp "$synthetic/stop-zones.json" "$bad/stop-zones.json"
for change in '.stops += [{zone:"other",apps:["x"]}]' '.ok=false | .outcome="refused" | .problems=["x"]' \
  'del(.planSHA256)' '.,.'; do
  jq "$change" "$synthetic/plan.json" >"$bad/plan.json"
  expect_kept "$bad" planned
done
: >"$bad/plan.json"
expect_kept "$bad" planned
# The plan changed between the check and prepare.
for fixture in "$synthetic" $real; do
  expect_kept "$fixture" changed STUB_LIVE="$(printf 'f%.0s' {1..64})"
done
if ! grep -qx older "$base/run.older/out/LATEST" || ! grep -qx keep "$base/notes.txt"; then
  fail "The job touched an older run"
fi

if [[ -n $real ]]; then
  echo "backup-inventory: all checks passed, also on the CLI's JSON"
else
  echo "backup-inventory: all checks passed (no Go: the CLI's JSON was not checked)"
fi
