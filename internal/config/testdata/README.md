# `internal/config` test data

This directory is deliberately **empty of fixture config files**, and that is
worth stating rather than leaving as an absence somebody later "fixes". It
does hold `golden/`: Go-output goldens (the resolved `Config` per load case,
the `Default*()` values, the shlex tokenisation), which are *outputs*, not
config inputs. They pin shachar's current behaviour; regenerate deliberately
with `SHACHAR_UPDATE_GOLDEN=1 go test ./internal/config/ -run '^<Test>$'` and
review the diff.

Two of them were captured BEFORE the struct decoder (decode.go) replaced the
hand-rolled `map[string]any` coercion, and are the proof that the change
resolved every accepted config to the same `Config`. Do not regenerate them to
make a test pass. A diff caused by a code change is a behaviour change and must
not be regenerated away; when `.agents/scheduler.toml` itself changed, regenerating
`TestCommittedLayerResolvesAsRecorded.golden` with `SHACHAR_UPDATE_GOLDEN=1` and
reviewing that the diff matches the policy edit is expected. For
`TestLayeredLoadsResolveAsRecorded`, which builds its own inputs, any diff is a
behaviour change:

- `TestCommittedLayerResolvesAsRecorded.golden` — the whole `Config` the
  committed `.agents/scheduler.toml` resolves to, loaded on its own.
- `TestLayeredLoadsResolveAsRecorded.golden` — three-layer loads (committed,
  local, explicit): nested tables merging key by key, arrays replacing,
  `[[fleets]]` replacing without carrying a `tab` over, stringified list, env
  and argv items, and `state_dir` resolved per layer.

`load_test.go` builds every config it loads at run time, into a `t.TempDir()`
laid out as a miniature repository (`.agents/scheduler.toml`,
`.scheduler/config.toml`). Checked-in fixtures were rejected for two reasons:

1. **The tests pin Go results next to the TOML that produces them.** Each
   test builds its TOML in a `t.TempDir()` and either asserts inline or
   compares against a golden under `testdata/golden/` (below). A fixture
   file would put the input away from the assertion it is about, for no
   gain over a string literal.
2. **A refusal test is one line of TOML.** Nearly every case here exists to
   prove that one key with one bad value is refused with a message naming it.
   Spreading forty of those across forty files would put the input and the
   expected refusal in different places, which is exactly how a test ends up
   asserting something other than what it appears to.

The one config file these tests read from disk is the repository's own
committed `.agents/scheduler.toml`, located by walking up from the test
source (`testutil.RepoRoot`) rather than by a hardcoded path, so the suite
behaves identically in the main checkout and in a git worktree. That file is
**not** a fixture: it is the live policy layer, and the test that loads it
exists precisely to fail if the committed policy and this package's defaults
ever stop agreeing.

The directory itself is kept, with this note, so the next person to reach for
a fixture finds the reasoning before they add one.
