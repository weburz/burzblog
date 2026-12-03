// Package store keeps BurzBlog's state in one SQLite file: posts, their
// revisions, accounts, sessions and API tokens.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	// Pure-Go SQLite driver, so one cross-compiled binary runs on a Pi.
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/weburz/burzblog/internal/post"
)

// Errors callers can branch on.
var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("changed since it was loaded")
	ErrTaken    = errors.New("already exists")
	ErrState    = errors.New("not allowed in the current state")
	// ErrHasUsers means an account already exists, so there is no first one.
	ErrHasUsers = errors.New("accounts already exist")
	// ErrLastAdmin means a change would leave BurzBlog without an admin.
	ErrLastAdmin = errors.New("it is the last admin")
)

// IsBusy reports a SQLite write lock timeout, including extended BUSY codes.
func IsBusy(err error) bool {
	var dbErr *sqlite.Error
	return errors.As(err, &dbErr) && dbErr.Code()&255 == sqlite3.SQLITE_BUSY
}

// Store is a handle on the database.
type Store struct {
	db   *sql.DB
	path string
	now  func() time.Time
	// unlock releases the data directory lock OpenShared took, if any.
	unlock func()
	// renames remembers recent draft renames; see rememberDraftRename.
	renamesMu sync.Mutex
	renames   map[string]draftRename
}

type draftRename struct {
	to string
	at time.Time
}

// FileName is the database file inside the data directory.
const FileName = "burzblog.db"

// Open creates the data directory if needed and opens or creates the
// database, applying migrations.
func Open(ctx context.Context, dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create data directory: %w", err)
	}
	path := filepath.Join(dir, FileName)
	return OpenPath(ctx, path)
}

// OpenPath opens the database at an explicit path. ":memory:" is not
// supported because each pooled connection would see a different database.
func OpenPath(ctx context.Context, path string) (*Store, error) {
	return openPath(ctx, path, true)
}

// ErrRestoring means a snapshot is being restored into the data directory.
var ErrRestoring = errors.New("a snapshot is being restored into the data directory; try again when it has finished")

// OpenShared is Open for a process working on a data directory a server may
// use too (the server itself, and the host's commands): it holds the shared
// lock until Close, so a restore cannot run meanwhile, and it fails with
// ErrRestoring while one does.
func OpenShared(ctx context.Context, dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create data directory: %w", err)
	}
	return lockedOpen(dir, func() (*Store, error) { return Open(ctx, dir) })
}

// OpenExisting opens the database in dir without creating or migrating it,
// holding the shared lock like OpenShared. It is for work that must not change
// the schema under a running server, such as a snapshot taken by a newer
// binary before the server restarted. It refuses a missing database and one
// newer than this BurzBlog.
func OpenExisting(ctx context.Context, dir string) (*Store, error) {
	path := filepath.Join(dir, FileName)
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	return lockedOpen(dir, func() (*Store, error) { return openPath(ctx, path, false) })
}

func lockedOpen(dir string, open func() (*Store, error)) (*Store, error) {
	unlock, err := LockShared(dir)
	if errors.Is(err, ErrInUse) {
		return nil, ErrRestoring
	}
	if err != nil {
		return nil, err
	}
	s, err := open()
	if err != nil {
		unlock()
		return nil, err
	}
	s.unlock = unlock
	return s, nil
}

func openPath(ctx context.Context, path string, migrate bool) (*Store, error) {
	q := url.Values{}
	for _, p := range []string{"busy_timeout(10000)", "journal_mode(WAL)", "foreign_keys(1)", "synchronous(NORMAL)"} {
		q.Add("_pragma", p)
	}
	q.Set("_txlock", "immediate")
	db, err := sql.Open("sqlite", "file:"+path+"?"+q.Encode())
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	db.SetMaxOpenConns(4)
	s := &Store{db: db, path: path, now: func() time.Time { return time.Now().UTC() }}
	if migrate {
		err = s.migrate(ctx)
	} else {
		err = s.checkSchema(ctx)
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	// The file holds password hashes; keep it private to the service user.
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Chmod(path+suffix, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			db.Close()
			return nil, fmt.Errorf("restrict database permissions: %w", err)
		}
	}
	return s, nil
}

