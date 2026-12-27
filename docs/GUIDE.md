# notes-mcp — guide

What it is, how to use it, how it works inside, and what you should know before
putting anything into it. Two audiences: a human (the owner and whoever deploys
it) and another neural network (an agent granted access).

Short version: **one Go process, one SQLite file, one MCP server over HTTPS.
Personal memory for agents where the server, not the model, owns the record
shape.**

---

## 1. What this is

`notes` is a personal knowledge base exposed to agents over MCP. It has four
record types: fact, thread (a document made of blocks), project (operational
memory in kv), and list. Records are searched through three channels — exact
anchor match, full-text search, and vectors — and returned to the agent as
`id, anchor, project, score, channel, text`, trimmed to fit the response budget.

Why: the model has no memory between sessions, and the owner does not want to
re-explain context every time. `AGENTS.md` is instructions; `notes` is data. The
first explains how to behave; the second answers what is already known.

### Is this RAG? Yes, but not that kind

Mechanically everything is there: `recall` retrieves blocks, the agent puts them
into context and answers with them; `eval` measures recall@5. This is
retrieval-augmented generation, no caveats.

One difference defines everything else: **chunking happens at write time, not at
import time.**

| | document RAG | notes |
|---|---|---|
| what enters the store | files as-is | blocks already split by meaning |
| who splits | a 512-token chunker | the author of the block, via a heading |
| metadata | extracted from text | written explicitly: id+ord, subject, project, `occurred_at`, `kind` |
| editing | reindex the document | revise one block |
| pipeline | parser → OCR → chunker → dedup → index | `thread_append` |

The practical difference shows in the answer: a PDF chunk has no address and
often no heading — retrieval returns a piece starting with "...and so we get".
A block here has both, because it was written by someone who knew the meaning.
One block is stored in three forms at once: `text` for humans, `search` —
stemmed for FTS, `embed_vec` — int8 for cosine. The embedding input is
`heading + "\n" + text`, so the heading participates in the vector, not just in
the display.

The cost is honest: you cannot just drop a folder in. There is no PDF parser, no
OCR, no one-command markdown import. So "digestible saving" here does not mean
"upload it and we'll figure it out" — it means "write it in a shape that will not
need re-parsing later".

### What this is not

- Not Obsidian and not a wiki. No tags, no folders, no markdown files as the
  source of truth, no web UI.
- Not "chat with documents". No PDF uploads, no chunker, no attachments: only
  paths like `vault://...`, bytes are not stored.
- Not a multi-user platform. One owner, one project per token, one SQLite file.
  It does not scale horizontally and should not.
- Not a replacement for `AGENTS.md`. Agent behavior is instructions; facts live
  here.

### Key decision

**The unit of search is a block, not a note.** A note (thread) is a container of
blocks with headings. So fixing a typo does not rewrite a document — it changes
one block; the old version stays in the revision log. The same decision removes
a separate `note` type: a note and research are the same thread.

The second decision: **the agent does not choose the taxonomy.** It calls `dump`,
`remember_fact`, `thread_append` — and does not think "is this a fact or a note?".
The server decides where it goes. This is the main difference from "give the
model CRUD over tables".

---

## 2. How to use it

### 2.1 For humans

Running, tokens, settings and deployment are in [`README.md`](../README.md).
Here — how to touch the data by hand: MCP is for agents, but everything is also
available via curl.

```sh
export NOTES_URL=https://notes.example.com
export NOTES_TOKEN=nk_...

# search
curl -s $NOTES_URL/v1/recall -H "Authorization: Bearer $NOTES_TOKEN" \
  -d '{"query":"where is the sops key","k":5}' | jq

# fact
curl -s $NOTES_URL/v1/fact -H "Authorization: Bearer $NOTES_TOKEN" \
  -d '{"subject":"domain","text":"primary domain is anisi.mov, DNS on Cloudflare"}'

# raw thought
curl -s $NOTES_URL/v1/dump -H "Authorization: Bearer $NOTES_TOKEN" \
  -d '{"text":"try restic instead of borg, check speed"}'

# full record by id
curl -s "$NOTES_URL/v1/get?id=f.7a2" -H "Authorization: Bearer $NOTES_TOKEN" | jq

# what is in there
curl -s $NOTES_URL/v1/index -H "Authorization: Bearer $NOTES_TOKEN"
```

