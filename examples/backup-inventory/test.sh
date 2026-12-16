#!/bin/bash
# Offline, on synthetic input, in a fresh temporary folder: no Hive
# service, socket, sudo or real data. With Go, it also captures the JSON of
# the real prepare and verify commands from the CLI's test fixtures,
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

# Synthetic outputs of hive backup prepare --all --allow-stop --json and
# hive backup verify --json, in the shape of the CLI's. Every path starts
# with the placeholder root, which the stand-in hive below replaces.
root=/placeholder/out
gen=20261215T020000Z-0a1b2c3d
sum=$(printf 'a%.0s' {1..64})
conf=$(printf 'c%.0s' {1..64})
synthetic=$scratch/synthetic
mkdir "$synthetic"
jq -n --arg root "$root" --arg gen "$gen" --arg sum "$sum" --arg conf "$conf" '
  ($root + "/" + $gen) as $dir
  | {directory: $dir, generation: $gen, created: "2026-12-15T02:00:00Z",
     manifestSHA256: $sum, configSHA256: $conf, scope: {}, files: 2, bytes: 4096,
     artifacts: [
       {id: ("image/sha256:" + "1" * 64), path: ("data/" + "2" * 64 + ".tar"), size: 2048, sha256: ("3" * 64)},
       {id: "media/volume/notes-db", path: ("data/" + "4" * 64 + ".tar"), size: 2048, sha256: ("5" * 64)}],
     external: ["media/shared/library"]} as $r
  | {ok: true, outcome: "prepared", scope: {}, config: "/home/owner/config", configSHA256: $conf,
     stops: [{zone: "media", apps: ["notes"]}], result: $r,
     handoff: {generation: $gen, directory: $dir, manifestSHA256: $sum, configSHA256: $conf,
               external: [{id: "media/shared/library", path: "/srv/library"}]},
     next: [{purpose: "Check this generation again later, offline.", command: ("hive backup verify --input " + $dir)}]}' \
  >"$synthetic/prepare.json"
jq '{ok: true, outcome: "verified", input: .result.directory, viaLatest: false, result}' \
  "$synthetic/prepare.json" >"$synthetic/verify.json"
jq '{ok: false, outcome: "refused", scope: {}, output: "/placeholder/out", stops,
     error: "This backup stops 1 app(s). Add --allow-stop to allow it."}' \
  "$synthetic/prepare.json" >"$synthetic/refused.json"
jq '.input = "/placeholder/out" | .viaLatest = true' "$synthetic/verify.json" >"$synthetic/latest.json"
echo '{"media/shared/library":"/srv/library"}' >"$synthetic/external.json"
echo '["media/shared/library"]' >"$synthetic/restored.json"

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
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Sheraff/hive/internal/backup"
)

// Writes what prepare and verify print, for examples/backup-inventory.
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
	h.env.backup.prepare = func(_ context.Context, p backup.Plan, out string, _ bool, _ backup.Remote, recheck func(backup.Plan) error) (backup.Result, error) {
		if err := recheck(p); err != nil {
			return backup.Result{}, err
		}
		return generationResult(filepath.Join(out, gen)), nil
	}
	h.env.backup.verify = func(_ context.Context, in string) (backup.Result, error) {
		return generationResult(filepath.Join(root, gen)), nil
	}
	for _, c := range []struct {
		name string
		code int
		args []string
	}{
		{"prepare.json", exitDone, []string{"backup", "prepare", "--all", "--allow-stop", "--output", root, "--json"}},
		{"refused.json", exitRefused, []string{"backup", "prepare", "--all", "--output", root, "--json"}},
		{"verify.json", exitDone, []string{"backup", "verify", "--input", filepath.Join(root, gen), "--json"}},
		{"latest.json", exitDone, []string{"backup", "verify", "--input", root, "--json"}},
	} {
		out, diag, code := runEnv(t, h.env, c.args...)
		if code != c.code {
			t.Fatalf("%s: %d %s %s", c.name, code, out, diag)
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
  # The synthetic documents keep the keys of the real ones.
  shape() {
    jq -S '{top: keys, result: (.result | keys), handoff: (.handoff | keys?),
            external: (.handoff.external[0] | keys?), artifact: (.result.artifacts[0] | keys - ["tree"])}' "$1"
  }
  for f in prepare.json verify.json; do
    [[ $(shape "$synthetic/$f") == "$(shape "$real/$f")" ]] || fail "The synthetic $f differs from the CLI's."
  done
fi

# handoff.jq, alone.
handoff() {
  jq -se --arg root "$root" --argjson reviewed "$reviewed" -f handoff.jq
}
receipt() {
  jq -se --argjson restored "$restored" -f receipt.jq
}
for fixture in "$synthetic" $real; do
  reviewed=$(cat "$fixture/external.json")
  prepared=$(cat "$fixture/prepare.json")
  record=$(handoff <<<"$prepared")
  jq -e --argjson p "$prepared" '. == $p.handoff' <<<"$record" >/dev/null
  for f in refused.json verify.json latest.json; do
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
  'del(.handoff)' 'del(.result)' '.,.' '[.]' 'null'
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
# The stand-in hive lays out the run folder as prepare does and prints the
# fixture, with the placeholder root replaced by the real one.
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
  jq --arg root "$1" '(.. | strings | select(startswith("/placeholder/out")))
    |= $root + ltrimstr("/placeholder/out")' "$2"
  jq -en 'first(inputs) | .ok == true' "$2" >/dev/null
}
case "$1 $2" in
"backup prepare")
  out=$(value --output "$@")
  mkdir -m 700 "$out"
  touch "$out/.hive-backup-root" "$out/.lock"
  if jq -en 'first(inputs) | .ok == true' "$STUB_PREPARE" >/dev/null; then
    gen=$(jq -rn 'first(inputs) | .result.generation' "$STUB_PREPARE")
    mkdir -m 700 "$out/$gen" "$out/$gen/data"
    touch "$out/$gen/manifest.json" "$out/$gen/manifest.sha256"
    jq -rn 'first(inputs) | .result.artifacts[].path' "$STUB_PREPARE" |
      while read -r f; do touch "$out/$gen/$f"; done
    echo "${STUB_LATEST:-$gen}" >"$out/LATEST"
    [[ -z ${STUB_EXTRA:-} ]] || touch "$out/$STUB_EXTRA"
  fi
  show "$out" "$STUB_PREPARE"
  ;;
