package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/weburz/burzblog/internal/post"
)

const postColumns = `id, slug, title, description, status, body, cover_url, cover_alt, extra,
	published_on, updated_on, created_at, updated_at, updated_by, version, publish_at, publish_by,
	author, seo_title, seo_description, canonical_url, featured`

type scanner interface {
	Scan(dest ...any) error
}

func scanPost(row scanner) (*post.Post, error) {
	var p post.Post
	var status, created, updated string
	var publishedOn, updatedOn, publishAt sql.NullString
	err := row.Scan(&p.ID, &p.Slug, &p.Title, &p.Description, &status, &p.Body, &p.CoverURL,
		&p.CoverAlt, &p.Extra, &publishedOn, &updatedOn, &created, &updated, &p.UpdatedBy, &p.Version, &publishAt, &p.PublishBy,
		&p.Author, &p.SEOTitle, &p.SEODescription, &p.CanonicalURL, &p.Featured)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("read post: %w", err)
	}
	p.Status = post.Status(status)
	p.PublishedOn = timePtr(publishedOn)
	p.UpdatedOn = timePtr(updatedOn)
	p.PublishAt = timePtr(publishAt)
	p.CreatedAt = parseStamp(created)
	p.UpdatedAt = parseStamp(updated)
	return &p, nil
}

// queryer is what *sql.DB and *sql.Tx share.
type queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// tagsByPost reads (post_id, tag) rows in tag order and groups them by post.
func tagsByPost(ctx context.Context, q queryer, query string, args ...any) (map[int64][]string, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read tags: %w", err)
	}
	defer rows.Close()
	tags := map[int64][]string{}
	for rows.Next() {
		var id int64
		var tag string
		if err := rows.Scan(&id, &tag); err != nil {
			return nil, fmt.Errorf("read tags: %w", err)
		}
		tags[id] = append(tags[id], tag)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read tags: %w", err)
	}
	return tags, nil
}

// loadTags fills in the tags of posts that were just read.
func loadTags(ctx context.Context, q queryer, posts ...*post.Post) error {
	if len(posts) == 0 {
		return nil
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(posts)), ",")
	ids := make([]any, len(posts))
	for i, p := range posts {
		ids[i] = p.ID
	}
	tags, err := tagsByPost(ctx, q, "SELECT post_id, tag FROM post_tags WHERE post_id IN ("+marks+") ORDER BY post_id, position", ids...)
	if err != nil {
		return err
	}
	for _, p := range posts {
		p.Tags = tags[p.ID]
	}
	return nil
}

// insertTags stores a post's tags in order.
func insertTags(ctx context.Context, tx *sql.Tx, id int64, tags []string) error {
	for i, tag := range tags {
		if _, err := tx.ExecContext(ctx, "INSERT INTO post_tags (post_id, position, tag) VALUES (?, ?, ?)", id, i, tag); err != nil {
			return fmt.Errorf("keep tag: %w", err)
		}
	}
	return nil
}

// CreatePost stores a new post. Slug, title and status must be set. A post
// without an author is credited to the account creating it.
func (s *Store) CreatePost(ctx context.Context, p *post.Post, by string) (*post.Post, error) {
	if err := post.Normalize(p); err != nil {
		return nil, err
	}
	if p.Author == "" {
		p.Author = by
	}
	if p.Status == "" {
		p.Status = post.Draft
	}
	if p.Status == post.Published && p.PublishedOn == nil {
		now := s.now().Truncate(time.Second)
		p.PublishedOn = &now
	}
	if err := post.Validate(p); err != nil {
		return nil, err
	}
	if err := post.ValidateDates(p, s.now()); err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin create: %w", err)
	}
	defer tx.Rollback()
	now := s.stamp()
	row := tx.QueryRowContext(ctx, `INSERT INTO posts
		(slug, title, description, status, body, cover_url, cover_alt, extra, published_on, updated_on,
		 created_at, updated_at, updated_by, version, words, author, seo_title, seo_description, canonical_url, featured)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (slug) DO NOTHING
		RETURNING `+postColumns,
		p.Slug, p.Title, p.Description, string(p.Status), p.Body, p.CoverURL, p.CoverAlt, p.Extra,
		publishedStamp(p.PublishedOn), nullTime(p.UpdatedOn), now, now, by, post.CountWords(p.Body),
		p.Author, p.SEOTitle, p.SEODescription, p.CanonicalURL, p.Featured)
	created, err := scanPost(row)
	if errors.Is(err, ErrNotFound) {
		return nil, ErrTaken
	}
	if err != nil {
		return nil, err
	}
	if err := insertTags(ctx, tx, created.ID, p.Tags); err != nil {
		return nil, err
	}
	if err := replaceMediaUses(ctx, tx, created); err != nil {
		return nil, err
	}
	created.Tags = p.Tags
	if err := indexPost(ctx, tx, created); err != nil {
		return nil, err
	}
	// A live slug wins over a redirect that used to claim it.
	if err := dropRedirect(ctx, tx, created.Slug); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit create: %w", err)
	}
	return created, nil
}

