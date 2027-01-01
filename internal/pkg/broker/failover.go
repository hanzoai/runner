package broker

import (
	"errors"
	"net"
	"syscall"
	"time"

	"github.com/valyala/fasthttp"
)

// Retry TCP establishment only. No request has been written, and the
// HostClient still performs TLS and certificate verification after dialing.
// In particular, never replay a registration after a lost reply.
func dialDuringFailover(addr string, timeout time.Duration) (net.Conn, error) {
	return connectFactory(addr, timeout, fasthttp.DialTimeout, time.Sleep)
}

func connectFactory(addr string, timeout time.Duration, dial fasthttp.DialFuncWithTimeout, sleep func(time.Duration)) (net.Conn, error) {
	if timeout <= 0 || timeout > 10*time.Second {
		timeout = 10 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for attempt := 0; ; attempt++ {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, fasthttp.ErrDialTimeout
		}
		conn, err := dial(addr, min(remaining, 2*time.Second))
		if err == nil || attempt >= 5 {
			return conn, err
		}
		var ne net.Error
		transient := errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, fasthttp.ErrDialTimeout) || (errors.As(err, &ne) && ne.Timeout())
		pause := time.Duration(1<<attempt) * 250 * time.Millisecond
		if !transient || time.Until(deadline) <= pause {
			return nil, err
		}
		sleep(pause)
	}
}
