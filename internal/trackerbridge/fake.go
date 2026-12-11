package trackerbridge

import "errors"

// fakeStore is an in-memory Store for tests: it numbers the beads it creates
// and records every Ticket it was asked to create.
type fakeStore struct {
	refs    map[string]string
	created []Ticket
	failOn  string
}

func newFakeStore(existing map[string]string) *fakeStore {
	refs := map[string]string{}
	for ref, id := range existing {
		refs[ref] = id
	}
	return &fakeStore{refs: refs}
}

func (s *fakeStore) ExternalRefs() (map[string]string, error) {
	out := map[string]string{}
	for ref, id := range s.refs {
		out[ref] = id
	}
	return out, nil
}

func (s *fakeStore) Create(t Ticket) (string, error) {
	if t.Ref == s.failOn {
		return "", errors.New("bd is down")
	}
	s.created = append(s.created, t)
	id := "t-" + string(rune('a'+len(s.created)-1))
	s.refs[t.Ref] = id
	return id, nil
}
