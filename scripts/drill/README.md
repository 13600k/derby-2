# Drills

They test a deployed router with real clients, and they kill model servers. Use
a router set up with `deploy/deploy.sh HOST ADDRESS testrig-media`, not one that
agents depend on. `testrig-voice` adds two servers for the voice drill; without
them it is skipped. They need a voice model, see `deploy/compose.testrig-voice.yml`.
`ollama.mjs` is for an Ollama on your own computer that has `qwen3:0.6b`. Set
`DERBY2_OLLAMA` to its address, such as `127.0.0.1:11434`, or it is skipped.
`strict.mjs` starts one more container on the router's machine, `derby2-strict`, and
removes it again.

    export DERBY2_HOST=myserver          # its name for ssh
    export DERBY2_ADDRESS=100.64.0.1     # the address it listens on
    export DERBY2_DRILL=$HOME/.derby2-drill
    scripts/drill/run.sh

`DERBY2_DRILL` keeps the admin password, the API keys and the logs. Claude Code
and Codex get empty home folders in it, so your own logins are not used. The
drills need macOS for its `say` command, Node, Chrome, `claude` in the PATH, and `npm ci` done in `web/`.
