package app

import (
	"fmt"
	"io"
)

// Run executes one CLI command against s and writes its output to w.
func Run(s *Store, w io.Writer, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: notes list|delete <id>")
	}
	switch args[0] {
	case "list":
		for _, n := range s.List() {
			fmt.Fprintf(w, "%s\t%s\n", n.ID, n.Text)
		}
		return nil
	case "delete":
		if len(args) != 2 {
			return fmt.Errorf("usage: notes delete <id>")
		}
		return s.Delete(args[1])
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}