// UntitledSlug is the slug of the first untitled draft; later ones are
// untitled-2, untitled-3 and so on.
const UntitledSlug = "untitled"

// CreateUntitled stores an empty draft under the first free slug of untitled,
// untitled-2, ... The slug is chosen and claimed by the same insert, so
// writers creating drafts at once never share one.
func (s *Store) CreateUntitled(ctx context.Context, by string) (*post.Post, error) {
	for range 20 {
		slug, err := s.nextUntitledSlug(ctx)
		if err != nil {
			return nil, err
		}
		created, err := s.CreatePost(ctx, &post.Post{Slug: slug, Status: post.Draft}, by)
		if !errors.Is(err, ErrTaken) {
			return created, err
		}
		// Another writer took the slug between the lookup and the insert.
	}
	return nil, errors.New("create untitled draft: no free untitled slug after 20 attempts")
}

// nextUntitledSlug returns the slug after the highest untitled, untitled-2,
// ... in use, so one query decides it however many drafts exist. A slug freed
// below the highest is not reused. A redirect from such a slug does not block
// it: CreatePost drops it.
func (s *Store) nextUntitledSlug(ctx context.Context) (string, error) {
	var highest sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT max(CASE WHEN slug = ? THEN 1 ELSE CAST(substr(slug, ?) AS INTEGER) END)
		FROM posts WHERE slug = ? OR (slug GLOB ? AND slug NOT GLOB ?)`,
		UntitledSlug, len(UntitledSlug)+2, UntitledSlug, UntitledSlug+"-[0-9]*", UntitledSlug+"-*[^0-9]*").Scan(&highest)
	if err != nil {
		return "", fmt.Errorf("find untitled slug: %w", err)
	}
	if !highest.Valid {
		return UntitledSlug, nil
	}
	return fmt.Sprintf("%s-%d", UntitledSlug, highest.Int64+1), nil
}

// GetPost loads one post by slug.
func (s *Store) GetPost(ctx context.Context, slug string) (*post.Post, error) {
	p, err := scanPost(s.db.QueryRowContext(ctx, "SELECT "+postColumns+" FROM posts WHERE slug = ?", slug))
	if err != nil {
		return nil, err
	}
	return p, loadTags(ctx, s.db, p)
}

// Filter narrows ListPosts.
type Filter struct {
	// IncludeArchived adds archived posts to a listing without a status.
	IncludeArchived bool
	// FilterCounts applies the search, tag and featured filters to the status totals.
	FilterCounts bool
	// Status limits results to one status; empty means drafts and published.
	Status post.Status
	// Scheduled limits results to drafts with a publish time.
	Scheduled bool
	// Query is searched for in title, description, body, tags, author and
	// slug as plain words, all of which must appear, the last one as a
	// prefix, ignoring case and accents. Without Sort, better matches
	// come first. A Query without a word in it filters nothing.
	Query string
	// Tag limits results to posts with this tag. It is normalized like a
	// post's tags, so "Machine Learning" finds "machine-learning".
	Tag string
	// Featured limits results to featured (true) or not featured (false)
	// posts; nil means both.
	Featured *bool
	// Sort orders the result; empty means SortUpdated, or best match first
	// when there is a Query.
	Sort Sort
	// Limit caps the number of posts returned and Offset skips that many
	// first, for paging; zero Limit means all of them.
	Limit, Offset int
}

// Sort names an ordering of ListPosts.
type Sort string

// The orderings ListPosts understands.
const (
	SortUpdated   Sort = "updated"
	SortPublished Sort = "published"
	SortTitle     Sort = "title"
	SortCreated   Sort = "created"
	SortScheduled Sort = "scheduled"
)

// ValidSort reports whether s is a known ordering.
func ValidSort(s Sort) bool {
	_, ok := orderBy[s]
	return ok
}

// orderBy holds fixed ORDER BY clauses; user input only selects one. Every
// clause ends in id so equal keys keep a stable order.
var orderBy = map[Sort]string{
	SortUpdated:   "updated_at DESC, id DESC",
	SortPublished: "published_on IS NULL, published_on DESC, updated_at DESC, id DESC",
	SortTitle:     "title COLLATE burzblog_title ASC, id ASC",
	SortCreated:   "created_at DESC, id DESC",
	SortScheduled: "publish_at IS NULL, publish_at ASC, id ASC",
}

// Summary is a post without its body, for lists.
type Summary struct {
	Slug        string
	Title       string
	Description string
	Status      post.Status
	Words       int
	Tags        []string
	Author      string
	Featured    bool
	PublishedOn *time.Time
	PublishAt   *time.Time
	UpdatedAt   time.Time
	UpdatedBy   string
	Version     int64
}

// Counts is the number of posts in each status. Scheduled counts the drafts
// that have a publish time, so it is part of Draft, not on top of it. Matched
// is the number of posts the filter matches, before Limit and Offset.
type Counts struct {
	Draft, Published, Archived, Scheduled, Matched int
}

// StatusCounts returns the number of posts in each status.
func (s *Store) StatusCounts(ctx context.Context) (Counts, error) {
	var counts Counts
	rows, err := s.db.QueryContext(ctx, "SELECT status, count(*) FROM posts GROUP BY status")
	if err != nil {
		return counts, fmt.Errorf("count posts: %w", err)
	}
	for rows.Next() {
		var status string
		var n int
		if err := rows.Scan(&status, &n); err != nil {
			rows.Close()
			return counts, fmt.Errorf("count posts: %w", err)
		}
		switch post.Status(status) {
		case post.Draft:
			counts.Draft = n
		case post.Published:
			counts.Published = n
		case post.Archived:
			counts.Archived = n
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return counts, fmt.Errorf("count posts: %w", err)
	}
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM posts WHERE status = 'draft' AND publish_at IS NOT NULL").
		Scan(&counts.Scheduled); err != nil {
		return counts, fmt.Errorf("count scheduled posts: %w", err)
	}
	return counts, nil
}

// TagCount is a tag and the number of posts that carry it.
type TagCount struct {
	Tag   string
	Count int
}

// Tags lists every tag in use with its number of posts, archived ones
// included, by tag.
func (s *Store) Tags(ctx context.Context) ([]TagCount, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT tag, count(*) FROM post_tags GROUP BY tag ORDER BY tag")
	if err != nil {
		return nil, fmt.Errorf("list tags: %w", err)
	}
	defer rows.Close()
	list := []TagCount{}
	for rows.Next() {
		var t TagCount
		if err := rows.Scan(&t.Tag, &t.Count); err != nil {
			return nil, fmt.Errorf("list tags: %w", err)
		}
		list = append(list, t)
	}
	return list, rows.Err()
}

// ListPosts returns matching posts, most recently changed first unless
// f.Sort says otherwise, and the count per status regardless of the filter.
// An unknown sort is an error.
func (s *Store) ListPosts(ctx context.Context, f Filter) ([]Summary, Counts, error) {
	match := matchExpr(f.Query)
	order, ok := orderBy[f.Sort]
	switch {
	case f.Sort == "" && match != "":
		order, ok = rankedOrder, true
	case f.Sort == "":
		order, ok = orderBy[SortUpdated], true
	}
	if !ok {
		return nil, Counts{}, fmt.Errorf("list posts: unknown sort %q", f.Sort)
	}
	from, args := "posts", []any{}
	if match != "" {
		from, args = searchSource(match)
	}
	where := []string{}
	if f.Tag != "" {
		// A tag that normalizes to nothing matches no post.
		where = append(where, "id IN (SELECT post_id FROM post_tags WHERE tag = ?)")
		args = append(args, post.NormalizeTag(f.Tag))
	}
	if f.Featured != nil {
		where = append(where, "featured = ?")
		args = append(args, *f.Featured)
	}
	var counts Counts
	var err error
	if f.FilterCounts && (match != "" || len(where) > 0) {
		query := "SELECT count(*) FILTER (WHERE status='draft'), count(*) FILTER (WHERE status='published'), count(*) FILTER (WHERE status='archived'), count(*) FILTER (WHERE status='draft' AND publish_at IS NOT NULL) FROM " + from
		if len(where) > 0 {
			query += " WHERE " + strings.Join(where, " AND ")
		}
		err = s.db.QueryRowContext(ctx, query, args...).Scan(&counts.Draft, &counts.Published, &counts.Archived, &counts.Scheduled)
	} else {
		counts, err = s.StatusCounts(ctx)
	}
	if err != nil {
		return nil, counts, fmt.Errorf("count posts for listing: %w", err)
	}
	if f.Scheduled {
		where = append(where, "status = 'draft' AND publish_at IS NOT NULL")
	} else if f.Status != "" {
		where = append(where, "status = ?")
		args = append(args, string(f.Status))
	} else if !f.IncludeArchived {
		where = append(where, "status != 'archived'")
	}
	cond := strings.Join(where, " AND ")
	source := " FROM " + from
	if cond != "" {
		source += " WHERE " + cond
	}
	page := source + " ORDER BY " + order
	listArgs := args
	if f.Limit > 0 || f.Offset > 0 {
		pageLimit := f.Limit
		if pageLimit == 0 {
			pageLimit = -1
		}
		page += " LIMIT ? OFFSET ?"
		listArgs = append(append([]any{}, args...), pageLimit, max(f.Offset, 0))
	}
	query := `SELECT id, slug, title, description, status, words, published_on,
		publish_at, updated_at, updated_by, version, author, featured` + page
	rows, err := s.db.QueryContext(ctx, query, listArgs...)
	if err != nil {
		return nil, counts, fmt.Errorf("list posts: %w", err)
	}
	defer rows.Close()
	list := []Summary{}
	ids := []int64{}
	for rows.Next() {
		var sm Summary
		var id int64
		var status, updated string
		var publishedOn, publishAt sql.NullString
		if err := rows.Scan(&id, &sm.Slug, &sm.Title, &sm.Description, &status, &sm.Words, &publishedOn, &publishAt,
			&updated, &sm.UpdatedBy, &sm.Version, &sm.Author, &sm.Featured); err != nil {
			return nil, counts, fmt.Errorf("list posts: %w", err)
		}
		ids = append(ids, id)
		sm.Status = post.Status(status)
		sm.PublishedOn = timePtr(publishedOn)
		sm.PublishAt = timePtr(publishAt)
		sm.UpdatedAt = parseStamp(updated)
		list = append(list, sm)
	}
	if err := rows.Err(); err != nil {
		return nil, counts, fmt.Errorf("list posts: %w", err)
	}
	rows.Close()
	if len(list) > 0 {
		// The same page again, as a subquery, so the number of posts never
		// becomes a number of query parameters.
		tags, err := tagsByPost(ctx, s.db, `SELECT post_id, tag FROM post_tags WHERE post_id IN (SELECT id`+page+
			`) ORDER BY post_id, position`, listArgs...)
		if err != nil {
			return nil, counts, err
		}
		for i := range list {
			list[i].Tags = tags[ids[i]]
		}
	}
	counts.Matched = len(list)
	if f.Offset > 0 || (f.Limit > 0 && len(list) == f.Limit) {
		if err := s.db.QueryRowContext(ctx, "SELECT count(*)"+source, args...).Scan(&counts.Matched); err != nil {
			return nil, counts, fmt.Errorf("count matching posts: %w", err)
		}
	}
	return list, counts, nil
}

// UpdatePost applies change to the post with slug, if its version still
// equals version. The previous content is kept as a revision. A change that
// leaves the content as it was returns the post unchanged, without a new
// version. On ErrConflict the current post is returned too.
func (s *Store) UpdatePost(ctx context.Context, slug string, version int64, by string,
	change func(*post.Post) error) (*post.Post, error) {
	return s.updatePost(ctx, slug, version, by, false, change)
}

// AutosaveWindow is the pause that ends a writing session. While a writer's
// autosaves follow one another within it, each replaces the revision the
// previous autosave left, so History shows one entry per session; a longer
// pause leaves the last autosave in place as a checkpoint.
const AutosaveWindow = 30 * time.Minute

// AutosavePost is UpdatePost for a save the editor made on its own. It keeps
// the version check and the revision, but folds the previous revision into
// this one when that revision was also an autosave by the same writer, within
// AutosaveWindow. A revision an explicit save produced is never folded.
func (s *Store) AutosavePost(ctx context.Context, slug string, version int64, by string,
	change func(*post.Post) error) (*post.Post, error) {
	return s.updatePost(ctx, slug, version, by, true, change)
}

func (s *Store) updatePost(ctx context.Context, slug string, version int64, by string, autosave bool,
	change func(*post.Post) error) (*post.Post, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin update: %w", err)
	}
	defer tx.Rollback()
	current, err := scanPost(tx.QueryRowContext(ctx, "SELECT "+postColumns+" FROM posts WHERE slug = ?", slug))
	if err != nil {
		return nil, err
	}
	if err := loadTags(ctx, tx, current); err != nil {
		return nil, err
	}
	if current.Version != version {
		return current, ErrConflict
	}
	next := *current
	next.Tags = slices.Clone(current.Tags)
	if err := change(&next); err != nil {
		return nil, err
	}
	if err := post.Normalize(&next); err != nil {
		return nil, err
	}
	// Only drafts wait for a publish time: publishing or archiving ends it.
	if next.Status != post.Draft || next.PublishAt == nil {
		next.PublishAt, next.PublishBy = nil, ""
	}
	// A published post keeps its first publish date when a save leaves the
	// date out, so re-pushing a file without one does not move the post.
	if next.Status == post.Published && next.PublishedOn == nil {
		if current.PublishedOn != nil {
			next.PublishedOn = current.PublishedOn
		} else {
			now := s.now().Truncate(time.Second)
			next.PublishedOn = &now
		}
	}
	if err := post.Validate(&next); err != nil {
		return nil, err
	}
	if post.SameContent(current, &next) {
		// Saving content an autosave stored is the writer keeping it: mark it
		// explicit, without a new version, so later autosaves do not fold it.
		if !autosave {
			if _, err := tx.ExecContext(ctx, "UPDATE posts SET autosaved = 0 WHERE id = ? AND autosaved = 1", current.ID); err != nil {
				return nil, fmt.Errorf("keep explicit save: %w", err)
			}
			if err := tx.Commit(); err != nil {
				return nil, fmt.Errorf("commit update: %w", err)
			}
		}
		return current, nil
	}
	if err := post.ValidateDates(&next, s.now()); err != nil {
		return nil, err
	}
	if next.Slug != current.Slug {
		var taken int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM posts WHERE slug = ?", next.Slug).Scan(&taken); err != nil {
			return nil, fmt.Errorf("check slug: %w", err)
		}
		if taken > 0 {
			return nil, ErrTaken
		}
	}
	now := s.stamp()
	oldTags, err := json.Marshal(current.Tags)
	if err != nil {
		return nil, fmt.Errorf("keep revision: %w", err)
	}
	if current.Tags == nil {
		oldTags = []byte("[]")
	}
	// Whether the content being replaced came from an autosave travels with
	// it into the revision, so a later autosave knows what it may fold.
	var wasAutosaved bool
	if err := tx.QueryRowContext(ctx, "SELECT autosaved FROM posts WHERE id = ?", current.ID).Scan(&wasAutosaved); err != nil {
		return nil, fmt.Errorf("keep revision: %w", err)
	}
	if autosave && wasAutosaved && current.UpdatedBy == by {
		if err := foldAutosave(ctx, tx, current, s.now()); err != nil {
			return nil, err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO revisions
		(post_id, version, slug, title, description, status, body, cover_url, cover_alt, extra,
		 published_on, updated_on, saved_at, saved_by, words, tags, author, seo_title, seo_description, canonical_url, featured,
		 autosaved)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		current.ID, current.Version, current.Slug, current.Title, current.Description, string(current.Status),
		current.Body, current.CoverURL, current.CoverAlt, current.Extra, nullTime(current.PublishedOn),
		nullTime(current.UpdatedOn), current.UpdatedAt.Format(time.RFC3339Nano), current.UpdatedBy, post.CountWords(current.Body),
		string(oldTags), current.Author, current.SEOTitle, current.SEODescription, current.CanonicalURL,
		current.Featured, wasAutosaved); err != nil {
		return nil, fmt.Errorf("keep revision: %w", err)
	}
	updated, err := scanPost(tx.QueryRowContext(ctx, `UPDATE posts SET
		slug = ?, title = ?, description = ?, status = ?, body = ?, cover_url = ?, cover_alt = ?, extra = ?,
		published_on = ?, updated_on = ?, publish_at = ?, publish_by = ?, updated_at = ?, updated_by = ?,
		words = ?, author = ?, seo_title = ?, seo_description = ?, canonical_url = ?, featured = ?,
		autosaved = ?, version = version + 1
		WHERE id = ? RETURNING `+postColumns,
		next.Slug, next.Title, next.Description, string(next.Status), next.Body, next.CoverURL, next.CoverAlt,
		next.Extra, publishedStamp(next.PublishedOn), nullTime(next.UpdatedOn), nullTime(next.PublishAt), next.PublishBy,
		now, by, post.CountWords(next.Body), next.Author, next.SEOTitle, next.SEODescription, next.CanonicalURL,
		next.Featured, autosave, current.ID))
	if err != nil {
		return nil, err
	}
	if current.Body != next.Body || current.CoverURL != next.CoverURL {
		if err := replaceMediaUses(ctx, tx, updated); err != nil {
			return nil, err
		}
	}
	if !slices.Equal(current.Tags, next.Tags) {
		if _, err := tx.ExecContext(ctx, "DELETE FROM post_tags WHERE post_id = ?", current.ID); err != nil {
			return nil, fmt.Errorf("replace tags: %w", err)
		}
		if err := insertTags(ctx, tx, current.ID, next.Tags); err != nil {
			return nil, err
		}
	}
	renamedDraft := next.Slug != current.Slug && neverPublished(current)
	if renamedDraft {
		// A draft that was never public has no address anyone could have
		// followed, so renaming it leaves no redirect. The new slug is live,
		// so it stops being a redirect if it was one.
		if err := dropRedirect(ctx, tx, next.Slug); err != nil {
			return nil, err
		}
	} else if next.Slug != current.Slug {
		// The new slug is live, so it stops being a redirect; the old one
		// starts being one. Earlier redirects of this post point at the
		// post, so they follow the rename without any work.
		if err := dropRedirect(ctx, tx, next.Slug); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO slug_redirects (old_slug, post_id, created_at)
			VALUES (?, ?, ?) ON CONFLICT (old_slug) DO UPDATE SET post_id = excluded.post_id`,
			current.Slug, current.ID, now); err != nil {
			return nil, fmt.Errorf("keep redirect: %w", err)
		}
	}
	updated.Tags = next.Tags
	if err := indexPost(ctx, tx, updated); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit update: %w", err)
	}
	if renamedDraft {
		s.rememberDraftRename(current.Slug, next.Slug)
	}
	return updated, nil
}

