package beads

import (
	"errors"
	"reflect"
	"testing"
)

// countingLister answers Unfinished with a fixed result and counts the calls.
type countingLister struct {
	records []Record
	err     error
	calls   int
}

func (c *countingLister) Unfinished() ([]Record, error) {
	c.calls++
	return c.records, c.err
}

func TestListingListsOnlyOnFirstGet(t *testing.T) {
	lister := &countingLister{records: []Record{{ID: "a"}}}
	listing := NewListing(lister)
	if lister.calls != 0 {
		t.Fatalf("calls before Get = %d, want 0", lister.calls)
	}
	for range 3 {
		got, err := listing.Get()
		if err != nil || !reflect.DeepEqual(got, []Record{{ID: "a"}}) {
			t.Fatalf("Get = %v, %v", got, err)
		}
	}
	if lister.calls != 1 {
		t.Fatalf("calls = %d, want 1", lister.calls)
	}
}

// A failed listing is replayed, not retried: every consumer in one command or
// tick sees the same answer.
func TestListingReplaysAnError(t *testing.T) {
	boom := errors.New("boom")
	lister := &countingLister{err: boom}
	listing := NewListing(lister)
	for range 2 {
		if _, err := listing.Get(); !errors.Is(err, boom) {
			t.Fatalf("err = %v, want boom", err)
		}
	}
	if lister.calls != 1 {
		t.Fatalf("calls = %d, want 1", lister.calls)
	}
}
