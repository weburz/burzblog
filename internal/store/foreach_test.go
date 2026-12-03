package store

import (
	"context"
	"fmt"
	"testing"

	"github.com/weburz/burzblog/internal/post"
)

func TestForEachPostSurvivesRenamesMidStream(t *testing.T) {
	ctx := context.Background()
	n := 3*forEachBatch + 2
	streams := map[string]func(*Store) func(context.Context, func(*post.Post) error) error{
		"published": func(s *Store) func(context.Context, func(*post.Post) error) error { return s.ForEachPublished },
		"all":       func(s *Store) func(context.Context, func(*post.Post) error) error { return s.ForEachPost },
	}
	for name, stream := range streams {
		t.Run(name, func(t *testing.T) {
			s := open(t)
			for i := range n {
				if _, err := s.CreatePost(ctx, &post.Post{Slug: fmt.Sprintf("p-%03d", i), Title: "T", Status: post.Published}, "u"); err != nil {
					t.Fatal(err)
				}
			}
			rename := func(from, to string) {
				t.Helper()
				p, err := s.GetPost(ctx, from)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := s.UpdatePost(ctx, from, p.Version, "u", func(p *post.Post) error { p.Slug = to; return nil }); err != nil {
					t.Fatal(err)
				}
			}
			// Paging by slug would write the first post twice (renamed to
			// sort later) and skip the last (renamed to sort earlier).
			seen := map[int64]int{}
			renamed := false
			err := stream(s)(ctx, func(p *post.Post) error {
				seen[p.ID]++
				if !renamed {
					renamed = true
					rename(p.Slug, "zz-moved")
					rename(fmt.Sprintf("p-%03d", n-1), "aa-moved")
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(seen) != n {
				t.Errorf("wrote %d distinct posts, want %d", len(seen), n)
			}
			for id, c := range seen {
				if c != 1 {
					t.Errorf("post %d written %d times, want once", id, c)
				}
			}
		})
	}
}

func TestForEachPublishedSkipsPostUnpublishedMidStream(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	n := 2*forEachBatch + 1
	for i := range n {
		if _, err := s.CreatePost(ctx, &post.Post{Slug: fmt.Sprintf("p-%03d", i), Title: "T", Status: post.Published}, "u"); err != nil {
			t.Fatal(err)
		}
	}
	last := fmt.Sprintf("p-%03d", n-1)
	seen, hidden := 0, false
	err := s.ForEachPublished(ctx, func(p *post.Post) error {
		seen++
		if p.Slug == last {
			t.Errorf("%s was exported after it was unpublished", last)
		}
		if hidden {
			return nil
		}
		hidden = true
		cur, err := s.GetPost(ctx, last)
		if err != nil {
			return err
		}
		_, err = s.UpdatePost(ctx, last, cur.Version, "u", func(p *post.Post) error { p.Status = post.Draft; return nil })
		return err
	})
	if err != nil || seen != n-1 {
		t.Errorf("saw %d posts, err %v; want %d", seen, err, n-1)
	}
}
