package node

import (
	"context"
	"math/rand"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"sbpanel/internal/pb"

	"github.com/sagernet/sing-box/adapter"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

// nopPacketConn is a UDP session that does nothing.
type nopPacketConn struct{ N.PacketConn }

func (nopPacketConn) Close() error { return nil }

// Many goroutines open and close TCP connections and UDP sessions for a few users across
// inbounds while policies change underneath. Open connections must never exceed a cap that
// was in force when they were admitted, and every count must return to zero at the end.
func TestTrackerStress(t *testing.T) {
	tr := NewTracker()
	const userCap, homeCap = 20, 5
	policies := func(withHome bool) []*pb.UserPolicy {
		var ps []*pb.UserPolicy
		for u := 1; u <= 4; u++ {
			p := &pb.UserPolicy{User: strconv.Itoa(u), ConnLimit: userCap, DeviceLimit: 3, KickOldest: u%2 == 0}
			if withHome {
				p.GroupLimits = []*pb.GroupDeviceLimit{{Id: "9", Inbounds: []string{"home"}, ConnLimit: homeCap, DeviceLimit: 2}}
			}
			ps = append(ps, p)
		}
		return ps
	}
	tr.SetPolicies(policies(true))
	var stop atomic.Bool
	var maxUser, maxHome atomic.Int64
	var refused, admitted atomic.Int64
	// watcher: caps hold at every instant (home only checked while its limit is on)
	watchDone := make(chan struct{})
	homeOn := atomic.Bool{}
	homeOn.Store(true)
	go func() {
		defer close(watchDone)
		for !stop.Load() {
			tr.mu.Lock()
			for u := 1; u <= 4; u++ {
				if n := int64(tr.conns[strconv.Itoa(u)]); n > maxUser.Load() {
					maxUser.Store(n)
				}
				if homeOn.Load() {
					if n := int64(tr.conns[strconv.Itoa(u)+"\x009"]); n > maxHome.Load() {
						maxHome.Store(n)
					}
				}
			}
			tr.mu.Unlock()
		}
	}()
	var wg sync.WaitGroup
	for g := 0; g < 32; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			rnd := rand.New(rand.NewSource(int64(g)))
			var mine []interface{ Close() error }
			for i := 0; i < 3000; i++ {
				if len(mine) > 0 && rnd.Intn(2) == 0 {
					k := rnd.Intn(len(mine))
					mine[k].Close()
					mine = append(mine[:k], mine[k+1:]...)
					continue
				}
				in := []string{"home", "main", "other"}[rnd.Intn(3)]
				m := adapter.InboundContext{User: strconv.Itoa(1 + rnd.Intn(4)), Inbound: in,
					Source:      M.ParseSocksaddrHostPort("10.0.0."+strconv.Itoa(1+rnd.Intn(4)), 1000),
					Destination: M.ParseSocksaddrHostPort("example.com", 443)}
				var c interface{ Close() error }
				if rnd.Intn(4) == 0 {
					m.Network = "udp"
					c = tr.RoutedPacketConnection(context.Background(), nopPacketConn{}, m, nil, nil)
					if _, ok := c.(*trackedPacketConn); !ok {
						refused.Add(1)
						continue
					}
				} else {
					m.Network = "tcp"
					c = tr.RoutedConnection(context.Background(), nopConn{}, m, nil, nil)
					if _, ok := c.(*trackedConn); !ok {
						refused.Add(1)
						continue
					}
				}
				admitted.Add(1)
				mine = append(mine, c)
			}
			for _, c := range mine {
				c.Close()
			}
		}(g)
	}
	// policy churn while traffic flows: a preset attached and detached
	churn := make(chan struct{})
	go func() {
		defer close(churn)
		for i := 0; i < 200 && !stop.Load(); i++ {
			tr.SetPolicies(policies(i%2 == 0))
		}
	}()
	wg.Wait()
	<-churn
	stop.Store(true)
	<-watchDone
	// kicked (evicted) connections are closed by admit itself; everything else was closed above
	if maxUser.Load() > userCap {
		t.Errorf("user-wide open connections reached %d, cap %d", maxUser.Load(), userCap)
	}
	if maxHome.Load() > homeCap {
		t.Errorf("preset open connections reached %d, cap %d", maxHome.Load(), homeCap)
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if len(tr.active) != 0 || len(tr.conns) != 0 || len(tr.ips) != 0 {
		t.Fatalf("leaked: %d active, conns %v, ips %d slots", len(tr.active), tr.conns, len(tr.ips))
	}
	t.Logf("admitted %d, refused %d, peak per user %d, peak on the preset %d", admitted.Load(), refused.Load(), maxUser.Load(), maxHome.Load())
	if refused.Load() == 0 || admitted.Load() == 0 {
		t.Fatal("the caps were never exercised")
	}
}
