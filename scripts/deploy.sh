#!/usr/bin/env bash
# Build notesd locally and deploy the binary to naboo (deploy/naboo/docker-compose.yaml).
#
#   1. go build (static linux/amd64, from the working copy — including uncommitted files)
#   2. scp to $REMOTE_DIR/bin/notesd.new and mv over the old one (atomic)
#   3. docker restart notesd — the image is empty (distroless), the binary is mounted from ./bin
#
#   HOST=root@naboo REMOTE_DIR=/root/notes ./scripts/deploy.sh
set -euo pipefail

HOST="${HOST:-root@naboo}"
REMOTE_DIR="${REMOTE_DIR:-/root/notes}"
cd "$(dirname "$0")/.."

echo "==> Build"
mkdir -p .dev/deploy
build='CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o .dev/deploy/notesd ./cmd/notesd'
if command -v go >/dev/null; then sh -c "$build"; else nix develop -c sh -c "$build"; fi

echo "==> Directories on $HOST:$REMOTE_DIR"
ssh "$HOST" "
  set -e
  mkdir -p '$REMOTE_DIR/bin' '$REMOTE_DIR/data' '$REMOTE_DIR/backups'
  # container env: keys and models. An empty file disables vectors.
  touch '$REMOTE_DIR/notes.env'
  chmod 600 '$REMOTE_DIR/notes.env'
  # uid 65532 = nonroot in distroless; the database and dumps must be owned by it
  chown 65532:65532 '$REMOTE_DIR/data' '$REMOTE_DIR/backups'
"

echo "==> Compose"
scp -q deploy/naboo/docker-compose.yaml "$HOST:$REMOTE_DIR/docker-compose.yaml.new"
ssh "$HOST" "
  set -e
  if [ -f '$REMOTE_DIR/docker-compose.yaml' ]; then
    cp -f '$REMOTE_DIR/docker-compose.yaml' '$REMOTE_DIR/docker-compose.yaml.bak'
  fi
  mv -f '$REMOTE_DIR/docker-compose.yaml.new' '$REMOTE_DIR/docker-compose.yaml'
"

echo "==> Deploying to $HOST:$REMOTE_DIR/bin/notesd"
scp -q .dev/deploy/notesd "$HOST:$REMOTE_DIR/bin/notesd.new"
ssh "$HOST" "
  set -e
  chmod 755 '$REMOTE_DIR/bin/notesd.new'
  mv -f '$REMOTE_DIR/bin/notesd.new' '$REMOTE_DIR/bin/notesd'
  cd '$REMOTE_DIR'
  docker compose up -d --no-build
  # the config may not have changed, but the binary is definitely new
  docker restart notesd >/dev/null
  for i in \$(seq 30); do
    s=\$(docker inspect -f '{{.State.Health.Status}}' notesd 2>/dev/null || echo missing)
    [ \"\$s\" = healthy ] && break
    sleep 2
  done
  echo \"notesd: \$s\"
  [ \"\$s\" = healthy ]
"
echo "==> Done"
