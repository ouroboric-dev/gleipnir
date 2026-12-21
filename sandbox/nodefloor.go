package sandbox

import (
	"fmt"
	"strconv"
	"strings"
)

// piNodeFloor is the oldest Node (major.minor) that pi needs. It lives here until another adapter needs a Node version.
const piNodeFloor = "22.19"

// nodeVersionBelow reports whether version, the output of node --version ("v22.19.0"), is older than floor ("22.19").
func nodeVersionBelow(version, floor string) (bool, error) {
	got, err := majorMinor(strings.TrimPrefix(strings.TrimSpace(version), "v"))
	if err != nil {
		return false, fmt.Errorf("node version %q: %w", version, err)
	}
	want, err := majorMinor(floor)
	if err != nil {
		return false, fmt.Errorf("node floor %q: %w", floor, err)
	}
	if got[0] != want[0] {
		return got[0] < want[0], nil
	}
	return got[1] < want[1], nil
}

func majorMinor(s string) ([2]int, error) {
	parts := strings.Split(s, ".")
	if len(parts) < 2 {
		return [2]int{}, fmt.Errorf("not a major.minor version")
	}
	var out [2]int
	for i := range out {
		n, err := strconv.Atoi(parts[i])
		if err != nil || n < 0 {
			return [2]int{}, fmt.Errorf("not a major.minor version")
		}
		out[i] = n
	}
	return out, nil
}

// nodeFloorMessage says which pinned image has a Node older than the floor.
func nodeFloorMessage(version, floor string) string {
	return fmt.Sprintf("the Node of the pinned image %s is %s, below the floor %s of pi: pin a newer Node image", NodeImage, strings.TrimSpace(version), floor)
}