`/v1/*`: `recall`, `dump`, `fact`, `project`, `revise`, `forget`, `get`,
`index`. This is not the full API — block edits, lists, links and `review` exist
only over MCP.

**Inspect the database by eye:** `sqlite3 notes.db '.tables'`, `select * from
record`, `select id, heading, substr(text,1,80) from block
where record_id='r.1f'`. Highlighted schema — `docs/schema.html`, canonical
form — `notes://schema`.

### 2.2 For agents (connecting)

MCP config and token are in [`README.md`](../README.md), section "Connecting an
agent". Writing rules arrive in `instructions` on `initialize`; no skill is
needed because the agent gets them with the connection, not from a separate
prompt.

Two lines in `~/AGENTS.md` are enough in case the agent reaches a task without
looking at the server:

```md
- Personal memory: MCP `notes`. Before asking "what/where was it" — `recall`.
  Learned a durable fact — `remember_fact`; raw thought — `dump`.
```

### 2.3 Agent workflow

Four beats, in this order:

1. **Before a question — `recall`.** Not "what is your domain?", search first.
   Write the query in your own words, not as a literal quote: FTS stems and
   searches normalized text, so a verbatim copy is often worse.
2. **Before a project task — `notes://project/<name>`.** One resource, ~15
   lines: how to run, how to deploy, where secrets live, what not to do. It is
   cheaper and more precise than `recall` over the project.
3. **After a new durable fact — `remember_fact`.** `subject` 1–3 words, `text`
   ≤200. The server returns the three closest facts: if it is a duplicate, do
   not create a second one — fix the existing one with `revise`.
4. **A raw thought — `dump`.** Do not think about the type, do not label it, do
   not polish it. Up to 8 KB. It shows up in `recall` as `[inbox]` until the
   gardener distills it once a day.

Then by situation: a note → `thread_append` (one block per thought, short
heading, `?` at the end = open question); a list → `list_add`/`list_set`/
`list_items`; a link between records → `link`; once a week → `review`.

### 2.4 Cheat sheet: 18 tools

**Write**

| tool | shape | limit |
|---|---|---|
| `dump` | `text`, `project?` | 8 KB, no type choice |
| `remember_fact` | `subject`, `text`, `project?`, `rank?` | text ≤200 |
| `project_set` | `project?`, `key`, `value` | value ≤120, fixed key vocabulary |
| `thread_append` | `thread`, `heading`, `text`, `project?`, `subject?` | block ≤500 |
| `list_add` | `list`, `title`, `state?`, `rating?`, `note?`, `project?`, `attrs?` | note ≤300 |
| `list_set` | `item`, `title?`, `state?`, `rating?`, `note?` | — |
| `link` | `src`, `dst`, `kind` | 5 link kinds |
| `block_edit` / `block_delete` | `id`, `ord`, `heading?`, `text?` | the last block cannot be deleted |
| `revise` | `id`, `rev`, `patch` | 409 on stale `rev` |
| `forget` | `id` | soft: `status=dead` |

**Read**

| tool | purpose |
|---|---|
| `recall` | search: `query` + `type/project/state/since/until/k/budget` |
| `get` | full record: blocks (`from_ord`, `limit`, `expand`), list items, links; project kv is blocks too |
| `browse` | metadata without a query: what is in a project, facet, date range |
| `list_items` | list by name; `dropped` hidden unless requested |
| `review` | dump inbox, duplicate facts, open questions older than 30 days |
| `eval` | `add`/`run`/`suggest` — recall@5 for your own queries |

