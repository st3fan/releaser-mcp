#!/bin/sh
set -eu

cd "$(dirname "$0")/.."
exec docker compose -f docker-compose.yaml -f docker-compose.dev.yaml up --build
