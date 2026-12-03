import type { Post, PostDraft } from "../types";

export interface FieldChange {
  field: string;
  label: string;
  mine: string;
  theirs: string;
}

// The settings the Compare view lists besides the body, which it diffs line by line.
const fields: { key: keyof PostDraft & keyof Post; label: string }[] = [
  { key: "slug", label: "Address" },
  { key: "title", label: "Title" },
  { key: "description", label: "Description" },
  { key: "tags", label: "Tags" },
  { key: "author", label: "Author" },
  { key: "coverUrl", label: "Cover image" },
  { key: "coverAlt", label: "Cover alt text" },
  { key: "seoTitle", label: "SEO title" },
  { key: "seoDescription", label: "SEO description" },
  { key: "canonicalUrl", label: "Canonical address" },
  { key: "featured", label: "Featured" },
  { key: "publishedOn", label: "Published date" },
  { key: "updatedOn", label: "Updated date" },
  { key: "extra", label: "Other frontmatter" },
];

const show = (value: unknown): string => {
  if (Array.isArray(value)) return value.join(", ");
  if (typeof value === "boolean") return value ? "Yes" : "No";
  return typeof value === "string" ? value.trim() : "";
};

// The non-body fields where the writer's draft differs from the saved post.
// Missing values count as empty, and edge whitespace is not a difference.
export const fieldChanges = (mine: PostDraft, theirs: Post): FieldChange[] =>
  fields
    .map(({ key, label }) => ({
      field: key,
      label,
      mine: show(key === "featured" ? Boolean(mine[key]) : mine[key]),
      theirs: show(key === "featured" ? Boolean(theirs[key]) : theirs[key]),
    }))
    .filter((change) => change.mine !== change.theirs);