// neverPublished reports whether p is a draft that has never been published.
func neverPublished(p *post.Post) bool {
	return p.Status == post.Draft && p.PublishedOn == nil
}

// Scheduled is a draft waiting for its publish time.
type Scheduled struct {
	Slug    string
	Version int64
	At      time.Time
	By      string
}

// ScheduledPosts lists drafts with a publish time, soonest first.
func (s *Store) ScheduledPosts(ctx context.Context) ([]Scheduled, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT slug, version, publish_at, publish_by FROM posts
		WHERE status = 'draft' AND publish_at IS NOT NULL`)
	if err != nil {
		return nil, fmt.Errorf("list scheduled posts: %w", err)
	}
	defer rows.Close()
	var list []Scheduled
	for rows.Next() {
		var sc Scheduled
		var at string
		if err := rows.Scan(&sc.Slug, &sc.Version, &at, &sc.By); err != nil {
			return nil, fmt.Errorf("list scheduled posts: %w", err)
		}
		sc.At = parseStamp(at)
		list = append(list, sc)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list scheduled posts: %w", err)
	}
	// Sorted here rather than in SQL: stored times are text.
	sort.Slice(list, func(i, j int) bool {
		if !list[i].At.Equal(list[j].At) {
			return list[i].At.Before(list[j].At)
		}
		return list[i].Slug < list[j].Slug
	})
	return list, nil
}

// DeletePost removes an archived post and its revisions for good.
func (s *Store) DeletePost(ctx context.Context, slug string, version int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete: %w", err)
	}
	defer tx.Rollback()
	current, err := scanPost(tx.QueryRowContext(ctx, "SELECT "+postColumns+" FROM posts WHERE slug = ?", slug))
	if err != nil {
		return err
	}
	if current.Version != version {
		return ErrConflict
	}
	if current.Status != post.Archived {
		return ErrState
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM posts WHERE id = ?", current.ID); err != nil {
		return fmt.Errorf("delete post: %w", err)
	}
	if err := unindexPost(ctx, tx, current.ID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit delete: %w", err)
	}
	return nil
}

// DeleteEmptyDraft removes a draft that was never published and holds nothing:
// no writing or metadata now, and none in any earlier revision, so nothing is
// lost. It returns ErrState for any other post, ErrConflict when the version
// moved on.
func (s *Store) DeleteEmptyDraft(ctx context.Context, slug string, version int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete: %w", err)
	}
	defer tx.Rollback()
	current, err := scanPost(tx.QueryRowContext(ctx, "SELECT "+postColumns+" FROM posts WHERE slug = ?", slug))
	if err != nil {
		return err
	}
	if current.Version != version {
		return ErrConflict
	}
	if err := loadTags(ctx, tx, current); err != nil {
		return err
	}
	if !IsEmptyDraft(current) {
		return ErrState
	}
	// A revision's author is the account that saved it unless someone wrote
	// one in, like the post's own (see IsEmptyDraft).
	var written int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM revisions
		WHERE post_id = ? AND (trim(title) != '' OR trim(body) != '' OR trim(description) != ''
			OR trim(cover_url) != '' OR trim(cover_alt) != '' OR trim(extra) != ''
			OR trim(seo_title) != '' OR trim(seo_description) != '' OR trim(canonical_url) != ''
			OR tags NOT IN ('', '[]', 'null') OR featured != 0
			OR (trim(author) != '' AND author != saved_by))`, current.ID).Scan(&written); err != nil {
		return fmt.Errorf("check revisions: %w", err)
	}
	if written > 0 {
		return ErrState
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM posts WHERE id = ?", current.ID); err != nil {
		return fmt.Errorf("delete post: %w", err)
	}
	if err := unindexPost(ctx, tx, current.ID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit delete: %w", err)
	}
	return nil
}

