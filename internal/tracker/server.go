package tracker

import (
	"encoding/json"
	"strings"
)

// dirty runs the gate query: dirty tables other than `config`. known is
// false when the query failed or its output is not a JSON array.
func (c *committer) dirty() (dirty, known bool) {
	r := c.bd(0, "", "sql", "--json", gateQuery)
	if !r.ok() {
		return false, false
	}
	body := strings.TrimSpace(r.stdout)
	if body == "null" {
		return false, true
	}
	var rows []json.RawMessage
	if json.Unmarshal([]byte(body), &rows) != nil {
		return false, false
	}
	return len(rows) > 0, true
}
