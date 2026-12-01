package node

import (
	"testing"

	"sbpanel/internal/pb"
)

// every limit at once: user devices + connections, two presets with both caps on the inbound
var allLimits = []*pb.UserPolicy{{User: "1", DeviceLimit: 5, ConnLimit: 100000, GroupLimits: []*pb.GroupDeviceLimit{
	{Id: "1", Inbounds: []string{"main", "b"}, DeviceLimit: 5, ConnLimit: 100000},
	{Id: "2", Inbounds: []string{"main"}, DeviceLimit: 5, ConnLimit: 100000}}}}

func BenchmarkHookAllLimits(b *testing.B)         { benchHook(b, allLimits, 0, false) }
func BenchmarkHookAllLimitsBusy10k(b *testing.B)  { benchHook(b, allLimits, 10000, false) }
func BenchmarkHookAllLimitsParallel(b *testing.B) { benchHook(b, allLimits, 10000, true) }
func BenchmarkHookConnLimitRefused(b *testing.B) {
	// at the cap: every new connection is refused (the abuse case)
	t := NewTracker()
	t.SetPolicies([]*pb.UserPolicy{{User: "1", ConnLimit: 1}})
	m := hookMeta("1", "main", "1.1.1.1")
	t.RoutedConnection(nil, nopConn{}, m, nil, nil)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		hookCycle(t, m)
	}
}
