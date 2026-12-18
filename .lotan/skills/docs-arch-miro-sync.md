---
name: docs-arch-miro-sync
description: Publishes or updates high-level architecture diagrams on a configured Miro board through Canvas Composer SVG, after merge or on demand. Not for editing ARCHITECTURE.md prose, auditing code, or running before the PR merges.
---

# docs-arch-miro-sync — publish architecture diagrams to Miro

<when-to-use>

The post-merge step of a build, or an operator request, to refresh the Miro
diagram of a repository whose `[architecture.miro]` policy is enabled. Do not
load it to edit architecture prose ([`docs-arch-update`](./docs-arch-update.md)),
to audit ([`docs-arch-audit`](./docs-arch-audit.md)), or before the PR merges:
unmerged work must never change a live board.

</when-to-use>

<inputs>

- Policy: `lotan --json status | jq .lifecycle.architecture`. Read
  `miro.enabled.value`, `miro.mode.value` (`shared-board` or `per-repo`),
  `miro.board_url.value`, `miro.section.value`, and `guidance.value`.
- The merged `ARCHITECTURE.md` at `path.value`, as the source of truth for
  diagram content.

</inputs>

<workflow>

1. **Gate on policy.** If `miro.enabled.value` is not `true`, stop with a no-op
   note. Miro is optional and off unless configured.
2. **Probe the MCP.** Call `canvas_get_canvas_composer_skill` first; it returns
   the current Canvas Composer SVG syntax, which overrides any shape or attribute
   assumption here. Then call `canvas_search` on `board_url.value` with
   `result_mode: "overview"`. On any failure (tool missing, unauthenticated,
   error response), follow [Failure policy](#failure-policy) and stop.
3. **Derive the diagram** from the document's context and container sections,
   with a component view only where essential. Use the diagram archetype in
   [repo-archetypes](./docs-arch-create/references/repo-archetypes.md) and
   `guidance.value` to decide what to show. Content rules are in
   [Diagram content](#diagram-content).
4. **Select the target by mode.**
   - `shared-board`: use `canvas_search` to find the frame titled
     `miro.section.value`. If it exists, call `canvas_read_as_svg` on that frame
     only, edit the SVG, and write it back with `canvas_update_from_svg`, keeping
     the frame's id, position, and size. If it does not exist, compute a
     non-overlapping rectangle from the overview bounding boxes, then call
     `canvas_create_from_svg` to create one frame titled with the section name.
   - `per-repo`: the board belongs to this repository. Use the overview to find
     existing diagram items, read them with `canvas_read_as_svg`, and update in
     place with `canvas_update_from_svg`. On an empty board, call
     `canvas_create_from_svg`.
5. **Preserve the rest of the board.** Never delete, move, resize, or rewrite a
   frame or item you did not create for this repository, including other
   repositories' frames on a shared board. Pass only your frame's content to the
   update call.
6. **Verify the write.** Call `canvas_search` again. Confirm the target frame
   exists with the new content and that the count of unrelated top-level frames
   did not drop. If it did, report it as a warning with the missing titles.
7. **Report** the mode, the frame or board touched, and the verification result.

</workflow>

## Diagram content

- Strictly high level: C4 system context and container views; add components
  only where they clarify an external boundary.
- Use frames and shapes, or a `<foreignObject data-type="diagram">` Mermaid
  block, as `canvas_get_canvas_composer_skill` describes.
- Short labels: the container name and a few words of role. Show arrows for
  protocol or dependency direction.
- Never place error-handling prose, retry tables, or code internals on the
  board. That strategy lives only in `ARCHITECTURE.md`.

## Failure policy

Miro is a best-effort mirror, so no Miro failure blocks the build.

- On unavailable tools, authentication errors, rate limits, malformed SVG
  rejections, or any other MCP error, emit one warning naming the tool, the
  failure, and the board, then exit successfully.
- Retry a rejected SVG write once after fixing the markup the error names. Do
  not loop.
- On a partial failure, report exactly what changed and what did not. Never
  attempt cleanup by deleting items.
- Policy-resolution failure is the exception: report it as an error, because it
  is a configuration defect and not a Miro outage.

<stop-conditions>

- `miro.enabled.value` is not `true`: stop as a no-op.
- Any Miro MCP failure: warn and continue; the step still succeeds.
- `shared-board` mode with an empty `section.value`: report a configuration
  error and write nothing.
- The merge has not happened or the run is not on the merged base: stop; never
  sync unmerged work.
- Never modify `ARCHITECTURE.md`, source, or any frame the sync does not own.

</stop-conditions>

<references>

- [Repository archetypes](./docs-arch-create/references/repo-archetypes.md):
  which containers and boundaries to draw per repository pattern.

</references>
