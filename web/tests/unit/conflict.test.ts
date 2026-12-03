import { describe, expect, it } from "vitest";
import type { Post, PostDraft } from "../../app/types";
import { fieldChanges } from "../../app/utils/conflict";

const theirs: Post = {
  slug: "a",
  title: "Title",
  description: "",
  status: "draft",
  body: "text",
  coverUrl: "",
  coverAlt: "",
  extra: "",
  tags: ["go"],
  author: "ada",
  seoTitle: "",
  seoDescription: "",
  canonicalUrl: "",
  featured: false,
  publishedOn: null,
  updatedOn: null,
  publishAt: null,
  createdAt: "2026-01-01T00:00:00Z",
  updatedAt: "2026-01-01T00:00:00Z",
  updatedBy: "ada",
  version: 2,
};
const mine = (change: Partial<PostDraft> = {}): PostDraft => ({
  slug: theirs.slug,
  title: theirs.title,
  description: theirs.description,
  body: "my text",
  coverUrl: "",
  coverAlt: "",
  extra: "",
  tags: [...theirs.tags],
  author: theirs.author,
  seoTitle: "",
  seoDescription: "",
  canonicalUrl: "",
  featured: false,
  publishedOn: null,
  updatedOn: null,
  ...change,
});

describe("field changes", () => {
  it("ignores the body and equal settings", () => {
    expect(fieldChanges(mine(), theirs)).toEqual([]);
  });
  it("lists title, tags and flags that differ", () => {
    const changes = fieldChanges(
      mine({ title: "My title", tags: ["go", "web"], featured: true }),
      theirs,
    );
    expect(changes.map((c) => [c.label, c.mine, c.theirs])).toEqual([
      ["Title", "My title", "Title"],
      ["Tags", "go, web", "go"],
      ["Featured", "Yes", "No"],
    ]);
  });
  it("does not count edge whitespace or missing values", () => {
    expect(
      fieldChanges(
        mine({ title: " Title ", featured: undefined as unknown as boolean }),
        theirs,
      ),
    ).toEqual([]);
  });
});