**Resources:** `notes://schema` (canonical record shape), `notes://index`
(everything that exists), `notes://project/{name}` (project memory).

---

## 3. How it works

### 3.1 One process and one file

`notesd` is a static Go binary (~13 MB, `CGO_ENABLED=0`), a distroless image,
and one SQLite connection. There is one writer anyway, and serializing readers
removes `database is locked` at no measurable cost at 50k blocks. MCP is
stateless: `POST /mcp`, no sessions, so any instance behind a load balancer can
handle any request.

Input limits: HTTP body ≤64 KB (the JSON envelope must fit a `dump` of 8 KB),
client request timeout 5 s, rate limit 60/min with burst 20 per client.

### 3.2 Data model

```
record   — a record: id, type, subject, slug, title, project, status, rank, rev,
           created_at, updated_at, occurred_at, accessed_at/count
block    — unit of search: record_id, ord, heading, text, kind,
           search (stemmed), embed_model/dim/vec
list_item— list item; people requires a unique attrs.telegram_id
link     — edge: see-also | supersedes | contradicts | part-of | depends-on
revision — every edit: reason, client, patch, old block text
event    — log: create/revise/forget, recall, embed.usage, eval.run
capture  — dump inbox; capture_fts — search over it
counter  — base36 id counters; client — tokens (sha256), scope, host, project
```

Four types:

- `fact` — `subject` (1–3 words) + `text` (≤200). One thought, the anchor for
  search.
- `thread` — blocks with headings. `title` is the name, `subject` is an optional
  facet. A `heading` ending in `?` becomes `kind=open`, and `review` will remind
  you about it later.
- `project` — operational memory: kv keys `run, deploy, secrets, access, urls,
  gotchas, never`, value ≤120. This is **not a table**: kv lives in blocks with
  `kind=kv` (`ord = 1000 + key`), so the same `recall` finds it. One unit of
  search is one block — there is nowhere for copies to drift apart.
- `list` — items `want | active | done | dropped`, rating 0–10, note ≤300.
  Indexed separately in `item_fts`, through their own lexical channel.

Invariants enforced by the server, not the model:

- `block.search` and `block_fts` are written only by the writer, in the same
  transaction as `block.text` — the search index cannot lag behind the text.
- A block has no `project` column of its own: the project comes from its record.
- `slug` is unique across the whole table. If taken by another record type,
  list/thread/project gets `<type>-<slug>`, and that is the name shown in search.
- `occurred_at` is when it happened; `created_at` is when it was recorded.
  `recall since/until` and `browse` filter by
  `coalesce(occurred_at, created_at)`.
- Soft delete: `status='dead'`. No tool physically deletes anything; a deleted
  block remains as text in `revision`.
- `revise` requires the current `rev`; a stale one returns 409. It is not a
  retry hint: `get` first, then edit.

### 3.3 What happens on write

Nothing smart, and that is a feature. `remember_fact` normalizes the subject,
checks the length, writes `record` + `block(ord=0)`, computes `search` (stemming)
and inserts into FTS in the same transaction, increments `counter`, writes
`event`, and returns the three closest existing facts. No model sits in the write
path — so a write cannot fail "because of a provider" and takes microseconds.

A block's vector is computed **later**, by a background loop (every 20 s, batch
32). That keeps writes fast; a freshly written record may take seconds to become
findable by the vector channel — lexical search covers it in the meantime.

The gardener is a separate background loop outside the synchronous write path:
once a day it reads undistilled `capture` rows, asks the model for JSON actions,
and applies them through the same store methods as MCP. The raw `dump` stays in
`capture` with `distilled_at`.

### 3.4 What happens on `recall`

The pipeline, in exactly this order:

1. **Query normalization.** Lowercase, `yo→ye` normalization, punctuation →
   spaces, snowball stemming. Stopwords (ru/en, e.g. `where`, `what`, `there`…)
   are removed only from the FTS query: without that, the `OR` pass over "where
   is the sops key" would match everything because of "where". Raw tokens are
   used for exact comparison against `subject`.
