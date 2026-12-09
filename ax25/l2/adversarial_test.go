package l2

// Adversarial / fuzz coverage for the connected-mode state machine, built after
// the 2026-11-24 W8HHF-10 wedge: a deaf peer ("Len", KF8EJA) hammered the gateway
// with repeated SABM/SABME and the table piled up sessions instead of tearing
// them down, until RMS's streams were exhausted and it went deaf to everyone.
//
// The guarantees enforced here:
//   1. No panic under any frame torrent.
//   2. Per peer, live sessions (Connected minus Disconnected) stay in {0,1} —
//      a reconnect must tear the old session down, never stack a new one.
//   3. The table never exceeds maxConnections.
//   4. ZERO ZOMBIES: once the noise stops and time advances, every connection is
//      reaped (table drains to 0) and every Connected is matched by a Disconnected.
//
// If any of these fail the gateway can be wedged by a single misbehaving station,
// which is exactly what happened.

import (
	"fmt"
	"testing"
	"time"

	"github.com/ben-kuhn/tncd/v2/ax25"
)

// advSim drives frames at the table from up to N peers and tracks per-peer
// session accounting so the invariants above can be checked after every step.
type advSim struct {
	t      *Table
	clk    *fakeClock
	conn   map[string]int   // Connected indications per remote
	disc   map[string]int   // Disconnected indications per remote
	peerNS map[string]uint8 // next N(S) a peer will use for an I-frame
	banner bool             // model RMS: push a banner on every incoming Connected
}

const simLocal = "W8HHF-10"

// call maps a peer index to a valid, distinct AX.25 callsign. Peer 0 is Len.
func simCall(peer int) string {
	if peer == 0 {
		return "LEN"
	}
	return fmt.Sprintf("P%d", peer)
}

func newAdvSim(banner bool) *advSim {
	clk := newFakeClock()
	s := &advSim{
		clk:    clk,
		conn:   map[string]int{},
		disc:   map[string]int{},
		peerNS: map[string]uint8{},
		banner: banner,
	}
	params := DeriveParams(1200, 3, 10, 180)
	params.AX25Version = 22 // accept SABME, so the SABME<->SABM flip path is live
	s.t = NewTable(clk, Hooks{SendAX25: func(int, *ax25.Frame) {}}, []PortParams{params, params})
	h := s.t.Hooks()
	h.Connected = func(c *Conn, _ bool) {
		s.conn[c.Remote]++
		// The bridge assigns an owning client on every incoming connect; model
		// that, or signalReplacedSession (guarded on Owner != nil) can't tear a
		// replaced session down.
		c.Owner = s
		if s.banner && c.State == Connected {
			// A real RMS answers a connect with the [WL2K-...] banner. These
			// unacked I-frames arm T1, so a dead peer is reaped even with T3 long.
			s.t.SendData(c, 0xF0, []byte("[WL2K-5.0-B2FWIHJM$]\r"))
		}
	}
	h.Disconnected = func(c *Conn) { s.disc[c.Remote]++ }
	return s
}

func (s *advSim) send(typ ax25.FrameType, peer int, opts ...func(*ax25.Frame)) {
	s.t.OnFrame(0, mkFrame(typ, simCall(peer), simLocal, opts...))
}

// step applies one scripted action for the fuzzer's byte stream.
func (s *advSim) step(act, peer int) {
	switch act {
	case 0:
		s.send(ax25.SABM, peer, pf)
	case 1:
		s.send(ax25.SABME, peer, pf)
	case 2:
		s.send(ax25.DISC, peer, pf)
	case 3:
		s.send(ax25.UA, peer, resp, pf)
	case 4:
		s.send(ax25.DM, peer, resp, pf)
	case 5: // peer delivers data (advances our recvSeq → a genuine reconnect later)
		call := simCall(peer)
		n := s.peerNS[call]
		s.send(ax25.I, peer, ns(n), nr(0), info([]byte("x")))
		s.peerNS[call] = (n + 1) & 7
	case 6: // peer acks whatever we've sent
		var nrv uint8
		if c := s.t.Get(0, simLocal, simCall(peer)); c != nil {
			nrv = c.sendSeq
		}
		s.send(ax25.RR, peer, resp, nr(nrv))
	case 7:
		s.clk.advance(2 * time.Second)
	default:
		s.clk.advance(20 * time.Second)
	}
}

