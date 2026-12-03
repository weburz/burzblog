package server

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/weburz/burzblog/internal/post"
	"github.com/weburz/burzblog/internal/render"
	"github.com/weburz/burzblog/internal/store"
)

type postReply struct {
	Slug           string      `json:"slug"`
	Title          string      `json:"title"`
	Description    string      `json:"description"`
	Status         post.Status `json:"status"`
	Body           string      `json:"body"`
	CoverURL       string      `json:"coverUrl"`
	CoverAlt       string      `json:"coverAlt"`
	Extra          string      `json:"extra"`
	Tags           []string    `json:"tags"`
	Author         string      `json:"author"`
	SEOTitle       string      `json:"seoTitle"`
	SEODescription string      `json:"seoDescription"`
	CanonicalURL   string      `json:"canonicalUrl"`
	Featured       bool        `json:"featured"`
	PublishedOn    *time.Time  `json:"publishedOn"`
	UpdatedOn      *time.Time  `json:"updatedOn"`
	PublishAt      *time.Time  `json:"publishAt"`
	CreatedAt      time.Time   `json:"createdAt"`
	UpdatedAt      time.Time   `json:"updatedAt"`
	UpdatedBy      string      `json:"updatedBy"`
	Version        int64       `json:"version"`
}

func postJSON(p *post.Post) postReply {
	return postReply{
		Slug: p.Slug, Title: p.Title, Description: p.Description, Status: p.Status, Body: p.Body,
		CoverURL: p.CoverURL, CoverAlt: p.CoverAlt, Extra: p.Extra, Tags: tagsJSON(p.Tags), Author: p.Author,
		SEOTitle: p.SEOTitle, SEODescription: p.SEODescription, CanonicalURL: p.CanonicalURL, Featured: p.Featured, PublishedOn: p.PublishedOn,
		UpdatedOn: p.UpdatedOn, PublishAt: p.PublishAt, CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt, UpdatedBy: p.UpdatedBy,
		Version: p.Version,
	}
}

// tagsJSON makes sure a post without tags is [] and not null in JSON.
func tagsJSON(tags []string) []string {
	if tags == nil {
		return []string{}
	}
	return tags
}

type summaryReply struct {
	Slug        string      `json:"slug"`
	Title       string      `json:"title"`
	Description string      `json:"description"`
	Status      post.Status `json:"status"`
	Words       int         `json:"words"`
	Tags        []string    `json:"tags"`
	Author      string      `json:"author"`
	Featured    bool        `json:"featured"`
	PublishedOn *time.Time  `json:"publishedOn"`
	PublishAt   *time.Time  `json:"publishAt"`
	UpdatedAt   time.Time   `json:"updatedAt"`
	UpdatedBy   string      `json:"updatedBy"`
	Version     int64       `json:"version"`
}

// postError maps store and validation errors to responses. current is the
// post as it is now, sent with conflicts so clients can show what changed.
func (s *Server) postError(w http.ResponseWriter, r *http.Request, err error, current *post.Post) {
	var fe *post.FieldError
	switch {
	case errors.As(err, &fe):
		fail(w, http.StatusUnprocessableEntity, "validation", "Fix the highlighted field, then save again.", fe.Error())
	case errors.Is(err, store.ErrNotFound):
		fail(w, http.StatusNotFound, "not_found", "That post does not exist. It may have been renamed or deleted.", "")
	case errors.Is(err, store.ErrTaken):
		fail(w, http.StatusConflict, "slug_taken", "Another post already uses that slug. Choose a different one.", "")
	case errors.Is(err, store.ErrState):
		fail(w, http.StatusConflict, "state", "Archive the post before deleting it.", "")
	case errors.Is(err, store.ErrConflict):
		body := map[string]any{"error": apiError{
			Code:    "conflict",
			Message: "This post changed since you opened it. Review the newer version before saving.",
		}}
		if current != nil {
			body["current"] = postJSON(current)
		}
		reply(w, http.StatusConflict, body)
	default:
		s.internal(w, r, err)
	}
}

// maxPageSize caps ?limit= on the post list.
const maxPageSize = 500

