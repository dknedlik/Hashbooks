# HashBooks Discovery Taxonomy & Ratings Bootstrap

> **Status:** Converged design brainstorm (synthesizing the first-principles Astra review, reader-UX Neon critique, and follow-up decisions). **Not yet implemented in code.**  
> **Ethos:** Pure Go stdlib backend · Zero-JS functional filters · Zero live LLM calls on user requests · Zero opaque "match %" · No social-feed clutter · Explicit provenance on every label and aggregate score.

---

## 1. Core Design Principle

**Greenfield, zero legacy UI/filter compatibility.**

Do not keep dead StoryGraph survey fields (`MoodMask`, `Pace`, `Focus`, `CharTraits`) in the product model or storage engine solely to round-trip another app's questionnaire.

- **StoryGraph CSV import** preserves real reading data — status, dates, ratings, format, owned flags, shelves, reviews, and content warnings — and **explicitly reports** skipped mood, pace, focus, and character columns.
- **Wire-fixture policy (separate concern):** Per `AGENTS.md`, frozen golden fixtures (`internal/store/testdata/v1_golden/`, `v2_golden/`, `internal/olarchive/testdata/v1_golden/`) remain untouched unless storage formats are intentionally versioned.

---

## 2. Experience Layer — 4 Extremes-Only Axes (`ReadingProfile`, 1 byte)

Pack four orthogonal axes into a single `uint8` (2 bits per axis):

| Bits | Meaning | UI rule |
|---|---|---|
| `00` | Unknown / insufficient evidence | Eligible for `Unknown` filter & retained by `Exclude` |
| `01` | Extreme A | Filterable chip & badge |
| `10` | Extreme B | Filterable chip & badge |
| `11` | Assessed; neither extreme applies | **Internal only — never display "Medium", "Balanced", or "Normal" as filter choices** |

| Axis | `01` (Extreme A) | `10` (Extreme B) | Scope | Anchors |
|---|---|---|---|---|
| **Demand** | **Accessible** | **Demanding** | Sentence-level & conceptual effort only | *The Martian*, *The Count of Monte Cristo* (Robin Buss) vs. *Ulysses*, *The Brothers Karamazov*, *Critique of Pure Reason* |
| **Pace** | **Unhurried** | **Propulsive** | Narrative momentum | *The Remains of the Day*, *Piranesi* vs. *The Martian*, *Endurance*, *The Count of Monte Cristo* |
| **Continuity** | **Dip-in** | **Cumulative** | Whether sessions depend on carrying earlier context | *Don Quixote*, *Tom Sawyer*, *Meditations*, Flannery O'Connor stories vs. *The Count of Monte Cristo*, *The Brothers Karamazov* |
| **Emotional Weight** | **Gentle** | **Heavy** | Sustained emotional safety vs. sustained grief/cruelty/distress | *The Wind in the Willows*, *A Psalm for the Wild-Built* vs. *A Little Life*, *Night*, *The Brothers Karamazov* |

**UI note:** Keep **`Dip-in`** flagship in discovery filters; treat **`Cumulative`** primarily as a card badge plus a quick **`Exclude`** chip.

---

## 3. Curated `Tone` Facet (5 optional tags, 5 bits)

Optional flavor tags, **max 1–2 per book** (stored in a `uint8` bitmask with 3 spare bits):

- **`Atmospheric`**
- **`Hopeful`**
- **`Reflective`**
- **`Tense`**
- **`Witty`**

Moves **`Humor`** out of `Genre` into **`Tone: Witty`**, so funny sci-fi, funny memoirs, and funny history classify naturally without crowding genre.

**Strict card rule:** Zero vote percentages and zero StoryGraph pie charts on book cards.

---

## 4. "NOT This" Guardrails & No Signal Borrowing

Every axis and tone measures one distinct property; classifiers, evaluators, and UI copy must not conflate them:

