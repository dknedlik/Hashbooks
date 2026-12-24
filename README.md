# PageZero

> **Later update · 1** — [Compare with the original](docs/planning-update-1.md#pagezero)

**A fast, quiet, zero-JavaScript, zero-dependency Goodreads / StoryGraph alternative.**

> *"I hate code, and I want as little of it as possible in my applications."*

PageZero is an open-source reading tracker in the planning stage. One codebase should serve an individual reader, a self-hosted group, and a public service. Readers can track editions and formats without uploading ebooks or audiobooks or maintaining a physical inventory.

The engineering experiment is central. How little code and infrastructure can deliver the shelf management readers like in Goodreads, the analytics they like in StoryGraph, and a first-class interface for their own AI agents? We count both code we write and code we take on through dependencies.

---

## Non-Negotiable Constraints

> **Later update · 1** — [Compare with the original](docs/planning-update-1.md#non-negotiable-constraints)

1. **0 bytes of JavaScript** — Every HTTP response enforces strict `Content-Security-Policy: script-src 'none'`. No bundlers, no `node_modules`, no hydration.
2. **0 external Go dependencies** — `go.mod` contains zero `require` lines. Pure Go standard library only (no SQLite driver, no web framework, no OAuth SDK, no MCP SDK).
3. **No social media bloat** — No algorithmic feeds, likes, follower counts, or performative review spam. Optional read-only public shelf links or RSS/Atom feeds may be added later, never a social network.
4. **Minimal code, maximum speed** — Sub-millisecond SSR page renders, server-rendered SVG analytics, single static binary, and low hosting costs. We aim to serve 10,000 registered readers on a $5/month VM. This is an untested compute target.

---

## Core Capabilities (Target)

> **Later update · 1** — [Compare with the original](docs/planning-update-1.md#core-capabilities)

* **Library & Shelves** — Want to Read (`tbr`), Currently Reading, Finished, DNF, and custom shelves/tags.
* **First-Class Re-Reads & Multi-Format Tracking** — Separate canonical `Work` from physical/ebook/audiobook `Edition`s and track multiple `ReadThrough`s with timestamped `ProgressLog`s (pages, `%`, or `hh:mm`).
* **StoryGraph-Style Analytics** — Pure server-rendered SVG charts (monthly books & pages/hours, reading streak heatmap, rating histogram, mood/pace/format breakdowns, yearly reading goals) filtered via bookmarkable URL query parameters.
* **Zero-Friction Catalog Discovery** — Local cache-on-miss backed by Open Library search/ISBN APIs, local cover caching, and Goodreads/StoryGraph CSV imports with live zero-JS streaming progress.
* **Optional Global Mood/Pace Enrichment** — One-time async classification per unique cached `Work` (e.g., Gemini Flash/Batch via raw `net/http`) to supply StoryGraph-style moods, pacing, and themes using a versioned, shared vocabulary. Readers and their agents can override classifications privately.
* **Dual Interface (Humans + Agents)** — Crisp Zero-JS HTML/CSS/SVG UI for humans alongside a lightweight stdlib JSON-RPC 2.0 MCP server so your own AI agents (Claude, Gemini, Codex, OpenClaw, etc.) can log progress, write reviews, and generate tailored recommendations with zero inference cost on the PageZero server.

---

## Documentation

* [docs/architecture.md](docs/architecture.md) — System design, zero-JS UI toolkit, pure-Go WAL/snapshot storage engine, zero-JS multi-tenant OAuth, MCP surface, and hosting profile.
* [docs/domain-model.md](docs/domain-model.md) — Canonical data model (`Work`, `Edition`, `UserBook`, `ReadThrough`, `ProgressLog`, `ImportJob`, auth/tokens) and GC-friendly in-memory representation.
