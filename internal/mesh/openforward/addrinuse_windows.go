package openforward

import "golang.org/x/sys/windows"

// errAddrInUse is what listening on a port another program has fails with.
// syscall.EADDRINUSE is a number of Go's own here, which no socket gives.
const errAddrInUse = windows.WSAEADDRINUSE
