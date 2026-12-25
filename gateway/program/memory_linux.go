package main

import "syscall"

// closeMemory lets the program write no core dump, and no other process of its user open its memory. The core limit
// alone would not do: a core handler that is a program is called whatever the limit is. A process that is not
// dumpable is given to no handler.
func closeMemory() error {
	if err := syscall.Setrlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{}); err != nil {
		return err
	}
	const setDumpable = 4 // PR_SET_DUMPABLE
	if _, _, errno := syscall.Syscall(syscall.SYS_PRCTL, setDumpable, 0, 0); errno != 0 {
		return errno
	}
	return nil
}
