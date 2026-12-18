package core

import (
	"fmt"
	"time"
)

// ParseDuration parses a duration of rule C-60. Go's time.ParseDuration accepts exactly that format.
func ParseDuration(s string) (time.Duration, error) {
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q: %w", s, err)
	}
	return d, nil
}

// FormatDuration writes a duration in the canonical form of rule C-61 (Go's Duration.String).
func FormatDuration(d time.Duration) string { return d.String() }
