# notes-mcp — decisions and history

What it does and how it is built — [`GUIDE.md`](GUIDE.md); operations — in
[`../README.md`](../README.md). This file is only about "why it is this way" and
in what order it appeared: so that six months from now we do not re-litigate the
same forks.

The design document that started it all stayed in the author's private plan and
is not part of the repository. Everything below is the result of changes made
along the way.

## Status

As of 2026-12-23: P0–P2 and P1.5 (threads, browse, block edits) are in
production; schema v3, the retrieval revision (filters in SQL, subject grams,
vector cache with metadata) and the inbox gardener are in this branch, to be
deployed after review. Next — importing old notes, eval on real queries,
duplicate merging, and possibly multi-hop.

## Data model

**A block is the unit of search, not a note.** A note (thread) is a container of
blocks with headings. Everything else follows: fixing a typo changes one block,
a revision keeps the old text, deletion is soft. There is no separate `note`
type: a note and research are one shape.

**`kv` is not a table.** `project_set` writes a block `kind=kv` with
`ord = 1000 + key`, and that is the only representation of project memory. A
separate table would inevitably drift from its search copy; the unit of search
is one — a block.

**Lists are indexed separately** (`item_fts` over title/note). A list item is not
a block: it has no heading or body, but it has state and rating. In recall it
arrives through channel `item`.

**`subject` is the anchor, `title` is the name.** For a thread these are
different fields; for a fact subject is the only anchor. One main topic, no tags:
multidimensionality will appear only if eval shows it is needed.

**Event date is `occurred_at`.** `created_at` is bookkeeping; `occurred_at` is
when it happened. `recall since/until` and `browse` filter by
`coalesce(occurred_at, created_at)`.

**Soft delete.** `status='dead'`, no tool has physical deletion. A deleted block
remains as text in `revision` — the price for "nothing is lost", accepted
consciously.

**Secrets are not blocked by default.** The owner decided a note matters more
than a deny-list: `NOTES_SECRETS=reject` enables rejection. The database is not
encrypted, so the rule "write a pointer" remains a recommendation, not a
guarantee.

## Retrieval

**Normalization and stemming in Go, before inserting into FTS.** `block.text`
stays displayable; `block.search` is normalized and stemmed (snowball ru/en). If
the writer and recall disagree on "what a word is", search breaks in a way no
eval can explain.

**FTS takes two passes.** First `AND` over content words, then `OR` at half
weight if there are fewer than three exact hits. Otherwise "where is the sops
key" misses kv that only contains `sops`, while "nothing at all" matches
everything because of "the" and "is".

**Subject searches 1–3-grams, not the whole query.** The first version compared
the whole query (equality or prefix), so "what about zellij" did not hit the
`zellij` subject. Now 1–3-word phrases are checked with exact `IN`, plus a
trigram index over `subject+title` for typos. Phrases are built from **raw**
tokens: subject is stored as written, and dropping stopwords would break "key for
sops". Stopwords stay only in the FTS query.

**A project subject is normalized, not a slug.** Projects were created with
subject `nade-factory`, while the query normalizes to `nade factory`, so the
subject channel did not find projects with a hyphen. Now subject is
`nade factory`, slug and title are `nade-factory`; existing records are fixed by
migration v4.

**One rank per record in the subject channel.** Previously every block of a
matched record got its own rank in a row, so a thread of 40 blocks occupied ranks
0–39 and pushed the next record down. Now a record occupies one position, with at
most two blocks from it (the final pass collapses them anyway).

**Filters in SQL, before limits.** Originally channels collected a global top
60, and `project/type/status/since` were applied afterwards. On a large database
a narrow filter lost matches that fell outside the top. Now filters are part of
the channel query, and what was cut is counted separately by `outsideSummary` —
that produces "more: N outside X".

**`outsideSummary` is capped and does not always run.** The first version ran a
separate UNION without LIMIT on every recall with a project: at 50k blocks a
frequent word cost 45 ms — almost the whole budget. Now it is three queries with
LIMIT inside the FTS subquery, capped at 100 records ("100+"), and it runs only
when the filter reduced results below `K`. Measured: 0.4 ms instead of 45 ms.

**The vec channel is calibrated to database size.** A fixed 60 candidates is 18%
of 338 blocks in production and 0.12% of 50k. The limit is now
`min(60, max(10, blocks/50))`, and a pure vec hit (no lexical/subject overlap)
gets 0.55 instead of 0.8: on a small corpus everything "looks alike", and a
semantic neighbor must not outrun an exact word. One block per record — so a
thread of 40 blocks does not take every slot. Threshold 0.16 and weight 0.55
await eval.

**Vectors are optional.** No key or provider down — recall works on subject + FTS;
that is a normal mode, not degradation. Vectors are int8 in memory, cosine = dot
product. Record metadata sits next to the vector, so foreign projects and `dead`
records are cut before selecting the top 60. The query vector is cached for an
hour, timeout 1.5 s; after an error the channel goes dark for 5 minutes so a
dead provider does not cost 1.5 s on every recall.

**The embedding includes the heading.** `title · heading` + block text: a short
block without a thread heading tells the vector nothing. A format version is
part of the `embed_model` key (`@t2`), so changing the format recalculates old
vectors in the background instead of mixing them with new ones.

