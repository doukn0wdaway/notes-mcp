package store

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"

	"notes/internal/text"
)

//go:embed schema.sql
var schemaSQL string

var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("revision conflict")
)

// SchemaVersion is the PRAGMA user_version this build writes and expects.
const SchemaVersion = 4

// Invalid is a rejected write: the caller sees why, nothing enters the DB.
type Invalid struct{ Msg string }

func (e *Invalid) Error() string { return e.Msg }

func invalid(format string, a ...any) error { return &Invalid{Msg: fmt.Sprintf(format, a...)} }

type Store struct {
	db            *sql.DB
	now           func() time.Time
	embedder      Embedder
	secretsPolicy string

	mu   sync.Mutex
	qvec map[string]qvec

	vecMu    sync.Mutex
	vecCache []vecRow

	// embedDown is a unix deadline: while it is in the future the vector
	// channel is skipped. A dead provider must cost one timeout, not ten
	// seconds on every recall.
	embedDown atomic.Int64
}

// Open creates or migrates the database. One connection on purpose: SQLite
// has one writer anyway, and serializing readers removes a whole class of
// "database is locked" reports without measurable cost at this size.
func Open(path string) (*Store, error) {
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		db.Close()
		return nil, err
	}
	s := &Store{db: db, now: time.Now, secretsPolicy: "allow"}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

// SetSecretPolicy controls the deny-list. The owner's call: "allow" lets a
// note through even if it looks like a key; "reject" refuses the write.
func (s *Store) SetSecretPolicy(p string) {
	if p != "reject" {
		p = "allow"
	}
	s.secretsPolicy = p
}

func (s *Store) secretRejected(v string) bool {
	return s.secretsPolicy == "reject" && text.LooksSecret(v)
}

func (s *Store) migrate() error {
	var v int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return err
	}
	if v >= SchemaVersion {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if v == 0 {
		// Fresh database: schema.sql is already the current shape.
		if _, err := tx.Exec(schemaSQL); err != nil {
			return err
		}
	} else {
		if v == 1 {
			// research became thread; notes need their own event date; capture
			// must be searchable until the gardener exists.
			if _, err := tx.Exec(`ALTER TABLE record ADD COLUMN occurred_at INTEGER`); err != nil {
				return err
			}
			if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS record_occurred ON record(occurred_at)`); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE record SET type = 'thread' WHERE type = 'research'`); err != nil {
				return err
			}
			if _, err := tx.Exec(`CREATE VIRTUAL TABLE IF NOT EXISTS capture_fts USING fts5(text, tokenize='unicode61 remove_diacritics 2')`); err != nil {
				return err
			}
			// Stemming lives in Go, so existing captures are re-inserted one by
			// one instead of a SQL SELECT.
			crows, err := tx.Query(`SELECT id, text FROM capture`)
			if err != nil {
				return err
			}
			type cap struct {
				id   int64
				text string
			}
			var caps []cap
			for crows.Next() {
				var c cap
				if err := crows.Scan(&c.id, &c.text); err != nil {
					crows.Close()
					return err
				}
				caps = append(caps, c)
			}
			crows.Close()
			for _, c := range caps {
				if _, err := tx.Exec(`INSERT INTO capture_fts(rowid, text) VALUES(?, ?)`, c.id, text.SearchText(c.text)); err != nil {
					return err
				}
			}
		}
		if v < 3 {
			if err := migrateV3(tx); err != nil {
				return err
			}
		}
		if v < 4 {
			if err := migrateV4(tx); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, SchemaVersion)); err != nil {
		return err
	}
	return tx.Commit()
}

