# PageZero — Domain Model

This document defines the core entities and invariants for PageZero. Separating **Work**, **Edition**, **UserBook**, and **ReadThrough** avoids the classic data-modeling pitfalls (broken re-reads, mixed audiobook/print progress, clobbered yearly stats).

---

## 1. Shared Global Catalog Entities

> **Later update · 1** — [Compare with the original](planning-update-1.md#shared-global-catalog-entities)

### `Work`
The canonical creative work (shared across users, materialized on demand from Open Library or manual entry).
* `id` (`uint32` internal dense ID + stable external slug/key)
* `open_library_key` (optional, e.g., `/works/OL123W`)
* `title`, `subtitle`
* `authors` (interned author IDs / names)
* `series_name`, `series_position` (optional, e.g., `1`, `2.5`)
* `first_publish_year`
* `subjects` (normalized genres/topics)
* `description` (optional; candidate for cold/disk storage if heap grows)
* `classification` (optional global StoryGraph-style metadata, cached once per Work):
  * `moods` (`uint64` bitmask — e.g., dark, funny, atmospheric, tense, hopeful, emotional, adventurous, reflective, etc.)
  * `pace` (`enum`: unknown / slow / medium / fast)
  * `focus` (`enum`: unknown / character / plot / balanced)
  * `themes` (interned tag IDs)
  * `content_warnings` (interned tag IDs)
  * `source` (`none` / `ai_inferred` / `curated`)
  * `taxonomy_version`, `classified_at`, and for inferred results `model` and `prompt_version`

### `Edition`
A specific publication/format of a `Work`.
* `id` (`uint32`)
* `work_id` (`uint32`)
* `format` (`enum`: `print` / `ebook` / `audiobook`)
* `isbn10`, `isbn13`, `asin`, `open_library_edition_key`
* `page_count` (for `print` / `ebook`)
* `audio_seconds` (for `audiobook`)
* `publisher`, `publish_year`, `language`
* `cover_sha256` (content-addressed file on disk; empty if no cover)

---

## 2. Identity, Auth & Tenancy Entities

> **Later update · 1** — [Compare with the original](planning-update-1.md#identity-auth-tenancy-entities)

### `User`
* `id` (`uint32`)
* `user_key` (stable across nodes and independent of storage location)
* `handle` (unique URL-safe username, e.g., for optional future public shelf links)
* `display_name`
* `email`, `email_verified`
* `password_hash` (optional PBKDF2-SHA256 if local login enabled)
* `totp_secret_enc` (optional 2FA)
* `yearly_goals` (`map[int]int`, e.g., `2026 -> 30` books)
* `created_at`

### `AuthIdentity`
Links external OAuth/OIDC providers to a `User`.
* `(provider, subject_id)` — **unique immutable primary key** (never rely solely on mutable email)
* `user_id` (`uint32`)
* `provider_email`
* `created_at`, `last_login_at`

### `Session`
* `token_hash` (`[32]byte` SHA-256 of opaque cookie token)
* `user_id` (`uint32`)
* `tenant_id` (`uint32`, equals `user_id` in consumer multi-user mode)
* `csrf_secret` (bound to session for HMAC form tokens)
* `created_at`, `expires_at`, `last_seen_at`

### `AccessToken` (MCP / API)
* `id` (`uint32`)
* `token_hash` (`[32]byte` SHA-256 of `pz_...` Bearer token)
* `user_id` (`uint32`)
* `label` (e.g., `"Claude Code MacBook"`)
* `scopes` (`read`, `write`)
* `created_at`, `last_used_at`, `revoked_at`

---

## 3. Per-User Reading Entities

> **Later update · 1** — [Compare with the original](planning-update-1.md#per-user-reading-entities)

### `UserBook`
A user's overall relationship to a `Work` (unique on `(user_id, work_id)`).
* `id` (`uint32`)
* `user_id`, `work_id`
* `preferred_edition_id` (`uint32`, optional)
* `status` (`enum`: `tbr` / `reading` / `finished` / `dnf`)
* `owned` (`bool`, optional format ownership flags)
* `rating` (`uint8`: `0` = unrated, `1..=10` representing `0.5` to `5.0` stars)
* `shelves` (`uint64` bitmask or `[]uint16` interned user-defined shelf IDs)
* `mood_overrides` (`uint64` bitmask, optional per-user override of Work's global moods)
* `pace_override` (`enum`, optional per-user override)
* `review_text` (plain text with template-rendered spoiler blocks)
* `private_notes`
* `added_at`, `updated_at`

### `ReadThrough`
Represents one distinct reading attempt of a `Work` — enabling first-class **re-reads** and **DNFs** without overwriting past years' stats.
* `id` (`uint32`)
* `user_book_id` (`uint32`), `user_id` (`uint32`), `work_id` (`uint32`)
* `edition_id` (`uint32`, optional — e.g., read in Print in 2021, re-read as Audiobook in 2026)
* `outcome` (`enum`: `in_progress` / `finished` / `dnf`)
* `started_at` (optional date)
* `ended_at` (optional date — finish date or DNF date)
* `dnf_reason` (optional short text)
* `dnf_percent` / `dnf_pages` (captures credit for pages/hours read before stopping)

### `ProgressLog`
Timestamped reading checkpoints attached to a `ReadThrough`. Powers accurate daily/monthly pages-read charts and activity-calendar heatmaps instead of only spiking on book finish dates.
* `id` (`uint32`)
* `read_through_id` (`uint32`)
* `logged_at` (UTC timestamp)
* `unit` (`enum`: `pages` / `percent` / `audio_seconds`)
* `value` (`uint32` — e.g., page `185`, `42%`, or `14400` seconds)
* `note` (optional short thought/quote at that checkpoint)

---

## 4. Ingestion & Background Job Entities

### `ImportJob` & `ImportRow`
Tracks Goodreads / StoryGraph CSV imports durably and idempotently.
* `ImportJob`: `id`, `user_id`, `source` (`goodreads_csv` / `storygraph_csv`), `status` (`pending` / `running` / `needs_review` / `completed` / `failed`), counts (`total`, `matched`, `needs_review`, `skipped`), `created_at`, `completed_at`.
* `ImportRow`: `job_id`, `row_index`, `raw_fields` (preserved for audit/retry), `match_status` (`pending` / `matched` / `ambiguous` / `unmatched` / `skipped`), `resolved_work_id`, `resolved_edition_id`, `candidates` (for user resolution in the Zero-JS review queue).

---

## 5. Key Invariants

> **Later update · 1** — [Compare with the original](planning-update-1.md#key-invariants)

1. **Tenant Isolation:** Resolve the library from the authenticated session or token. Restrict lookups to that library, including child records such as progress logs and import rows through their owning parents. Bind background jobs to the same owner.
2. **Half-Star Ratings:** Stored strictly as `uint8` in `0..=10` (never floats).
3. **Re-Read Integrity:** Starting a re-read creates a new `ReadThrough` (`in_progress`) and sets `UserBook.status = reading` without modifying prior `finished` or `dnf` `ReadThrough` records.
4. **Progress Monotonicity (Soft):** `ProgressLog` entries normalize to both raw unit and estimated percentage/pages against the `ReadThrough`'s `Edition` so monthly totals aggregate cleanly across print, ebook, and audiobook formats.
5. **WAL Idempotency:** Record the last included sequence number in each snapshot. Replay only later committed events in order to recover the same logical records.
6. **Classification ownership:** Only the designated classifier or curator writes shared classifications. Personal overrides apply per facet through HTML or MCP. An absent override inherits the shared value. An explicit empty mood set clears inherited moods for that reader.
