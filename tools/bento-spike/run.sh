#!/usr/bin/env bash
# Runs the whole spike: unit tests without Docker, then the NATS JetStream
# tests (ack/nack, kill -9) against a container in a uniquely named compose
# project. Removes only that project and the image it pulled.
set -euo pipefail
cd "$(dirname "$0")"
PROJECT="bento-spike-$$-$(date +%s)"
export SPIKE_NATS_PORT="${SPIKE_NATS_PORT:-56190}"
export SPIKE_NATS_URL="nats://127.0.0.1:${SPIKE_NATS_PORT}"
cleanup() { docker compose -p "$PROJECT" down -v --remove-orphans >/dev/null 2>&1 || true; }
trap cleanup EXIT
go test -count=1 -v -run 'Input|Nack|Close|Output' ./... -skip 'JetStream|Kill|WithoutAck'
docker compose -p "$PROJECT" up -d
for i in $(seq 1 30); do
  curl -sf "http://127.0.0.1:${SPIKE_NATS_PORT}" >/dev/null 2>&1 || nc -z 127.0.0.1 "$SPIKE_NATS_PORT" && break
  sleep 1
done
sleep 2
go test -count=1 -v -run 'JetStream|Kill|WithoutAck' ./...
