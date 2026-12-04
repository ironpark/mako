package core

import "errors"

// ExecRingSize is the 64 KiB RAM ring capacity used for --mode exec stderr.
const ExecRingSize = 64 << 10

var errExecUnsupported = errors.New("core: operation unsupported in exec mode")
