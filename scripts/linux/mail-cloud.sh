#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
BIN="$ROOT/mail-cloud"
CONFIG="${2:-$ROOT/config.toml}"
ACTION="${1:-run}"
VERSION="$(tr -d '[:space:]' <"$ROOT/VERSION")"

ensure_go() {
	if ! command -v go >/dev/null 2>&1; then
		echo "mail-cloud: Go was not found. Install it from https://go.dev/dl/" >&2
		exit 1
	fi
}

build() {
	ensure_go
	cd "$ROOT"
	echo "[mail-cloud] Tidying modules..."
	go mod tidy
	echo "[mail-cloud] Building Linux executable..."
	go build -trimpath -ldflags "-X main.version=$VERSION" -o "$BIN" ./cmd/mail-cloud
	echo "[mail-cloud] Built: $BIN"
}

run() {
	if [[ ! -x "$BIN" ]]; then
		build
	fi
	echo "[mail-cloud] Starting with $CONFIG"
	exec "$BIN" -config "$CONFIG"
}

stop() {
	local target=""
	local stopped=0
	if [[ -e "$BIN" ]]; then
		target="$(readlink -f "$BIN")"
	fi
	while read -r pid; do
		[[ -n "$pid" ]] || continue
		local actual
		actual="$(readlink -f "/proc/$pid/exe" 2>/dev/null || true)"
		if [[ -n "$target" && "$actual" == "$target" ]]; then
			echo "[mail-cloud] Stopping PID $pid"
			kill -TERM "$pid"
			stopped=1
		fi
	done < <(pgrep -x mail-cloud 2>/dev/null || true)
	if [[ "$stopped" -eq 0 ]]; then
		echo "[mail-cloud] No local process is running."
	fi
}

usage() {
	cat <<'EOF'
Usage: mail-cloud.sh [run|build|stop] [config-path]

  run    Start the service. This is the default action.
  build  Build the local Linux executable.
  stop   Stop the instance launched from this directory.
EOF
}

case "$ACTION" in
run) run ;;
build) build ;;
stop) stop ;;
help | --help | -h) usage ;;
*)
	echo "mail-cloud: unknown action: $ACTION" >&2
	usage >&2
	exit 1
	;;
esac