// IsEmptyDraft reports whether p is a never-published draft with every
// writable field blank after trimming: title, body, description, tags, cover,
// SEO fields, canonical URL, extra frontmatter and author. An author that is
// just the account that last saved the draft counts as blank, because
// creating a draft credits its creator.
func IsEmptyDraft(p *post.Post) bool {
	blank := func(texts ...string) bool {
		return !slices.ContainsFunc(texts, func(t string) bool { return strings.TrimSpace(t) != "" })
	}
	author := p.Author
	if strings.TrimSpace(author) == strings.TrimSpace(p.UpdatedBy) {
		author = ""
	}
	return neverPublished(p) && !p.Featured && len(p.Tags) == 0 &&
		blank(p.Title, p.Body, p.Description, p.CoverURL, p.CoverAlt, p.Extra,
			p.SEOTitle, p.SEODescription, p.CanonicalURL, author)
}

// SweepEmptyDrafts deletes the untitled drafts (untitled, untitled-2, ...)
// that are still empty and were last saved before cutoff, and returns their
// slugs. A draft that ever held writing in a revision stays.
func (s *Store) SweepEmptyDrafts(ctx context.Context, cutoff time.Time) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT slug, version, updated_at FROM posts
		WHERE status = ? AND published_on IS NULL
		AND (slug = ? OR (slug GLOB ? AND slug NOT GLOB ?))`,
		string(post.Draft), UntitledSlug, UntitledSlug+"-[0-9]*", UntitledSlug+"-*[^0-9]*")
	if err != nil {
		return nil, fmt.Errorf("find stale drafts: %w", err)
	}
	type candidate struct {
		slug    string
		version int64
	}
	var stale []candidate
	for rows.Next() {
		var c candidate
		var updated string
		if err := rows.Scan(&c.slug, &c.version, &updated); err != nil {
			rows.Close()
			return nil, fmt.Errorf("find stale drafts: %w", err)
		}
		if parseStamp(updated).Before(cutoff) {
			stale = append(stale, c)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, fmt.Errorf("find stale drafts: %w", err)
	}
	var removed []string
	for _, c := range stale {
		switch err := s.DeleteEmptyDraft(ctx, c.slug, c.version); {
		case err == nil:
			removed = append(removed, c.slug)
		case errors.Is(err, ErrState), errors.Is(err, ErrConflict), errors.Is(err, ErrNotFound):
			// Written in, or changed since the lookup: it stays.
		default:
			return removed, fmt.Errorf("sweep %s: %w", c.slug, err)
		}
	}
	return removed, nil
}

// draftRenameWindow is how long a renamed draft's old slug still leads to the
// new one.
const draftRenameWindow = 24 * time.Hour

// rememberDraftRename notes that a never-published draft moved from one slug
// to another. A draft leaves no redirect, so an editor that reloads under the
// old slug would otherwise find nothing. The notes live in memory only and
// are dropped after draftRenameWindow.
func (s *Store) rememberDraftRename(from, to string) {
	s.renamesMu.Lock()
	defer s.renamesMu.Unlock()
	now := s.now()
	for old, r := range s.renames {
		if now.Sub(r.at) >= draftRenameWindow {
			delete(s.renames, old)
		}
	}
	if s.renames == nil {
		s.renames = map[string]draftRename{}
	}
	s.renames[from] = draftRename{to: to, at: now}
}

// RenamedDraft returns the slug a never-published draft that was called from
// has now, when it was renamed within the last day and still exists. It
// returns ErrNotFound otherwise.
func (s *Store) RenamedDraft(ctx context.Context, from string) (string, error) {
	slug := from
	for range 8 {
		s.renamesMu.Lock()
		r, ok := s.renames[slug]
		s.renamesMu.Unlock()
		if !ok || s.now().Sub(r.at) >= draftRenameWindow {
			break
		}
		slug = r.to
		_, err := s.GetPost(ctx, slug)
		if err == nil {
			return slug, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return "", err
		}
	}
	return "", ErrNotFound
}

// Revision is an earlier version of a post.
type Revision struct {
	Version int64
	SavedAt time.Time
	SavedBy string
	// Words is set by Revisions, which leaves the body out.
	Words int
	Post  post.Post
}

// Revisions lists a post's earlier versions, newest first, without bodies but
// with word counts.
// foldAutosave removes the revision the previous autosave left, when it is by
// the same writer and each save in the run came less than AutosaveWindow after
// the one before: the window runs from the last save, not from two saves
// back. That revision's content was itself an autosave of the same session;
// the revision about to be written (the current content) takes its place. A
// revision from an explicit save, or from before a pause of the window, is
// kept.
func foldAutosave(ctx context.Context, tx *sql.Tx, current *post.Post, now time.Time) error {
	var saved string
	err := tx.QueryRowContext(ctx, `SELECT saved_at FROM revisions
		WHERE post_id = ? AND version = ? AND autosaved = 1 AND saved_by = ?`,
		current.ID, current.Version-1, current.UpdatedBy).Scan(&saved)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("fold autosave: %w", err)
	}
	if current.UpdatedAt.Sub(parseStamp(saved)) >= AutosaveWindow || now.Sub(current.UpdatedAt) >= AutosaveWindow {
		return nil
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM revisions WHERE post_id = ? AND version = ?",
		current.ID, current.Version-1); err != nil {
		return fmt.Errorf("fold autosave: %w", err)
	}
	return nil
}

func (s *Store) Revisions(ctx context.Context, slug string) ([]Revision, error) {
	p, err := s.GetPost(ctx, slug)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT version, slug, title, description, status, words, cover_url, cover_alt,
		extra, published_on, updated_on, saved_at, saved_by, tags, author, seo_title, seo_description, canonical_url,
		featured FROM revisions WHERE post_id = ? ORDER BY version DESC LIMIT 200`, p.ID)
	if err != nil {
		return nil, fmt.Errorf("list revisions: %w", err)
	}
	defer rows.Close()
	list := []Revision{}
	for rows.Next() {
		var r Revision
		var status, saved, tags string
		var publishedOn, updatedOn sql.NullString
		if err := rows.Scan(&r.Version, &r.Post.Slug, &r.Post.Title, &r.Post.Description, &status, &r.Words,
			&r.Post.CoverURL, &r.Post.CoverAlt, &r.Post.Extra, &publishedOn, &updatedOn, &saved, &r.SavedBy,
			&tags, &r.Post.Author, &r.Post.SEOTitle, &r.Post.SEODescription, &r.Post.CanonicalURL,
			&r.Post.Featured); err != nil {
			return nil, fmt.Errorf("list revisions: %w", err)
		}
		if r.Post.Tags, err = decodeTags(tags); err != nil {
			return nil, err
		}
		r.Post.Status = post.Status(status)
		r.Post.PublishedOn = timePtr(publishedOn)
		r.Post.UpdatedOn = timePtr(updatedOn)
		r.SavedAt = parseStamp(saved)
		list = append(list, r)
	}
	return list, rows.Err()
}

