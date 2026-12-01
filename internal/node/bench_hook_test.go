package node

import (
	"context"
	"net"
	"strconv"
	"testing"
	"time"

	"sbpanel/internal/pb"

	"github.com/sagernet/sing-box/adapter"
	M "github.com/sagernet/sing/common/metadata"
)

// nopConn is a connection that does nothing, so benchmarks measure the tracker hook only.
type nopConn struct{}

func (nopConn) Read([]byte) (int, error)         { return 0, nil }
func (nopConn) Write(p []byte) (int, error)      { return len(p), nil }
func (nopConn) Close() error                     { return nil }
func (nopConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (nopConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (nopConn) SetDeadline(time.Time) error      { return nil }
func (nopConn) SetReadDeadline(time.Time) error  { return nil }
func (nopConn) SetWriteDeadline(time.Time) error { return nil }

func hookMeta(user, inbound, ip string) adapter.InboundContext {
	return adapter.InboundContext{User: user, Inbound: inbound, Network: "tcp",
		Source: M.ParseSocksaddrHostPort(ip, 40000), Destination: M.ParseSocksaddrHostPort("example.com", 443)}
}

// hookCycle is what sing-box does per proxied connection: the routed hook, later the close.
func hookCycle(t *Tracker, m adapter.InboundContext) {
	c := t.RoutedConnection(context.Background(), nopConn{}, m, nil, nil)
	c.Close()
}

// fill opens n long-lived connections of other users, like a busy node.
func fill(t *Tracker, n int) {
	for i := 0; i < n; i++ {
		t.RoutedConnection(context.Background(), nopConn{}, hookMeta(strconv.Itoa(100+i%500), "main", "10.0."+strconv.Itoa(i/250%250)+"."+strconv.Itoa(i%250)), nil, nil)
	}
}

func benchHook(b *testing.B, ps []*pb.UserPolicy, busy int, parallel bool) {
	t := NewTracker()
	t.SetPolicies(ps)
	fill(t, busy)
	m := hookMeta("1", "main", "1.1.1.1")
	b.ReportAllocs()
	b.ResetTimer()
	if !parallel {
		for i := 0; i < b.N; i++ {
			hookCycle(t, m)
		}
		return
	}
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			hookCycle(t, m)
		}
	})
}

func BenchmarkHookNoLimit(b *testing.B) { benchHook(b, nil, 0, false) }
func BenchmarkHookDeviceLimit(b *testing.B) {
	benchHook(b, []*pb.UserPolicy{{User: "1", DeviceLimit: 5}}, 0, false)
}
func BenchmarkHookDeviceLimitBusy10k(b *testing.B) {
	benchHook(b, []*pb.UserPolicy{{User: "1", DeviceLimit: 5}}, 10000, false)
}
func BenchmarkHookDeviceLimitParallel(b *testing.B) {
	benchHook(b, []*pb.UserPolicy{{User: "1", DeviceLimit: 5}}, 10000, true)
}
