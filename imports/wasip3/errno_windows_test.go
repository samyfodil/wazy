package wasip3

import "syscall"

// What Winsock reports for a refused connection and an unsupported
// operation: syscall's ECONNREFUSED and EOPNOTSUPP are values of Go's own
// on Windows, which no socket call returns.
var errRefused, errNotSupported error = syscall.Errno(10061), syscall.Errno(10045) // WSAECONNREFUSED, WSAEOPNOTSUPP
