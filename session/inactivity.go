package session

import (
	"fmt"
	"time"
)

// The schema bounds a role's inactivity to 30s..1h when factory.yaml loads. ParseInactivity is the same check again,
// so a Role built in code does not reach an adapter with a value the schema would refuse (0 would turn the guard off).
const (
	minInactivity = 30 * time.Second
	maxInactivity = time.Hour
)

// ParseInactivity reads a role's inactivity: a duration from 30s to 1h.
func ParseInactivity(v string) (time.Duration, error) {
	d, err := time.ParseDuration(v)
	if err != nil || d < minInactivity || d > maxInactivity {
		return 0, fmt.Errorf("inactivity %q must be a duration from %v to %v, such as 5m", v, minInactivity, maxInactivity)
	}
	return d, nil
}
