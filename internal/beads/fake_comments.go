package beads

import (
	"encoding/json"
	"strconv"
	"time"
)

// ListComments returns Comments[id] as Comment values, in order. The fake keeps
// only texts, so each entry gets the stable id "<id>-c<n>" (1-based), author
// "fake" and a fixed created_at. ShowErrors[id] and ReadError fail it.
func (f *Fake) ListComments(id string) ([]Comment, error) {
	if err := f.ShowErrors[id]; err != nil {
		return nil, err
	}
	if f.ReadError != nil {
		return nil, f.ReadError
	}
	texts := f.Comments[id]
	out := make([]Comment, 0, len(texts))
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, text := range texts {
		out = append(out, Comment{
			ID:        id + "-c" + strconv.Itoa(i+1),
			IssueID:   id,
			Author:    "fake",
			Text:      text,
			CreatedAt: at.Add(time.Duration(i) * time.Second).Format(time.RFC3339),
		})
	}
	return out, nil
}

// SetMetadataKey merges key=value (a JSON string) into id's metadata object and
// records the resulting object in MetadataWrites. MetadataErr[id] fails it.
func (f *Fake) SetMetadataKey(id, key, value string) error {
	if err := checkMetadataTarget(id, key); err != nil {
		return err
	}
	if err := f.MetadataErr[id]; err != nil {
		return err
	}
	r, ok := f.Records[id]
	if !ok || r.ID == "" {
		r = Bead(id, "Do a thing")
	}
	merged, err := MergeMetadataJSON(r.Metadata, key, value)
	if err != nil {
		return err
	}
	f.MetadataWrites[id] = append(f.MetadataWrites[id], append(json.RawMessage(nil), merged...))
	r.Metadata = merged
	f.Records[id] = r
	return nil
}
