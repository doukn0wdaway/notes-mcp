# notes-mcp — personal memory for agents

One SQLite file, one Go process, one MCP server over HTTPS. The idea: a model has
no memory between sessions — facts, threads, projects and lists live here, and the
record shape is defined by the server, not by the model.

- What it does and how it works — [`docs/GUIDE.md`](docs/GUIDE.md)
- Why it is built this way — [`docs/PROJECT.md`](docs/PROJECT.md)
- Database schema, highlighted — [`docs/schema.html`](docs/schema.html)

This file covers operations only: running, tokens, settings, and deployment.

## Quick start

```sh
nix develop                     # go, gopls, sqlite
go test ./...
go build -o notesd ./cmd/notesd

export NOTES_DB=$PWD/notes.db   # default is /data/notes.db; it does not exist locally
./notesd token add opencode@laptop --host laptop
./notesd serve                  # :8080 → /mcp, /v1/*, /healthz
```

`--project X` stores `X` in the token's `default_project`: tools may omit `project`
and writes land in that project. Without the flag the project is empty (personal).
The token is printed once; only its `sha256` is stored in the database.

## CLI

| command | what it does |
|---|---|
| `notesd serve` | run the server on `NOTES_ADDR` |
| `notesd token add <name> [--host H] [--project P] [--scope read\|write]` | issue a token (default scope `write`) |
| `notesd token list` | list clients, scope, host, project |
| `notesd token revoke <name>` | revoke a token; requests with it get 401 immediately |
| `notesd embed` | backfill vectors manually |
| `notesd garden [--dry-run] [--limit N]` | distill the inbox once (dry-run shows decisions without writing) |
| `notesd garden --stats [--days N]` | gardener stats for the last N days and recent errors |
| `notesd backup` | `VACUUM INTO $NOTES_BACKUP_DIR` |
| `notesd backup verify <file>` | read-only dump check: integrity, schema version, counts |
| `notesd healthcheck` | `GET /healthz` (for Docker images without curl) |
| `notesd version` | version |

## Settings

None are required: every setting has a default. Locally, `NOTES_DB` is only needed
because the default `/data` directory does not exist on the machine.

| variable | default | meaning |
|---|---|---|
| `NOTES_ADDR` | `:8080` | HTTP listen address |
| `NOTES_DB` | `/data/notes.db` | database file |
| `NOTES_SECRETS` | `allow` | `reject` enables the secrets deny-list |
| `NOTES_BACKUP_DIR` | `/backup` | dump directory |
| `NOTES_BACKUP_EVERY` | `1h` | backup interval |
| `NOTES_BACKUP_KEEP` | `48` | number of dumps to keep |
| `NOTES_OPENROUTER_KEY` | — | enables embeddings |
| `NOTES_OPENROUTER_KEY_FILE` | — | same, read from a file: better for `chmod 600` |
| `NOTES_EMBED_MODEL` | `openai/text-embedding-3-small` | embedding model |
| `NOTES_EMBED_DIM` | `1536` | vector dimension; validated |
| `NOTES_EMBED_URL` | OpenRouter `/api/v1/embeddings` | OpenAI-compatible endpoint |
| `NOTES_EMBED_EVERY` | `20s` | background cycle interval |
| `NOTES_EMBED_BATCH` | `32` | blocks per request (max 128) |
| `NOTES_OPENCODE_KEY` | — | OpenCode Console API key (Models only); enables the gardener |
| `NOTES_OPENCODE_KEY_FILE` | — | same, read from a file: better for `chmod 600` |
| `NOTES_GARDEN_MODEL` | `deepseek-v4.1-flash` | gardener model |
| `NOTES_GARDEN_URL` | `https://opencode.ai/inference/go/openai/v1/chat/completions` | endpoint (OpenAI-compatible) |
| `NOTES_GARDEN_EVERY` | `24h` | inbox distillation interval |
| `NOTES_GARDEN_BATCH` | `20` | dumps per run |
| `NOTES_GARDEN_RETRY` | `30m` | retry after a provider error (capped at `EVERY`) |

Without the embeddings key, vectors are disabled — that is a normal mode, not an
error. Without `NOTES_OPENCODE_KEY` the gardener is also disabled: `dump` entries
simply accumulate in the inbox and can be processed manually with
`notesd garden --dry-run`.