2. **Candidates, three channels.** Filters (`project`, `type`, `status`,
   `since/until`) are applied here, in SQL: a channel does not spend its top 60
   on records that would be dropped anyway.
   - *subject*: 1–3-grams of raw query tokens are matched against `subject` with
     exact `IN`, plus a trigram index over `subject+title` (typos and prefixes;
     does not work for fewer than 3 runes). So "what about zellij" finds the
     `zellij` subject, and "key for sops" finds a subject with a preposition
     inside. Project subjects are stored normalized (`nade factory`), so a
     hyphen in a query does not hurt. Rank is once per record, not once per
     block;
   - *lexical*: FTS5 bm25. Two passes — first `AND` over content words, and only
     if there are fewer than three exact hits, `OR` at half weight. Otherwise
     "where is the sops key" misses kv that only contains `sops`, while "nothing
     at all" matches everything because of "the" and "is";
   - *vectors*: cosine over int8, threshold ~0.16, limit scales with database
     size — `min(60, max(10, blocks/50))`, one block per record. A hit found
     **only** by vector gets weight 0.55 instead of 0.8: it is useful but must not
     outrank an exact word. The vector cache stores project, type, status and
     record date, so dead and foreign records are cut before selection, not
     after;
   - plus `item_fts` for lists (title/note), with no vectors.
3. **RRF fusion** `1/(60+rank)`, weights: subject 1.0, lexical 0.9, item 0.9,
   vector 0.8. The channel label is assembled from all triggered bits
   (`subject+lex`, `lex+vec`), not collapsed into one "mix".
4. **Priors:** +0.15 project match, +0.05 freshness <30 days, −0.15 `done`.
5. **Collapse:** no more than two blocks from one record; trigram Jaccard >0.8
   counts as a duplicate.
6. **Budget:** `budget*3` characters (Cyrillic ≈ 3 characters per token), a block
   is trimmed to 300 characters. A line is: id, anchor, project (`~` = personal),
   score, channel, text.
7. **Inbox:** `capture` is added as channel `[inbox]` (max 3) — and only when
   `type` is not set.

Score is normalized against an "ideal hit in two channels", not against the
maximum in the sample: a weak result must look weak. This matters more than it
seems — otherwise the agent trusts a random match.

The `project` filter is hard. Because it is applied in SQL, a separate query
counts what was cut by lexical, anchor and list channels: the end of the answer
says `more: N outside X`, so the agent sees that a record exists but belongs to
another project. This is advice, not a filter: purely vector matches outside the
project are not counted. The counter runs only when the filter reduced the
result below `K`, and is capped at one hundred: at 50k blocks a full recount cost
45 ms, now 0.4 ms, and "100+" is enough for an agent.

Benchmark on 50k blocks (AMD 9800X3D): subject 9 ms, lexical 53 ms, three words
63 ms, with a project filter 24 ms. The p95 <100 ms budget holds for the worst
FTS query (a word present in every document).

The network embedding call for the query is not included: the query vector is
cached in memory for an hour, timeout 1.5 s. If the provider does not answer,
the vector channel goes dark for 5 minutes, and `recall` does not wait for it
every time.

### 3.5 Vectors are an option, not a dependency

Enabled by a key (`NOTES_OPENROUTER_KEY` or `NOTES_OPENROUTER_KEY_FILE`); the
full variable list is in [`README.md`](../README.md). The embedding input is
`title · heading` plus block text: a short block like "set 2.4, it worked"
without a thread heading tells the vector nothing. A format version is part of
the `embed_model` key, so changing it recalculates old vectors instead of mixing
them with new ones.

Every OpenRouter request sends `provider: {zdr: true, data_collection: deny}` —
notes do not go to providers with retention. Without a ZDR endpoint the request
fails, `recall` keeps working without vectors, and the error is logged to
`event` at most 5 times per hour.

Without a key, search stays on subject + FTS. That is **a normal mode**, not
degradation: this is how the server runs on an empty setup, and how you can
stand it up without a single external bill.

