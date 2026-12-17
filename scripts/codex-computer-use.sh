#!/bin/bash
# Compatibility entry point for the original macOS launcher.
set -eu
bin="$(dirname "$0")/../dist/aipmc"
if [[ ! -x "$bin" ]]; then bin=aipmc; fi
exec "$bin" codex --computer-use -- "$@"
