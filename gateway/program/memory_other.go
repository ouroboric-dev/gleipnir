//go:build !linux

package main

import "errors"

// closeMemory fails anywhere but on Linux, where the image runs: the program then takes no token.
func closeMemory() error { return errors.New("not on this system") }