// Close releases the database, and the data directory lock if it holds one.
func (s *Store) Close() error {
	err := s.db.Close()
	if s.unlock != nil {
		s.unlock()
		s.unlock = nil
	}
	return err
}

// Now returns the store's current time.
func (s *Store) Now() time.Time {
	return s.now()
}

// SetClock replaces the time source; tests use it.
func (s *Store) SetClock(now func() time.Time) {
	s.now = now
}

// Ping checks the database answers.
func (s *Store) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

var migrations = []string{
	`CREATE TABLE users (
		id INTEGER PRIMARY KEY,
		username TEXT NOT NULL UNIQUE COLLATE NOCASE CHECK (length(username) BETWEEN 1 AND 64),
		password_hash TEXT NOT NULL,
		created_at TEXT NOT NULL
	);
	CREATE TABLE posts (
		id INTEGER PRIMARY KEY,
		slug TEXT NOT NULL UNIQUE CHECK (length(slug) BETWEEN 1 AND 120),
		title TEXT NOT NULL,
		description TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL CHECK (status IN ('draft', 'published', 'archived')),
		body TEXT NOT NULL DEFAULT '',
		cover_url TEXT NOT NULL DEFAULT '',
		cover_alt TEXT NOT NULL DEFAULT '',
		extra TEXT NOT NULL DEFAULT '',
		published_on TEXT,
		updated_on TEXT,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		updated_by TEXT NOT NULL DEFAULT '',
		version INTEGER NOT NULL DEFAULT 1 CHECK (version >= 1)
	);
	CREATE INDEX posts_status_updated ON posts (status, updated_at DESC);
	CREATE TABLE revisions (
		id INTEGER PRIMARY KEY,
		post_id INTEGER NOT NULL REFERENCES posts (id) ON DELETE CASCADE,
		version INTEGER NOT NULL,
		slug TEXT NOT NULL,
		title TEXT NOT NULL,
		description TEXT NOT NULL,
		status TEXT NOT NULL,
		body TEXT NOT NULL,
		cover_url TEXT NOT NULL,
		cover_alt TEXT NOT NULL,
		extra TEXT NOT NULL,
		published_on TEXT,
		updated_on TEXT,
		saved_at TEXT NOT NULL,
		saved_by TEXT NOT NULL,
		UNIQUE (post_id, version)
	);
	CREATE TABLE sessions (
		token_hash TEXT PRIMARY KEY,
		user_id INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
		csrf TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		expires_at INTEGER NOT NULL
	);
	CREATE INDEX sessions_user ON sessions (user_id, expires_at);
	CREATE TABLE tokens (
		id INTEGER PRIMARY KEY,
		token_hash TEXT NOT NULL UNIQUE,
		user_id INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
		name TEXT NOT NULL CHECK (length(name) BETWEEN 1 AND 100),
		scope TEXT NOT NULL CHECK (scope IN ('write', 'export')),
		created_at TEXT NOT NULL,
		last_used_at TEXT
	);
	CREATE TABLE login_attempts (
		key TEXT PRIMARY KEY,
		window_start INTEGER NOT NULL,
		failures INTEGER NOT NULL
	);`,
	// Scheduled publishing: a draft with publish_at set publishes itself then.
	// Revisions keep content history only, so they do not mirror these.
	`ALTER TABLE posts ADD COLUMN publish_at TEXT;
	ALTER TABLE posts ADD COLUMN publish_by TEXT NOT NULL DEFAULT '';`,
	// Lists show a word count, so keep it next to the post and revision
	// instead of reading every body to count it (backfillWords fills it in).
	`ALTER TABLE posts ADD COLUMN words INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE revisions ADD COLUMN words INTEGER NOT NULL DEFAULT 0;`,
	// Blog metadata. Tags get a table of their own so a list can be filtered
	// by tag through an index; position keeps the author's order. Revisions
	// keep tags as a JSON array because they are only ever read back whole.
	// backfillMetadata moves tags, author, seo and canonical out of extra.
	`ALTER TABLE posts ADD COLUMN author TEXT NOT NULL DEFAULT '';
	ALTER TABLE posts ADD COLUMN seo_title TEXT NOT NULL DEFAULT '';
	ALTER TABLE posts ADD COLUMN seo_description TEXT NOT NULL DEFAULT '';
	ALTER TABLE posts ADD COLUMN canonical_url TEXT NOT NULL DEFAULT '';
	CREATE TABLE post_tags (
		post_id INTEGER NOT NULL REFERENCES posts (id) ON DELETE CASCADE,
		position INTEGER NOT NULL,
		tag TEXT NOT NULL,
		PRIMARY KEY (post_id, position),
		UNIQUE (post_id, tag)
	);
	CREATE INDEX post_tags_tag ON post_tags (tag, post_id);
	ALTER TABLE revisions ADD COLUMN tags TEXT NOT NULL DEFAULT '[]';
	ALTER TABLE revisions ADD COLUMN author TEXT NOT NULL DEFAULT '';
	ALTER TABLE revisions ADD COLUMN seo_title TEXT NOT NULL DEFAULT '';
	ALTER TABLE revisions ADD COLUMN seo_description TEXT NOT NULL DEFAULT '';
	ALTER TABLE revisions ADD COLUMN canonical_url TEXT NOT NULL DEFAULT '';`,
	// Full-text search over posts (see search.go). Revisions are not indexed.
	// backfillSearch indexes the posts that exist.
	`CREATE VIRTUAL TABLE posts_fts USING fts5 (
		title, description, body, tags, author, slug,
		tokenize = 'unicode61 remove_diacritics 2', prefix = '2 3 4'
	);`,
	// Old slugs of renamed posts, so a website can redirect old addresses.
	// A redirect points at the post, not at a slug, so chains need no work.
	`CREATE TABLE slug_redirects (
		old_slug TEXT PRIMARY KEY CHECK (length(old_slug) BETWEEN 1 AND 120),
		post_id INTEGER NOT NULL REFERENCES posts (id) ON DELETE CASCADE,
		created_at TEXT NOT NULL
	);
	CREATE INDEX slug_redirects_post ON slug_redirects (post_id);`,
	// Two-factor sign-in (TOTP). A user_totp row exists from the start of
	// enrolment; enabled turns it on once a code was confirmed. last_step is
	// the newest 30-second step accepted, so a code cannot be replayed.
	// Recovery codes and sign-in challenges are stored as SHA-256 digests.
	`CREATE TABLE user_totp (
		user_id INTEGER PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
		secret TEXT NOT NULL,
		enabled INTEGER NOT NULL DEFAULT 0 CHECK (enabled IN (0, 1)),
		last_step INTEGER NOT NULL DEFAULT 0,
		created_at TEXT NOT NULL
	);
	CREATE TABLE recovery_codes (
		code_hash TEXT PRIMARY KEY,
		user_id INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE
	);
	CREATE INDEX recovery_codes_user ON recovery_codes (user_id);
	CREATE TABLE login_challenges (
		token_hash TEXT PRIMARY KEY,
		user_id INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
		expires_at INTEGER NOT NULL
	);
	CREATE INDEX login_challenges_user ON login_challenges (user_id);`,
	// Roles. Every account that exists when this runs becomes an admin, as
	// every account could do everything before; accounts made later say their
	// role explicitly.
	`ALTER TABLE users ADD COLUMN role TEXT NOT NULL DEFAULT 'admin' CHECK (role IN ('admin', 'author'));`,
	// The audit log. Rows are only ever added: the triggers refuse to change or
	// remove one, and AUTOINCREMENT keeps ids from being reused. Who did it is
	// kept as text, not a foreign key, so the entry outlives the account.
	`CREATE TABLE audit_log (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		at TEXT NOT NULL,
		actor_user_id INTEGER,
		actor_name TEXT NOT NULL,
		token_id INTEGER,
		action TEXT NOT NULL CHECK (length(action) BETWEEN 1 AND 64),
		target TEXT NOT NULL DEFAULT '',
		remote TEXT NOT NULL DEFAULT ''
	);
	CREATE TRIGGER audit_log_no_update BEFORE UPDATE ON audit_log
	BEGIN SELECT RAISE(ABORT, 'audit log rows cannot be changed'); END;
	CREATE TRIGGER audit_log_no_delete BEFORE DELETE ON audit_log
	BEGIN SELECT RAISE(ABORT, 'audit log rows cannot be removed'); END;`,
	// Uploaded images and PDFs. The bytes live in the data directory under
	// file_name, which is derived from sha256, so identical uploads share one
	// row. width and height are 0 when the format is not decoded.
	`CREATE TABLE media (
		id INTEGER PRIMARY KEY,
		file_name TEXT NOT NULL UNIQUE CHECK (length(file_name) BETWEEN 1 AND 100),
		original_name TEXT NOT NULL,
		mime TEXT NOT NULL,
		size INTEGER NOT NULL CHECK (size >= 0),
		sha256 TEXT NOT NULL UNIQUE CHECK (length(sha256) = 64),
		width INTEGER NOT NULL DEFAULT 0,
		height INTEGER NOT NULL DEFAULT 0,
		alt TEXT NOT NULL DEFAULT '',
		uploaded_by TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL
	);
	CREATE INDEX media_created ON media (created_at DESC, id DESC);`,
	// Featured posts. The index serves the content API's ?featured= filter
	// within a status. Revisions keep the flag so history shows the change.
	// backfillFeatured moves a featured key out of extra.
	`ALTER TABLE posts ADD COLUMN featured INTEGER NOT NULL DEFAULT 0 CHECK (featured IN (0, 1));
	ALTER TABLE revisions ADD COLUMN featured INTEGER NOT NULL DEFAULT 0;
	CREATE INDEX posts_featured ON posts (status, featured, published_on DESC);`,
	// Display labels for tags. The tag stays the identity; a tag without a row
	// shows the label derived from it (post.DefaultTagLabel).
	`CREATE TABLE tag_labels (
		tag TEXT PRIMARY KEY CHECK (length(tag) BETWEEN 1 AND 40),
		label TEXT NOT NULL CHECK (length(label) BETWEEN 1 AND 60),
		updated_at TEXT NOT NULL,
		updated_by TEXT NOT NULL DEFAULT ''
	);`,
	// Autosaves. A post remembers whether its content came from an autosave,
	// and so does each revision, so consecutive autosaves by one writer can
	// be folded into one revision (see AutosavePost) while explicit saves
	// are always kept.
	`ALTER TABLE posts ADD COLUMN autosaved INTEGER NOT NULL DEFAULT 0 CHECK (autosaved IN (0, 1));
	ALTER TABLE revisions ADD COLUMN autosaved INTEGER NOT NULL DEFAULT 0;`,
	// media_uses records which posts mention which upload in their body or
	// cover, so the media list counts uses with an index lookup instead of
	// scanning every post per file. Triggers keep it exact inside the
	// transaction of every write to posts or media, so concurrent saves
	// cannot leave it stale. It is filled here for existing data.
	`CREATE TABLE media_uses (
		file_name TEXT NOT NULL,
		post_id INTEGER NOT NULL,
		PRIMARY KEY (file_name, post_id)
	) WITHOUT ROWID;
	CREATE INDEX media_uses_post ON media_uses (post_id);
	INSERT INTO media_uses (file_name, post_id)
		SELECT m.file_name, p.id FROM media m JOIN posts p
		ON instr(p.body, m.file_name) > 0 OR instr(p.cover_url, m.file_name) > 0;
	CREATE TRIGGER media_uses_post_insert AFTER INSERT ON posts BEGIN
		INSERT INTO media_uses (file_name, post_id)
			SELECT m.file_name, NEW.id FROM media m
			WHERE instr(NEW.body, m.file_name) > 0 OR instr(NEW.cover_url, m.file_name) > 0;
	END;
	CREATE TRIGGER media_uses_post_update AFTER UPDATE OF body, cover_url ON posts BEGIN
		DELETE FROM media_uses WHERE post_id = NEW.id;
		INSERT INTO media_uses (file_name, post_id)
			SELECT m.file_name, NEW.id FROM media m
			WHERE instr(NEW.body, m.file_name) > 0 OR instr(NEW.cover_url, m.file_name) > 0;
	END;
	CREATE TRIGGER media_uses_post_delete AFTER DELETE ON posts BEGIN
		DELETE FROM media_uses WHERE post_id = OLD.id;
	END;
	CREATE TRIGGER media_uses_media_insert AFTER INSERT ON media BEGIN
		INSERT INTO media_uses (file_name, post_id)
			SELECT NEW.file_name, p.id FROM posts p
			WHERE instr(p.body, NEW.file_name) > 0 OR instr(p.cover_url, NEW.file_name) > 0;
	END;
	CREATE TRIGGER media_uses_media_delete AFTER DELETE ON media BEGIN
		DELETE FROM media_uses WHERE file_name = OLD.file_name;
	END;`,
	// Post writes now look up only the filenames that occur in their content.
	`DROP TRIGGER media_uses_post_insert;
	DROP TRIGGER media_uses_post_update;`,
	// Browsers that signed in before get their own sign-in attempt counter.
	`CREATE TABLE login_devices (
		token_hash TEXT PRIMARY KEY,
		user_id INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
		expires_at INTEGER NOT NULL
	);
	CREATE INDEX login_devices_user ON login_devices (user_id, expires_at);`,
}

