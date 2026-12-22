//go:build !unix

package lexq

import "net"

// arrived does not look on these systems. The watch over an unused connection does, once it has
// begun.
func arrived(net.Conn) bool { return false }
