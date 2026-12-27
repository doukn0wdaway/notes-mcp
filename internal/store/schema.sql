PRAGMA foreign_keys=ON;
PRAGMA busy_timeout=5000;

CREATE TABLE client(
  id text primary key,
  name text not null,
  host text,
  default_project text,
  token_sha256 blob not null unique,
  scope text not null,
  created_at integer not null,
  last_used_at integer,
  revoked_at integer
);

CREATE TABLE record(
  id text primary key,
  type text not null,
  subject text,
  slug text unique,
  title text not null,
  project text,
  status text not null default 'live',
  rank integer not null default 0,
  rev integer not null default 1,
  created_at integer not null,
  updated_at integer not null,
  occurred_at integer,          -- when it happened; import sets it, NULL = unknown
  accessed_at integer,
  accessed_count integer not null default 0
);
CREATE INDEX record_subject ON record(subject);
CREATE INDEX record_project ON record(project);
CREATE INDEX record_type ON record(type, status);
CREATE INDEX record_occurred ON record(occurred_at);

CREATE TABLE block(
  id text primary key,
  record_id text not null references record(id),
  ord integer not null,
  heading text,
  text text not null,
  kind text not null default 'body',
  search text not null default '',
  embed_model text, embed_dim integer, embed_vec blob,
  unique(record_id, ord)
);
CREATE INDEX block_record ON block(record_id, ord);

CREATE VIRTUAL TABLE block_fts USING fts5(search, tokenize='unicode61 remove_diacritics 2');
CREATE VIRTUAL TABLE anchor_fts USING fts5(anchor, tokenize='trigram');
CREATE VIRTUAL TABLE item_fts USING fts5(search, tokenize='unicode61 remove_diacritics 2');

CREATE TABLE list_item(
  id text primary key,
  list_id text not null references record(id),
  title text not null,
  norm text not null,
  state text not null,
  added_at integer not null,
  done_at integer,
  rating integer,
  note text,
  attrs text
);
CREATE INDEX list_item_list ON list_item(list_id, state);

CREATE TABLE link(
  src text, dst text, kind text, created_at integer,
  primary key(src, dst, kind)
);

CREATE TABLE revision(
  id integer primary key,
  record_id text,
  rev integer,
  at integer,
  client_id text,
  patch text,
  reason text
);
CREATE INDEX revision_record ON revision(record_id, rev);

CREATE TABLE event(
  id integer primary key,
  at integer,
  kind text,
  client_id text,
  payload text
);

CREATE TABLE capture(
  id integer primary key,
  at integer,
  text text not null,
  project text,
  client_id text,
  distilled_at integer,
  attempts integer default 0
);

CREATE VIRTUAL TABLE capture_fts USING fts5(text, tokenize='unicode61 remove_diacritics 2');

CREATE TABLE job(
  id integer primary key,
  kind text, payload text, run_after integer,
  attempts integer default 0, last_error text
);

CREATE TABLE eval_query(
  id integer primary key, text text not null, tier text,
  expected_ids text, created_at integer
);

CREATE TABLE recall_miss(
  id integer primary key, at integer, client_id text, query text,
  filters text, result_count integer
);

CREATE TABLE counter(name text primary key, value integer not null);

-- type is the discriminator for the whole store: a typo must fail loudly,
-- not produce a record no tool can read. block.kind is the same, one level
-- down. SQLite cannot add CHECK to an existing table without a rebuild, so
-- triggers carry the guard for both fresh and migrated databases.
CREATE TRIGGER record_type_guard_ins BEFORE INSERT ON record
WHEN NEW.type NOT IN ('fact','thread','project','list')
BEGIN SELECT RAISE(ABORT, 'record.type must be fact, thread, project or list'); END;

CREATE TRIGGER record_type_guard_upd BEFORE UPDATE OF type ON record
WHEN NEW.type NOT IN ('fact','thread','project','list')
BEGIN SELECT RAISE(ABORT, 'record.type must be fact, thread, project or list'); END;

CREATE TRIGGER block_kind_guard_ins BEFORE INSERT ON block
WHEN NEW.kind NOT IN ('body','open','summary','kv')
BEGIN SELECT RAISE(ABORT, 'block.kind must be body, open, summary or kv'); END;

CREATE TRIGGER block_kind_guard_upd BEFORE UPDATE OF kind ON block
WHEN NEW.kind NOT IN ('body','open','summary','kv')
BEGIN SELECT RAISE(ABORT, 'block.kind must be body, open, summary or kv'); END;