// migrationSteps run in the migration's transaction after its SQL, for work
// SQL cannot do. Keyed by the migration's number (its index + 1).
var migrationSteps = map[int]func(context.Context, *sql.Tx) error{
	3:  backfillWords,
	4:  backfillMetadata,
	5:  backfillSearch,
	11: backfillFeatured,
	15: normalizePublishDates,
}

// normalizePublishDates updates only the indexed timestamp. Content versions
// and revisions remain those of the original writes.
func normalizePublishDates(ctx context.Context, tx *sql.Tx) error {
	var lastID int64
	for {
		var id int64
		var raw string
		err := tx.QueryRowContext(ctx, "SELECT id,published_on FROM posts WHERE id > ? AND published_on IS NOT NULL ORDER BY id LIMIT 1", lastID).Scan(&id, &raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		stamp, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return fmt.Errorf("read publish date of post %d: %w", id, err)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE posts SET published_on = ? WHERE id = ?", publishedStamp(&stamp), id); err != nil {
			return err
		}
		lastID = id
	}
}

// backfillWords counts the words of the posts and revisions that existed
// before the words column did.
func backfillWords(ctx context.Context, tx *sql.Tx) error {
	for _, table := range []string{"posts", "revisions"} {
		rows, err := tx.QueryContext(ctx, "SELECT id, body FROM "+table)
		if err != nil {
			return err
		}
		counts := map[int64]int{}
		for rows.Next() {
			var id int64
			var body string
			if err := rows.Scan(&id, &body); err != nil {
				rows.Close()
				return err
			}
			counts[id] = post.CountWords(body)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for id, n := range counts {
			if _, err := tx.ExecContext(ctx, "UPDATE "+table+" SET words = ? WHERE id = ?", n, id); err != nil {
				return err
			}
		}
	}
	return nil
}

// backfillMetadata moves tags, author, seo and canonical that posts and
// revisions carried inside extra into the new columns. Extras that cannot be
// moved as they are (see post.MoveMetadataFromExtra) stay as they were.
func backfillMetadata(ctx context.Context, tx *sql.Tx) error {
	for _, table := range []string{"posts", "revisions"} {
		rows, err := tx.QueryContext(ctx, "SELECT id, extra FROM "+table+" WHERE extra != ''")
		if err != nil {
			return err
		}
		type move struct {
			id    int64
			moved *post.Post
			rest  string
		}
		var moves []move
		for rows.Next() {
			var id int64
			var extra string
			if err := rows.Scan(&id, &extra); err != nil {
				rows.Close()
				return err
			}
			if moved, rest, ok := post.MoveMetadataFromExtra(extra); ok {
				moves = append(moves, move{id, moved, rest})
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, m := range moves {
			p := m.moved
			if table == "revisions" {
				tags, err := json.Marshal(p.Tags)
				if err != nil {
					return err
				}
				if p.Tags == nil {
					tags = []byte("[]")
				}
				_, err = tx.ExecContext(ctx, `UPDATE revisions SET extra = ?, tags = ?, author = ?, seo_title = ?,
					seo_description = ?, canonical_url = ? WHERE id = ?`,
					m.rest, string(tags), p.Author, p.SEOTitle, p.SEODescription, p.CanonicalURL, m.id)
				if err != nil {
					return err
				}
				continue
			}
			if _, err := tx.ExecContext(ctx, `UPDATE posts SET extra = ?, author = ?, seo_title = ?,
				seo_description = ?, canonical_url = ? WHERE id = ?`,
				m.rest, p.Author, p.SEOTitle, p.SEODescription, p.CanonicalURL, m.id); err != nil {
				return err
			}
			if err := insertTags(ctx, tx, m.id, p.Tags); err != nil {
				return err
			}
		}
	}
	return nil
}

// backfillFeatured moves a featured flag that posts and revisions carried
// inside extra into the new column. A value that is not true or false stays in
// extra as it was.
func backfillFeatured(ctx context.Context, tx *sql.Tx) error {
	for _, table := range []string{"posts", "revisions"} {
		rows, err := tx.QueryContext(ctx, "SELECT id, extra FROM "+table+" WHERE extra LIKE '%featured%'")
		if err != nil {
			return err
		}
		type move struct {
			id       int64
			featured bool
			rest     string
		}
		var moves []move
		for rows.Next() {
			var id int64
			var extra string
			if err := rows.Scan(&id, &extra); err != nil {
				rows.Close()
				return err
			}
			if featured, rest, ok := post.MoveFeaturedFromExtra(extra); ok {
				moves = append(moves, move{id, featured, rest})
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, m := range moves {
			if _, err := tx.ExecContext(ctx, "UPDATE "+table+" SET extra = ?, featured = ? WHERE id = ?",
				m.rest, m.featured, m.id); err != nil {
				return err
			}
		}
	}
	return nil
}

// readSchema reads the database's schema version, refusing one newer than this
// BurzBlog.
func readSchema(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (int, error) {
	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return 0, fmt.Errorf("read schema version: %w", err)
	}
	if version > len(migrations) {
		return 0, fmt.Errorf("database schema %d is newer than this BurzBlog (%d); upgrade BurzBlog", version, len(migrations))
	}
	return version, nil
}

// checkSchema accepts a database at any schema this BurzBlog knows, without
// changing it.
func (s *Store) checkSchema(ctx context.Context) error {
	version, err := readSchema(ctx, s.db)
	if err == nil && version == 0 {
		err = errors.New("the database has no BurzBlog schema yet")
	}
	return err
}

// migrationError names the pre-upgrade copy to restore from. The failed
// upgrade was rolled back, so the database itself is unchanged.
func migrationError(n int, backup string, err error) error {
	if backup == "" {
		return fmt.Errorf("apply migration %d: %w", n, err)
	}
	return fmt.Errorf("apply migration %d: %w\n"+
		"The database was not changed. A copy from before the upgrade is at %s; to restore it, see the self-hosting guide", n, err, backup)
}

func (s *Store) migrate(ctx context.Context) error {
	version, err := readSchema(ctx, s.db)
	if err != nil {
		return err
	}
	if version == len(migrations) {
		return nil
	}
	// BEGIN IMMEDIATE serializes concurrent starts. Read the schema again
	// after acquiring the lock, then commit all upgrades together so a retry
	// always starts with the complete pre-upgrade database.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin schema upgrade: %w", err)
	}
	defer tx.Rollback()
	version, err = readSchema(ctx, tx)
	if err != nil {
		return err
	}
	if version == len(migrations) {
		return nil
	}
	var backup string
	if version > 0 {
		if backup, err = s.backupBeforeMigrating(ctx, version); err != nil {
			return err
		}
	}
	for i := version; i < len(migrations); i++ {
		if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
			return migrationError(i+1, backup, err)
		}
		if step := migrationSteps[i+1]; step != nil {
			if err := step(ctx, tx); err != nil {
				return migrationError(i+1, backup, err)
			}
		}
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", len(migrations))); err != nil {
		return fmt.Errorf("record schema version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit schema upgrade: %w", err)
	}
	return nil
}

func (s *Store) stamp() string {
	return s.now().Format(time.RFC3339Nano)
}

func parseStamp(v string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, v)
	return t
}

// The published lists sort this column as text. Fixed-width UTC preserves
// chronological order across offsets and fractional seconds.
func publishedStamp(t *time.Time) sql.NullString {
	if t == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: t.UTC().Format("2006-01-02T15:04:05.000000000Z"), Valid: true}
}

func nullTime(t *time.Time) sql.NullString {
	if t == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: t.Format(time.RFC3339Nano), Valid: true}
}

func timePtr(v sql.NullString) *time.Time {
	if !v.Valid {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, v.String)
	if err != nil {
		return nil
	}
	return &t
}
