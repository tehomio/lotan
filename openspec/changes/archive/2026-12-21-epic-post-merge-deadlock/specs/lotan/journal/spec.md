## ADDED Requirements

### Requirement: `epic.closeout_updated` supports the `post-merge` stage

`epic.closeout_updated` on the `_scheduler` journal SHALL accept `stage: "post-merge"` and fold it into `Board.EpicCloseouts[epic]` with `Stage == model.CloseoutPostMerge`, preserving `pr_number`, `pr_url`, `merge_sha`, `release_mode`, `release_tag`, and `started_at` across same-stage updates. `EpicCloseout.CloseoutAlertPending()` SHALL return `false` for `stage: "post-merge"`.

#### Scenario: Folding `epic.closeout_updated` with stage `post-merge` preserves integration facts without alerting

- **WHEN** `_scheduler` records `epic.closeout_updated{epic: E, stage: "post-merge", pr_number: 42, merge_sha: "abc123", release_tag: "v1.2.3"}`
- **THEN** `Board.EpicCloseouts[E]` folds with `Stage == model.CloseoutPostMerge`, `PRNumber == 42`, `MergeSHA == "abc123"`, `ReleaseTag == "v1.2.3"`, and `CloseoutAlertPending() == false`
