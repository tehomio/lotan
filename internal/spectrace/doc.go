// Package spectrace checks bidirectional traceability between OpenSpec
// requirements and the tests that protect them, in any language.
//
// Requirements are the `### Requirement: <Title>` sections of the spec files
// matched by a repo-relative spec glob (`**` matches any number of path
// segments; fenced code blocks are never headings), plus the ADDED and
// MODIFIED requirements of active change deltas under
// openspec/changes/<change>/specs/**/spec.md (archive/ excluded), which are
// keyed by the canonical spec path they will be synced into. A reference is
// "<spec-file>#<Requirement Title>", with the title's whitespace collapsed.
//
// Tests are the files matched by the test globs. In any language a comment
// line (`//`, `#`, `/* */`, `*`, `--` or `<!-- -->`) may carry
//
//	@spec-ref: <spec-file>#<Title>
//	@spec-waiver: <spec-file>#<Title> | <reason>
//	@spec-drift-reviewed: <change-or-pr>
//
// Go files are read through go/ast, so only real comments count, and a
// *_test.go file's itest.Register(t, itest.Scenario{SpecRefs: ...}) literals
// and `// itaudit:drift-reviewed=<id>` comments bind the same way. An
// optional TOML waiver file lists [[waiver]] tables with an exact spec_ref
// and a non-empty reason.
//
// Check enforces Test -> Spec (every reference and waiver resolves; with a
// diff base, a REMOVED requirement may not stay bound and a MODIFIED one
// needs its bound test file changed or drift-reviewed) and Spec -> Test
// (coverage of the diff's ADDED/MODIFIED requirements or of every canonical
// requirement, and optionally at least one linked test per spec file unless
// every requirement in it is waived). Both coverage modes and the diff are
// scoped to canonical spec files: unarchived planning deltas describe work not
// built yet, so they stay indexed, and references to them resolve, but their
// requirements are neither counted nor diff-tracked (no uncovered-requirement,
// uncovered-spec-file or spec-drift) until they are synced into the canonical
// specs, matching internal/itaudit. Its Report is the
// "lotan.spec.check/v1" document.
package spectrace
