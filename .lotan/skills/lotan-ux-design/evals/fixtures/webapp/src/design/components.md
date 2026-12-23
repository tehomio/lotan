# Acme Console components

Shared React components in `src/components/`. New screens compose these.

| Component | Variants and behavior |
| --- | --- |
| `Button` | `primary`, `secondary`, `danger`, `ghost`; `loading` prop shows a spinner and disables the button. |
| `DataTable` | Sortable columns, optional row selection with a header checkbox, sticky header, `emptyState` slot, keyboard row navigation (arrow keys, Enter opens the row). |
| `ConfirmDialog` | Modal; focus trapped; Escape cancels; `destructive` variant uses `--color-danger` and can require typing the object's name before the confirm button enables. |
| `InlineBanner` | `info`, `warning`, `error`, `offline`; optional action button (for example Retry). |
| `Toast` | Transient status; `undo` action slot; announced through an `aria-live="polite"` region. |
| `EmptyState` | Illustration, one-line explanation, one primary action. |
| `Skeleton` | Loading placeholder rows sized to the final content. |
| `SettingsLayout` | Left settings navigation plus a content area with a page header and primary action slot. |
