---
description: "Helms design system (@helms-ai/tokens + @helms-ai/ui + @helms-ai/docs) and accessibility floor"
mode: glob
paths:
  - "**/*.css"
  - "site/src/**"
  - "sites/**/src/**"
  - "src/**"
---

# Helms Design System (@helms-ai/tokens + @helms-ai/ui + @helms-ai/docs)

- `@helms-ai/ui` (`atoms/`, `molecules/`, `organisms/`, `templates/`) is the **single standard components package** for Helms plugin sites. Import shared components (`PluginSiteTemplate`, `SiteHeader`, `SiteFooter`, `InstallConsole`, `ReleaseLedger`, `SectionBand`, `CodeBlock`, `DigestBadge`, `Kbd`, `Button`, `LinkButton`, `IconButton`, `Badge`, `Tag`, `Surface`, `CommandBox`, `FactList`, `Timeline`, `DataTable`, `StatusBar`) instead of duplicating site chrome or UI primitives per repo; promote any new reusable component into `@helms-ai/ui` in its proper atomic layer.
- Use `@helms-ai/docs` (`DocsBrowser`, `KnowledgeGraph`, `LocalGraph`, `DocsSearchModal`, `ProvenanceBar`) for the shared documentation browser — including two-state pinned per-URL rails with hover-peek edge tabs and the Obsidian-style interactive force-directed Knowledge Graph.
- Import `@helms-ai/ui/css/fonts.css`, `@helms-ai/tokens/index.css`, `@helms-ai/ui/css/index.css`, and `@helms-ai/docs/styles.css` in entry order.
- Never hardcode literal hex/rgb colors or literal font families in component or page stylesheets — consume `var(--bg-*)`, `var(--line-*)`, `var(--text-*)`, `var(--accent*)`, `var(--signal)`, and `var(--font-*)` tokens from `@helms-ai/tokens`.
- Support dark-first rendering with a persisted light/dark toggle (`data-theme="dark" | "light"` on `<html>`).
- Enforce accessibility and layout invariants:
  - `overflow-x: clip` on both `html` and `body` (never `hidden` or `100vw`).
  - Instant `:focus-visible` outline using `var(--focus-ring)` on every interactive control.
  - Full `prefers-reduced-motion: reduce` fallback; never use `transition: all` or animate layout properties (`width`, `height`, `top`, `left`).
  - Cap container width at `var(--max)` (`1240px`) centered; keep hero headline, value sentence, and primary install action visible above the fold at `1280x800`.
  - Never invent metrics, testimonials, logos, or placeholder social proof.
