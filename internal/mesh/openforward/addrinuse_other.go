//go:build !windows

package openforward

import "syscall"

// errAddrInUse is what listening on a port another program has fails with.
const errAddrInUse = syscall.EADDRINUSE