### 3.6 Access and data

- Bearer `nk_<32 bytes>`, stored as `sha256` plus scope `read|write`, host,
  `default_project`, `last_used_at`. Issuing and revoking are in `README.md`.
- MCP is stateless, `POST /mcp`; `initialize` returns `instructions` — writing
  rules travel with the server instead of living in someone else's prompt.
- Migrations: `PRAGMA user_version`, applied at startup; what changed in each
  version is in `PROJECT.md`.
- Secrets: the database is **not encrypted**. The default policy is `allow`;
  `NOTES_SECRETS=reject` enables the deny-list. The rule "write a pointer
  (`sops ops/secrets.enc.yaml`), not the value" is a recommendation, not a
  guarantee. Backups are encrypted by restic; why `allow` was chosen is in
  `PROJECT.md`.

## 4. Review

### What is done well

**Record shape on the server.** The most valuable decision. The agent does not
fill a table according to its taste — it calls one of six verbs, and the server
decides where it lands. This removes the main disease of "memory for LLMs":
a month later the database holds three incompatible representations of the same
thing.

**The block as the unit of search and editing.** Fixing a typo does not rewrite
a document, revisions keep the old text, deletion is soft. For memory meant to
last years, this is cheaper than any versioning scheme layered on top.

**Search that does not lie.** RRF instead of "add up the scores", two FTS passes
instead of one, normalization against an ideal hit, a hard project filter with a
report of what was dropped. And `eval` — recall@5 over your own queries, not
"feels better".

**Vectors are optional.** No key — it works. Provider down — it works. The error
goes into the log, not into the user's answer. Many "memory servers" simply do
not start without embeddings.

**Small surface.** One binary, one file, stateless HTTP, backup via
`VACUUM INTO`. You can stand it up on a VPS in five minutes and never maintain
it.

### Where the boundaries are

- **One owner.** No users, roles, or sharing. Tokens are clients of one person,
  not accounts.
- **The gardener only distills the inbox.** `dump` is distilled once a day:
  fact, fact update, thread block, list item, or `none`. Duplicate facts and old
  open questions still stay in `review` for a human or an agent; there is no
  automatic duplicate merge yet.
- **No multi-hop.** `link` writes edges, but `recall` does not traverse them.
  "What did I decide last time I touched this topic" runs into the quality of a
  single query.
- **No import.** 87 old notes are moved by a one-off model run through MCP, one
  block per `thread_append`. There is no CLI import — deliberately, but it is
  expensive.
- **Secrets are not protected.** No encryption, no default deny-list. The model
  can write a key, and it remains in backups until retention expires.
- **Attachments are paths only.** No images or PDFs: a `vault://` link that
  breaks if the path moves.
- **No web UI.** To look by eye — `sqlite3` or `docs/schema.html`. For a
  database read by one person that is fine; for a second pair of hands it is
  not.

### What to compare it with

| | notes | markdown + git (basic-memory) | mem0 / "memory API" | Obsidian + plugin |
|---|---|---|---|---|
| source of truth | SQLite | files | their cloud | files |
| drop in a folder of documents | no (block by block) | yes | yes | yes |
| who chooses the shape | the server | human/model | library | human |
| search | subject + FTS + vec, RRF | grep/embeddings | embeddings | FTS/embeddings |
| editing | block + revision | git diff | overwrite | manually |
| autonomy | own VPS, no vendor | self-hosted | vendor | self-hosted |
| cost of an error | hourly backup | git | vendor-dependent | git |

One difference: the markdown approach optimizes for "nice for a human to read";
`notes` optimizes for "cheap and precise for an agent to remember". If the owner
reads the database more often than the agent, markdown wins. Otherwise this
does.

### Assessment

