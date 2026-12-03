export type PostStatus = "draft" | "published" | "archived";

export interface Post {
  slug: string;
  title: string;
  description: string;
  status: PostStatus;
  body: string;
  coverUrl: string;
  coverAlt: string;
  // Frontmatter keys BurzBlog does not model, as YAML, kept on every round trip.
  extra: string;
  // Topics and categories in one list: lowercase words with hyphens.
  tags: string[];
  author: string;
  seoTitle: string;
  seoDescription: string;
  // An absolute https address, or empty.
  canonicalUrl: string;
  // A post the website should lead with.
  featured: boolean;
  publishedOn: string | null;
  updatedOn: string | null;
  // When a draft publishes itself; null unless it is scheduled.
  publishAt: string | null;
  createdAt: string;
  updatedAt: string;
  updatedBy: string;
  version: number;
}

// The fields the editor can change; status changes go through post actions.
export type PostDraft = Pick<
  Post,
  | "slug"
  | "title"
  | "description"
  | "body"
  | "coverUrl"
  | "coverAlt"
  | "extra"
  | "tags"
  | "author"
  | "seoTitle"
  | "seoDescription"
  | "canonicalUrl"
  | "featured"
  | "publishedOn"
  | "updatedOn"
>;

export interface PostSummary {
  slug: string;
  title: string;
  description: string;
  status: PostStatus;
  words: number;
  tags: string[];
  author: string;
  featured: boolean;
  publishedOn: string | null;
  publishAt: string | null;
  updatedAt: string;
  updatedBy: string;
  version: number;
}

export interface TagCount {
  tag: string;
  count: number;
  // What readers see for the tag: the admin's label, or one derived from the slug.
  label: string;
  // False while the label is the derived one.
  custom: boolean;
}

// The answer to setting or clearing a tag's label.
export interface TagLabel {
  tag: string;
  label: string;
  custom: boolean;
}

// Scheduled drafts are counted in draft as well.
export interface PostList {
  items: PostSummary[];
  // Posts matching the filter, of which items holds the first page(s).
  total: number;
  counts: Record<PostStatus | "scheduled", number>;
}

// What an account may do: admins manage the instance, authors write.
export type Role = "admin" | "author";

export interface Session {
  authenticated: boolean;
  username?: string;
  role?: Role;
  csrf?: string;
  // Public address of a post with {slug} in it; absent without a site URL.
  postUrl?: string;
}

// The answer to a correct password when the account also needs a code.
export interface SecondFactorReply {
  second_factor: true;
  challenge: string;
}

export interface TwoFactorStatus {
  enabled: boolean;
  pending: boolean;
  recoveryCodes: number;
}

export interface Revision {
  version: number;
  title: string;
  status: PostStatus;
  savedAt: string;
  savedBy: string;
  post?: Post;
}

// What the revision list reports per version, enough to say what a save changed.
export interface RevisionState {
  slug: string;
  title: string;
  status: PostStatus;
  words: number;
  descriptionDigest: string;
  coverDigest: string;
  settingsDigest: string;
}

export interface RevisionSummary extends RevisionState {
  version: number;
  savedAt: string;
  savedBy: string;
}

export interface RevisionList {
  items: RevisionSummary[];
  current: RevisionState;
}

export interface Token {
  id: number;
  name: string;
  scope: "write" | "export";
  username: string;
  createdAt: string;
  lastUsedAt: string | null;
  // Only present in the response that creates the token.
  secret?: string;
}

export interface AuditEntry {
  id: number;
  at: string;
  // The account's id, absent for the host's command line and the scheduler.
  actorId?: number;
  actor: string;
  // The API token the request came with, absent for a browser.
  tokenId?: number;
  action: string;
  target: string;
  remote: string;
}

export interface AuditList {
  items: AuditEntry[];
  total: number;
}

export interface DeployStatus {
  configured: boolean;
  pending: boolean;
  running: boolean;
  retrying: boolean;
  lastAt: string | null;
  lastStatus: "" | "ok" | "failed";
  lastError: string;
}

export interface SiteSettings {
  configured: boolean;
  feeds: string[];
  url?: string;
  title?: string;
  description?: string;
  language?: string;
  postPath?: string;
  tagPath?: string;
}

export interface Settings {
  username: string;
  origin: string;
  version: string;
  deploy: DeployStatus;
  site: SiteSettings;
  // The newest `burzblog snapshot create`, or null before the first.
  snapshot: SnapshotInfo | null;
  // Automatic snapshots, or null when they are off.
  schedule: SnapshotSchedule | null;
}

export interface SnapshotSchedule {
  everySeconds: number;
  // A folder or s3://bucket/prefix/, never with credentials.
  to: string;
  keep: number;
  encrypted: boolean;
  heartbeat: boolean;
  nextAt: string | null;
  running: boolean;
  lastError?: string;
  lastErrorAt?: string;
  // A problem of a snapshot that still worked, such as old ones not deleted.
  warning?: string;
}

export interface SnapshotInfo {
  at: string;
  // The file name, or "to standard output", and ", encrypted" when it was.
  file: string;
}

export interface UpdateInfo {
  current: string;
  latest: string;
  available: boolean;
  url: string;
  checkedAt: string;
}

// GET /api/updates: update is null when checks are off or none has worked yet.
export interface Updates {
  enabled: boolean;
  update: UpdateInfo | null;
}

// An uploaded image or PDF, served publicly at url.
export interface MediaItem {
  id: number;
  name: string;
  url: string;
  originalName: string;
  mime: string;
  size: number;
  // Absent when the format is not decoded (WebP, AVIF, PDF).
  width?: number;
  height?: number;
  alt: string;
  // How many posts mention the file.
  usedIn: number;
  uploadedBy: string;
  createdAt: string;
}

// The Media page's type filter: empty means every kind.
export type MediaKind = "" | "image" | "pdf";

export interface MediaList {
  items: MediaItem[];
  total: number;
}
