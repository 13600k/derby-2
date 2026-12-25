#!/bin/sh
# Runs every drill against a router deployed with the test servers.
cd "$(dirname "$0")" || exit 2
: "${DERBY2_DRILL:?a private folder for passwords and keys}"
export DERBY2_DRILL
umask 077; mkdir -p "$DERBY2_DRILL"
[ -s "$DERBY2_DRILL/pass" ] || openssl rand -base64 18 > "$DERBY2_DRILL/pass"
[ -d node_modules ] || npm ci --no-audit --no-fund || exit 1
if [ -s "$DERBY2_DRILL/keys.json" ]; then node signin.mjs; else node setup.mjs; fi || exit 1
node models.mjs || exit 1

bad=0
# Each round uses separate model servers, so its drills don't slow each other.
round() {
  pids=
  for d in "$@"; do node $d > "$DERBY2_DRILL/$(echo "$d" | tr ' .' '--').log" 2>&1 & pids="$pids $!"; done
  for p in $pids; do wait "$p" || bad=1; done
  for d in "$@"; do echo "== $d"; cat "$DERBY2_DRILL/$(echo "$d" | tr ' .' '--').log"; done
}
make -s -C ../.. build || exit 1
round sdks.mjs images.mjs scripted.mjs ollama.mjs
round breakin.mjs revoke.mjs others.mjs video.mjs
round load.mjs recall.mjs strict.mjs
round kill.mjs
round cache.mjs
round handoff.mjs
round keyboard.mjs voice.mjs
# A small model manages this with one tool. With every tool it is too slow on a
# CPU, or gives up; scripted.mjs covers that part.
round "agent.mjs claude claude-drill 150 --tools Read"
exit $bad
