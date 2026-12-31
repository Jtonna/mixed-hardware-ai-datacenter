package launch

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"
)

// errSelfConnect: the connection's two ends are the same socket.
var errSelfConnect = errors.New("connected to itself: nothing listens on the port")

// dialOther dials addr and refuses a connection to itself, which the kernel
// makes when nothing listens on a port of this machine and the connection
// got that same port as its source. It is closed at once and counts as not
// ready.
//
// This is only the second guard. Closing such a connection leaves the port
// in TIME_WAIT for a minute (measured on Linux: 60 s), and nothing can listen
// on it meanwhile, with SO_REUSEADDR or without. What keeps the port free is
// that the readiness check does not dial before something listens
// (Manager.mayListen).
func dialOther(ctx context.Context, d net.Dialer, network, addr string) (net.Conn, error) {
	c, err := d.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	if c.LocalAddr().String() == c.RemoteAddr().String() {
		c.Close()
		return nil, errSelfConnect
	}
	return c, nil
}

// ReadyTransport is http.DefaultTransport with dialOther, for the health
// checks of launches on this machine.
var ReadyTransport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	d := net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second} // as DefaultTransport's
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return dialOther(ctx, d, network, addr)
	}
	return t
}()
