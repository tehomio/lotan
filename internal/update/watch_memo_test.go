package update

import (
	"errors"
	"testing"

	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/payload/archive"
)

// memoLoader returns a loader that counts calls per scope and names the scope
// in the one entry it returns.
func memoLoader(calls map[install.Scope]int) func(install.Target) ([]archive.Entry, error) {
	return func(t install.Target) ([]archive.Entry, error) {
		calls[t.Scope]++
		if t.Scope == install.ScopeUser {
			return []archive.Entry{{Path: "user-set"}}, nil
		}
		return []archive.Entry{{Path: t.Root}}, nil
	}
}

func TestMemoEntriesLoadsEachRepoSeparately(t *testing.T) {
	calls := map[install.Scope]int{}
	m := memoEntries(memoLoader(calls))
	targets := []struct {
		t    install.Target
		want string
	}{
		{install.Target{Scope: install.ScopeRepo, Root: "/r1"}, "/r1"},
		{install.Target{Scope: install.ScopeUser, Root: "/h1"}, "user-set"},
		{install.Target{Scope: install.ScopeRepo, Root: "/r2"}, "/r2"},
		{install.Target{Scope: install.ScopeUser, Root: "/h1"}, "user-set"},
	}
	for _, c := range targets {
		es, err := m(c.t)
		if err != nil || len(es) != 1 || es[0].Path != c.want {
			t.Fatalf("%s %s: got %v, %v; want %s", c.t.Scope, c.t.Root, es, err, c.want)
		}
	}
	if calls[install.ScopeRepo] != 2 || calls[install.ScopeUser] != 1 {
		t.Fatalf("loads per scope: %v, want two repos, one user target", calls)
	}
}

func TestMemoEntriesNeverLoadsAnUnaskedScope(t *testing.T) {
	calls := map[install.Scope]int{}
	m := memoEntries(memoLoader(calls))
	for _, root := range []string{"/r1", "/r2"} {
		if _, err := m(install.Target{Scope: install.ScopeRepo, Root: root}); err != nil {
			t.Fatal(err)
		}
	}
	if calls[install.ScopeUser] != 0 || calls[install.ScopeRepo] != 2 {
		t.Fatalf("loads per scope: %v", calls)
	}
}

func TestMemoEntriesMemoisesErrors(t *testing.T) {
	calls := map[install.Scope]int{}
	m := memoEntries(func(t install.Target) ([]archive.Entry, error) {
		calls[t.Scope]++
		return nil, errors.New("bad")
	})
	for range 2 {
		if _, err := m(install.Target{Scope: install.ScopeUser, Root: "/h1"}); err == nil || err.Error() != "bad" {
			t.Fatalf("err = %v, want bad", err)
		}
	}
	if calls[install.ScopeUser] != 1 {
		t.Fatalf("user loads = %d, want 1", calls[install.ScopeUser])
	}
}
