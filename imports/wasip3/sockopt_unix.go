//go:build unix

package wasip3

import "syscall"

func setHopLimit(rc syscall.RawConn, family uint32, v uint8) error {
	level, opt := syscall.IPPROTO_IP, syscall.IP_TTL
	if family == familyIPv6 {
		level, opt = syscall.IPPROTO_IPV6, syscall.IPV6_UNICAST_HOPS
	}
	var serr error
	if err := rc.Control(func(fd uintptr) { serr = syscall.SetsockoptInt(int(fd), level, opt, int(v)) }); err != nil {
		return err
	}
	return serr
}

var errHostDown error = syscall.EHOSTDOWN
