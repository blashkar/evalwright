// Package netx holds network helpers shared by evalwright's HTTP clients.
package netx

import (
	"errors"
	"syscall"
)

// IsConnRefused reports whether err means that nothing listens at the
// address dialled, so the server isn't running there.
func IsConnRefused(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) || isConnRefusedOS(err)
}