// pageParams reads ?limit= and ?offset=, answering 422 itself when they are
// out of range. A zero limit means the result is not paged.
func pageParams(w http.ResponseWriter, r *http.Request) (limit, offset int, ok bool) {
	for _, f := range []struct {
		name string
		dst  *int
	}{{"limit", &limit}, {"offset", &offset}} {
		name, dst := f.name, f.dst
		raw := r.URL.Query().Get(name)
		if raw == "" {
			continue
		}
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 || (name == "limit" && (n < 1 || n > maxPageSize)) {
			fail(w, http.StatusUnprocessableEntity, "validation",
				fmt.Sprintf("Limit must be 1 to %d and offset 0 or more.", maxPageSize), name)
			return 0, 0, false
		}
		*dst = n
	}
	return limit, offset, true
}

// listPosts lists post summaries (never bodies). Without ?limit= it returns
// every match, as the CLI expects; the panel pages with limit and offset.
func (s *Server) listPosts(w http.ResponseWriter, r *http.Request) {
	status := post.Status(r.URL.Query().Get("status"))
	scheduled := status == "scheduled"
	includeArchived := status == "all"
	if scheduled || includeArchived {
		status = ""
	}
	if status != "" && !post.ValidStatus(status) {
		fail(w, http.StatusBadRequest, "bad_request", "Status must be all, draft, published, scheduled or archived.", "")
		return
	}
	sort := store.Sort(r.URL.Query().Get("sort"))
	if sort != "" && !store.ValidSort(sort) {
		fail(w, http.StatusUnprocessableEntity, "validation", "Sort must be updated, published, title, created or scheduled.", "sort")
		return
	}
	limit, offset, ok := pageParams(w, r)
	if !ok {
		return
	}
	featured, ok := featuredParam(w, r)
	if !ok {
		return
	}
	list, counts, err := s.store.ListPosts(r.Context(), store.Filter{Status: status, Scheduled: scheduled, IncludeArchived: includeArchived, FilterCounts: r.URL.Query().Get("counts") == "filtered",
		Query: r.URL.Query().Get("q"), Tag: r.URL.Query().Get("tag"), Featured: featured, Sort: sort, Limit: limit, Offset: offset})
	if err != nil {
		s.internal(w, r, err)
		return
	}
	items := make([]summaryReply, 0, len(list))
	for _, p := range list {
		items = append(items, summaryReply{
			Slug: p.Slug, Title: p.Title, Description: p.Description, Status: p.Status, Words: p.Words,
			Tags: tagsJSON(p.Tags), Author: p.Author, Featured: p.Featured, PublishedOn: p.PublishedOn, PublishAt: p.PublishAt, UpdatedAt: p.UpdatedAt, UpdatedBy: p.UpdatedBy,
			Version: p.Version,
		})
	}
	reply(w, http.StatusOK, map[string]any{
		"items": items,
		"total": counts.Matched,
		"counts": map[string]int{"draft": counts.Draft, "published": counts.Published, "archived": counts.Archived,
			"scheduled": counts.Scheduled},
	})
}

// featuredParam reads ?featured=true or ?featured=false, answering 422 itself
// for anything else. Without it the result is nil: featured and not.
func featuredParam(w http.ResponseWriter, r *http.Request) (*bool, bool) {
	raw := r.URL.Query().Get("featured")
	if raw == "" {
		return nil, true
	}
	featured, err := strconv.ParseBool(raw)
	if err != nil || (raw != "true" && raw != "false") {
		fail(w, http.StatusUnprocessableEntity, "validation", "Featured must be true or false.", "featured")
		return nil, false
	}
	return &featured, true
}

