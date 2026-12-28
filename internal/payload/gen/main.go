// Command gen regenerates payload.tar.gz from the repository's asset roots.
// It imports archive only, never payload, so it runs without the embedded
// artifact being present or valid.
package main

import (
	"bytes"
	"compress/gzip"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/tehomio/lotan/internal/payload/archive"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "payload gen:", err)
		os.Exit(1)
	}
}

func run() error {
	repo := flag.String("repo", "../..", "repository root")
	out := flag.String("out", "payload.tar.gz", "output artifact path")
	checkOnly := flag.Bool("check", false, "compare an existing archive without writing")
	flag.Parse()
	if *checkOnly {
		return check(*repo, *out)
	}
	n, size, err := generate(*repo, *out)
	if err != nil {
		return err
	}
	fmt.Printf("%d entries, %d bytes gzipped\n", n, size)
	return nil
}

// check compares decompressed entries and never writes the artifact.
func check(repo, out string) error {
	root, err := filepath.Abs(repo)
	if err != nil {
		return err
	}
	want, err := archive.Collect(root)
	if err != nil {
		return err
	}
	if err := archive.VerifyHarnessBundles(want); err != nil {
		return err
	}
	data, err := os.ReadFile(out)
	if err != nil {
		return err
	}
	got, err := archive.Read(data)
	if err != nil {
		return fmt.Errorf("invalid archive: %w", err)
	}
	if err := archive.VerifyHarnessBundles(got); err != nil {
		return fmt.Errorf("invalid archive: %w", err)
	}
	// archive.Read stops at tar EOF, before gzip necessarily validates its
	// trailer. Drain the stream with a bound so a corrupt checksum is refused.
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("invalid gzip stream")
	}
	limited := &io.LimitedReader{R: zr, N: (512 << 20) + 1}
	_, err = io.Copy(io.Discard, limited)
	closeErr := zr.Close()
	if err != nil || closeErr != nil || limited.N == 0 {
		return fmt.Errorf("invalid gzip stream")
	}
	if len(got) != len(want) {
		return fmt.Errorf("archive entry count differs")
	}
	for i := range want {
		if got[i].Path != want[i].Path || !bytes.Equal(got[i].Content, want[i].Content) {
			return fmt.Errorf("archive entry differs at index %d", i)
		}
	}
	return nil
}

// generate collects the asset roots under repo and writes the gzipped archive
// to out (via an unpredictable temp file and rename). It returns the entry count and size.
func generate(repo, out string) (entries, size int, err error) {
	root, err := filepath.Abs(repo)
	if err != nil {
		return 0, 0, err
	}
	es, err := archive.Collect(root)
	if err != nil {
		return 0, 0, err
	}
	if err := archive.VerifyHarnessBundles(es); err != nil {
		return 0, 0, err
	}
	gz, err := archive.Build(es)
	if err != nil {
		return 0, 0, err
	}
	if err := writeAtomic(out, gz); err != nil {
		return 0, 0, err
	}
	return len(es), len(gz), nil
}

// writeAtomic writes b to out through an exclusively created, randomly named
// temp file in out's directory (os.CreateTemp: O_EXCL, so a pre-planted name
// or symlink is never written through), then renames it over out. The temp
// file is removed on any failure.
func writeAtomic(out string, b []byte) (err error) {
	f, err := os.CreateTemp(filepath.Dir(out), "."+filepath.Base(out)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			_ = os.Remove(tmp)
		}
	}()
	if _, err = f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Chmod(0o644); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, out)
}
