//go:build !windows

package wasip3

import "syscall"

// What the system reports for a refused connection and an unsupported
// operation.
var errRefused, errNotSupported error = syscall.ECONNREFUSED, syscall.EOPNOTSUPP