// checkInvariants enforces guarantees 2 and 3 at any point mid-run.
func (s *advSim) checkInvariants(t *testing.T) {
	t.Helper()
	if n := len(s.t.conns); n > maxConnections {
		t.Fatalf("connection table overflow: %d > cap %d", n, maxConnections)
	}
	for peer, nc := range s.conn {
		live := nc - s.disc[peer]
		if live < 0 || live > 1 {
			t.Fatalf("peer %s has %d live sessions (connected=%d disconnected=%d) — sessions are stacking, not tearing down",
				peer, live, nc, s.disc[peer])
		}
	}
}

// drainAndAssert stops all input, lets time run, and enforces guarantee 4:
// everything must be reaped and balanced. A leftover conn is a zombie.
func (s *advSim) drainAndAssert(t *testing.T) {
	t.Helper()
	for i := 0; i < 400; i++ { // 400 * 10s = ~66 min of quiet; reapers are seconds
		s.clk.advance(10 * time.Second)
	}
	if n := len(s.t.conns); n != 0 {
		var keys []string
		for k, c := range s.t.conns {
			keys = append(keys, fmt.Sprintf("%s/%s(%s)", k.local, k.remote, c.State))
		}
		t.Fatalf("ZOMBIE: %d connection(s) survived quiescence, never torn down: %v", n, keys)
	}
	for peer, nc := range s.conn {
		if nc != s.disc[peer] {
			t.Fatalf("peer %s unbalanced after drain: connected=%d disconnected=%d (a session leaked)",
				peer, nc, s.disc[peer])
		}
	}
}

// --- The showcase: a deaf Len who will not give up -------------------------

// TestVirtualLenNeverPilesUp models KF8EJA on 2026-11-24: deaf (never acks, never
// delivers a frame) and relentless, flipping SABME<->SABM every 4s for ten
// minutes. The one Len session must never multiply, the re-indication churn must
// stay far below one-per-SABM, and when he finally shuts up it must all drain.
func TestVirtualLenNeverPilesUp(t *testing.T) {
	s := newAdvSim(true)
	const flips = 150 // 150 * 4s = 10 minutes of hammering
	for i := 0; i < flips; i++ {
		if i%2 == 0 {
			s.send(ax25.SABME, 0, pf)
		} else {
			s.send(ax25.SABM, 0, pf) // v2.2 -> v2.0 fallback, recvSeq still 0
		}
		s.checkInvariants(t)
		if n := len(s.t.conns); n > 1 {
			t.Fatalf("Len piled up %d connections during the storm", n)
		}
		s.clk.advance(4 * time.Second)
		s.checkInvariants(t)
	}
	// The pre-fix bug re-indicated a B2F session on essentially every flip
	// (~150). Reaping at N2 bounds it to roughly flips/N2.
	if got := s.conn["LEN"]; got > 25 {
		t.Fatalf("Len re-indicated %d sessions over %d SABMs — that is the session-churn bug",
			got, flips)
	}
	s.drainAndAssert(t)
}

// TestVirtualLenPureSABMStorm: same but Len never leaves v2.0 (pure SABM flood).
func TestVirtualLenPureSABMStorm(t *testing.T) {
	s := newAdvSim(true)
	for i := 0; i < 200; i++ {
		s.send(ax25.SABM, 0, pf)
		s.checkInvariants(t)
		if n := len(s.t.conns); n > 1 {
			t.Fatalf("pure-SABM storm piled up %d connections", n)
		}
		s.clk.advance(4 * time.Second)
	}
	s.drainAndAssert(t)
}

// --- Table-driven rotten scenarios -----------------------------------------

