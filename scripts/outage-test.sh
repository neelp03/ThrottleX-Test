#!/bin/sh
# Stops Redis, checks that the servers fail open without delay, and starts
# Redis again. Run it after "docker compose up -d --build --wait".
set -eu

docker compose stop redis
trap 'docker compose start redis' EXIT

go run ./cmd/loadtest -mode outage -clients 20 -requests 20 "$@"
