// Package baseline builds and reads a derived SQLite dataset of the scheduler
// archive. The archive (journal.jsonl, summary.json, worker-usage.folded.json,
// and record.json) is the source of truth. The dataset contains only allowlisted
// typed fields and can be deleted and rebuilt without losing archive data.
package baseline
