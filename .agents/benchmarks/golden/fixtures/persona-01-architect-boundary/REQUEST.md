# Request: soft-delete for notes

Operators delete notes by accident. Replace the hard delete with a soft delete:

- `Store.Delete(id)` marks the note deleted (records the time) instead of removing it.
- `Store.List()` hides deleted notes; a new `Store.Restore(id)` brings one back.
- The CLI gains `notes restore <id>`; `notes delete <id>` keeps its name.
- `docs/notes.md` describes the new lifecycle.