- **`Demand` ≠ page count or cast size** — *The Count of Monte Cristo* is `Accessible` + `~1,200p` + `Cumulative`.
- **`Pace` ≠ intellectual difficulty** — *Endurance* is `Propulsive`; *Ulysses* is `Demanding`.
- **`Tense` = plot suspense, danger, or anticipation** (*The Count of Monte Cristo*, *Gone Girl*) — **NOT** moral or psychological anguish (that is **`Heavy`**, e.g. *The Brothers Karamazov*).
- **`Heavy` ≠ "someone dies" or dramatic stakes** — reserved for sustained grief, cruelty, or distress.
- **`Gentle` ≠ guaranteed happy ending.**
- **`Dip-in` ≠ trivial or light** — *Meditations* is `Demanding` + `Dip-in`.

---

## 5. Canonical Anchor Examples

Used to align human judgment, UI copy, and the classifier's golden evaluation set:

| Work | Reading Profile | Tone | Genre / Form (notes) |
|---|---|---|---|
| *The Count of Monte Cristo* (`1844`, `~1,200p`) | `Accessible` · `Propulsive` · `Cumulative` | `Tense` · `Atmospheric` | `Adventure`, `Historical` |
| *The Brothers Karamazov* (`1880`, `~800p`) | `Demanding` · `Cumulative` · `Heavy` | `Reflective` | `Literary` |
| *The Martian* | `Accessible` · `Propulsive` | `Witty` | — |
| *The Remains of the Day* | `Unhurried` | `Reflective` | — |
| *Endurance* | `Propulsive` | `Hopeful` | — |
| *Piranesi* | `Unhurried` | `Atmospheric` | — |
| *Meditations* | `Demanding` · `Dip-in` | `Reflective` | — |
| *Don Quixote* / *Tom Sawyer* | `Dip-in` | — | Episodic anchor |
| *A Little Life* / *Night* | `Cumulative` · `Heavy` / `Heavy` | — | Sustained-distress anchors |

---

## 6. Reorganized `GenreThemeMask` (Kind / Genre / Subject / Form)

**27 active bits** (`2 + 11 + 9 + 5`), or **28 bits** if keeping a reserved/searchable `Classics` bit in the mask:

- **Kind (2):** `Fiction`, `Nonfiction`
- **Genre (11):** `Fantasy`, `Science Fiction`, `Mystery`, `Thriller`, `Horror`, `Historical`, `Romance`, `Adventure`, `Literary`, `Dystopian`, `Crime` *(moved `Humor` → `Tone: Witty`)*
- **Subject (9):** `Biography`, `History`, `Philosophy`, `Religion`, `Science`, `War`, **`Nature & Travel`**, **`Arts & Culture`**, **`Society & Politics`**
- **Form (5):** `Poetry`, `Drama`, `Essays`, **`Memoir`**, **`Short Stories`**

Other taxonomy fields:
- **`Classics`:** Demoted from top-level discovery filter to a searchable tag (replaced in discovery by **Original publication year** + 1-click era presets).
- **`ContentWarnings`:** Kept separate as an independent avoidance filter.
- **`Themes`:** Free-form text kept for detail pages and search only (not discovery checkboxes).

---

## 7. Practical & Edition-Level Backbone

Highest-leverage TBR filters alongside the experience taxonomy:

- **Length:**
  - **Pages:** `≤200`, `≤350`, `≤500`, custom — selected edition first; work median labeled clearly as an estimate.
  - **Audiobook duration:** `≤5h`, `≤10h`, `≤20h`, custom — **actual** duration only; never fabricated from page counts.
- **Same-edition fidelity:** `Format`, `Language`, and `Abridgement` (`Any` / `Unabridged` / `Abridged` / `Unknown`) all match on the **same edition** (critical for translated classics like *Monte Cristo* and *The Brothers Karamazov*).
- **Original publication year + 1-click Era presets:** e.g. `Pre-1900`, `1900–1959`, etc. — **no fallback** to edition publication year.
- **Single clean filter algebra everywhere:**
  - `OR` within a facet
  - `AND` across facets
  - `Exclude` removes known matches while **retaining Unknowns** (*"avoid known `Heavy`"* ≠ *"only confirmed `Gentle`"*)
  - Explicit `Unknown` option where useful
