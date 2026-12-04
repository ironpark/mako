package shim

import "errors"

// ExecRingSize is the 64 KiB RAM ring capacity used for --mode exec stderr.
const ExecRingSize = 64 << 10

var errExecUnsupported = errors.New("shim: operation unsupported in exec mode")
