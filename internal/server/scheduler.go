package server

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/weburz/burzblog/internal/post"
	"github.com/weburz/burzblog/internal/store"
)

// schedulerTick is the longest the scheduler sleeps, so a missed wake-up or a
// failed attempt is retried within a minute.
var schedulerTick = time.Minute

// schedulerUser stands in for the account when a schedule has none recorded.
const schedulerUser = "scheduler"

// maxPublishAttempts bounds retries when a post keeps changing underneath us.
const maxPublishAttempts = 3

// errNotDue means the post is no longer a draft waiting for its time.
var errNotDue = errors.New("not due")

// scheduler publishes drafts whose publish time has come.
type scheduler struct {
	poke chan struct{}
	wg   sync.WaitGroup
}

func newScheduler() *scheduler {
	return &scheduler{poke: make(chan struct{}, 1)}
}

// wake asks the loop to look at the schedule again now.
func (sc *scheduler) wake() {
	select {
	case sc.poke <- struct{}{}:
	default:
	}
}

// StartScheduler runs the scheduler in the background until ctx ends. Close
// waits for it, so cancel ctx before calling Close.
func (s *Server) StartScheduler(ctx context.Context) {
	s.scheduler.wg.Add(1)
	go func() {
		defer s.scheduler.wg.Done()
		s.runScheduler(ctx)
	}()
}

// runScheduler publishes whatever is due, including posts that came due while
// the server was down, then sleeps until the next one.
func (s *Server) runScheduler(ctx context.Context) {
	for {
		published, next, err := s.publishDue(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			s.log.Error("scheduled publishing failed", "err", err)
		}
		wait := schedulerWait(s.store.Now(), next)
		if published > 0 {
			s.log.Info("published scheduled posts", "count", published)
		}
		s.sweepEmptyDrafts(ctx)
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		case <-s.scheduler.poke:
			t.Stop()
		}
	}
}

// schedulerWait is how long to sleep before looking at the schedule again: until
// the next post is due, but never less than a second, so a post that keeps
// failing cannot make the loop spin, and never more than schedulerTick. A failed
// attempt does not change it: the other posts keep their times.
func schedulerWait(now time.Time, next *time.Time) time.Duration {
	wait := schedulerTick
	if next != nil {
		if d := next.Sub(now); d < wait {
			wait = max(d, time.Second)
		}
	}
	return wait
}

// emptyDraftAge is how long an untitled draft may sit untouched and empty
// before the sweep removes it.
const emptyDraftAge = 24 * time.Hour

// sweepEmptyDrafts deletes untitled drafts that nobody wrote in, which closed
// tabs and reloads leave behind, and audits each like any other delete.
func (s *Server) sweepEmptyDrafts(ctx context.Context) {
	removed, err := s.store.SweepEmptyDrafts(ctx, s.store.Now().Add(-emptyDraftAge))
	if err != nil && ctx.Err() == nil {
		s.log.Error("sweeping empty drafts failed", "err", err)
	}
	for _, slug := range removed {
		s.addAudit(ctx, store.Audit{ActorName: "scheduler", Action: "post.delete", Target: slug, Remote: "local"})
	}
	if len(removed) > 0 {
		s.log.Info("removed empty untitled drafts", "count", len(removed))
	}
}

// publishDue publishes every due post and returns how many it published and
// when the next scheduled post is due, if any. It publishes the rest even
// when one fails, and returns the first error.
func (s *Server) publishDue(ctx context.Context) (int, *time.Time, error) {
	list, err := s.store.ScheduledPosts(ctx)
	if err != nil {
		return 0, nil, err
	}
	now := s.store.Now()
	published := 0
	var first error
	for _, sc := range list {
		if sc.At.After(now) {
			return published, &sc.At, first
		}
		ok, err := s.publishScheduled(ctx, sc.Slug, sc.Version, sc.By)
		if err != nil && first == nil {
			first = fmt.Errorf("publish %s: %w", sc.Slug, err)
		}
		if ok {
			published++
		}
	}
	return published, nil, first
}

// publishScheduled publishes the post as it is now through the versioned
// update path, whatever was edited since it was scheduled. On a version
// conflict it re-reads and tries again; it never overwrites newer content.
// It reports whether this call published the post.
func (s *Server) publishScheduled(ctx context.Context, slug string, version int64, by string) (bool, error) {
	if by == "" {
		by = schedulerUser
	}
	for range maxPublishAttempts {
		updated, err := s.store.UpdatePost(ctx, slug, version, by, func(p *post.Post) error {
			if p.Status != post.Draft || p.PublishAt == nil || p.PublishAt.After(s.store.Now()) {
				return errNotDue
			}
			if p.PublishedOn == nil {
				at := *p.PublishAt
				p.PublishedOn = &at
				if p.UpdatedOn != nil && p.UpdatedOn.Before(at) {
					p.UpdatedOn = &at
				}
			}
			p.Status = post.Published
			return nil
		})
		switch {
		case errors.Is(err, errNotDue), errors.Is(err, store.ErrNotFound):
			return false, nil
		case errors.Is(err, store.ErrConflict):
			version = updated.Version
			continue
		case err != nil:
			return false, err
		}
		s.addAudit(ctx, store.Audit{ActorName: "scheduler", Action: "post.publish", Target: slug, Remote: "local"})
		s.deploy.schedule()
		return true, nil
	}
	return false, errors.New("the post kept changing; will retry")
}