- **Helpers:**
  - **"Pick three":** Unscored random draw from the filtered TBR with plain reasons + *"pick another three"*.
  - **`UnclassifiedOnly`:** Housekeeping filter to surface books missing taxonomy fields.

---

## 8. Explicitly Cut / Deferred

- **Dropped:**
  - `MoodMask` (16 StoryGraph moods)
  - Old `Pace`, `Focus`, and `CharTraits`
  - `Character Agency`
  - `Prose / Register`
  - `Scale`
  - `Ending Feel` (spoiler risk)
- **Deferred:**
  - **`Verse` bit** — rely on `Poetry` for now; revisit if real demand appears.
  - **Translator / narration prose-voice hints** — lean on edition samples, translator/narrator metadata, and personal DNF reflections first.

---

## 9. Bootstrapping, Provenance & Drifting Community Weights

### Taxonomy Dimensions

1. **Deterministic facts first:** Pages, actual audio duration, language, abridgement, original publication year, and structural rules (`Essays` / `Short Stories` → `Dip-in`).
2. **Offline batch `Catalog.ClassifyWork`:** Run offline over the top **`X`** works by `SeedPopularity` so most imports have immediate day-1 signal.
   - Explicit `inferred` provenance, versioned by `taxonomy` + `model` + `prompt` + `input revision`.
   - Zero live LLM calls on user requests.
   - Allowed to abstain as `Unknown` (`00`).
   - Evaluated against a small golden set enforcing the §4 "NOT this" guardrails.
3. **Private user overrides always win:** Carries `user` provenance via a minimal *"Correct this"* control — zero forced post-read survey.
4. **Gradual community drift (opt-in):** As real HashBooks readers submit or confirm labels, blend aggregate votes smoothly against the bootstrapped prior using a damped prior weight so one noisy vote cannot flip a classic, while sustained readership shifts it over time. Enforce a minimum reader threshold before surfacing `community` labels. Never render cluttered vote percentages or fake match %.

### Aggregate Work Star Ratings

- **Bootstrap:** Seed a work's initial aggregate rating from **Open Library ratings** (`average` + `count`, from the OL ratings API or offline dump) when added or seeded, tagged with `external` / `catalog` source.
- **Exact damped Bayesian rating blend:**
  ```text
  wOL            = min(olCount, K)
  effectiveScore = (wOL * olAvg + hbSum) / (wOL + hbCount)
  ```
  - Capping the Open Library prior weight at a modest **`K`** lets HashBooks readers gradually steer the aggregate rating instead of being buried under thousands of legacy OL votes, while preventing a single outlier vote from tanking an established book.
  - **One vote per user:** Only a user's canonical `UserBook.Rating` (`0..20` quarter-stars) counts toward `hbSum`/`hbCount` — never double-counting multiple `ReadThrough.Rating` entries. Updating, clearing, or soft-deleting (`RemoveBook`) adjusts the user's delta cleanly.
  - If no Open Library rating exists (`wOL == 0`), fall back smoothly to HashBooks ratings (or unrated when `hbCount == 0`).
- **Strict separation:** Aggregate/external work ratings are completely distinct from personal `UserBook.Rating` (`0..20` quarter-stars) and per-read `ReadThrough.Rating`. Never silently overwrite a user's personal rating.

### Hot Materialized Bitmasks vs. Cold Vote Counters

- **0 bytes of counts/percentages in `workSlot`:** Keep hot catalog scans pure bitwise/integer math. Store per-work integer counters in cold records (disk / on-demand only):
  - **Axes:** 4 axes × 3 assessed buckets (`Extreme A`, `Extreme B`, `Neither`) = **12 counters**
  - **Tone:** 5 `Tone` tags + total voters = **6 counters**
  - **Aggregate rating:** `olAvg`, `olCount`, capped effective prior weight `wOL = min(olCount, K)`, `hbSum`, `hbCount` *(plus optional per-bucket histogram counters if rendering a star distribution)*
