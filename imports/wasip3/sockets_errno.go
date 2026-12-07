//go:build !plan9 && !windows

package wasip3

import "syscall"

// sockErrnos maps what the system reports to wasi:sockets error-codes.
var sockErrnos = []struct {
	err  error
	code uint32
}{
	{syscall.EACCES, sockAccessDenied},
	{syscall.EPERM, sockAccessDenied},
	{syscall.EAFNOSUPPORT, sockNotSupported},
	{syscall.EOPNOTSUPP, sockNotSupported},
	{syscall.ENOPROTOOPT, sockNotSupported},
	{syscall.EINVAL, sockInvalidArgument},
	{syscall.ENOMEM, sockOutOfMemory},
	{syscall.ENOBUFS, sockOutOfMemory},
	{syscall.ETIMEDOUT, sockTimeout},
	{syscall.EADDRNOTAVAIL, sockAddressNotBindable},
	{syscall.EADDRINUSE, sockAddressInUse},
	{syscall.EHOSTUNREACH, sockRemoteUnreachable},
	{errHostDown, sockRemoteUnreachable},
	{syscall.ENETUNREACH, sockRemoteUnreachable},
	{syscall.ENETDOWN, sockRemoteUnreachable},
	{syscall.ECONNREFUSED, sockConnectionRefused},
	{syscall.EPIPE, sockConnectionBroken},
	{syscall.ECONNRESET, sockConnectionReset},
	{syscall.ECONNABORTED, sockConnectionAborted},
	{syscall.EMSGSIZE, sockDatagramTooLarge},
}
