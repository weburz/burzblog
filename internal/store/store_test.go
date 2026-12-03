package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/weburz/burzblog/internal/post"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestOpenRestrictsFileAndReopens(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreatePost(ctx, &post.Post{Slug: "a", Title: "A"}, "me"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	info, err := os.Stat(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	// Windows does not keep Unix permission bits.
	if mode := info.Mode().Perm(); runtime.GOOS != "windows" && mode != 0o600 {
		t.Errorf("database mode = %o, want 600", mode)
	}
	s, err = Open(ctx, dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s.Close()
	if _, err := s.GetPost(ctx, "a"); err != nil {
		t.Errorf("post lost after reopen: %v", err)
	}
}

func TestOpenRefusesNewerSchema(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("PRAGMA user_version = 99"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := Open(ctx, dir); err == nil {
		t.Fatal("Open accepted a schema from a newer BurzBlog")
	}
}

func TestCreateAndGetPost(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	p, err := s.CreatePost(ctx, &post.Post{Slug: "hello", Title: "  Hello  ", Body: "a\r\nb"}, "grace")
	if err != nil {
		t.Fatal(err)
	}
	if p.Version != 1 || p.Status != post.Draft || p.Title != "Hello" || p.Body != "a\nb" || p.UpdatedBy != "grace" {
		t.Errorf("created post = %+v", p)
	}
	if _, err := s.CreatePost(ctx, &post.Post{Slug: "hello", Title: "Again"}, "x"); !errors.Is(err, ErrTaken) {
		t.Errorf("duplicate slug: err = %v, want ErrTaken", err)
	}
	if _, err := s.CreatePost(ctx, &post.Post{Slug: "Bad Slug", Title: "x"}, "x"); !post.IsFieldError(err) {
		t.Errorf("bad slug: err = %v, want FieldError", err)
	}
	if _, err := s.GetPost(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing post: err = %v", err)
	}
	pub, err := s.CreatePost(ctx, &post.Post{Slug: "live", Title: "Live", Status: post.Published}, "x")
	if err != nil || pub.PublishedOn == nil {
		t.Errorf("published create: %v %v", err, pub)
	}
}

func TestUpdatePostVersionsAndRevisions(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	p, _ := s.CreatePost(ctx, &post.Post{Slug: "a", Title: "A", Body: "one"}, "u1")

	same, err := s.UpdatePost(ctx, "a", 1, "u2", func(p *post.Post) error { p.Title = " A "; return nil })
	if err != nil || same.Version != 1 {
		t.Fatalf("no-op save created a version: %v %+v", err, same)
	}

	p, err = s.UpdatePost(ctx, "a", 1, "u2", func(p *post.Post) error { p.Body = "two"; return nil })
	if err != nil || p.Version != 2 || p.UpdatedBy != "u2" {
		t.Fatalf("update: %v %+v", err, p)
	}

	current, err := s.UpdatePost(ctx, "a", 1, "u3", func(p *post.Post) error { p.Body = "stale"; return nil })
	if !errors.Is(err, ErrConflict) || current == nil || current.Body != "two" {
		t.Fatalf("stale update: err = %v, current = %+v", err, current)
	}

	if _, err := s.UpdatePost(ctx, "a", 2, "u2", func(p *post.Post) error { p.Title = "a\nb"; return nil }); !post.IsFieldError(err) {
		t.Fatalf("invalid update: %v", err)
	}

	revs, err := s.Revisions(ctx, "a")
	if err != nil || len(revs) != 1 || revs[0].Version != 1 || revs[0].SavedBy != "u1" {
		t.Fatalf("revisions = %+v, %v", revs, err)
	}
	if revs[0].Words != 1 || revs[0].Post.Slug != "a" || revs[0].Post.Body != "" {
		t.Errorf("revision summary = %+v, want one word, slug a, no body", revs[0])
	}
	old, err := s.Revision(ctx, "a", 1)
	if err != nil || old.Post.Body != "one" {
		t.Fatalf("revision 1 = %+v, %v", old, err)
	}
}

func TestUpdatePostRenameAndPublish(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	s.CreatePost(ctx, &post.Post{Slug: "a", Title: "A"}, "u")
	s.CreatePost(ctx, &post.Post{Slug: "b", Title: "B"}, "u")
	if _, err := s.UpdatePost(ctx, "a", 1, "u", func(p *post.Post) error { p.Slug = "b"; return nil }); !errors.Is(err, ErrTaken) {
		t.Errorf("rename onto existing: %v", err)
	}
	fixed := time.Date(2026, 10, 24, 9, 0, 0, 0, time.UTC)
	s.SetClock(func() time.Time { return fixed })
	p, err := s.UpdatePost(ctx, "a", 1, "u", func(p *post.Post) error {
		p.Slug = "c"
		p.Status = post.Published
		return nil
	})
	if err != nil || p.Slug != "c" || p.PublishedOn == nil || !p.PublishedOn.Equal(fixed) {
		t.Fatalf("rename+publish: %v %+v", err, p)
	}
	if _, err := s.GetPost(ctx, "a"); !errors.Is(err, ErrNotFound) {
		t.Errorf("old slug still resolves: %v", err)
	}
	published, err := s.PublishedPosts(ctx)
	if err != nil || len(published) != 1 || published[0].Slug != "c" {
		t.Errorf("published posts = %v, %v", published, err)
	}
}

func TestSaveWithoutDateKeepsPublishDate(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	first := time.Date(2026, 10, 24, 9, 0, 0, 0, time.UTC)
	s.SetClock(func() time.Time { return first })
	s.CreatePost(ctx, &post.Post{Slug: "a", Title: "A"}, "u")
	if _, err := s.UpdatePost(ctx, "a", 1, "u", func(p *post.Post) error { p.Status = post.Published; return nil }); err != nil {
		t.Fatal(err)
	}
	s.SetClock(func() time.Time { return first.Add(time.Hour) })
	// A pushed file without publishedOn clears the date before the save.
	p, err := s.UpdatePost(ctx, "a", 2, "u", func(p *post.Post) error { p.PublishedOn = nil; return nil })
	if err != nil || p.Version != 2 || !p.PublishedOn.Equal(first) {
		t.Fatalf("dateless save moved the post: %v %+v", err, p)
	}
	p, err = s.UpdatePost(ctx, "a", 2, "u", func(p *post.Post) error { p.PublishedOn, p.Title = nil, "B"; return nil })
	if err != nil || p.Version != 3 || !p.PublishedOn.Equal(first) {
		t.Errorf("edit without date: %v %+v", err, p)
	}
}

func TestDeletePostOnlyWhenArchived(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	s.CreatePost(ctx, &post.Post{Slug: "a", Title: "A"}, "u")
	if err := s.DeletePost(ctx, "a", 1); !errors.Is(err, ErrState) {
		t.Errorf("delete draft: %v", err)
	}
	s.UpdatePost(ctx, "a", 1, "u", func(p *post.Post) error { p.Status = post.Archived; return nil })
	if err := s.DeletePost(ctx, "a", 1); !errors.Is(err, ErrConflict) {
		t.Errorf("delete with stale version: %v", err)
	}
	if err := s.DeletePost(ctx, "a", 2); err != nil {
		t.Errorf("delete archived: %v", err)
	}
	var n int
	s.db.QueryRow("SELECT count(*) FROM revisions").Scan(&n)
	if n != 0 {
		t.Errorf("revisions left behind: %d", n)
	}
}

func TestListPosts(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	s.CreatePost(ctx, &post.Post{Slug: "go-tips", Title: "Go Tips", Body: "one two three"}, "u")
	s.CreatePost(ctx, &post.Post{Slug: "rust", Title: "Rust 100%", Status: post.Published}, "u")
	s.CreatePost(ctx, &post.Post{Slug: "old", Title: "Old", Status: post.Archived}, "u")

	list, counts, err := s.ListPosts(ctx, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || counts != (Counts{Draft: 1, Published: 1, Archived: 1, Matched: 2}) {
		t.Errorf("list = %+v counts = %+v", list, counts)
	}
	list, _, _ = s.ListPosts(ctx, Filter{Query: "GO"})
	if len(list) != 1 || list[0].Words != 3 {
		t.Errorf("query GO = %+v", list)
	}
	list, _, _ = s.ListPosts(ctx, Filter{Query: "%"})
	if len(list) != 2 {
		t.Errorf("query %% has no word, so it should filter nothing: %+v", list)
	}
	list, _, _ = s.ListPosts(ctx, Filter{Status: post.Archived})
	if len(list) != 1 || list[0].Slug != "old" {
		t.Errorf("archived = %+v", list)
	}
}

func TestListPostsSort(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	// Each write is a minute later than the last, so updated order never
	// depends on the clock's resolution (about 16 ms on Windows).
	tick := time.Date(2026, 2, 1, 9, 0, 0, 0, time.UTC)
	s.SetClock(func() time.Time { tick = tick.Add(time.Minute); return tick })
	at := func(d int) *time.Time { v := time.Date(2026, 1, d, 9, 0, 0, 0, time.UTC); return &v }
	// Created in this order: b-post, A-post, c-post, d-post.
	s.CreatePost(ctx, &post.Post{Slug: "b-post", Title: "banana", Status: post.Published, PublishedOn: at(5)}, "u")
	s.CreatePost(ctx, &post.Post{Slug: "a-post", Title: "Apple"}, "u")
	s.CreatePost(ctx, &post.Post{Slug: "c-post", Title: "cherry", Status: post.Published, PublishedOn: at(9)}, "u")
	s.CreatePost(ctx, &post.Post{Slug: "d-post", Title: "Date"}, "u")
	// Touch b-post so updated order differs from created order.
	if _, err := s.UpdatePost(ctx, "b-post", 1, "u", func(p *post.Post) error { p.Body = "changed"; return nil }); err != nil {
		t.Fatal(err)
	}

	slugs := func(sort Sort) string {
		t.Helper()
		list, _, err := s.ListPosts(ctx, Filter{Sort: sort})
		if err != nil {
			t.Fatalf("sort %q: %v", sort, err)
		}
		var out []string
		for _, p := range list {
			out = append(out, p.Slug)
		}
		return strings.Join(out, ",")
	}
	for sort, want := range map[Sort]string{
		"":            "b-post,d-post,c-post,a-post",
		SortUpdated:   "b-post,d-post,c-post,a-post",
		SortCreated:   "d-post,c-post,a-post,b-post",
		SortTitle:     "a-post,b-post,c-post,d-post",
		SortPublished: "c-post,b-post,d-post,a-post",
	} {
		if got := slugs(sort); got != want {
			t.Errorf("sort %q = %s, want %s", sort, got, want)
		}
	}
	if _, _, err := s.ListPosts(ctx, Filter{Sort: "title; DROP TABLE posts"}); err == nil {
		t.Error("unknown sort was accepted")
	}
	if ValidSort("") || !ValidSort(SortTitle) || ValidSort("size") {
		t.Error("ValidSort mismatch")
	}
}

func TestAccounts(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	u, err := s.CreateUser(ctx, "Ada", "hash1", RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateUser(ctx, "ada", "x", RoleAdmin); !errors.Is(err, ErrTaken) {
		t.Errorf("case-insensitive duplicate: %v", err)
	}
	if got, err := s.UserByName(ctx, "ADA"); err != nil || got.ID != u.ID {
		t.Errorf("lookup ignoring case: %v %v", got, err)
	}

	exp := time.Now().Add(time.Hour)
	s.CreateSession(ctx, Session{TokenHash: "keep", UserID: u.ID, CSRF: "c", ExpiresAt: exp})
	s.CreateSession(ctx, Session{TokenHash: "drop", UserID: u.ID, CSRF: "c", ExpiresAt: exp})
	if err := s.SetPassword(ctx, u.ID, "hash2", "keep"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SessionByHash(ctx, "keep"); err != nil {
		t.Errorf("kept session gone: %v", err)
	}
	if _, err := s.SessionByHash(ctx, "drop"); !errors.Is(err, ErrNotFound) {
		t.Errorf("other session survived password change: %v", err)
	}

	s.CreateSession(ctx, Session{TokenHash: "old", UserID: u.ID, CSRF: "c", ExpiresAt: time.Now().Add(-time.Second)})
	if _, err := s.SessionByHash(ctx, "old"); !errors.Is(err, ErrNotFound) {
		t.Errorf("expired session accepted: %v", err)
	}

	tok, err := s.CreateToken(ctx, u.ID, "th", "laptop", ScopeWrite)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.TokenByHash(ctx, "th")
	if err != nil || got.Username != "Ada" || got.Scope != ScopeWrite {
		t.Errorf("token lookup = %+v, %v", got, err)
	}
	if err := s.DeleteToken(ctx, tok.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TokenByHash(ctx, "th"); !errors.Is(err, ErrNotFound) {
		t.Errorf("revoked token accepted: %v", err)
	}
}

func TestLoginAttempts(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	now := time.Unix(1_800_000_000, 0)
	s.SetClock(func() time.Time { return now })
	for i := 0; i < 3; i++ {
		if ok, err := s.ReserveLoginAttempt(ctx, "k", 3, time.Minute); !ok || err != nil {
			t.Fatalf("attempt %d refused: %v", i+1, err)
		}
	}
	if ok, _ := s.ReserveLoginAttempt(ctx, "k", 3, time.Minute); ok {
		t.Error("allowed after reaching the limit")
	}
	now = now.Add(time.Minute)
	if ok, _ := s.ReserveLoginAttempt(ctx, "k", 3, time.Minute); !ok {
		t.Error("still blocked after the window passed")
	}
	s.ClearLoginFailures(ctx, "k")
	for i := 0; i < 3; i++ {
		if ok, _ := s.ReserveLoginAttempt(ctx, "k", 3, time.Minute); !ok {
			t.Fatalf("attempt %d after clearing refused", i+1)
		}
	}
}

func TestSetPasswordRevokesWriteTokensOnly(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	u, err := s.CreateUser(ctx, "ada", "hash", RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.CreateUser(ctx, "other", "hash", RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	for _, tok := range []struct {
		hash  string
		user  int64
		scope string
	}{{"w1", u.ID, ScopeWrite}, {"e1", u.ID, ScopeExport}, {"w2", other.ID, ScopeWrite}} {
		if _, err := s.CreateToken(ctx, tok.user, tok.hash, tok.hash, tok.scope); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetPassword(ctx, u.ID, "new", ""); err != nil {
		t.Fatal(err)
	}
	for hash, want := range map[string]bool{"w1": false, "e1": true, "w2": true} {
		_, err := s.TokenByHash(ctx, hash)
		if got := err == nil; got != want {
			t.Errorf("token %s alive = %v, want %v (err %v)", hash, got, want, err)
		}
	}
	if err := s.SetPassword(ctx, 9999, "new", ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown user = %v, want ErrNotFound", err)
	}
}

func TestLoginAttemptsPruned(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	now := time.Unix(1_800_000_000, 0)
	s.SetClock(func() time.Time { return now })
	for i := 0; i < 5; i++ {
		if ok, err := s.ReserveLoginAttempt(ctx, fmt.Sprintf("old-%d", i), 3, time.Minute); !ok || err != nil {
			t.Fatalf("old-%d refused: %v", i, err)
		}
	}
	count := func() int {
		var n int
		if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM login_attempts").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	now = now.Add(30 * time.Second)
	if ok, _ := s.ReserveLoginAttempt(ctx, "live", 3, time.Minute); !ok {
		t.Fatal("live refused")
	}
	if got := count(); got != 6 {
		t.Fatalf("rows before expiry = %d, want 6: nothing is old enough to prune", got)
	}
	now = now.Add(31 * time.Second)
	if ok, _ := s.ReserveLoginAttempt(ctx, "newer", 3, time.Minute); !ok {
		t.Fatal("newer refused")
	}
	// The five old rows expired and were pruned; live (31 s old) and newer stay.
	if got := count(); got != 2 {
		t.Errorf("rows after expiry = %d, want 2", got)
	}
	// A live row keeps counting after pruning ran.
	for i := 0; i < 2; i++ {
		if ok, _ := s.ReserveLoginAttempt(ctx, "live", 3, time.Minute); !ok {
			t.Fatalf("live attempt %d refused", i+2)
		}
	}
	if ok, _ := s.ReserveLoginAttempt(ctx, "live", 3, time.Minute); ok {
		t.Error("live row was pruned: limit no longer enforced")
	}
}

func TestAutosaveFoldsRevisionsWithinASession(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	clock := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)
	s.SetClock(func() time.Time { return clock })
	tick := func(d time.Duration) { clock = clock.Add(d) }
	body := func(text string) func(*post.Post) error {
		return func(p *post.Post) error { p.Body = text; return nil }
	}
	p, err := s.CreatePost(ctx, &post.Post{Slug: "a", Title: "A", Body: "start"}, "ada")
	if err != nil {
		t.Fatal(err)
	}
	tick(time.Minute)
	if p, err = s.UpdatePost(ctx, "a", p.Version, "ada", body("explicit")); err != nil {
		t.Fatal(err)
	}
	// Three autosaves in one session: only the state before the session and
	// the latest autosave survive.
	for i, text := range []string{"auto one", "auto two", "auto three"} {
		tick(2 * time.Minute)
		if p, err = s.AutosavePost(ctx, "a", p.Version, "ada", body(text)); err != nil {
			t.Fatalf("autosave %d: %v", i, err)
		}
	}
	if p.Version != 5 || p.Body != "auto three" {
		t.Fatalf("after autosaves: %+v", p)
	}
	versions := func() []int64 {
		revs, err := s.Revisions(ctx, "a")
		if err != nil {
			t.Fatal(err)
		}
		out := []int64{}
		for _, r := range revs {
			out = append(out, r.Version)
		}
		return out
	}
	if got := versions(); fmt.Sprint(got) != "[4 2 1]" {
		t.Fatalf("revisions after a session = %v, want [4 2 1]", got)
	}
	if rev, err := s.Revision(ctx, "a", 2); err != nil || rev.Post.Body != "explicit" {
		t.Fatalf("explicit save kept: %+v %v", rev, err)
	}
	if _, err := s.Revision(ctx, "a", 3); !errors.Is(err, ErrNotFound) {
		t.Fatalf("folded revision still there: %v", err)
	}

	// An explicit save keeps the autosaved content it replaces, and the
	// next autosave does not fold it.
	tick(time.Minute)
	if p, err = s.UpdatePost(ctx, "a", p.Version, "ada", body("explicit two")); err != nil {
		t.Fatal(err)
	}
	tick(time.Minute)
	if p, err = s.AutosavePost(ctx, "a", p.Version, "ada", body("auto four")); err != nil {
		t.Fatal(err)
	}
	tick(time.Minute)
	if p, err = s.AutosavePost(ctx, "a", p.Version, "ada", body("auto five")); err != nil {
		t.Fatal(err)
	}
	if got := versions(); fmt.Sprint(got) != "[7 6 5 4 2 1]" {
		t.Fatalf("revisions after an explicit save = %v, want [7 6 5 4 2 1]", got)
	}

	// Another writer's autosave never folds the first writer's.
	tick(time.Minute)
	if p, err = s.AutosavePost(ctx, "a", p.Version, "grace", body("grace one")); err != nil {
		t.Fatal(err)
	}
	tick(time.Minute)
	if p, err = s.AutosavePost(ctx, "a", p.Version, "grace", body("grace two")); err != nil {
		t.Fatal(err)
	}
	if got := versions(); fmt.Sprint(got) != "[9 8 7 6 5 4 2 1]" {
		t.Fatalf("revisions after a second writer = %v, want [9 8 7 6 5 4 2 1]", got)
	}

	// A pause longer than the window ends the session: the state before
	// the pause (version 10) stays as a checkpoint, and the new session
	// folds from there on.
	tick(AutosaveWindow + time.Second)
	if p, err = s.AutosavePost(ctx, "a", p.Version, "grace", body("grace three")); err != nil {
		t.Fatal(err)
	}
	tick(time.Minute)
	if p, err = s.AutosavePost(ctx, "a", p.Version, "grace", body("grace four")); err != nil {
		t.Fatal(err)
	}
	tick(time.Minute)
	if _, err = s.AutosavePost(ctx, "a", p.Version, "grace", body("grace five")); err != nil {
		t.Fatal(err)
	}
	if got := versions(); fmt.Sprint(got) != "[12 10 9 8 7 6 5 4 2 1]" {
		t.Fatalf("revisions after a long pause = %v, want [12 10 9 8 7 6 5 4 2 1]", got)
	}
}

func TestExplicitSaveOfAutosavedContentIsKept(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	clock := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)
	s.SetClock(func() time.Time { return clock })
	tick := func(d time.Duration) { clock = clock.Add(d) }
	body := func(text string) func(*post.Post) error {
		return func(p *post.Post) error { p.Body = text; return nil }
	}
	p, err := s.CreatePost(ctx, &post.Post{Slug: "a", Title: "A", Body: "start"}, "ada")
	if err != nil {
		t.Fatal(err)
	}
	tick(time.Minute)
	if p, err = s.AutosavePost(ctx, "a", p.Version, "ada", body("typed")); err != nil {
		t.Fatal(err)
	}
	// Saving the same content explicitly adds no version, but marks it as one
	// the writer chose to keep.
	tick(time.Minute)
	saved, err := s.UpdatePost(ctx, "a", p.Version, "ada", body("typed"))
	if err != nil {
		t.Fatal(err)
	}
	if saved.Version != p.Version {
		t.Fatalf("explicit save of unchanged content raised the version to %d", saved.Version)
	}
	for _, text := range []string{"more", "even more"} {
		tick(time.Minute)
		if p, err = s.AutosavePost(ctx, "a", saved.Version, "ada", body(text)); err != nil {
			t.Fatal(err)
		}
		saved = p
	}
	rev, err := s.Revision(ctx, "a", 2)
	if err != nil || rev.Post.Body != "typed" {
		t.Fatalf("explicit save was folded out of History: %+v %v", rev, err)
	}

	// An explicit save that changes nothing and follows an explicit save
	// leaves the post alone.
	tick(time.Minute)
	again, err := s.UpdatePost(ctx, "a", saved.Version, "ada", body("even more"))
	if err != nil || again.Version != saved.Version {
		t.Fatalf("repeat explicit save: %+v %v", again, err)
	}
}

func TestAutosaveWindowRunsFromTheLastSave(t *testing.T) {
	body := func(text string) func(*post.Post) error {
		return func(p *post.Post) error { p.Body = text; return nil }
	}
	for _, tc := range []struct {
		name     string
		gap      time.Duration
		wantKept bool
	}{
		{"just inside the window", AutosaveWindow - time.Second, false},
		{"at the window", AutosaveWindow, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := open(t)
			ctx := context.Background()
			clock := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)
			s.SetClock(func() time.Time { return clock })
			p, err := s.CreatePost(ctx, &post.Post{Slug: "a", Title: "A", Body: "start"}, "ada")
			if err != nil {
				t.Fatal(err)
			}
			// Two autosaves a minute apart; the second leaves version 2 as a
			// revision.
			clock = clock.Add(time.Minute)
			if p, err = s.AutosavePost(ctx, "a", p.Version, "ada", body("one")); err != nil {
				t.Fatal(err)
			}
			clock = clock.Add(time.Minute)
			if p, err = s.AutosavePost(ctx, "a", p.Version, "ada", body("two")); err != nil {
				t.Fatal(err)
			}
			// The third comes tc.gap after the second. Counted from the last
			// save it decides whether version 2 is folded; counted from the
			// first autosave it would be a minute longer.
			clock = clock.Add(tc.gap)
			if _, err = s.AutosavePost(ctx, "a", p.Version, "ada", body("three")); err != nil {
				t.Fatal(err)
			}
			_, err = s.Revision(ctx, "a", 2)
			if kept := err == nil; kept != tc.wantKept {
				t.Fatalf("revision 2 kept = %v (err %v), want %v", kept, err, tc.wantKept)
			}
		})
	}
}

func TestListingUsesInstantsAndStandaloneOffset(t *testing.T) {
	s := open(t)
	for slug, raw := range map[string]string{"newest": "2026-01-01T23:00:00-05:00", "middle": "2026-01-02T01:00:00.000000001Z", "oldest": "2026-01-02T01:00:00Z"} {
		at, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.CreatePost(t.Context(), &post.Post{Slug: slug, Title: slug, Status: post.Published, PublishedOn: &at}, "ada")
		if err != nil {
			t.Fatal(err)
		}
	}
	list, total, err := s.ListPublished(t.Context(), "", "", 0, 1)
	if err != nil || total != 3 || len(list) != 2 || list[0].Post.Slug != "middle" || list[1].Post.Slug != "oldest" {
		t.Fatalf("page = %+v, total %d, err %v", list, total, err)
	}
}

func TestPanelListFiltersAndNaturalOrder(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	for _, p := range []*post.Post{
		{Slug: "ten", Title: "Report 10", Tags: []string{"group"}},
		{Slug: "two", Title: "Report 2", Tags: []string{"group"}},
		{Slug: "old", Title: "Report 1", Status: post.Archived, Tags: []string{"group"}},
		{Slug: "other", Title: "Report 3"},
	} {
		if _, err := s.CreatePost(ctx, p, "u"); err != nil {
			t.Fatal(err)
		}
	}
	list, c, err := s.ListPosts(ctx, Filter{Query: "report", Tag: "group", FilterCounts: true, Sort: SortTitle, Limit: 1})
	if err != nil || len(list) != 1 || list[0].Slug != "two" || c.Draft != 2 || c.Archived != 1 || c.Matched != 2 {
		t.Fatalf("active: %+v %+v %v", list, c, err)
	}
	list, c, err = s.ListPosts(ctx, Filter{Query: "report", Tag: "group", IncludeArchived: true, FilterCounts: true, Sort: SortTitle, Limit: 1})
	if err != nil || len(list) != 1 || list[0].Slug != "old" || c.Matched != 3 {
		t.Fatalf("all statuses: %+v %+v %v", list, c, err)
	}
}

func TestLoginDevices(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	now := time.Unix(1_800_000_000, 0)
	s.SetClock(func() time.Time { return now })
	ada, err := s.CreateUser(ctx, "ada", "hash", RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	day := 24 * time.Hour
	if err := s.AddLoginDevice(ctx, "first", ada.ID, now.Add(day), ""); err != nil {
		t.Fatal(err)
	}
	if id, err := s.LoginDeviceUser(ctx, "first"); err != nil || id != ada.ID {
		t.Fatalf("first = %d, %v", id, err)
	}
	if _, err := s.LoginDeviceUser(ctx, "unknown"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown = %v, want ErrNotFound", err)
	}

	// Signing in again replaces the browser's token.
	if err := s.AddLoginDevice(ctx, "second", ada.ID, now.Add(day), "first"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoginDeviceUser(ctx, "first"); !errors.Is(err, ErrNotFound) {
		t.Errorf("replaced token = %v, want ErrNotFound", err)
	}

	// An expired token is unknown.
	now = now.Add(day)
	if _, err := s.LoginDeviceUser(ctx, "second"); !errors.Is(err, ErrNotFound) {
		t.Errorf("expired token = %v, want ErrNotFound", err)
	}

	// One account keeps at most maxLoginDevices browsers; the oldest go.
	for i := range maxLoginDevices + 5 {
		if err := s.AddLoginDevice(ctx, fmt.Sprintf("b%d", i), ada.ID, now.Add(time.Duration(i+1)*time.Hour), ""); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM login_devices").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != maxLoginDevices {
		t.Errorf("kept %d browsers, want %d", n, maxLoginDevices)
	}
	if _, err := s.LoginDeviceUser(ctx, "b0"); !errors.Is(err, ErrNotFound) {
		t.Errorf("oldest browser = %v, want ErrNotFound", err)
	}

	// Deleting the account removes its browsers.
	if _, err := s.db.ExecContext(ctx, "DELETE FROM users WHERE id = ?", ada.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM login_devices").Scan(&n); err != nil || n != 0 {
		t.Errorf("browsers after deleting the account = %d, %v", n, err)
	}
}