- **Hysteresis on write:** Recompute the winning discrete labels (`ReadingProfile` + `ToneMask`) and blended aggregate rating on bootstrap or vote write with **hysteresis** so votes hovering near a threshold do not flap labels.
- **Detail-page transparency (Zero-JS):** Expose the cold record only on the book detail page via a collapsed native `<details>` *"Rating & tagging details"* section (or dedicated sub-page), showing:
  - Blended score + count and Open Library prior (`average`, raw `count`, effective weight `K`)
  - Optional pure-SVG star histogram
  - Per-axis/tone provenance (`Your take` / `Community` / `Seeded / inferred` / `Catalog`) and optional vote splits (e.g., *"14 Accessible · 3 Demanding · 2 Neither"*)
  - Shelf/discovery cards stay calm with **zero** pie charts or vote percentages.
- **Privacy threshold:** Only surface aggregate HashBooks reader counts and distributions once a work crosses a minimum reader threshold (so small instances never leak individual votes). Personal ratings and overrides always stay private.

---

## 10. Storage & Engine Notes

Current `workSlot` in `internal/store/catalog.go` is **48 bytes** (`moods` `uint64` [8B] + `genreThemes` `uint64` [8B] + `key`/`title`/`auth`/`medianPages` [24B] + `authLen`/`popularity`/`year` [6B] + `flags` [1B] + trailing pad [1B]):

- Replacing `MoodMask` (8B) with `ReadingProfile` (1B, 4×2b axes) + `ToneMask` (1B, 5 bits + 3 spare):
  - Leaves 41B raw → still **48B** aligned if `genreThemes` remains `uint64`, **40B** exact if `ToneMask` (5b) + active `flags` (`hasAuthors`, `classified` = 2b) share 1B (1 spare bit).
  - Narrowing `GenreThemeMask` from `uint64` to `uint32` (27/32 bits used, or 28/32 if retaining `Classics`) shrinks `workSlot` to **37B raw → 40B aligned** (or **36B** with `ToneMask` + flags packed in 1B).
  - Re-verify exact struct layout and `unsafe.Sizeof` assertions before implementation.
- **User overrides, counters & provenance:** One compact override byte plus optional tone override on `UserBook`; per-dimension provenance (`user` / `imported` / `catalog` / `inferred` / `community`) and cold per-work vote/rating counters (see §9) live outside `workSlot` (0 bytes in the hot slot).
- **Zero-alloc filtering:** Extend `WorkNumericInfo` and the edition numeric path (`Abridged`, actual audio duration, language) to support same-edition filtering without heap allocations.
- **Golden fixtures:** Keep `internal/store/testdata/v1_golden/`, `v2_golden/`, and `internal/olarchive/testdata/v1_golden/` untouched unless intentionally versioning the on-disk format.

---

## 11. Open Implementation Questions

1. **Damping prior weight (`K`):** Exact `K` for Open Library aggregate rating drift and for bootstrapped taxonomy drift.
2. **Community threshold:** Minimum HashBooks reader count before surfacing `community` labels or shifting aggregate ratings.
3. **Open Library ratings ingestion:** Fetch `ratings.json` on demand vs. ingest an offline OL ratings dump in `hb-seed` (or both).
4. **Offline classifier batch (`X`):** Cutoff by `SeedPopularity` for the initial `Catalog.ClassifyWork` run, plus golden eval set size and precision bar.
5. **`Tone` cap & era presets:** Enforce `max 2` strictly vs. `max 1–2` soft guidance; finalize exact era preset boundaries for `Original publication year`.
6. **`GenreThemeMask` width:** Whether to narrow `GenreThemeMask` from `uint64` to `uint32` (`27/32` bits, or `28/32` with `Classics`) in the same schema pass.
7. **Post-launch revisit:** Whether to reconsider `Verse` or translator/narration prose-voice hints after collecting real hard/soft DNF reflections.
8. **Dimension hints & plain-language UI labels:** Add concise user-facing hints/tooltips (zero-JS, e.g. native `<details>` legend / short sub-hints / anchor examples) explaining what each axis and tone means in context — exact copy and placement TBD at implementation time.