For one person with several agents and their own infrastructure, this is a solid
tool: narrow, verifiable, no vendor dependency. Its weak spots are known and
named in `docs/PROJECT.md` (import, duplicates, multi-hop), not hidden. The main
risk is not technical: **the database lives exactly as long as the agent writing
to it stays disciplined.** That is why the rules in `instructions` and
`AGENTS.md` are load-bearing, not decoration.

---

## 5. For another neural network

The block below can be pasted into a system prompt as-is. It is shorter than
`instructions` but covers decisions where agents usually break.

```md
# notes — how to use it

You have an MCP server `notes` — the owner's only memory. There are no files or
other memory: if it is not here, it does not exist.

## Before answering
- Asked "how/where/what happened" → `recall` first, in your own words (not a quote).
- A project task → read the whole `notes://project/<name>` resource first.
- Few results → broaden the query. Do NOT sweep k and do not ask the same
  question in five paraphrases.

## After
- Durable fact (will survive a week, will change a decision) → `remember_fact`:
  subject 1–3 words, text ≤200. The server returns similar records — if it is a
  duplicate, edit it with `revise`, do not create a second one.
- Raw thought, conclusion, "should try" → `dump` ≤8KB. Do not label it, do not
  invent a type: it will be distilled later.
- Document/note → `thread_append`, one block per thought. Short heading, `?` at
  the end = open question.
- Fact is stale/wrong → `revise` with the current rev (409 = re-read with `get`,
  retry). Do not "fix" it with a second fact next to it — you will get two
  contradictory ones.

## What not to do
- Do not call `forget` just to hide something: it is a soft delete, the record
  stays in revisions. For wrong text — `revise`.
- Do not write secrets as values. Write a pointer: `sops ops/secrets.enc.yaml`.
  The database is not encrypted.
- Do not create a project via `project_set` with a new key: the vocabulary is
  closed (run, deploy, secrets, access, urls, gotchas, never).
- Do not treat `browse` as search: it is metadata. For meaning — `recall`.
- Do not delete the last block of a thread and do not rewrite a whole thread for
  a typo — use `block_edit`.

## Reading recall output
`id · anchor · project · score · channel · text`
- `~` in project = personal.
- channel `item` = list item, `[inbox]` = undistilled dump.
- score is relative: 0.9 — strong match, 0.2 — "something similar".
- `more: N outside X` = the project filter cut N records. If the answer is
  empty in substance, ask again without the filter.

## Once a week
`review` — undistilled dumps, duplicate facts, open questions older than 30
days. Process them; do not let them pile up.
```

### Three things agents do wrong

1. **They write everything to `dump`.** `dump` is an inbox, not the database.
   If a thought already has the shape of a fact, it belongs in `remember_fact`;
   if it is a document — in `thread_append`. An unprocessed inbox is a dumpster.
2. **They create a "clarifying" fact instead of editing.** Two facts with the
   same subject and different text are not a clarification but a contradiction
   — `recall` will return both. The fix is `revise`.
3. **They search once.** `recall` is not Google: it stems and fuses channels, so
   "sops" and "where is the sops key" return different things. One rephrased
   query is fine; five is noise in `event`.

---

## 6. Open questions

Not bugs, but places where the decision was made by feel and awaits numbers from
`eval`:

- **Vector threshold 0.16** has not been measured on real queries.
  `text-embedding-3-small` sometimes gives unrelated texts 0.15–0.3, in which
  case the vec channel always brings 60 candidates and `recall_miss` is almost
  never written. Check with `eval`: if it is noise, raise the threshold rather
  than change weights.
- **Project prior +0.15** is comparable in size to the whole RRF spread between
  rank 1 and rank 60. After the filter fix it influences results for real for the
  first time; its weight is also a question for `eval`.
- **Multi-hop** is not implemented: `link` writes edges, `recall` does not
  traverse them. Decide after eval shows that one-step search hits a wall.

See also: [`README.md`](../README.md) (running, tokens, settings, deployment),
[`PROJECT.md`](PROJECT.md) (decisions and history), [`schema.html`](schema.html)
(highlighted schema), `notes://schema` (canonical record shape, served by the
server).
