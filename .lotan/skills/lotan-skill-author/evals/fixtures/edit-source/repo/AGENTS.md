# Demo checkout

Command reference for skill work in this checkout:

- Render generated adapters: `mise run go:adapters:render`
- Audit a skill: `lotan skill audit <path>`
- Test a skill: `lotan skill test <path>`
- Blast-radius eval (three steps; a plan directory is printed by prepare):
  `lotan skill eval prepare --affected HEAD`, then
  `lotan skill eval run --plan <dir> --approve-model-run`, then
  `lotan skill eval score --plan <dir> --json`