// listTags lists the tags in use, how many posts carry each and the label
// shown for it. Custom says whether an admin set that label.
func (s *Server) listTags(w http.ResponseWriter, r *http.Request) {
	tags, err := s.store.Tags(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	labels, err := s.store.TagLabels(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	items := make([]map[string]any, 0, len(tags))
	for _, t := range tags {
		_, custom := labels[t.Tag]
		items = append(items, map[string]any{"tag": t.Tag, "count": t.Count, "label": tagLabel(labels, t.Tag), "custom": custom})
	}
	reply(w, http.StatusOK, map[string]any{"items": items})
}

type postInput struct {
	Version        int64    `json:"version"`
	Slug           string   `json:"slug"`
	Title          string   `json:"title"`
	Description    string   `json:"description"`
	Body           string   `json:"body"`
	CoverURL       string   `json:"coverUrl"`
	CoverAlt       string   `json:"coverAlt"`
	Extra          string   `json:"extra"`
	Tags           []string `json:"tags"`
	Author         string   `json:"author"`
	SEOTitle       string   `json:"seoTitle"`
	SEODescription string   `json:"seoDescription"`
	CanonicalURL   string   `json:"canonicalUrl"`
	// Featured left out keeps the post's flag, so a client written before
	// the flag existed does not unfeature a post by saving it.
	Featured    *bool      `json:"featured"`
	PublishedOn *time.Time `json:"publishedOn"`
	UpdatedOn   *time.Time `json:"updatedOn"`
	// Autosave marks a save the editor made on its own while the writer
	// typed. It is checked and versioned like any other, but consecutive
	// autosaves by one writer share one revision (store.AutosavePost).
	Autosave bool `json:"autosave"`
	// Untitled, on create, asks for an empty draft under the next free
	// untitled slug (untitled, untitled-2, ...); it takes no slug or title.
	Untitled bool `json:"untitled"`
}

func (in *postInput) apply(p *post.Post) {
	if in.Slug != "" {
		p.Slug = in.Slug
	}
	p.Title, p.Description, p.Body = in.Title, in.Description, in.Body
	p.CoverURL, p.CoverAlt, p.Extra = in.CoverURL, in.CoverAlt, in.Extra
	p.Tags, p.Author = in.Tags, in.Author
	p.SEOTitle, p.SEODescription, p.CanonicalURL = in.SEOTitle, in.SEODescription, in.CanonicalURL
	if in.Featured != nil {
		p.Featured = *in.Featured
	}
	p.PublishedOn, p.UpdatedOn = in.PublishedOn, in.UpdatedOn
}

func (s *Server) createPost(w http.ResponseWriter, r *http.Request) {
	var in postInput
	if !decode(w, r, &in) {
		return
	}
	var created *post.Post
	var err error
	if in.Untitled {
		if in.Slug != "" || in.Title != "" {
			s.postError(w, r, &post.FieldError{Field: "untitled", Message: "drafts take no slug or title; the panel fills them in later."}, nil)
			return
		}
		created, err = s.store.CreateUntitled(r.Context(), who(r).user.Username)
	} else {
		p := &post.Post{Status: post.Draft}
		in.apply(p)
		if p.Slug == "" {
			p.Slug = post.Slugify(p.Title)
		}
		if err = post.RequireTitle(p); err == nil {
			created, err = s.store.CreatePost(r.Context(), p, who(r).user.Username)
		}
	}
	if err != nil {
		s.postError(w, r, err, nil)
		return
	}
	reply(w, http.StatusCreated, postJSON(created))
}

// duplicatePost creates a draft copy of a post and returns it.
func (s *Server) duplicatePost(w http.ResponseWriter, r *http.Request) {
	copied, err := s.store.DuplicatePost(r.Context(), r.PathValue("slug"), who(r).user.Username)
	if err != nil {
		s.postError(w, r, err, nil)
		return
	}
	s.record(r, "post.duplicate", r.PathValue("slug")+" to "+copied.Slug)
	reply(w, http.StatusCreated, postJSON(copied))
}

func (s *Server) getPost(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	p, err := s.store.GetPost(r.Context(), slug)
	if errors.Is(err, store.ErrNotFound) {
		// A draft renamed in the last day has no redirect; tell the editor
		// where it went so a reload under the old address can follow it.
		if to, rerr := s.store.RenamedDraft(r.Context(), slug); rerr == nil {
			reply(w, http.StatusNotFound, map[string]apiError{"error": {
				Code:      "not_found",
				Message:   "That draft was renamed. Open it under its new slug.",
				RenamedTo: to,
			}})
			return
		}
	}
	if err != nil {
		s.postError(w, r, err, nil)
		return
	}
	reply(w, http.StatusOK, postJSON(p))
}

func (s *Server) savePost(w http.ResponseWriter, r *http.Request) {
	var in postInput
	if !decode(w, r, &in) {
		return
	}
	save := s.store.UpdatePost
	if in.Autosave {
		save = s.store.AutosavePost
	}
	s.updateWith(w, r, save, r.PathValue("slug"), in.Version, func(p *post.Post) error {
		in.apply(p)
		return nil
	})
}

// update runs a versioned change and triggers a reader rebuild when
// published content changed.
func (s *Server) update(w http.ResponseWriter, r *http.Request, slug string, version int64, change func(*post.Post) error) {
	s.updateWith(w, r, s.store.UpdatePost, slug, version, change)
}

type postUpdater func(ctx context.Context, slug string, version int64, by string, change func(*post.Post) error) (*post.Post, error)

func (s *Server) updateWith(w http.ResponseWriter, r *http.Request, save postUpdater, slug string, version int64, change func(*post.Post) error) {
	var before post.Post
	updated, err := save(r.Context(), slug, version, who(r).user.Username, func(p *post.Post) error {
		before = *p
		return change(p)
	})
	if err != nil {
		s.postError(w, r, err, updated)
		return
	}
	if updated.Version != before.Version {
		s.recordStatus(r, &before, updated)
	}
	if updated.Version != before.Version && (before.Status == post.Published || updated.Status == post.Published) {
		s.deploy.schedule()
	}
	reply(w, http.StatusOK, postJSON(updated))
}

func (s *Server) postAction(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Version *int64 `json:"version"`
		// At is the publish time for the schedule action.
		At *time.Time `json:"at"`
	}
	if !decode(w, r, &body) {
		return
	}
	version, ok := requireVersion(w, body.Version)
	if !ok {
		return
	}
	action := r.PathValue("action")
	switch action {
	case "schedule":
		s.schedule(w, r, version, body.At)
		return
	case "unschedule":
		s.update(w, r, r.PathValue("slug"), version, func(p *post.Post) error {
			p.PublishAt = nil
			return nil
		})
		return
	}
	var next post.Status
	var from []post.Status
	switch action {
	case "publish":
		next, from = post.Published, []post.Status{post.Draft}
	case "unpublish":
		next, from = post.Draft, []post.Status{post.Published}
	case "archive":
		next, from = post.Archived, []post.Status{post.Draft, post.Published}
	case "restore":
		next, from = post.Draft, []post.Status{post.Archived}
	default:
		fail(w, http.StatusNotFound, "not_found", "There is no such post action.", "")
		return
	}
	s.update(w, r, r.PathValue("slug"), version, func(p *post.Post) error {
		for _, f := range from {
			if p.Status == f {
				p.Status = next
				return nil
			}
		}
		return &post.FieldError{Field: "status", Message: fmt.Sprintf("is %s, so the post cannot be %s.", p.Status, pastTense(action))}
	})
}

// requireVersion answers 400 itself when a request left out the version it
// started from, instead of letting 0 read as a stale edit.
func requireVersion(w http.ResponseWriter, version *int64) (int64, bool) {
	if version == nil {
		fail(w, http.StatusBadRequest, "bad_request", "Send the version you started from.", "version")
		return 0, false
	}
	return *version, true
}

// schedule gives a draft a publish time; the scheduler publishes it then.
func (s *Server) schedule(w http.ResponseWriter, r *http.Request, version int64, at *time.Time) {
	if at == nil {
		fail(w, http.StatusUnprocessableEntity, "validation", "Send the publish time as at, for example 2026-11-03T09:00:00Z.", "at")
		return
	}
	when := at.UTC().Truncate(time.Second)
	by := who(r).user.Username
	s.update(w, r, r.PathValue("slug"), version, func(p *post.Post) error {
		if err := post.ValidateSchedule(when, s.store.Now()); err != nil {
			return err
		}
		if p.Status != post.Draft {
			return &post.FieldError{Field: "status", Message: fmt.Sprintf("is %s, so the post cannot be scheduled. Only drafts can.", p.Status)}
		}
		p.PublishAt, p.PublishBy = &when, by
		return nil
	})
	s.scheduler.wake()
}

func pastTense(action string) string {
	switch action {
	case "publish":
		return "published again"
	case "unpublish":
		return "unpublished"
	case "archive":
		return "archived again"
	default:
		return "restored"
	}
}

func (s *Server) deletePost(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	p, err := s.store.GetPost(r.Context(), slug)
	if err != nil {
		s.postError(w, r, err, nil)
		return
	}
	// A never-published draft with no writing in it may be deleted by any
	// writer: the panel does so when an author leaves a new post empty.
	// Everything else stays admin-only and archived-only.
	empty := store.IsEmptyDraft(p)
	if !empty && !isAdmin(r) {
		forbidRole(w)
		return
	}
	version, err := strconv.ParseInt(r.URL.Query().Get("version"), 10, 64)
	if err != nil {
		fail(w, http.StatusBadRequest, "bad_request", "Pass the post version you are deleting as ?version=N.", "")
		return
	}
	if empty {
		err = s.store.DeleteEmptyDraft(r.Context(), slug, version)
	} else {
		err = s.store.DeletePost(r.Context(), slug, version)
	}
	// A draft that looks empty but once held writing is not the writer's to
	// delete, and a writer can never delete it after archiving it either.
	if empty && !isAdmin(r) && errors.Is(err, store.ErrState) {
		forbidRole(w)
		return
	}
	if err != nil {
		s.postError(w, r, err, nil)
		return
	}
	s.record(r, "post.delete", slug)
	reply(w, http.StatusOK, map[string]bool{"deleted": true})
}

func etag(version int64) string {
	return `"` + strconv.FormatInt(version, 10) + `"`
}

func (s *Server) getMarkdown(w http.ResponseWriter, r *http.Request) {
	p, err := s.store.GetPost(r.Context(), r.PathValue("slug"))
	if err != nil {
		s.postError(w, r, err, nil)
		return
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("ETag", etag(p.Version))
	w.Header().Set("X-BurzBlog-Status", string(p.Status))
	_, _ = io.WriteString(w, post.Encode(p))
}

// putMarkdown saves a whole frontmatter document, as the CLI edits it.
// If-Match carries the version the edit started from; If-None-Match: *
// creates a new post instead.
func (s *Server) putMarkdown(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		fail(w, http.StatusRequestEntityTooLarge, "too_large", "That post is more than BurzBlog accepts.", "")
		return
	}
	doc, err := post.Decode(string(raw))
	if err != nil {
		s.postError(w, r, err, nil)
		return
	}
	slug := r.PathValue("slug")
	if doc.Slug != "" && doc.Slug != slug {
		s.postError(w, r, &post.FieldError{Field: "slug", Message: fmt.Sprintf(
			"in the frontmatter is %q but the post is %q; remove the slug line or make them match.", doc.Slug, slug)}, nil)
		return
	}
	if r.Header.Get("If-None-Match") == "*" {
		p := &post.Post{Slug: slug}
		doc.Apply(p)
		if err := post.RequireTitle(p); err != nil {
			s.postError(w, r, err, nil)
			return
		}
		created, err := s.store.CreatePost(r.Context(), p, who(r).user.Username)
		if err != nil {
			s.postError(w, r, err, nil)
			return
		}
		if created.Status == post.Published {
			s.record(r, "post.publish", created.Slug)
			s.deploy.schedule()
		}
		w.Header().Set("ETag", etag(created.Version))
		reply(w, http.StatusCreated, postJSON(created))
		return
	}
	version, err := strconv.ParseInt(strings.Trim(r.Header.Get("If-Match"), `"`), 10, 64)
	if err != nil {
		fail(w, http.StatusPreconditionRequired, "version_required", "Send the version you edited in an If-Match header.", "")
		return
	}
	s.update(w, r, slug, version, func(p *post.Post) error {
		switch {
		case !doc.HasStatus:
			// A file without a status line keeps the post's status; it must
			// not quietly unpublish anything.
			doc.Status = p.Status
		case p.Status == post.Archived && doc.Status == post.Published:
			return &post.FieldError{Field: "status", Message: "cannot go from archived to published in one step; restore the post first."}
		case p.Status == post.Archived:
			// Saving an archived post from a file keeps it archived.
			doc.Status = post.Archived
		}
		doc.Apply(p)
		return post.RequireTitle(p)
	})
}

type revisionReply struct {
	Version int64       `json:"version"`
	Title   string      `json:"title"`
	Status  post.Status `json:"status"`
	SavedAt time.Time   `json:"savedAt"`
	SavedBy string      `json:"savedBy"`
	Post    *postReply  `json:"post,omitempty"`
}

// revisionState is what the panel needs to say what a save changed: the
// fields it shows, a word count and short digests of the rest.
type revisionState struct {
	Slug              string      `json:"slug"`
	Title             string      `json:"title"`
	Status            post.Status `json:"status"`
	Words             int         `json:"words"`
	DescriptionDigest string      `json:"descriptionDigest"`
	CoverDigest       string      `json:"coverDigest"`
	SettingsDigest    string      `json:"settingsDigest"`
}

type revisionSummary struct {
	Version int64     `json:"version"`
	SavedAt time.Time `json:"savedAt"`
	SavedBy string    `json:"savedBy"`
	revisionState
}

// digest is a short fingerprint of parts: equal inputs give equal digests.
func digest(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:6])
}