// migrateV4 normalizes project subjects. Projects were created with the slug
// as subject ("nade-factory"), while queries normalize to "nade factory", so
// the subject channel could never match a project by name.
func migrateV4(tx *sql.Tx) error {
	type proj struct {
		id, subject, title string
	}
	rows, err := tx.Query(`SELECT id, coalesce(subject,''), coalesce(title,'')
		FROM record WHERE type = 'project'`)
	if err != nil {
		return err
	}
	var ps []proj
	for rows.Next() {
		var p proj
		if err := rows.Scan(&p.id, &p.subject, &p.title); err != nil {
			rows.Close()
			return err
		}
		ps = append(ps, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, p := range ps {
		src := p.subject
		if src == "" {
			src = p.title
		}
		norm := text.Normalize(src)
		if norm == p.subject && norm != "" {
			continue
		}
		if _, err := tx.Exec(`UPDATE record SET subject = ? WHERE id = ?`, norm, p.id); err != nil {
			return err
		}
		if err := updateAnchor(tx, p.id, norm, p.title); err != nil {
			return err
		}
	}
	return nil
}

// migrateV3 folds the duplicated stores into the record model: list items get
// their own FTS rows, project kv stops living twice, and block.project stops
// shadowing record.project. Guards for the type discriminator land here too.
func migrateV3(tx *sql.Tx) error {
	if _, err := tx.Exec(`CREATE VIRTUAL TABLE IF NOT EXISTS item_fts USING fts5(search, tokenize='unicode61 remove_diacritics 2')`); err != nil {
		return err
	}
	type item struct {
		rowid int64
		title string
		note  string
	}
	irows, err := tx.Query(`SELECT rowid, title, coalesce(note,'') FROM list_item`)
	if err != nil {
		return err
	}
	var items []item
	for irows.Next() {
		var it item
		if err := irows.Scan(&it.rowid, &it.title, &it.note); err != nil {
			irows.Close()
			return err
		}
		items = append(items, it)
	}
	irows.Close()
	for _, it := range items {
		if _, err := tx.Exec(`INSERT INTO item_fts(rowid, search) VALUES(?,?)`, it.rowid, text.SearchText(it.title, it.note)); err != nil {
			return err
		}
	}

	// Every kv write already produced a mirror block, but a row added behind
	// project_set must not be lost on the way out.
	type kvRow struct {
		recordID, key, value string
		ord                  int
	}
	krows, err := tx.Query(`SELECT record_id, key, value, ord FROM kv`)
	if err != nil {
		return err
	}
	var kvs []kvRow
	for krows.Next() {
		var k kvRow
		if err := krows.Scan(&k.recordID, &k.key, &k.value, &k.ord); err != nil {
			krows.Close()
			return err
		}
		kvs = append(kvs, k)
	}
	krows.Close()
	for _, k := range kvs {
		id := k.recordID + ".kv." + k.key
		var exists int
		if err := tx.QueryRow(`SELECT count(*) FROM block WHERE id = ?`, id).Scan(&exists); err != nil {
			return err
		}
		if exists > 0 {
			continue
		}
		var title string
		if err := tx.QueryRow(`SELECT title FROM record WHERE id = ?`, k.recordID).Scan(&title); err != nil {
			return err
		}
		b := Block{ID: id, RecordID: k.recordID, Ord: 1000 + keyIndex(k.key), Heading: k.key, Text: k.value, Kind: "kv"}
		if err := insertBlock(tx, b, text.SearchText(title, k.key, k.value)); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`DROP TABLE IF EXISTS kv`); err != nil {
		return err
	}

	if _, err := tx.Exec(`DROP INDEX IF EXISTS block_project`); err != nil {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE block DROP COLUMN project`); err != nil {
		return err
	}

	guards := []string{
		`CREATE TRIGGER IF NOT EXISTS record_type_guard_ins BEFORE INSERT ON record
		 WHEN NEW.type NOT IN ('fact','thread','project','list')
		 BEGIN SELECT RAISE(ABORT, 'record.type must be fact, thread, project or list'); END`,
		`CREATE TRIGGER IF NOT EXISTS record_type_guard_upd BEFORE UPDATE OF type ON record
		 WHEN NEW.type NOT IN ('fact','thread','project','list')
		 BEGIN SELECT RAISE(ABORT, 'record.type must be fact, thread, project or list'); END`,
		`CREATE TRIGGER IF NOT EXISTS block_kind_guard_ins BEFORE INSERT ON block
		 WHEN NEW.kind NOT IN ('body','open','summary','kv')
		 BEGIN SELECT RAISE(ABORT, 'block.kind must be body, open, summary or kv'); END`,
		`CREATE TRIGGER IF NOT EXISTS block_kind_guard_upd BEFORE UPDATE OF kind ON block
		 WHEN NEW.kind NOT IN ('body','open','summary','kv')
		 BEGIN SELECT RAISE(ABORT, 'block.kind must be body, open, summary or kv'); END`,
	}
	for _, q := range guards {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) Ping() error { return s.db.Ping() }

// NextID allocates a stable, never-reused id: prefix + base36 counter.
func (s *Store) nextID(tx *sql.Tx, prefix string) (string, error) {
	if _, err := tx.Exec(`INSERT INTO counter(name, value) VALUES(?, 0) ON CONFLICT(name) DO NOTHING`, prefix); err != nil {
		return "", err
	}
	var v int64
	if err := tx.QueryRow(`SELECT value FROM counter WHERE name = ?`, prefix).Scan(&v); err != nil {
		return "", err
	}
	v++
	if _, err := tx.Exec(`UPDATE counter SET value = ? WHERE name = ?`, v, prefix); err != nil {
		return "", err
	}
	return prefix + "." + strconv36(v), nil
}

func strconv36(v int64) string {
	const digits = "0123456789abcdefghijklmnopqrstuvwxyz"
	if v == 0 {
		return "0"
	}
	var b []byte
	for v > 0 {
		b = append([]byte{digits[v%36]}, b...)
		v /= 36
	}
	return string(b)
}

func slugify(s string) string {
	n := text.Normalize(s)
	n = strings.ReplaceAll(n, " ", "-")
	n = strings.Trim(n, "-")
	r := []rune(n)
	if len(r) > 48 {
		r = r[:48]
	}
	n = strings.Trim(string(r), "-")
	if n == "" {
		n = "n"
	}
	return n
}

// record.slug is a single namespace for every type, while list, thread and
// project lookups are scoped by type. When another type already owns the slug
// ("nex-2-0" is a project, "tasks" is a list), a plain numbered suffix hides
// the new record from its own lookup: every call then creates one more record.
// So the ladder prefers "<type>-<slug>", which the same name derives again.
func slugLadder(kind, base string) []string {
	ladder := []string{base, kind + "-" + base}
	for i := 2; i < 1000; i++ {
		ladder = append(ladder, fmt.Sprintf("%s-%s-%d", kind, base, i))
	}
	return ladder
}

func (s *Store) uniqueSlug(tx *sql.Tx, kind, base string) (string, error) {
	for _, candidate := range slugLadder(kind, base) {
		var n int
		if err := tx.QueryRow(`SELECT count(*) FROM record WHERE slug = ?`, candidate).Scan(&n); err != nil {
			return "", err
		}
		if n == 0 {
			return candidate, nil
		}
	}
	return "", invalid("cannot allocate slug for %q", base)
}

// rowQuerier is what findByKindAndName needs: *sql.DB and *sql.Tx both fit.
type rowQuerier interface {
	QueryRow(query string, args ...any) *sql.Row
}

// findByKindAndName resolves a list, thread or project by its human name,
// walking the same ladder as uniqueSlug plus the numbered slugs written before
// the type prefix existed. Live records win: a forgotten one must not shadow a
// new one.
func (s *Store) findByKindAndName(q rowQuerier, kind, name string) (Record, error) {
	base := slugify(name)
	order := `ORDER BY CASE status WHEN 'dead' THEN 1 ELSE 0 END, length(slug) LIMIT 1`
	rec, err := scanRecord(q.QueryRow(`SELECT `+recordCols+` FROM record WHERE type = ? AND slug IN (?, ?) `+order,
		kind, base, kind+"-"+base).Scan)
	if err == sql.ErrNoRows {
		num, numTail := base+"-[0-9]*", base+"-[0-9]*-*"
		pref, prefTail := kind+"-"+base+"-[0-9]*", kind+"-"+base+"-[0-9]*-*"
		rec, err = scanRecord(q.QueryRow(`SELECT `+recordCols+` FROM record WHERE type = ?
			AND ((slug GLOB ? AND slug NOT GLOB ?) OR (slug GLOB ? AND slug NOT GLOB ?)) `+order,
			kind, num, numTail, pref, prefTail).Scan)
	}
	if err == sql.ErrNoRows {
		return rec, ErrNotFound
	}
	return rec, err
}

func (s *Store) nowUnix() int64 { return s.now().Unix() }

// ---- auth ----

type Client struct {
	ID             string
	Name           string
	Host           string
	DefaultProject string
	Scope          string
}

// AddClient creates a profile and returns the token once. The database keeps
// only sha256, so a stolen dump does not hand out access.
func (s *Store) AddClient(name, host, project, scope string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", invalid("client name is required")
	}
	if scope != "read" && scope != "write" {
		return "", invalid("scope must be read or write")
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	token := "nk_" + base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(token))
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO client(id, name, host, default_project, token_sha256, scope, created_at)
		VALUES(?,?,?,?,?,?,?)`, name, name, host, project, sum[:], scope, s.nowUnix()); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return "", invalid("client %q already exists", name)
		}
		return "", err
	}
	if _, err := tx.Exec(`INSERT INTO event(at, kind, client_id, payload) VALUES(?,?,?,?)`,
		s.nowUnix(), "token.create", name, name); err != nil {
		return "", err
	}
	return token, tx.Commit()
}

