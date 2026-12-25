#!/bin/sh
# Builds here, then runs the container on another machine over SSH.
#   deploy/deploy.sh HOST ADDRESS [testrig|testrig-media|testrig-voice]
# ADDRESS is the address on that machine to listen on, such as its Tailscale one.
# testrig-media adds the servers for embeddings, audio and more to those of testrig,
# and testrig-voice adds two for voice conversations to all of these.
set -eu
[ $# -ge 2 ] || { sed -n 2,6p "$0"; exit 2; }
host=$1 bind=$2 rig=${3:-}
cd "$(dirname "$0")/.."
version=$(git describe --tags --always --dirty)
make linux VERSION="$version"
tar cz --no-xattrs --no-fflags .dockerignore bin/linux/derby2 deploy | ssh "$host" 'mkdir -p ~/derby2/app && tar xz -C ~/derby2/app'
files="-f deploy/compose.yml"
[ -z "$rig" ] || files="$files -f deploy/compose.testrig.yml"
case $rig in testrig-media|testrig-voice) files="$files -f deploy/compose.testrig-media.yml" ;; esac
[ "$rig" != testrig-voice ] || files="$files -f deploy/compose.testrig-voice.yml"
ssh "$host" "cd ~/derby2/app && docker build -q -f deploy/Dockerfile.prebuilt -t derby2:latest . &&
  DERBY2_BIND=$bind DERBY2_MODELS=\$HOME/derby2/models DERBY2_TOOLS=\$HOME/derby2/tools DERBY2_VOICE=\$HOME/derby2/voice docker compose $files up -d --no-build --wait"
echo "derby2 $version runs on $host. Web UI: http://$bind:8421"