// Revision loads one earlier version of a post in full.
func (s *Store) Revision(ctx context.Context, slug string, version int64) (*Revision, error) {
	p, err := s.GetPost(ctx, slug)
	if err != nil {
		return nil, err
	}
	var r Revision
	var status, saved, tags string
	var publishedOn, updatedOn sql.NullString
	err = s.db.QueryRowContext(ctx, `SELECT version, slug, title, description, status, body, cover_url,
		cover_alt, extra, published_on, updated_on, saved_at, saved_by, tags, author, seo_title,
		seo_description, canonical_url, featured
		FROM revisions WHERE post_id = ? AND version = ?`, p.ID, version).Scan(
		&r.Version, &r.Post.Slug, &r.Post.Title, &r.Post.Description, &status, &r.Post.Body, &r.Post.CoverURL,
		&r.Post.CoverAlt, &r.Post.Extra, &publishedOn, &updatedOn, &saved, &r.SavedBy,
		&tags, &r.Post.Author, &r.Post.SEOTitle, &r.Post.SEODescription, &r.Post.CanonicalURL, &r.Post.Featured)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("read revision: %w", err)
	}
	if r.Post.Tags, err = decodeTags(tags); err != nil {
		return nil, err
	}
	r.Post.Status = post.Status(status)
	r.Post.PublishedOn = timePtr(publishedOn)
	r.Post.UpdatedOn = timePtr(updatedOn)
	r.SavedAt = parseStamp(saved)
	return &r, nil
}

