package proc

import (
	"fmt"
	"math/rand/v2"
	"net"
)

// Reserve listens on a free local port that an app can take over later. The port
// is outside the ranges from which Linux, macOS and Windows pick the ports of
// outgoing connections; otherwise one of those could get it before the app does.
func Reserve() (net.Listener, error) {
	for range 100 {
		if l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", 20000+rand.IntN(10000))); err == nil {
			return l, nil
		}
	}
	return net.Listen("tcp", "127.0.0.1:0")
}
