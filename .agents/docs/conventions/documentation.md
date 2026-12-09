# Documentation Conventions

- Keep canonical documentation under `/docs` and index pages in `docs/README.md`.
- Rewrite documentation in place to reflect current truth; avoid appending
  historical superseded notes.
- Verify links in `.shachar/skills/`, `.shachar/workflows/`, and
  `.shachar/personas/` with `mise run go:skills:lint` and
  `mise run go:personas:lint`.