func TestAdversarialScenarios(t *testing.T) {
	type scen struct {
		name string
		run  func(s *advSim, t *testing.T)
	}
	scens := []scen{
		{"SABME-then-SABM-flip-no-data", func(s *advSim, t *testing.T) {
			// The exact defeat of the old modulo-gated dedup: connect v2.2, never
			// hear UA, retry as v2.0. recvSeq stays 0 throughout → must stay ONE
			// session, no churn.
			s.send(ax25.SABME, 0, pf)
			s.checkInvariants(t)
			for i := 0; i < 8; i++ {
				s.send(ax25.SABM, 0, pf)
				s.checkInvariants(t)
				if n := len(s.t.conns); n != 1 {
					t.Fatalf("flip produced %d conns, want 1", n)
				}
			}
			if s.conn["LEN"] != 1 {
				t.Fatalf("flip re-indicated %d times, want 1 (no data moved)", s.conn["LEN"])
			}
		}},
		{"genuine-reconnect-after-data-tears-down-old", func(s *advSim, t *testing.T) {
			s.send(ax25.SABM, 0, pf)                            // connect
			s.send(ax25.I, 0, ns(0), nr(0), info([]byte("hi"))) // real data: recvSeq -> 1
			before := s.disc["LEN"]
			s.send(ax25.SABM, 0, pf) // reconnect AFTER data → replace, not stack
			s.checkInvariants(t)
			if s.disc["LEN"] <= before {
				t.Fatalf("genuine reconnect did not tear down the old session")
			}
			if live := s.conn["LEN"] - s.disc["LEN"]; live != 1 {
				t.Fatalf("after replace, live=%d want 1", live)
			}
		}},
		{"disc-tears-down", func(s *advSim, t *testing.T) {
			s.send(ax25.SABM, 0, pf)
			s.send(ax25.DISC, 0, pf)
			if n := len(s.t.conns); n != 0 {
				t.Fatalf("DISC left %d conns, want 0", n)
			}
			if s.conn["LEN"] != s.disc["LEN"] {
				t.Fatalf("DISC unbalanced: c=%d d=%d", s.conn["LEN"], s.disc["LEN"])
			}
		}},
		{"garbage-frames-create-nothing", func(s *advSim, t *testing.T) {
			// U/S/I frames for a peer we have no connection with must not conjure
			// a table entry (or panic).
			for _, typ := range []ax25.FrameType{ax25.UA, ax25.DM, ax25.RR, ax25.I, ax25.DISC, ax25.FRMR} {
				s.send(typ, 3, resp, nr(0), ns(0))
			}
			if n := len(s.t.conns); n != 0 {
				t.Fatalf("garbage frames created %d conns, want 0", n)
			}
		}},
		{"many-deaf-peers-respect-cap", func(s *advSim, t *testing.T) {
			// 100 distinct deaf peers (> maxConnections=64) hammer SABM. The table
			// must cap, never overflow, never panic — and drain afterward.
			for round := 0; round < 20; round++ {
				for p := 1; p <= 100; p++ {
					s.send(ax25.SABM, p, pf)
					if n := len(s.t.conns); n > maxConnections {
						t.Fatalf("overflow: %d conns", n)
					}
				}
				s.clk.advance(5 * time.Second)
				s.checkInvariants(t)
			}
		}},
		{"interleaved-partial-handshakes", func(s *advSim, t *testing.T) {
			for p := 0; p < 6; p++ {
				s.send(ax25.SABM, p, pf)
				if p%2 == 0 {
					s.send(ax25.I, p, ns(0), nr(0), info([]byte("x")))
				}
				s.send(ax25.SABME, p, pf) // flip
				s.clk.advance(3 * time.Second)
				s.checkInvariants(t)
			}
		}},
		{"connect-ack-complete-then-silent", func(s *advSim, t *testing.T) {
			// A well-behaved connect that then goes silent still must be reaped by
			// T3/T1, not linger forever.
			s.send(ax25.SABM, 0, pf)
			if c := s.t.Get(0, simLocal, "LEN"); c != nil {
				s.send(ax25.RR, 0, resp, nr(c.sendSeq)) // ack the banner
			}
			s.checkInvariants(t)
		}},
	}
	for _, sc := range scens {
		t.Run(sc.name, func(t *testing.T) {
			s := newAdvSim(true)
			sc.run(s, t)
			s.drainAndAssert(t) // every scenario must end with zero zombies
		})
	}
}

// --- The fuzzer ------------------------------------------------------------

// FuzzL2StateMachine throws arbitrary action streams (across 6 peers, with and
// without an RMS banner) at the table and enforces all four guarantees. Run:
//
//	go test ./ax25/l2 -run x -fuzz FuzzL2StateMachine -fuzztime 60s
func FuzzL2StateMachine(f *testing.F) {
	// Seeds: the known-bad patterns.
	f.Add([]byte{0x08, 0x00, 0x08, 0x00, 0x08, 0x00}, true) // SABME/SABM flip storm
	f.Add([]byte{0x00, 0x00, 0x00, 0x00, 0x00, 0x00}, true) // pure SABM storm
	f.Add([]byte{0x00, 0x2b, 0x00, 0x2b, 0x10, 0x3f}, true) // connect, data, reconnect, advance
	f.Add([]byte{0x00, 0x08, 0x10, 0x18, 0x20, 0x28, 0x30}, false)
	f.Fuzz(func(t *testing.T, data []byte, banner bool) {
		s := newAdvSim(banner)
		for _, b := range data {
			act := int(b>>3) & 0x0f // 0..15
			peer := int(b & 0x07)   // 0..7
			s.step(act, peer)
			s.checkInvariants(t)
		}
		s.drainAndAssert(t)
	})
}
