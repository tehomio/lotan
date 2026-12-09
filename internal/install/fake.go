package install

// SkipFsyncForTests makes every later Install and Reconcile write skip the
// fsync of each written file and of its directory; the write, rename and every
// refusal are unchanged. Durability is then the page cache's, which a test
// never observes, while a test binary that installs the whole payload hundreds
// of times stops paying two real fsyncs per file: on a CI runner with slow
// fsync that cost alone pushed cmd/shachar past go test's 10m package timeout
// (tevel-540x7j.19).
//
// Call it from a test binary's TestMain before m.Run, never concurrently with
// an install. It is process-wide and irreversible, so a package whose tests pin
// fsync behaviour (internal/install, internal/fspath) must not call it.
func SkipFsyncForTests() {
	entrySync.file = skipFsync
	entrySync.dir = skipFsync
}

// skipFsync is the no-op fsync SkipFsyncForTests installs.
func skipFsync(int) error { return nil }
