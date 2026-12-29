#!/usr/bin/env bash
# Run the acceptance tests against a throwaway Ergo container.
#
# Starts ghcr.io/ergochat/ergo (v2.19.3, the minimum version the provider
# supports) with testdata/ircd.yaml, which enables the HTTP API with one bearer
# token. The token is random per run: it is written into a temporary copy of the
# config and never printed. The API port and the TLS IRC port (6697, the
# self-signed certificate the image generates on first start) are published on
# 127.0.0.1 only. Runs
# `go test` with TF_ACC=1 and removes the container on every exit path. It never
# talks to any other Ergo server.
set -euo pipefail

IMAGE="${ERGO_IMAGE:-ghcr.io/ergochat/ergo:v2.19.3}"
NAME="tfergo-acc-$$"
GO="${GO:-go}"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

# The plugin testing library downloads a Terraform CLI when none is found.
# Make that an explicit choice instead of a surprise.
if ! command -v terraform >/dev/null 2>&1 && [ -z "${TF_ACC_TERRAFORM_PATH:-}" ]; then
	echo "testacc: no terraform CLI on PATH. Install one or set TF_ACC_TERRAFORM_PATH." >&2
	exit 1
fi

random() { od -An -N16 -tx1 /dev/urandom | tr -d ' \n'; }

TOKEN="$(random)"
CONF="$(mktemp)"
cleanup() {
	docker rm -f "$NAME" >/dev/null 2>&1 || true
	rm -f "$CONF"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

sed "s/@API_TOKEN@/$TOKEN/" "$HERE/testdata/ircd.yaml" >"$CONF"
if grep -q '@API_TOKEN@' "$CONF" || ! grep -q "\"$TOKEN\"" "$CONF"; then
	echo "testacc: could not put the token into testdata/ircd.yaml" >&2
	exit 1
fi
chmod 644 "$CONF" # the container's user is not this one

docker run -d --name "$NAME" \
	-p 127.0.0.1::8089 \
	-p 127.0.0.1::6697 \
	-v "$CONF:/ircd/ircd.yaml:ro" \
	"$IMAGE" >/dev/null

PORT="$(docker port "$NAME" 8089/tcp | head -n1 | sed 's/.*://')"
IRC_PORT="$(docker port "$NAME" 6697/tcp | head -n1 | sed 's/.*://')"
ENDPOINT="http://127.0.0.1:${PORT}"
echo "testacc: $IMAGE as $NAME on $ENDPOINT, IRC (TLS) on 127.0.0.1:${IRC_PORT}"

ready=""
for _ in $(seq 1 60); do
	if curl -fsS -X POST -H "Authorization: Bearer $TOKEN" -d '{}' "$ENDPOINT/v1/status" >/dev/null 2>&1 &&
		(exec 3<>"/dev/tcp/127.0.0.1/${IRC_PORT}") 2>/dev/null; then
		ready=1
		break
	fi
	# A container that already exited will never become ready.
	[ "$(docker inspect -f '{{.State.Running}}' "$NAME")" = true ] || break
	sleep 1
done
if [ -z "$ready" ]; then
	echo "testacc: Ergo did not become ready; container log:" >&2
	docker logs "$NAME" >&2 || true
	exit 1
fi

export TF_ACC=1
export ERGO_ENDPOINT="$ENDPOINT"
export ERGO_IRC_ADDRESS="127.0.0.1:${IRC_PORT}"
export ERGO_API_TOKEN="$TOKEN"

# On failure show the server log, with the throwaway token removed.
if ! "$GO" test -count=1 -v -timeout 20m ./internal/provider/; then
	echo "testacc: tests failed; Ergo log:" >&2
	docker logs "$NAME" 2>&1 | tail -40 | sed "s/$TOKEN/<token>/g" >&2 || true
	exit 1
fi