func stamp(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func stateOf(p *post.Post, words int) revisionState {
	return revisionState{
		Slug: p.Slug, Title: p.Title, Status: p.Status, Words: words,
		DescriptionDigest: digest(p.Description),
		CoverDigest:       digest(p.CoverURL, p.CoverAlt),
		SettingsDigest: digest(p.Extra, stamp(p.PublishedOn), stamp(p.UpdatedOn), strings.Join(p.Tags, ","),
			p.Author, p.SEOTitle, p.SEODescription, p.CanonicalURL, strconv.FormatBool(p.Featured)),
	}
}

func (s *Server) listRevisions(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	list, err := s.store.Revisions(r.Context(), slug)
	if err != nil {
		s.postError(w, r, err, nil)
		return
	}
	current, err := s.store.GetPost(r.Context(), slug)
	if err != nil {
		s.postError(w, r, err, nil)
		return
	}
	items := make([]revisionSummary, 0, len(list))
	for _, rev := range list {
		items = append(items, revisionSummary{Version: rev.Version, SavedAt: rev.SavedAt, SavedBy: rev.SavedBy,
			revisionState: stateOf(&rev.Post, rev.Words)})
	}
	reply(w, http.StatusOK, map[string]any{"items": items, "current": stateOf(current, post.CountWords(current.Body))})
}

func (s *Server) revision(w http.ResponseWriter, r *http.Request) *store.Revision {
	version, err := strconv.ParseInt(r.PathValue("version"), 10, 64)
	if err != nil {
		fail(w, http.StatusNotFound, "not_found", "That version does not exist.", "")
		return nil
	}
	rev, err := s.store.Revision(r.Context(), r.PathValue("slug"), version)
	if errors.Is(err, store.ErrNotFound) {
		fail(w, http.StatusNotFound, "not_found", "That version does not exist.", "")
		return nil
	}
	if err != nil {
		s.internal(w, r, err)
		return nil
	}
	return rev
}

func (s *Server) getRevision(w http.ResponseWriter, r *http.Request) {
	rev := s.revision(w, r)
	if rev == nil {
		return
	}
	p := postJSON(&rev.Post)
	reply(w, http.StatusOK, revisionReply{Version: rev.Version, Title: rev.Post.Title, Status: rev.Post.Status, SavedAt: rev.SavedAt, SavedBy: rev.SavedBy, Post: &p})
}

// restoreRevision brings back an earlier version's content as a new
// version. The slug and status stay as they are now.
func (s *Server) restoreRevision(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Version *int64 `json:"version"`
	}
	if !decode(w, r, &body) {
		return
	}
	version, ok := requireVersion(w, body.Version)
	if !ok {
		return
	}
	rev := s.revision(w, r)
	if rev == nil {
		return
	}
	s.update(w, r, r.PathValue("slug"), version, func(p *post.Post) error {
		old := rev.Post
		p.Title, p.Description, p.Body = old.Title, old.Description, old.Body
		p.CoverURL, p.CoverAlt, p.Extra = old.CoverURL, old.CoverAlt, old.Extra
		p.Tags, p.Author = old.Tags, old.Author
		p.SEOTitle, p.SEODescription, p.CanonicalURL = old.SEOTitle, old.SEODescription, old.CanonicalURL
		p.Featured = old.Featured
		p.PublishedOn, p.UpdatedOn = old.PublishedOn, old.UpdatedOn
		return nil
	})
}

