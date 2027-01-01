//go:build unix

package registry_test

import "syscall"

// setRcvBuf sets a socket's receive buffer; see smallRcvBufDialer.
func setRcvBuf(fd uintptr, n int) error {
	return syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, n)
}