### Gardener

At startup (if the inbox is not empty) and then once per `NOTES_GARDEN_EVERY`, the
server sends undistilled `capture` rows to the OpenCode Inference API and applies
the returned actions: a short fact, an update to an existing fact, a thread block,
a list item, or `none`. The model only proposes JSON actions; validation of
lengths, projects, context ids and secrets happens on the server. On success the
capture gets `distilled_at` and disappears from `[inbox]`; a model error increments
`attempts` and leaves the dump queued. The gardener does not merge duplicate facts
yet — that is a separate step.

Run results and errors are written to `event` (`garden.run`, `garden.error`,
`garden.distill`); `notesd garden --stats` shows a 7-day summary (or `--days N`),
and `review` appends it as its last block.

## Deploying to naboo

Everything lives in `/root/notes`: the binary, data, dumps, compose file, and
`notes.env`. First deploy and updates use the same command:

```sh
./scripts/deploy.sh
```

The script builds `linux/amd64` from the working copy, creates the directories and
`notes.env`, copies `deploy/naboo/docker-compose.yaml`, swaps the binary in with
`mv`, and waits for `healthy`. `HOST` and `REMOTE_DIR` can be overridden via
environment variables.

Create tokens **only inside the container**, otherwise SQLite creates `-wal`/`-shm`
files owned by root and the service running as uid 65532 can no longer write:

```sh
ssh naboo docker exec notesd /app/notesd token add opencode@laptop \
  --host laptop --project nade-factory
```

Secrets go into `/root/notes/notes.env` (`chmod 600`); compose reads it as
`env_file`. For the gardener, put `NOTES_OPENCODE_KEY=oc_sk_...` there too (an
OpenCode Console key with Models-only access).

### Two compose files — don't mix them up

| | `compose.yaml` (root) | `deploy/naboo/docker-compose.yaml` |
|---|---|---|
| image | built from `Dockerfile` | distroless, binary in `./bin` |
| binary path in container | `/notesd` | `/app/notesd` |
| domain | `${NOTES_HOST}` (example `notes.example.com`) | `notes.anisi.mov` |
| certificate | `${NOTES_CERTRESOLVER:-letsencrypt}` | `cf` |
| data | named volume | bind mount `./data` |
| purpose | local / own Docker | production on naboo |

`docker exec` paths differ: `/notesd` for the root compose file, `/app/notesd`
for the production container.

## Connecting an agent

`~/.config/opencode/opencode.json` (global — applies to all projects):

```jsonc
{
  "mcp": {
    "servers": {
      "notes": {
        "type": "remote",
        "url": "https://notes.example.com/mcp",
        "oauth": false,
        "headers": { "Authorization": "Bearer {env:NOTES_TOKEN}" }
      }
    }
  }
}
```

`oauth: false` is required: the server only supports Bearer auth, there is no
OAuth. The server negotiates the protocol version itself — it replies `2025-06-18`
to anything it does not match, so `protocol` is not needed in the config.

`NOTES_TOKEN` lives in the OpenCode process environment, not in the config. Check:
`opencode mcp list` → `notes connected`.

Writing rules are delivered in `instructions` on `initialize`. Two lines in
`~/AGENTS.md` are enough in case the agent did not look at the server:

```md
- Personal memory: MCP `notes`. Before asking "where/how was it" — `recall`.
  Learned a durable fact — `remember_fact`; raw thought — `dump`.
```

## Operations

```sh
curl https://notes.example.com/healthz          # SELECT 1
ssh naboo docker logs -f notesd                 # logs
ssh naboo docker exec notesd /app/notesd backup verify /backup/notes-<ts>.db
NOTES_URL=... NOTES_TOKEN=... ./scripts/smoke.sh
```

Backups: `VACUUM INTO` once an hour, 48 files kept. Copying `.db-wal` manually is
pointless. Restore drill: run `backup verify` against a real dump once a week —
integrity, schema version, record and block counts. The test
`go test ./internal/store -run 'TestBackup|TestVerify'` checks the same path on a
temporary database.

Migrations run at startup based on `PRAGMA user_version`; the current version is 4.
The secrets policy (`allow` by default) and why the database is not encrypted are
covered in [`docs/GUIDE.md`](docs/GUIDE.md), section 3.6.
