// Package procstart reads a process's OS-reported start time, which together
// with its PID identifies one process across PID reuse.
package procstart

import "errors"

// ErrNotFound reports that no live process has the given pid. Any other error
// from StartTime means the lookup itself failed and the process may be alive.
var ErrNotFound = errors.New("process not found")
