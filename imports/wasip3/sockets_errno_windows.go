package wasip3

import "syscall"

// sockErrnos maps what Winsock reports to wasi:sockets error-codes. Go's
// syscall names these errnos for unix only: on Windows the system's own
// WSA codes come back.
var sockErrnos = []struct {
	err  error
	code uint32
}{
	{syscall.Errno(10013), sockAccessDenied},       // WSAEACCES
	{syscall.Errno(10047), sockNotSupported},       // WSAEAFNOSUPPORT
	{syscall.Errno(10045), sockNotSupported},       // WSAEOPNOTSUPP
	{syscall.Errno(10042), sockNotSupported},       // WSAENOPROTOOPT
	{syscall.Errno(10022), sockInvalidArgument},    // WSAEINVAL
	{syscall.Errno(10055), sockOutOfMemory},        // WSAENOBUFS
	{syscall.Errno(10060), sockTimeout},            // WSAETIMEDOUT
	{syscall.Errno(10049), sockAddressNotBindable}, // WSAEADDRNOTAVAIL
	{syscall.Errno(10048), sockAddressInUse},       // WSAEADDRINUSE
	{syscall.Errno(10065), sockRemoteUnreachable},  // WSAEHOSTUNREACH
	{syscall.Errno(10064), sockRemoteUnreachable},  // WSAEHOSTDOWN
	{syscall.Errno(10051), sockRemoteUnreachable},  // WSAENETUNREACH
	{syscall.Errno(10050), sockRemoteUnreachable},  // WSAENETDOWN
	{syscall.Errno(10052), sockRemoteUnreachable},  // WSAENETRESET
	{syscall.Errno(10061), sockConnectionRefused},  // WSAECONNREFUSED
	{syscall.Errno(10054), sockConnectionReset},    // WSAECONNRESET
	{syscall.Errno(10053), sockConnectionAborted},  // WSAECONNABORTED
	{syscall.Errno(10040), sockDatagramTooLarge},   // WSAEMSGSIZE
}
