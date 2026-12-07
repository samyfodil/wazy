//go:build !unix && !windows

package wasip3

import "syscall"

// setHopLimit has no socket option to set where Go's syscall package names
// none: the hop limit is kept, and reported back, but not applied.
func setHopLimit(syscall.RawConn, uint32, uint8) error { return nil }

// errHostDown is nil where Go's syscall package has no EHOSTDOWN, so no
// error matches it.
var errHostDown error