**Normalization against an ideal hit**, not the maximum in the sample: a weak
result must look weak. Otherwise the agent trusts a random match.

**Duplicates are searched twice.** `remember_fact` compares both by subject and
by fact text: the same thought under a different subject is what FTS and vectors
should catch. This lookup uses `SkipTouch`: nobody read the record, so
`accessed_count` on "similar" records does not move.

## Gardener

**The model proposes, the server applies.** `internal/garden` once a day (plus an
attempt at startup if the inbox is not empty) takes `capture WHERE distilled_at
IS NULL`, pulls similar records via `Recall`, and sends them to the
OpenAI-compatible OpenCode Inference API endpoint. The answer is strict JSON with
actions `fact` / `update_fact` / `thread_block` / `list_add` / `none`. The loop is
like `embedLoop`: without a key the gardener is disabled.

**Trust boundaries.** `update_fact` and `thread_block` may reference only ids
present in the context; project always comes from `capture.project`; lengths and
format are validated before writing; `LooksSecret` cuts secrets from automatic
actions. The raw `capture` is not deleted: on success it gets `distilled_at`, an
error increments `attempts` and leaves the dump in the inbox. `notesd garden
--dry-run` shows what the model would do without writing.

**Order and retries.** A provider error aborts the run and does not spend a
specific dump's attempt; a bad answer for one dump increments its `attempts` and
moves on. There is no scheduler in the database: the loop lives in `notesd
serve` and starts again on boot, while `garden.run`/`garden.error`/`garden.distill`
are written to `event`. Stats store no separate counters: `GardenStats` reads
those events for a window (`notesd garden --stats`, a block in `review`), so
numbers do not drift from the log.

**Duplicates are not handled here.** The gardener distills the inbox, but `DUPES`
are still shown in `review`: merging two facts requires deciding which text
survives, and silently overwriting is more dangerous than an extra question.

## Operations

**One SQLite connection.** There is one writer anyway; serializing readers
removes `database is locked` at no measurable cost at 50k blocks.

**IDs are `counter` + base36**, allocated in a transaction. The counter is not
reconstructed from `max(id)`, so ids are not reused.

**HTTP body ≤64 KB**, `dump.text` ≤8 KB. An 8 KB limit on the whole body would
contradict an 8 KB `dump`: the JSON envelope would not fit.

**Rate limit 60/min, burst 20** — a guess made before client-day metrics, not a
measurement.

**Backup is `VACUUM INTO`**, not copying a file with `-wal`. `backup verify`
opens the dump read-only and checks integrity, version and counts: a restore
drill should be a command, not a ritual.

**Create tokens only in the container.** Root on the host will create `-wal`/`-shm`
with a foreign owner, and the service under uid 65532 will stop writing.

## Decisions not in the original design

1. **`kv` is blocks** (see above): "where is the sops key" is found by the same
   `recall`.
2. **`revise.patch`** is JSON over a field whitelist; unknown fields are rejected.
   For `fact` the text is block `ord=0`; editing text = a new revision. For
   `project` it is `{"kv": {"deploy": "..."}}`.
3. **Response budget** is `budget * 3` characters (Cyrillic ≈ 3 characters per
   token), a block is trimmed to 300. There is no tokenizer, and a `budget` you
   cannot verify is decoration.
4. **`recall_miss`** is written only on zero results, deduplicated per
   client+query per day. Otherwise the table grows on every query.
5. **Stemming** is snowball ru/en in Go; `trigram` only on `subject/title` and
   does not work on strings shorter than 3 runes.
6. **`rank`** is manual importance: a tiebreaker on equal score, not a prior.
7. **One SQLite connection** — see above.
8. **Secrets `allow` by default** — see above.
9. **P2 embeddings are optional** — see above; errors are written to `event` at
   most 5 times per hour.
10. **FTS query takes two passes** — see above.
11. **Slugs are typed on collision**: `slug` is unique across the whole table,
    and list/thread/project gets `<type>-<slug>` when the name is taken. A
    numeric `-2` suffix is no longer appended.
12. **Lists live in `item_fts`, `block.project` is gone** (schema v3): one field —
    one place. Type and kind are protected by triggers.

## Migrations

`PRAGMA user_version`, applied at startup. Current version — 4.

- **v1→v2**: `research` → `thread`; `occurred_at` + index; `capture_fts` with
  reindexing of existing dumps.
- **v2→v3**: lists get `item_fts`; kv is folded into blocks; `block.project` is
  removed; `type`/`kind` are protected by triggers.
- **v3→v4**: project subjects are normalized (`nade-factory` → `nade factory`),
  the anchor is rebuilt. Without this the subject channel did not find projects
  with a hyphen.

## Next steps

1. Import old notes with a model over MCP: `thread` + blocks + `occurred_at`, one
   `thread_append` per block. We are not writing a CLI import — it is a one-off
   run.
2. `eval add` on real queries, three tiers including multi-hop; use the numbers
   to tune the vector threshold and project prior weight.
3. Gardener v2: merge duplicate facts from `DUPES` and process old open
   questions. Inbox distillation is already implemented in `internal/garden`.
4. `related` (1–2 hops over `link` with provenance) — only if eval shows that
   one-step search hits a wall.
