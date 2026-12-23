# Documentation Conventions

- Keep canonical documentation under `/docs` and index pages in `docs/README.md`.
- Root `ARCHITECTURE.md` (or `lifecycle.architecture.path`) is owned by
  `architecture-documenter` through the `docs-arch-*` skills; its Miro diagrams are
  published by `architecture-diagrammer` (`docs-arch-miro-sync`), the only persona
  granted Miro MCP tools; `technical-writer` and engineers keep `/docs` and package
  `README.md` files.
- Rewrite documentation in place to reflect current truth; avoid appending
  historical superseded notes.
- Verify links in `.lotan/skills/`, `.lotan/workflows/`, and
  `.lotan/personas/` with `mise run go:skills:lint` and
  `mise run go:personas:lint`.
