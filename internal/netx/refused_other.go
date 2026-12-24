//go:build !windows

package netx

func isConnRefusedOS(error) bool { return false }
