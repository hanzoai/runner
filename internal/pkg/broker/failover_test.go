package broker

import (
	"errors"
	"net"
	"syscall"
	"testing"
	"time"
)

func TestConnectFactory(t *testing.T) {
	for _, tc := range []struct {
		name             string
		fail             error
		recoverAt, tries int
		budget           time.Duration
	}{
		{"writer election", syscall.ECONNREFUSED, 3, 3, 10 * time.Second},
		{"route convergence", syscall.EHOSTUNREACH, 2, 2, time.Second},
		{"bounded", syscall.ECONNREFUSED, 0, 6, 10 * time.Second},
		{"caller deadline", syscall.ECONNREFUSED, 0, 1, 100 * time.Millisecond},
		{"permanent", errors.New("not allowed"), 0, 1, time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls, waits := 0, 0
			conn, err := connectFactory("factory", tc.budget, func(addr string, d time.Duration) (net.Conn, error) {
				calls++
				if addr != "factory" || d <= 0 || d > tc.budget || d > 2*time.Second {
					t.Fatal(addr, d)
				}
				if calls == tc.recoverAt {
					a, b := net.Pipe()
					b.Close()
					return a, nil
				}
				return nil, tc.fail
			}, func(time.Duration) { waits++ })
			if conn != nil {
				conn.Close()
			}
			if calls != tc.tries || waits != calls-1 || (err == nil) != (tc.recoverAt > 0) {
				t.Fatal(calls, waits, err)
			}
		})
	}
}
