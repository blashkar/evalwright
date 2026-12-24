package netx

import (
	"errors"
	"syscall"
)

// wsaeconnrefused is Windows' own code for a refused connection, which is
// what a dial returns there; syscall.ECONNREFUSED doesn't match it.
const wsaeconnrefused = syscall.Errno(10061)

func isConnRefusedOS(err error) bool {
	return errors.Is(err, wsaeconnrefused)
}
