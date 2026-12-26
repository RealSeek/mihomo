package dialer

import "golang.org/x/sys/windows"

func init() {
	// Winsock reports native error numbers, distinct from Go's POSIX errno values.
	routeErrors = append(routeErrors, windows.WSAENETUNREACH, windows.WSAEADDRNOTAVAIL,
		windows.WSAEAFNOSUPPORT, windows.WSAENETDOWN, windows.ERROR_NETWORK_UNREACHABLE)
}