// renderError answers a failed render and reports whether there was none.
func (s *Server) renderError(w http.ResponseWriter, r *http.Request, err error) bool {
	var limit *render.LimitError
	switch {
	case err == nil:
		return true
	case errors.As(err, &limit):
		fail(w, http.StatusUnprocessableEntity, "preview_limit", "This post cannot be previewed as written. Saving still works.", limit.Message)
	case errors.Is(err, render.ErrBusy):
		w.Header().Set("Retry-After", "5")
		fail(w, http.StatusServiceUnavailable, "busy", "The server is busy rendering other previews. The preview will refresh on your next edit.", "")
	default:
		s.internal(w, r, err)
	}
	return false
}

func (s *Server) preview(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Markdown string `json:"markdown"`
	}
	if !decode(w, r, &body) {
		return
	}
	html, err := render.Preview(r.Context(), body.Markdown)
	if !s.renderError(w, r, err) {
		return
	}
	reply(w, http.StatusOK, map[string]string{"html": html})
}

// export streams every published post as <slug>.md in a gzipped tar, for
// reader builds, followed by feed.xml, feed.atom, feed.json and sitemap.xml
// when a site URL is set. Posts are read and written one at a time, so memory use does
// not grow with the blog.
func (s *Server) export(w http.ResponseWriter, r *http.Request) {
	counts, err := s.store.StatusCounts(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", `attachment; filename="burzblog-export.tar.gz"`)
	w.Header().Set("X-BurzBlog-Posts", strconv.Itoa(counts.Published))
	gz := gzip.NewWriter(streaming(w, streamWindow))
	tw := tar.NewWriter(gz)
	err = s.store.ForEachPublished(r.Context(), func(p *post.Post) error {
		return addToTar(tw, p.Slug+".md", post.Encode(p), p.UpdatedAt)
	})
	if err == nil {
		err = s.addSiteFiles(r.Context(), tw)
	}
	if err == nil {
		err = s.addRedirects(r.Context(), tw)
	}
	if err == nil {
		err = tw.Close()
	}
	if err == nil {
		err = gz.Close()
	}
	if err != nil {
		s.log.Error("export failed", "err", err)
	}
}

// addSiteFiles adds the feeds and the sitemap to an export archive when a site
// URL is set.
func (s *Server) addSiteFiles(ctx context.Context, tw *tar.Writer) error {
	files, err := s.siteFiles(ctx)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if err := addToTar(tw, name, string(files[name]), now); err != nil {
			return err
		}
	}
	return nil
}

