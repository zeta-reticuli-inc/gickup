//go:build !unix

package slowlink

import "syscall"

func markLowPriority(_, _ string, _ syscall.RawConn) error { return nil }