"backup verify")
  show "$(dirname "$(value --input "$@")")" "$STUB_VERIFY"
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
cp handoff.jq receipt.jq "$home/.config/hive-backup/"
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
  cp "$fixture/external.json" "$home/.config/hive-backup/external.json"
  : >"$scratch/tool.log"
  env HOME="$home" PATH="$scratch/bin:$PATH" TOOL_LOG="$scratch/tool.log" \
    STUB_PREPARE="$fixture/prepare.json" STUB_VERIFY="$fixture/verify.json" "$@" \
    bash "$scratch/job.sh" >/dev/null 2>"$scratch/job.err"
}
# The newest run folder the job left.
left() {
  LC_ALL=C comm -13 <(echo "$before") <(listing) | grep -E '^\./run\.[^/]+$' | tail -n 1
}
for fixture in "$synthetic" $real; do
  job "$fixture" || { cat "$scratch/job.err" >&2; fail "The job failed on $fixture"; }
  [[ $(listing) == "$before" ]] || fail "The job left or removed something else: $(diff <(echo "$before") <(listing))"
  # It copied and checked the handoff of a fresh run folder.
  [[ $(cut -d' ' -f1 "$scratch/tool.log" | paste -sd' ') == "copy check" ]] || fail "The job did not copy, then check"
  jq -Rre 'sub("^[a-z]+ "; "") | fromjson | .directory' "$scratch/tool.log" |
    grep -qxE "$base/run\.[A-Za-z0-9]{10}/out/[0-9]{8}T[0-9]{6}Z-[0-9a-f]{8}" || fail "The job copied another directory"
done

# expect_kept FIXTURE STAGE VAR=VALUE...: the job must fail and keep its
# run folder. STAGE says how far it got: none (no copy), copied (its
# generation whole) or removing (stopped at the unexpected STUB_EXTRA).
expect_kept() {
  local fixture=$1 stage=$2 run
  shift 2
  if job "$fixture" "$@"; then fail "The job succeeded with $*"; fi
  run=$base/$(left)
  [[ -f $run/prepare.json ]] || fail "The job did not keep its run with $*"
  case $stage in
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
echo '{"media/shared/library":"/srv/moved"}' >"$bad/external.json"
expect_kept "$bad" none
cp "$synthetic/external.json" "$bad/external.json"
for change in '.result.manifestSHA256=("b"*64)' '.input+="/.."' '.ok=false' '.,.'; do
  jq "$change" "$synthetic/verify.json" >"$bad/verify.json"
  expect_kept "$bad" none
done
cp "$synthetic/latest.json" "$bad/verify.json"
expect_kept "$bad" none
: >"$bad/verify.json"
expect_kept "$bad" none
if [[ -n $real ]]; then
  cp "$real"/*.json "$bad/"
  cp "$real/latest.json" "$bad/verify.json"
  expect_kept "$bad" none
fi
if ! grep -qx older "$base/run.older/out/LATEST" || ! grep -qx keep "$base/notes.txt"; then
  fail "The job touched an older run"
fi

if [[ -n $real ]]; then
  echo "backup-inventory: all checks passed, also on the CLI's JSON"
else
  echo "backup-inventory: all checks passed (no Go: the CLI's JSON was not checked)"
fi