// decodeTags reads the JSON array a revision keeps its tags in.
func decodeTags(raw string) ([]string, error) {
	var tags []string
	if err := json.Unmarshal([]byte(raw), &tags); err != nil {
		return nil, fmt.Errorf("read revision tags: %w", err)
	}
	return tags, nil
}

// ForEachPost calls fn with every post in full, whatever its status, by
// status and slug, a few at a time so a large blog is never held in memory.
// Each post is read once, as it is when its turn comes: a post renamed or
// moved to another status mid-stream is neither skipped nor repeated.
func (s *Store) ForEachPost(ctx context.Context, fn func(*post.Post) error) error {
	return s.forEach(ctx, "", fn)
}

// ForEachPublished calls fn with every published post in full, by slug, a
// few at a time. A post unpublished mid-stream is left out.
func (s *Store) ForEachPublished(ctx context.Context, fn func(*post.Post) error) error {
	return s.forEach(ctx, "status = 'published'", fn)
}

// forEachBatch is how many full posts forEach holds at once.
const forEachBatch = 10

// forEach fixes the list of post ids in (status, slug) order up front, then
// reads the posts by id in small batches and calls fn between queries. Ids
// never change, so paging by them survives renames; holding no transaction
// or connection while fn runs means a slow reader of an export never blocks
// writers or takes one of the few database connections. A post deleted or
// no longer matching where when its batch is read is skipped.
func (s *Store) forEach(ctx context.Context, where string, fn func(*post.Post) error) error {
	query := "SELECT id FROM posts"
	filter := ""
	if where != "" {
		query += " WHERE " + where
		filter = " AND " + where
	}
	rows, err := s.db.QueryContext(ctx, query+" ORDER BY status, slug")
	if err != nil {
		return fmt.Errorf("list posts: %w", err)
	}
	var ids []any
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return fmt.Errorf("list posts: %w", err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("list posts: %w", err)
	}
	for len(ids) > 0 {
		n := min(forEachBatch, len(ids))
		batch, err := s.postsByID(ctx, ids[:n], filter)
		if err != nil {
			return err
		}
		ids = ids[n:]
		for _, p := range batch {
			if err := fn(p); err != nil {
				return err
			}
		}
	}
	return nil
}

// postsByID reads the posts with ids that also match filter (an " AND ..."
// clause or empty), in the order of ids. Missing ones are left out.
func (s *Store) postsByID(ctx context.Context, ids []any, filter string) ([]*post.Post, error) {
	marks := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	rows, err := s.db.QueryContext(ctx, "SELECT "+postColumns+" FROM posts WHERE id IN ("+marks+")"+filter, ids...)
	if err != nil {
		return nil, fmt.Errorf("list posts: %w", err)
	}
	found := make(map[int64]*post.Post, len(ids))
	for rows.Next() {
		p, err := scanPost(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		found[p.ID] = p
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list posts: %w", err)
	}
	batch := make([]*post.Post, 0, len(found))
	for _, id := range ids {
		if p, ok := found[id.(int64)]; ok {
			batch = append(batch, p)
		}
	}
	if err := loadTags(ctx, s.db, batch...); err != nil {
		return nil, err
	}
	return batch, nil
}

// PublishedPosts returns every published post in full, by slug.
func (s *Store) PublishedPosts(ctx context.Context) ([]*post.Post, error) {
	var list []*post.Post
	err := s.ForEachPublished(ctx, func(p *post.Post) error {
		list = append(list, p)
		return nil
	})
	return list, err
}