func addToTar(tw *tar.Writer, name, doc string, modTime time.Time) error {
	hdr := &tar.Header{
		Name: name, Mode: 0o644, Size: int64(len(doc)), ModTime: modTime,
		Typeflag: tar.TypeReg, Format: tar.FormatPAX,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err := io.WriteString(tw, doc)
	return err
}

// backup streams every post, drafts and archived ones included, as
// <status>/<slug>.md in a gzipped tar with a README.txt, for a full copy of
// the writing, followed by the uploaded files as media/<name>. Revisions are
// not included.
func (s *Server) backup(w http.ResponseWriter, r *http.Request) {
	counts, err := s.store.StatusCounts(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	posts := counts.Draft + counts.Published + counts.Archived
	s.record(r, "backup.download", "")
	now := time.Now().UTC()
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", `attachment; filename="burzblog-backup-`+now.Format("2006-01-02")+`.tar.gz"`)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-BurzBlog-Posts", strconv.Itoa(posts))
	gz := gzip.NewWriter(streaming(w, streamWindow))
	tw := tar.NewWriter(gz)
	err = addToTar(tw, "README.txt", backupReadme(now, s.cfg.Version, posts), now)
	if err == nil {
		err = s.store.ForEachPost(r.Context(), func(p *post.Post) error {
			return addToTar(tw, string(p.Status)+"/"+p.Slug+".md", post.Encode(p), p.UpdatedAt)
		})
	}
	if err == nil {
		err = s.addMediaToTar(r, tw)
	}
	if err == nil {
		err = tw.Close()
	}
	if err == nil {
		err = gz.Close()
	}
	if err != nil {
		s.log.Error("backup failed", "err", err)
	}
}

func backupReadme(at time.Time, version string, posts int) string {
	return fmt.Sprintf(`BurzBlog backup

Made:    %s
Version: BurzBlog %s
Posts:   %d

This archive holds every post as it is now, as Markdown with frontmatter, in
one folder per status: draft/, published/ and archived/. Uploaded images and
PDFs are in media/. Earlier versions (history), accounts and tokens are not
included; the database file with the media folder next to it is the complete
backup (see docs/self-hosting.md).

To restore, push each file to a running BurzBlog:

  burzblog push <folder>/<slug>.md

Uploaded files keep their address when uploaded again, because their names
come from their content.

The file name is the post's slug. Archived posts are stored with status: draft
in their frontmatter; run "burzblog archive <slug>" after pushing to archive
them again.
`, at.Format(time.RFC3339), version, posts)
}
