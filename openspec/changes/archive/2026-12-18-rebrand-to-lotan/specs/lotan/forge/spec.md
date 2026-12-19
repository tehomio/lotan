## ADDED Requirements

### Requirement: Untrusted review-feedback document schema (`lotan.review-feedback/v1`)
From Phase 1B (`v0.8.0`) onward, the scheduler's sanitized PR review-comment feedback document (`<runDir>/review-feedback-<round>.json`) SHALL emit `"schema": "lotan.review-feedback/v1"` in place of `"shachar.review-feedback/v1"`.

#### Scenario: Review loop emits `lotan.review-feedback/v1`
- **WHEN** the PR review-comment feedback loop detects human `CHANGES_REQUESTED` comments and writes `<runDir>/review-feedback-1.json`
- **THEN** the JSON document carries `"schema": "lotan.review-feedback/v1"`
