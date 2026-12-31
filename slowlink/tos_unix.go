//go:build unix

package slowlink

import "syscall"

// markLowPriority sets DSCP CS1 (lower effort). It only has an effect where
// routers on the path are configured to honour it.
func markLowPriority(network, _ string, c syscall.RawConn) error {
	return c.Control(func(fd uintptr) {
		if network == "tcp6" {
			_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IPV6, syscall.IPV6_TCLASS, 0x20)
			return
		}
		_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, syscall.IP_TOS, 0x20)
	})
}
