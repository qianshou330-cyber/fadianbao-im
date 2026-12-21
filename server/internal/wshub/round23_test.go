package wshub

import (
	"sync"
	"testing"
)

func TestRound23HubTotalConnsNoLeakOnKickAndDisconnect(t *testing.T) {
	h := NewHub(nil)
	h.SetConnLimits(100, 10, 5)

	newTestConn := func(uid, sess string) *ClientConn {
		cc := &ClientConn{
			UID:       uid,
			SessionID: sess,
			Platform:  "web",
			sendCh:    make(chan []byte, 16),
			done:      make(chan struct{}),
		}
		_, ok := h.registerConn(cc, []string{"g_r23"}, true)
		if !ok {
			t.Fatalf("registerConn rejected unexpectedly for %s/%s", uid, sess)
		}
		return cc
	}

	// 1. KickUser must decrement totalConns immediately AND subsequent unregisterConn must NOT double-decrement.
	c1 := newTestConn("u_a", "s1")
	c2 := newTestConn("u_a", "s2")
	if got := h.TotalConns(); got != 2 {
		t.Fatalf("expected TotalConns=2, got %d", got)
	}
	h.KickUser("u_a", "banned")
	if got := h.TotalConns(); got != 0 {
		t.Fatalf("expected TotalConns=0 after KickUser, got %d", got)
	}
	// Simulate ServeWSConn defer unregisterConn racing after KickUser.
	h.unregisterConn(c1)
	h.unregisterConn(c2)
	if got := h.TotalConns(); got != 0 {
		t.Fatalf("expected TotalConns=0 after post-kick unregisterConn, got %d", got)
	}

	// 2. KickSession decrements only the targeted session's tabs.
	c3 := newTestConn("u_b", "s1")
	c4 := newTestConn("u_b", "s1")
	c5 := newTestConn("u_b", "s2")
	if got := h.TotalConns(); got != 3 {
		t.Fatalf("expected TotalConns=3, got %d", got)
	}
	h.KickSession("u_b", "s1", "revoked")
	if got := h.TotalConns(); got != 1 {
		t.Fatalf("expected TotalConns=1 after KickSession(s1), got %d", got)
	}
	h.unregisterConn(c3)
	h.unregisterConn(c4)
	if got := h.TotalConns(); got != 1 {
		t.Fatalf("expected TotalConns=1 after post-KickSession unregister, got %d", got)
	}

	// 3. KickOtherSessions keeps only the specified session.
	c6 := newTestConn("u_b", "s3")
	if got := h.TotalConns(); got != 2 {
		t.Fatalf("expected TotalConns=2, got %d", got)
	}
	h.KickOtherSessions("u_b", "s2", "revoked_others")
	if got := h.TotalConns(); got != 1 {
		t.Fatalf("expected TotalConns=1 after KickOtherSessions(keep s2), got %d", got)
	}
	h.unregisterConn(c6)
	h.unregisterConn(c5)
	if got := h.TotalConns(); got != 0 {
		t.Fatalf("expected TotalConns=0 after final unregister, got %d", got)
	}

	// 4. High-concurrency kick + unregister stress test under -race: must end cleanly at 0 and never exhaust global cap.
	h.SetConnLimits(20, 20, 20)
	for round := 0; round < 30; round++ {
		conns := make([]*ClientConn, 0, 10)
		for i := 0; i < 10; i++ {
			conns = append(conns, newTestConn("u_stress", "s_stress"))
		}
		var wg sync.WaitGroup
		wg.Add(len(conns) + 1)
		go func() {
			defer wg.Done()
			h.KickUser("u_stress", "stress_kick")
		}()
		for _, c := range conns {
			cc := c
			go func() {
				defer wg.Done()
				h.unregisterConn(cc)
			}()
		}
		wg.Wait()
		if got := h.TotalConns(); got != 0 {
			t.Fatalf("round %d: expected TotalConns=0 after concurrent kick+unregister, got %d", round, got)
		}
	}
}
