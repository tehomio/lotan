// Package notifier broadcasts messages through a pluggable Notifier.
package notifier

import (
	"context"
	"errors"
	"fmt"
)

// Notifier delivers one message to a destination.
type Notifier interface {
	Notify(ctx context.Context, msg string) error
}

// Broadcast sends every message in order through n. It keeps going after a
// failed delivery and returns the joined errors, each naming the index of the
// message that failed.
func Broadcast(ctx context.Context, n Notifier, msgs []string) error {
	var errs []error
	for i, m := range msgs {
		if err := n.Notify(ctx, m); err != nil {
			errs = append(errs, fmt.Errorf("message %d: %w", i, err))
		}
	}
	return errors.Join(errs...)
}