func (s *Store) RevokeClient(name string) error {
	res, err := s.db.Exec(`UPDATE client SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`, s.nowUnix(), name)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) Clients() ([]Client, error) {
	rows, err := s.db.Query(`SELECT id, name, coalesce(host,''), coalesce(default_project,''), scope
		FROM client WHERE revoked_at IS NULL ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Client
	for rows.Next() {
		var c Client
		if err := rows.Scan(&c.ID, &c.Name, &c.Host, &c.DefaultProject, &c.Scope); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Authenticate resolves a bearer token and touches last_used_at at most once
// per minute, so a busy agent does not turn every read into a write.
func (s *Store) Authenticate(token string) (*Client, error) {
	if !strings.HasPrefix(token, "nk_") {
		return nil, ErrNotFound
	}
	sum := sha256.Sum256([]byte(token))
	var c Client
	var last sql.NullInt64
	err := s.db.QueryRow(`SELECT id, name, coalesce(host,''), coalesce(default_project,''), scope, last_used_at
		FROM client WHERE token_sha256 = ? AND revoked_at IS NULL`, sum[:]).
		Scan(&c.ID, &c.Name, &c.Host, &c.DefaultProject, &c.Scope, &last)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	now := s.nowUnix()
	if !last.Valid || now-last.Int64 > 60 {
		if _, err := s.db.Exec(`UPDATE client SET last_used_at = ? WHERE id = ?`, now, c.ID); err != nil {
			return nil, err
		}
	}
	return &c, nil
}

// ---- backup ----

// Backup writes a consistent snapshot with VACUUM INTO and prunes old ones.
// A plain file copy of a WAL database is not a backup; this is.
func (s *Store) Backup(dir string, keep int) (string, error) {
	if dir == "" {
		return "", nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	name := "notes-" + s.now().UTC().Format("20060102T150405") + ".db"
	path := filepath.Join(dir, name)
	if _, err := s.db.Exec(`VACUUM INTO ?`, path); err != nil {
		return "", err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return path, nil
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), "notes-") && strings.HasSuffix(e.Name(), ".db") {
			files = append(files, e.Name())
		}
	}
	sort.Strings(files)
	for len(files) > keep {
		_ = os.Remove(filepath.Join(dir, files[0]))
		files = files[1:]
	}
	return path, nil
}

// SchemaDoc is the canonical form, served as notes://schema. Static on
// purpose: it must read the same even if the code grows a new field.
const SchemaDoc = `# notes-mcp — canonical form

Four record types. Write tools never ask the model to choose one.

fact      subject (1-3 words) + text (<=200). One thought.
thread    blocks with headings (<=500 each); heading ending in ? is kind=open.
          subject is an optional 1-3 word facet, title is the name.
          A note is a thread: same shape, no separate type.
project   operational memory: kv rows, keys from a fixed dictionary.
list      items with state: want | active | done | dropped; people needs
          attrs.telegram_id (unique) and optional attrs.aliases.

Links: see-also | supersedes | contradicts | part-of | depends-on.

Dates: created_at/updated_at are bookkeeping; occurred_at is when it happened
(set via revise or import). recall since/until and browse filter by
coalesce(occurred_at, created_at).

Edits: block_edit/block_delete change one block of a thread; revise changes
title/subject/status/occurred_at. Nothing is physically erased: old block
text is in the revision log.

Ids: f.N r.N p.N l.N (base36), block id = record id + "." + ord.
Address records by id or slug. Revision conflicts return 409; never retry
blindly — re-read, then revise.

kv keys: deploy secrets never urls gotchas access run
Values are pointers, not secrets. Key-looking strings are allowed by default;
NOTES_SECRETS=reject turns the deny-list on.
`
