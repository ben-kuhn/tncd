package l2

import (
	"testing"
	"time"

	"github.com/ben-kuhn/tncd/v2/ax25"
)

func TestConnectSendsSABM(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	c, err := tbl.Connect(0, "KU0HN-10", "N0CALL-2", nil)
	if err != nil || c.State != Connecting {
		t.Fatalf("state=%v err=%v", c.State, err)
	}
	if len(rec.sent) != 1 || rec.sent[0].Type != ax25.SABM ||
		!rec.sent[0].PF || !rec.sent[0].Command {
		t.Fatalf("sent = %+v", rec.sent)
	}
}

func TestUACompletesConnect(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	c, _ := tbl.Connect(0, "KU0HN-10", "N0CALL-2", nil)
	tbl.OnFrame(0, mkFrame(ax25.UA, "N0CALL-2", "KU0HN-10", pf, resp))
	if c.State != Connected {
		t.Fatalf("state = %v", c.State)
	}
	if len(rec.connected) != 1 || rec.connected[0] != "N0CALL-2:outgoing" {
		t.Fatalf("connected = %v", rec.connected)
	}
}

func TestDMWhileConnectingFails(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	tbl.Connect(0, "KU0HN-10", "N0CALL-2", nil)
	tbl.OnFrame(0, mkFrame(ax25.DM, "N0CALL-2", "KU0HN-10", pf, resp))
	if rec.failed != 1 || tbl.Get(0, "KU0HN-10", "N0CALL-2") != nil {
		t.Fatalf("failed=%d", rec.failed)
	}
}

func TestSABMRetransmitAndN2GiveUp(t *testing.T) {
	tbl, rec, clk := newHarness(1200)
	tbl.Connect(0, "KU0HN-10", "N0CALL-2", nil)
	for i := 0; i < 11; i++ { // N2=10 retries then give up
		clk.advance(120 * time.Second)
	}
	if rec.failed != 1 {
		t.Fatalf("failed = %d, want 1 after N2 exhaustion", rec.failed)
	}
	// 1 initial + 10 retransmits
	sabms := 0
	for _, f := range rec.sent {
		if f.Type == ax25.SABM {
			sabms++
		}
	}
	if sabms != 11 {
		t.Fatalf("SABMs = %d, want 11", sabms)
	}
}

func TestIncomingSABMAccepted(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	tbl.OnFrame(0, mkFrame(ax25.SABM, "N0CALL-2", "KU0HN-10", pf))
	c := tbl.Get(0, "KU0HN-10", "N0CALL-2")
	if c == nil || c.State != Connected {
		t.Fatalf("conn = %+v", c)
	}
	if len(rec.sent) != 1 || rec.sent[0].Type != ax25.UA || !rec.sent[0].PF ||
		rec.sent[0].Command {
		t.Fatalf("response = %+v", rec.sent)
	}
	if rec.connected[0] != "N0CALL-2:incoming" {
		t.Fatalf("connected = %v", rec.connected)
	}
}

func TestSABMEGetsDM(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	tbl.OnFrame(0, mkFrame(ax25.SABME, "N0CALL-2", "KU0HN-10", pf))
	if len(rec.sent) != 1 || rec.sent[0].Type != ax25.DM || !rec.sent[0].PF {
		t.Fatalf("response = %+v", rec.sent)
	}
	if tbl.Get(0, "KU0HN-10", "N0CALL-2") != nil {
		t.Fatal("SABME must not create a connection")
	}
}

func TestRemoteDISC(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	tbl.OnFrame(0, mkFrame(ax25.SABM, "N0CALL-2", "KU0HN-10", pf))
	tbl.OnFrame(0, mkFrame(ax25.DISC, "N0CALL-2", "KU0HN-10", pf))
	last := rec.sent[len(rec.sent)-1]
	if last.Type != ax25.UA || rec.disconnected != 1 ||
		tbl.Get(0, "KU0HN-10", "N0CALL-2") != nil {
		t.Fatalf("last=%+v disc=%d", last, rec.disconnected)
	}
}

func TestDISCWithoutConnGetsDM(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	tbl.OnFrame(0, mkFrame(ax25.DISC, "N0CALL-2", "KU0HN-10", pf))
	if len(rec.sent) != 1 || rec.sent[0].Type != ax25.DM {
		t.Fatalf("response = %+v", rec.sent)
	}
}

func TestOverheardSABMOnOtherPortDropped(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	tbl.OnFrame(0, mkFrame(ax25.SABM, "N0CALL-2", "KU0HN-10", pf))
	n := len(rec.sent)
	tbl.OnFrame(1, mkFrame(ax25.SABM, "N0CALL-2", "KU0HN-10", pf)) // same pair, port 1
	if len(rec.sent) != n {
		t.Fatal("overheard SABM must be dropped silently")
	}
	if tbl.Get(1, "KU0HN-10", "N0CALL-2") != nil {
		t.Fatal("phantom connection created")
	}
}

func TestFRMRResetsConnection(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	tbl.OnFrame(0, mkFrame(ax25.SABM, "N0CALL-2", "KU0HN-10", pf))
	tbl.OnFrame(0, mkFrame(ax25.FRMR, "N0CALL-2", "KU0HN-10", resp))
	c := tbl.Get(0, "KU0HN-10", "N0CALL-2")
	if c.State != Connecting {
		t.Fatalf("state = %v, want Connecting", c.State)
	}
	last := rec.sent[len(rec.sent)-1]
	if last.Type != ax25.SABM {
		t.Fatalf("last = %+v, want fresh SABM", last)
	}
}

// TestStaleTimerExpiryIgnored verifies that each advance() fires exactly one
// T1 expiry per period — no double-fire from a stale cancelled timer (I4).
// In the real engine, a timer closure that raced with Cancel could still post
// to the loop; the c.t1 == self guard prevents it from doing anything. Under
// the fake clock, cancelled timers are already skipped, so this test validates
// the invariant (each T1 period fires exactly one retransmit).
func TestStaleTimerExpiryIgnored(t *testing.T) {
	tbl, rec, clk := newHarness(1200)
	_, err := tbl.Connect(0, "KU0HN-10", "N0CALL-2", nil)
	if err != nil {
		t.Fatal(err)
	}
	c := tbl.Get(0, "KU0HN-10", "N0CALL-2")

	// Advance T1 once → one retransmit (initial SABM already sent).
	pollsBefore := c.t1Polls
	clk.advance(120 * time.Second) // well past T1 at 1200 baud (~4.7s)
	if c.t1Polls != pollsBefore+1 {
		t.Fatalf("t1Polls after one T1 expiry = %d, want %d", c.t1Polls, pollsBefore+1)
	}

	// Advance T1 again → second retransmit only.
	clk.advance(120 * time.Second)
	if c.t1Polls != pollsBefore+2 {
		t.Fatalf("t1Polls after two T1 expiries = %d, want %d", c.t1Polls, pollsBefore+2)
	}

	// Each T1 expiry in Connecting state sends exactly one SABM.
	// Initial SABM + 2 retransmits = 3 total. If a stale timer double-fired,
	// we'd see more.
	sabms := 0
	for _, f := range rec.sent {
		if f.Type == ax25.SABM {
			sabms++
		}
	}
	if sabms != 3 {
		t.Fatalf("SABMs = %d, want 3 (initial + 2 retransmits)", sabms)
	}
}

// TestRemovedConnTimerIgnored verifies that timers cancelled when a connection
// is removed do not fire any frames afterward (I4 — removed-conn invariant).
// The c.t3 == self guard in startT3 ensures this even under real-timer races.
func TestRemovedConnTimerIgnored(t *testing.T) {
	tbl, rec, clk := newHarness(1200)
	// Establish a Connected state via incoming SABM (T3 starts after OnFrame).
	tbl.OnFrame(0, mkFrame(ax25.SABM, "N0CALL-2", "KU0HN-10", pf))
	c := tbl.Get(0, "KU0HN-10", "N0CALL-2")
	if c == nil || c.State != Connected {
		t.Fatal("connection not established")
	}

	framesBefore := len(rec.sent)

	// Remove the connection while T3 is armed.
	tbl.remove(0, "KU0HN-10", "N0CALL-2")

	// Advance past T3 (180 s by default at 1200 baud).
	clk.advance(200 * time.Second)

	// No frames should have been sent from the stale T3 expiry.
	if got := len(rec.sent); got != framesBefore {
		t.Fatalf("stale T3 sent %d unexpected frame(s) after conn removed", got-framesBefore)
	}
}

func setV22(tbl *Table, port int) {
	tbl.params[port].AX25Version = 22
}

func TestConnectSendsSABMEOnV22(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	setV22(tbl, 0)
	c, _ := tbl.Connect(0, "KU0HN-10", "N0CALL-2", nil)
	if c.modulo != 128 {
		t.Fatalf("modulo = %d, want 128", c.modulo)
	}
	if len(rec.sent) != 1 || rec.sent[0].Type != ax25.SABME {
		t.Fatalf("sent = %+v, want one SABME", rec.sent)
	}
}

func TestIncomingSABMEAcceptedOnV22(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	setV22(tbl, 0)
	tbl.OnFrame(0, mkFrame(ax25.SABME, "N0CALL-2", "KU0HN-10", pf))
	c := tbl.Get(0, "KU0HN-10", "N0CALL-2")
	if c == nil || c.State != Connected || c.modulo != 128 {
		t.Fatalf("conn = %+v", c)
	}
	if len(rec.sent) != 1 || rec.sent[0].Type != ax25.UA {
		t.Fatalf("sent = %+v, want UA", rec.sent)
	}
}

func TestIncomingSABMERejectedOnV20(t *testing.T) {
	tbl, rec, _ := newHarness(1200) // AX25Version stays 0 (== 2.0 only)
	tbl.OnFrame(0, mkFrame(ax25.SABME, "N0CALL-2", "KU0HN-10", pf))
	if tbl.Get(0, "KU0HN-10", "N0CALL-2") != nil {
		t.Fatal("no conn should be created on a 2.0 port")
	}
	if len(rec.sent) != 1 || rec.sent[0].Type != ax25.DM {
		t.Fatalf("sent = %+v, want DM", rec.sent)
	}
}

func TestFallbackOnDM(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	setV22(tbl, 0)
	c, _ := tbl.Connect(0, "KU0HN-10", "N0CALL-2", nil) // sends SABME
	tbl.OnFrame(0, mkFrame(ax25.DM, "N0CALL-2", "KU0HN-10", pf, resp))
	if c.State != Connecting || c.modulo != 8 || !c.triedFallback {
		t.Fatalf("after DM: state=%v modulo=%d triedFallback=%v", c.State, c.modulo, c.triedFallback)
	}
	// Last sent frame is a SABM (the fallback).
	last := rec.sent[len(rec.sent)-1]
	if last.Type != ax25.SABM {
		t.Fatalf("fallback frame = %s, want SABM", last.Type)
	}
}

func TestFallbackOnTimeoutAtMaxV22(t *testing.T) {
	tbl, rec, clk := newHarness(1200)
	setV22(tbl, 0)
	c, _ := tbl.Connect(0, "KU0HN-10", "N0CALL-2", nil) // SABME #1
	// N2Retry=10 → maxV22=3. Expiries 1,2 resend SABME; expiry 3 downgrades.
	for i := 0; i < 3; i++ {
		clk.advance(65 * time.Second) // exceed T1 (with backoff)
	}
	if c.modulo != 8 {
		t.Fatalf("modulo = %d after 3 timeouts, want 8", c.modulo)
	}
	sabmeCount, sabmCount := 0, 0
	for _, f := range rec.sent {
		switch f.Type {
		case ax25.SABME:
			sabmeCount++
		case ax25.SABM:
			sabmCount++
		}
	}
	if sabmeCount != 3 {
		t.Fatalf("SABME count = %d, want 3", sabmeCount)
	}
	if sabmCount != 1 {
		t.Fatalf("SABM count = %d, want exactly 1 after fallback", sabmCount)
	}
}

func TestModuloForDefaultsTo8(t *testing.T) {
	tbl, _, _ := newHarness(1200)
	if m := tbl.ModuloFor(0, "KU0HN-10", "N0CALL-2"); m != 8 {
		t.Fatalf("ModuloFor with no conn = %d, want 8", m)
	}
	c, _ := tbl.Connect(0, "KU0HN-10", "N0CALL-2", nil)
	c.modulo = 128
	if m := tbl.ModuloFor(0, "KU0HN-10", "N0CALL-2"); m != 128 {
		t.Fatalf("ModuloFor = %d, want 128", m)
	}
}

func TestReceivedSREJRetransmitsOneFrame(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	setV22(tbl, 0)
	tbl.params[0].MaxWindow = 7 // ensure all 4 I-frames transmit before SREJ arrives
	// Establish outgoing mod-128 link.
	c, _ := tbl.Connect(0, "KU0HN-10", "N0CALL-2", nil) // SABME
	tbl.OnFrame(0, mkFrame(ax25.UA, "N0CALL-2", "KU0HN-10", pf, resp))
	rec.sent = nil

	// Queue 4 I-frames (N(S) 0..3).
	for i := 0; i < 4; i++ {
		tbl.SendData(c, 0xF0, []byte{byte('A' + i)})
	}
	rec.sent = nil

	// Peer SREJs frame 1 (F=0: no ack implied), requesting only frame 1.
	srej := mkFrame(ax25.SREJ, "N0CALL-2", "KU0HN-10", resp, nr(1))
	tbl.OnFrame(0, srej)

	// Exactly one I-frame retransmitted, and it is N(S)=1.
	var iframes []*ax25.Frame
	for _, f := range rec.sent {
		if f.Type == ax25.I {
			iframes = append(iframes, f)
		}
	}
	if len(iframes) != 1 || iframes[0].NS != 1 {
		t.Fatalf("SREJ retransmit = %d frames, first NS=%v; want exactly frame 1", len(iframes), iframes)
	}
}

func TestXIDCommandGetsResponse(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	setV22(tbl, 0)
	// Establish an incoming mod-128 link first.
	tbl.OnFrame(0, mkFrame(ax25.SABME, "N0CALL-2", "KU0HN-10", pf))
	rec.sent = nil

	// Peer's XID command: modulo 128, SREJ single, N1 256, window 7.
	cmd := ax25.XIDParams{Modulo: 128, SREJ: ax25.SREJSingle, IFieldLenRxBytes: 256, WindowRx: 7}
	xf := mkFrame(ax25.XID, "N0CALL-2", "KU0HN-10", pf)
	xf.Info = cmd.Encode(true)
	tbl.OnFrame(0, xf)

	if len(rec.sent) != 1 || rec.sent[0].Type != ax25.XID {
		t.Fatalf("sent = %+v, want one XID response", rec.sent)
	}
	got, err := ax25.ParseXID(rec.sent[0].Info)
	if err != nil {
		t.Fatal(err)
	}
	if got.SREJ != ax25.SREJNone {
		t.Errorf("SREJ = %v, want none (must suppress Direwolf SREJ)", got.SREJ)
	}
	if got.Modulo != 128 || got.IFieldLenRxBytes != 256 {
		t.Errorf("params = %+v", got)
	}
	if got.WindowRx != 3 { // min(7, MaxWindow=3)
		t.Errorf("window = %d, want 3", got.WindowRx)
	}
}

// TestConnectResetsTriedFallback verifies that calling Connect on a reused Conn
// resets triedFallback so that a fresh v2.2 attempt can still downgrade to SABM
// if needed. getOrCreate returns the same Conn object on reconnect, so the reset
// must happen inside Connect itself.
func TestConnectResetsTriedFallback(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	setV22(tbl, 0)

	// First connect — sends SABME; force DM fallback so triedFallback becomes true.
	c, _ := tbl.Connect(0, "KU0HN-10", "N0CALL-2", nil)
	tbl.OnFrame(0, mkFrame(ax25.DM, "N0CALL-2", "KU0HN-10", pf, resp))
	if !c.triedFallback || c.modulo != 8 {
		t.Fatalf("precondition: triedFallback=%v modulo=%d", c.triedFallback, c.modulo)
	}

	// Reconnect using the same (port, local, remote) — getOrCreate returns the
	// same Conn. Connect must reset triedFallback and send SABME (not SABM).
	rec.sent = nil
	c2, err := tbl.Connect(0, "KU0HN-10", "N0CALL-2", nil)
	if err != nil {
		t.Fatalf("Connect returned error: %v", err)
	}
	if c2 != c {
		t.Fatal("expected getOrCreate to return the same Conn object")
	}
	if c.triedFallback {
		t.Error("triedFallback must be false after Connect (was not reset)")
	}
	if c.modulo != 128 {
		t.Errorf("modulo = %d, want 128 (v2.2 port reset)", c.modulo)
	}
	if len(rec.sent) != 1 || rec.sent[0].Type != ax25.SABME {
		t.Errorf("sent = %+v, want exactly one SABME after reconnect", rec.sent)
	}
}

func setSREJ(tbl *Table, port int, on bool) { tbl.params[port].SREJ = on }

func TestXIDAnswererEnablesSREJ(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	setV22(tbl, 0)
	setSREJ(tbl, 0, true)
	tbl.OnFrame(0, mkFrame(ax25.SABME, "N0CALL-2", "KU0HN-10", pf)) // mod-128 conn
	rec.sent = nil

	cmd := ax25.XIDParams{Modulo: 128, SREJ: ax25.SREJSingle, IFieldLenRxBytes: 256, WindowRx: 7}
	xf := mkFrame(ax25.XID, "N0CALL-2", "KU0HN-10", pf)
	xf.Info = cmd.Encode(true)
	tbl.OnFrame(0, xf)

	c := tbl.Get(0, "KU0HN-10", "N0CALL-2")
	if c == nil || !c.srejEnabled {
		t.Fatalf("srejEnabled = false, want true")
	}
	if len(rec.sent) != 1 || rec.sent[0].Type != ax25.XID {
		t.Fatalf("want one XID response, got %+v", rec.sent)
	}
	got, _ := ax25.ParseXID(rec.sent[0].Info)
	if got.SREJ != ax25.SREJSingle {
		t.Errorf("response SREJ = %v, want SREJSingle", got.SREJ)
	}
}

func TestXIDAnswererSREJNoneWhenPeerNone(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	setV22(tbl, 0)
	setSREJ(tbl, 0, true)
	tbl.OnFrame(0, mkFrame(ax25.SABME, "N0CALL-2", "KU0HN-10", pf))
	rec.sent = nil
	cmd := ax25.XIDParams{Modulo: 128, SREJ: ax25.SREJNone, IFieldLenRxBytes: 256, WindowRx: 7}
	xf := mkFrame(ax25.XID, "N0CALL-2", "KU0HN-10", pf)
	xf.Info = cmd.Encode(true)
	tbl.OnFrame(0, xf)
	c := tbl.Get(0, "KU0HN-10", "N0CALL-2")
	if c.srejEnabled {
		t.Fatalf("srejEnabled = true, want false (peer advertised none)")
	}
	got, _ := ax25.ParseXID(rec.sent[0].Info)
	if got.SREJ != ax25.SREJNone {
		t.Errorf("response SREJ = %v, want SREJNone", got.SREJ)
	}
}

func TestXIDAnswererSREJOffConfig(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	setV22(tbl, 0)
	setSREJ(tbl, 0, false) // config off
	tbl.OnFrame(0, mkFrame(ax25.SABME, "N0CALL-2", "KU0HN-10", pf))
	rec.sent = nil
	cmd := ax25.XIDParams{Modulo: 128, SREJ: ax25.SREJSingle, IFieldLenRxBytes: 256, WindowRx: 7}
	xf := mkFrame(ax25.XID, "N0CALL-2", "KU0HN-10", pf)
	xf.Info = cmd.Encode(true)
	tbl.OnFrame(0, xf)
	c := tbl.Get(0, "KU0HN-10", "N0CALL-2")
	if c.srejEnabled {
		t.Fatalf("srejEnabled = true, want false (srej config off)")
	}
	got, _ := ax25.ParseXID(rec.sent[0].Info)
	if got.SREJ != ax25.SREJNone {
		t.Errorf("response SREJ = %v, want SREJNone (config off)", got.SREJ)
	}
}

func TestInitiatorSendsXIDOnConnect(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	setV22(tbl, 0)
	setSREJ(tbl, 0, true)
	c, _ := tbl.Connect(0, "KU0HN-10", "N0CALL-2", nil) // sends SABME
	rec.sent = nil
	tbl.OnFrame(0, mkFrame(ax25.UA, "N0CALL-2", "KU0HN-10", pf, resp)) // connect confirmed
	// After UA, tncd should send an XID command advertising SREJSingle.
	if len(rec.sent) != 1 || rec.sent[0].Type != ax25.XID || !rec.sent[0].Command {
		t.Fatalf("want one XID command, got %+v", rec.sent)
	}
	got, _ := ax25.ParseXID(rec.sent[0].Info)
	if got.SREJ != ax25.SREJSingle {
		t.Errorf("XID cmd SREJ = %v, want SREJSingle", got.SREJ)
	}
	if c.srejEnabled {
		t.Errorf("srejEnabled true before response; want false until response arrives")
	}
}

func TestInitiatorEnablesSREJOnXIDResponse(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	setV22(tbl, 0)
	setSREJ(tbl, 0, true)
	c, _ := tbl.Connect(0, "KU0HN-10", "N0CALL-2", nil)
	tbl.OnFrame(0, mkFrame(ax25.UA, "N0CALL-2", "KU0HN-10", pf, resp))
	rec.sent = nil
	// Peer's XID response advertising SREJSingle (F=1 response).
	rsp := ax25.XIDParams{Modulo: 128, SREJ: ax25.SREJSingle, IFieldLenRxBytes: 256, WindowRx: 7}
	xf := mkFrame(ax25.XID, "N0CALL-2", "KU0HN-10", pf, resp) // response
	xf.Info = rsp.Encode(false)
	tbl.OnFrame(0, xf)
	if !c.srejEnabled {
		t.Fatalf("srejEnabled = false after SREJSingle XID response, want true")
	}
	if len(rec.sent) != 0 {
		t.Fatalf("must not reply to an XID response, sent %+v", rec.sent)
	}
}

func TestInitiatorNoXIDWhenSREJOff(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	setV22(tbl, 0)
	setSREJ(tbl, 0, false)
	tbl.Connect(0, "KU0HN-10", "N0CALL-2", nil)
	rec.sent = nil
	tbl.OnFrame(0, mkFrame(ax25.UA, "N0CALL-2", "KU0HN-10", pf, resp))
	for _, fr := range rec.sent {
		if fr.Type == ax25.XID {
			t.Fatalf("XID command sent with srej=off")
		}
	}
}

// TestIncomingSABMESuppressedOnOtherPort mirrors TestOverheardSABMOnOtherPortDropped
// but for SABME: if (local, remote) already has a Connecting/Connected conn on
// port 0, an incoming SABME for the same pair on port 1 must be silently dropped
// (no UA, no DM, no conn created on port 1).
// establishIncomingSREJ brings up a mod-128 conn with srejEnabled=true and
// returns it, clearing rec.sent.
func establishIncomingSREJ(t *testing.T, tbl *Table, rec *recorder) *Conn {
	t.Helper()
	setV22(tbl, 0)
	setSREJ(tbl, 0, true)
	tbl.params[0].MaxWindow = 7
	tbl.OnFrame(0, mkFrame(ax25.SABME, "N0CALL-2", "KU0HN-10", pf))
	cmd := ax25.XIDParams{Modulo: 128, SREJ: ax25.SREJSingle, IFieldLenRxBytes: 256, WindowRx: 7}
	xf := mkFrame(ax25.XID, "N0CALL-2", "KU0HN-10", pf)
	xf.Info = cmd.Encode(true)
	tbl.OnFrame(0, xf)
	c := tbl.Get(0, "KU0HN-10", "N0CALL-2")
	if c == nil || !c.srejEnabled {
		t.Fatalf("setup: srejEnabled not true")
	}
	rec.sent = nil
	rec.data = nil
	return c
}

// iframe delivers an incoming I-frame with N(S)=ns carrying one payload byte.
func iframe(tbl *Table, ns uint8, payload byte) {
	f := mkFrame(ax25.I, "N0CALL-2", "KU0HN-10")
	f.Modulo = 128
	f.NS = ns
	f.NR = 0
	f.PID = 0xF0
	f.Info = []byte{payload}
	tbl.OnFrame(0, f)
}

func TestSREJReceiverBuffersAndDelivers(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	c := establishIncomingSREJ(t, tbl, rec)

	iframe(tbl, 0, 'A') // in sequence → delivered
	if len(rec.data) != 1 || rec.data[0][0] != 'A' {
		t.Fatalf("after NS=0, data=%v want [A]", rec.data)
	}
	iframe(tbl, 2, 'C') // ahead → buffered, SREJ(1)
	iframe(tbl, 3, 'D') // ahead → buffered, SREJ(1) already sent (dedup)
	if len(rec.data) != 1 {
		t.Fatalf("frames 2,3 must not be delivered yet, data=%v", rec.data)
	}
	// Exactly one SREJ for N(R)=1 emitted.
	srejCount, srejNR := 0, uint8(255)
	for _, f := range rec.sent {
		if f.Type == ax25.SREJ {
			srejCount++
			srejNR = f.NR
		}
	}
	if srejCount != 1 || srejNR != 1 {
		t.Fatalf("want exactly one SREJ for NR=1, got count=%d nr=%d", srejCount, srejNR)
	}
	// Fill the gap.
	iframe(tbl, 1, 'B')
	// Now B, C, D delivered in order; V(R) advanced to 4.
	if len(rec.data) != 4 ||
		rec.data[1][0] != 'B' || rec.data[2][0] != 'C' || rec.data[3][0] != 'D' {
		t.Fatalf("after fill, data=%v want [A B C D]", rec.data)
	}
	if c.recvSeq != 4 {
		t.Fatalf("recvSeq=%d want 4", c.recvSeq)
	}
	if len(c.rxBuf) != 0 {
		t.Fatalf("rxBuf not drained: %v", c.rxBuf)
	}
}

func TestSREJFBitOnVR(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	establishIncomingSREJ(t, tbl, rec)
	iframe(tbl, 0, 'A')
	iframe(tbl, 1, 'B') // in seq → delivered, V(R)=2
	iframe(tbl, 3, 'D') // gap at 2 → SREJ(2) with F=1 (2 == V(R))
	for _, f := range rec.sent {
		if f.Type == ax25.SREJ && f.NR == 2 {
			if !f.PF {
				t.Fatalf("SREJ for V(R)=2 must have F=1")
			}
			return
		}
	}
	t.Fatalf("no SREJ(2) emitted")
}

func TestSREJDisabledUsesREJ(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	setV22(tbl, 0)
	setSREJ(tbl, 0, false) // SREJ off → REJ path
	tbl.params[0].MaxWindow = 7
	tbl.OnFrame(0, mkFrame(ax25.SABME, "N0CALL-2", "KU0HN-10", pf))
	c := tbl.Get(0, "KU0HN-10", "N0CALL-2")
	if c.srejEnabled {
		t.Fatal("srejEnabled must be false")
	}
	rec.sent = nil
	rec.data = nil
	iframe(tbl, 0, 'A')
	iframe(tbl, 2, 'C') // gap → REJ (phase-3 behavior), not SREJ
	sawREJ, sawSREJ := false, false
	for _, f := range rec.sent {
		switch f.Type {
		case ax25.REJ:
			sawREJ = true
		case ax25.SREJ:
			sawSREJ = true
		}
	}
	if !sawREJ || sawSREJ {
		t.Fatalf("SREJ-off path: sawREJ=%v sawSREJ=%v (want REJ, no SREJ)", sawREJ, sawSREJ)
	}
	if len(c.rxBuf) != 0 {
		t.Fatalf("REJ path must not buffer: %v", c.rxBuf)
	}
}

// TestSREJTrailingHoleFBitZero verifies that an SREJ for a hole *beyond* V(R)
// (while V(R)'s own hole is still outstanding) carries F=0.  The SREJ for V(R)
// itself must be F=1; the SREJ for any later hole must be F=0.
func TestSREJTrailingHoleFBitZero(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	establishIncomingSREJ(t, tbl, rec) // V(R)=0, srejEnabled=true

	// Deliver NS=1 first: gap at 0 (V(R)=0 missing) → SREJ(0) with F=1.
	iframe(tbl, 1, 'B')

	// Deliver NS=3 next: gap at 2 also outstanding, V(R) still 0 → SREJ(2) with F=0.
	iframe(tbl, 3, 'D')

	var srejNR0PF, srejNR2PF *bool
	for _, f := range rec.sent {
		if f.Type != ax25.SREJ {
			continue
		}
		pf := f.PF
		switch f.NR {
		case 0:
			srejNR0PF = &pf
		case 2:
			srejNR2PF = &pf
		}
	}
	if srejNR0PF == nil {
		t.Fatal("no SREJ(NR=0) emitted for V(R) hole")
	}
	if !*srejNR0PF {
		t.Fatal("SREJ(NR=0) must have F=1 (NR == V(R))")
	}
	if srejNR2PF == nil {
		t.Fatal("no SREJ(NR=2) emitted for trailing hole")
	}
	if *srejNR2PF {
		t.Fatal("SREJ(NR=2) must have F=0 (NR != V(R)=0)")
	}
}

func TestFRMROfXIDPreservesConnection(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	setV22(tbl, 0)
	setSREJ(tbl, 0, true)
	c, _ := tbl.Connect(0, "KU0HN-10", "N0CALL-2", nil)                // SABME
	tbl.OnFrame(0, mkFrame(ax25.UA, "N0CALL-2", "KU0HN-10", pf, resp)) // -> Connected + XID sent
	rec.sent = nil
	// Peer FRMRs our XID (partial v2.2: accepted SABME, rejects XID).
	tbl.OnFrame(0, mkFrame(ax25.FRMR, "N0CALL-2", "KU0HN-10", resp))
	if c.State != Connected {
		t.Fatalf("state = %v, want Connected (must not reset)", c.State)
	}
	if c.srejEnabled {
		t.Fatalf("srejEnabled true, want false after XID rejected")
	}
	for _, f := range rec.sent {
		if f.Type == ax25.SABM || f.Type == ax25.SABME {
			t.Fatalf("re-SABM sent after FRMR-of-XID (loop risk): %+v", rec.sent)
		}
	}
}

func TestDMOfXIDPreservesConnection(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	setV22(tbl, 0)
	setSREJ(tbl, 0, true)
	c, _ := tbl.Connect(0, "KU0HN-10", "N0CALL-2", nil)
	tbl.OnFrame(0, mkFrame(ax25.UA, "N0CALL-2", "KU0HN-10", pf, resp))
	rec.sent = nil
	tbl.OnFrame(0, mkFrame(ax25.DM, "N0CALL-2", "KU0HN-10", resp))
	if tbl.Get(0, "KU0HN-10", "N0CALL-2") == nil || c.State != Connected {
		t.Fatalf("connection torn down by DM-of-XID; want preserved")
	}
	if c.srejEnabled {
		t.Fatalf("srejEnabled true, want false")
	}
}

func TestIncomingSABMESuppressedOnOtherPort(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	setV22(tbl, 0)
	setV22(tbl, 1)

	// Establish mod-128 conn for (KU0HN-10, N0CALL-2) on port 0 via incoming SABME.
	tbl.OnFrame(0, mkFrame(ax25.SABME, "N0CALL-2", "KU0HN-10", pf))
	c0 := tbl.Get(0, "KU0HN-10", "N0CALL-2")
	if c0 == nil || c0.State != Connected {
		t.Fatalf("precondition: port-0 conn not Connected (got %+v)", c0)
	}

	// Record frame count after port-0 setup, then deliver SABME on port 1.
	n := len(rec.sent)
	tbl.OnFrame(1, mkFrame(ax25.SABME, "N0CALL-2", "KU0HN-10", pf))

	// No new frames must have been sent (no UA, no DM).
	if len(rec.sent) != n {
		t.Errorf("overheard SABME sent %d unexpected frame(s) on port 1: %+v",
			len(rec.sent)-n, rec.sent[n:])
	}
	// No conn must have been created on port 1.
	if tbl.Get(1, "KU0HN-10", "N0CALL-2") != nil {
		t.Error("phantom connection created on port 1 for overheard SABME")
	}
}

// TestSetupT1 covers the connection-phase retransmit interval. It is
// deliberately NOT the data-phase T1: sizing a SABM/UA exchange (~17 bytes each
// way) with the time to push a full window of 256-byte I-frames gave 13s at
// 1200 baud, so retries were ~4x sparser than Dire Wolf's and a failed connect
// took 130s. Base 3s matches Dire Wolf's AX25_T1V_FRACK_DEFAULT, scaled 2m+1
// per digipeater hop like its INIT_T1V_SRT.
func TestSetupT1(t *testing.T) {
	cases := []struct {
		name  string
		base  time.Duration
		digis int
		want  time.Duration
	}{
		{"direct path uses the base interval", 3 * time.Second, 0, 3 * time.Second},
		{"one digipeater triples it", 3 * time.Second, 1, 9 * time.Second},
		{"two digipeaters: 2m+1 = 5", 3 * time.Second, 2, 15 * time.Second},
		{"honours a tuned frack", 4 * time.Second, 0, 4 * time.Second},
		{"tuned frack still scales", 4 * time.Second, 1, 12 * time.Second},
		{"unset base falls back to the default", 0, 0, defaultT1Setup},
		{"negative digis cannot shorten the wait", 3 * time.Second, -1, 3 * time.Second},
	}
	for _, tc := range cases {
		if got := setupT1(tc.base, tc.digis); got != tc.want {
			t.Errorf("%s: setupT1(%v, %d) = %v, want %v", tc.name, tc.base, tc.digis, got, tc.want)
		}
	}
}

// TestDeriveParamsSeparatesSetupFromDataT1 pins the divergence: at 1200 baud the
// data-phase T1 is ~13s, and the connection-setup timer must NOT inherit it.
func TestDeriveParamsSeparatesSetupFromDataT1(t *testing.T) {
	pp := DeriveParams(1200, 3, 10, 180)
	if pp.T1 < 10*time.Second {
		t.Fatalf("precondition: data-phase T1 = %v, expected the ~13s window-derived value", pp.T1)
	}
	if pp.T1Setup != defaultT1Setup {
		t.Errorf("T1Setup = %v, want %v (must not inherit the data-phase T1)", pp.T1Setup, defaultT1Setup)
	}
}

// TestConnectUsesSetupT1 proves the wiring: an outgoing connect arms T1 with the
// setup interval, not the data-phase one. Regression guard for the 13s SABME
// spacing seen on the air 2026-09-22.
func TestConnectUsesSetupT1(t *testing.T) {
	tbl, _, _ := newHarness(1200)
	c, err := tbl.Connect(0, "LOCAL-1", "REMOTE-2", nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if c.t1Value != defaultT1Setup {
		t.Errorf("t1Value after Connect = %v, want %v (data-phase T1 is %v)",
			c.t1Value, defaultT1Setup, tbl.portParams(0).T1)
	}
}

// TestSetupRetriesAreNotDataPhaseSpaced is the on-the-wire regression guard for
// the 2026-09-22 field report: SABME retries were ~13s apart at 1200 baud
// because connection setup used the data-phase T1. Advancing one setup interval
// at a time must produce one retransmission per step.
func TestSetupRetriesAreNotDataPhaseSpaced(t *testing.T) {
	tbl, rec, clk := newHarness(1200)
	if dataT1 := tbl.portParams(0).T1; dataT1 <= 4*defaultT1Setup {
		t.Fatalf("precondition: data-phase T1 = %v, too close to the setup interval "+
			"for this test to distinguish them", dataT1)
	}
	tbl.Connect(0, "KU0HN-10", "N0CALL-2", nil) // setup frame #1
	const steps = 4
	for i := 0; i < steps; i++ {
		clk.advance(defaultT1Setup)
	}
	got := 0
	for _, f := range rec.sent {
		if f.Type == ax25.SABM || f.Type == ax25.SABME {
			got++
		}
	}
	if want := 1 + steps; got != want {
		t.Errorf("setup frames after %d x %v = %d, want %d "+
			"(retries still spaced by the data-phase T1?)", steps, defaultT1Setup, got, want)
	}
}

// TestT1ReturnsToDataPhaseOnConnect is the fix for a regression that corrupted
// Winlink uploads.
//
// T1Setup (FRACK) is sized for a handshake -- a ~17-byte command and a ~17-byte
// UA. It was left in place after the link came up, so the data phase ran with a
// 3s retransmit timer when a single window of 254-byte I-frames takes several
// seconds to transmit at 1200 baud. tncd retransmitted frames still in flight,
// and a mod-8 receiver whose N(R) had advanced counted them as NEW data: a BPQ
// gateway assembled 10,275 bytes for an 8,175 byte message and the application
// checksum failed, while every AX.25 FCS stayed valid. Five of six large uploads
// failed; none did once T1 was handed back on connect.
func TestT1ReturnsToDataPhaseOnConnect(t *testing.T) {
	for _, tc := range []struct {
		name string
		est  func(tbl *Table)
	}{
		{"outgoing connect confirmed by UA", func(tbl *Table) {
			tbl.Connect(0, "KU0HN", "KU0HN-10", nil)
			tbl.OnFrame(0, mkFrame(ax25.UA, "KU0HN-10", "KU0HN", resp, pf))
		}},
		{"incoming SABM", func(tbl *Table) {
			tbl.OnFrame(0, mkFrame(ax25.SABM, "KU0HN-10", "KU0HN", pf))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tbl, _, _, _ := newSessionHarness()
			// A setup timer far shorter than the data-phase T1, as FRACK is.
			params := DeriveParams(1200, 3, 10, 180)
			params.T1Setup = 3 * time.Second
			tbl = NewTable(newFakeClock(), Hooks{
				SendAX25:     func(port int, f *ax25.Frame) {},
				Connected:    func(c *Conn, in bool) {},
				Data:         func(c *Conn, pid uint8, d []byte) {},
				Disconnected: func(c *Conn) {},
			}, []PortParams{params, params})

			tc.est(tbl)

			c := tbl.Get(0, "KU0HN", "KU0HN-10")
			if c == nil {
				t.Fatal("no connection after establishment")
			}
			if c.State != Connected {
				t.Fatalf("state = %v, want Connected", c.State)
			}
			if c.t1Value != params.T1 {
				t.Errorf("t1Value = %v after connect, want the data-phase T1 %v -- "+
					"the setup timer leaked into the data phase, which retransmits "+
					"into frames still in flight and duplicates data at the receiver",
					c.t1Value, params.T1)
			}
			if c.t1Value <= params.T1Setup {
				t.Errorf("t1Value = %v is no larger than T1Setup %v", c.t1Value, params.T1Setup)
			}
		})
	}
}

// TestT1FloorRespectsLinkSpeed: the RTT estimator must never settle below the
// time it physically takes to put the outstanding window on the air and get an
// answer back. A flat 3s floor ignored the link speed and was far too short at
// 1200 baud, where a 3-frame window of 254-byte I-frames needs ~6s of air time
// on its own -- so tncd retransmitted into its own in-flight data and a mod-8
// receiver counted the retransmission as new data.
//
// The samples that drive the estimator down are themselves misleading: RTT is
// measured on whatever gets acked, and the small FC/FS exchanges around a
// Winlink transfer come back in about a second.
func TestT1FloorRespectsLinkSpeed(t *testing.T) {
	for _, tc := range []struct {
		baud      int
		wantFloor time.Duration
	}{
		{1200, 6 * time.Second}, // must be well above the flat 3s
		{9600, 3 * time.Second}, // fast links keep the old floor
		{19200, 3 * time.Second},
	} {
		p := DeriveParams(tc.baud, 3, 10, 180)
		if p.T1Floor < tc.wantFloor {
			t.Errorf("%d baud: T1Floor = %v, want >= %v", tc.baud, p.T1Floor, tc.wantFloor)
		}
		if p.T1Floor > p.T1 {
			t.Errorf("%d baud: T1Floor %v exceeds T1 %v", tc.baud, p.T1Floor, p.T1)
		}
	}
}

// TestSRTTNeverSinksBelowTheLinkFloor drives the estimator with the short RTTs a
// handshake produces and asserts it cannot pull T1 under the link's floor.
func TestSRTTNeverSinksBelowTheLinkFloor(t *testing.T) {
	params := DeriveParams(1200, 3, 10, 180)
	tbl := NewTable(newFakeClock(), Hooks{
		SendAX25:     func(port int, f *ax25.Frame) {},
		Connected:    func(c *Conn, in bool) {},
		Data:         func(c *Conn, pid uint8, d []byte) {},
		Disconnected: func(c *Conn) {},
	}, []PortParams{params})

	tbl.OnFrame(0, mkFrame(ax25.SABM, "KU0HN-10", "KU0HN", pf))
	c := tbl.Get(0, "KU0HN", "KU0HN-10")
	if c == nil {
		t.Fatal("no connection")
	}
	// Feed it handshake-sized round trips repeatedly.
	for i := 0; i < 20; i++ {
		tbl.updateSRTT(c, 800*time.Millisecond)
	}
	if c.t1Value < params.T1Floor {
		t.Errorf("t1Value = %v after 20 fast samples, want >= the link floor %v -- "+
			"the estimator sized the data phase from handshake traffic",
			c.t1Value, params.T1Floor)
	}
}

// TestSRTTCeilingNeverCutsBelowFloor: with paclen 1024 at 300 baud the link
// floor (~195s) exceeds the flat 60s ceiling. The ceiling may only cap
// estimates ABOVE the floor; clamping the floored value back to 60s recreates
// the retransmit-into-in-flight bug TestT1FloorRespectsLinkSpeed fixed.
func TestSRTTCeilingNeverCutsBelowFloor(t *testing.T) {
	params := DeriveParams(300, 7, 10, 180, 1024)
	if params.T1Floor <= 60*time.Second {
		t.Fatalf("precondition: T1Floor = %v, want > 60s (else this test proves nothing)", params.T1Floor)
	}
	tbl := NewTable(newFakeClock(), Hooks{}, []PortParams{params})
	c := newConn(0, "KU0HN", "N0CALL")
	tbl.updateSRTT(c, 5*time.Second) // a short handshake-ish sample
	if c.t1Value < params.T1Floor {
		t.Fatalf("t1Value = %v, want >= floor %v (ceiling must not cut below the floor)",
			c.t1Value, params.T1Floor)
	}
}

// TestT1BackoffNeverShrinksBelowRunningValue: doubling a T1 above the flat
// ceiling must not clamp it back DOWN — backoff grows the timer or freezes it.
func TestT1BackoffNeverShrinksBelowRunningValue(t *testing.T) {
	params := DeriveParams(300, 7, 10, 180, 1024) // floor ~195s, T1 ~393s
	tbl := NewTable(newFakeClock(), Hooks{SendAX25: func(int, *ax25.Frame) {}}, []PortParams{params})
	c := newConn(0, "KU0HN", "N0CALL")
	c.State = Connected
	c.t1Value = params.T1
	tbl.t1Expired(c) // poll #1: also doubles T1 under the old code
	if c.t1Value < params.T1 {
		t.Fatalf("after T1 expiry, t1Value = %v, want >= running value %v",
			c.t1Value, params.T1)
	}
}

// TestXIDPeerWindowCapsOurTX: the peer's advertised WindowRx bounds our
// outstanding frames, so a window-127 port does not overrun a window-2 peer.
// Both XID directions must work: a command received as answerer, and a
// response received after our own XID command.
func TestXIDPeerWindowCapsOurTX(t *testing.T) {
	// Answerer role: incoming SABME, peer sends an XID command with WindowRx=2.
	tbl, rec, _ := newHarness(1200)
	setV22(tbl, 0)
	setSREJ(tbl, 0, true)
	tbl.params[0].MaxWindow = 127
	tbl.OnFrame(0, mkFrame(ax25.SABME, "N0CALL-2", "KU0HN-10", pf))
	cmd := ax25.XIDParams{Modulo: 128, SREJ: ax25.SREJSingle, IFieldLenRxBytes: 256, WindowRx: 2}
	xf := mkFrame(ax25.XID, "N0CALL-2", "KU0HN-10", pf)
	xf.Info = cmd.Encode(true)
	tbl.OnFrame(0, xf)
	c := tbl.Get(0, "KU0HN-10", "N0CALL-2")
	if c == nil || !c.srejEnabled {
		t.Fatalf("setup: no SREJ conn")
	}
	rec.sent = nil
	for i := 0; i < 5; i++ {
		tbl.SendData(c, 0xF0, append([]byte{byte('A' + i)}, make([]byte, 255)...))
	}
	if got := len(iframes(rec)); got != 2 {
		t.Fatalf("answerer: sent %d I-frames, want 2 (peer WindowRx=2)", got)
	}

	// Initiator role: outgoing SABME, peer sends an XID response with WindowRx=2.
	tbl2, rec2, _ := newHarness(1200)
	setV22(tbl2, 0)
	setSREJ(tbl2, 0, true)
	tbl2.params[0].MaxWindow = 127
	c2, _ := tbl2.Connect(0, "KU0HN-10", "N0CALL-2", nil)
	tbl2.OnFrame(0, mkFrame(ax25.UA, "N0CALL-2", "KU0HN-10", pf, resp))
	rsp := ax25.XIDParams{Modulo: 128, SREJ: ax25.SREJSingle, IFieldLenRxBytes: 256, WindowRx: 2}
	xf2 := mkFrame(ax25.XID, "N0CALL-2", "KU0HN-10", pf, resp)
	xf2.Info = rsp.Encode(false)
	tbl2.OnFrame(0, xf2)
	rec2.sent = nil
	for i := 0; i < 5; i++ {
		tbl2.SendData(c2, 0xF0, append([]byte{byte('A' + i)}, make([]byte, 255)...))
	}
	if got := len(iframes(rec2)); got != 2 {
		t.Fatalf("initiator: sent %d I-frames, want 2 (peer WindowRx=2)", got)
	}
}

// TestXIDPeerPaclenCapsOurTXInfo: the peer's advertised IFieldLenRxBytes
// bounds our fragment size — a 250-byte payload with a 100-byte peer limit
// fragments 100+100+50, not one paclen-sized chunk.
func TestXIDPeerPaclenCapsOurTXInfo(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	setV22(tbl, 0)
	setSREJ(tbl, 0, true)
	tbl.params[0].MaxWindow = 7
	tbl.params[0].Paclen = 256
	tbl.OnFrame(0, mkFrame(ax25.SABME, "N0CALL-2", "KU0HN-10", pf))
	cmd := ax25.XIDParams{Modulo: 128, SREJ: ax25.SREJSingle, IFieldLenRxBytes: 100, WindowRx: 7}
	xf := mkFrame(ax25.XID, "N0CALL-2", "KU0HN-10", pf)
	xf.Info = cmd.Encode(true)
	tbl.OnFrame(0, xf)
	c := tbl.Get(0, "KU0HN-10", "N0CALL-2")
	if c == nil {
		t.Fatal("setup: no conn")
	}
	rec.sent = nil
	tbl.SendData(c, 0xF0, make([]byte, 250))
	got := iframes(rec)
	if len(got) != 3 || len(got[0].Info) != 100 || len(got[1].Info) != 100 || len(got[2].Info) != 50 {
		lens := make([]int, len(got))
		for i, f := range got {
			lens[i] = len(f.Info)
		}
		t.Fatalf("I-frame info lens = %v, want [100 100 50]", lens)
	}
}

// TestXIDGateHoldsDataUntilNegotiated: the client's first data is queued
// ~1 RTT before the peer's XID response can arrive. The drain must hold
// until the exchange completes, then send at the NEGOTIATED size — a frame
// fragmented at our 1024 port default must never go on the air to a
// 128-byte peer, because retransmission can never shrink it.
func TestXIDGateHoldsDataUntilNegotiated(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	setV22(tbl, 0)
	setSREJ(tbl, 0, true)
	tbl.params[0].MaxWindow = 127
	tbl.params[0].Paclen = 1024
	c, _ := tbl.Connect(0, "KU0HN-10", "N0CALL-2", nil)
	tbl.OnFrame(0, mkFrame(ax25.UA, "N0CALL-2", "KU0HN-10", pf, resp))
	rec.sent = nil
	tbl.SendData(c, 0xF0, make([]byte, 1024))
	if got := len(iframes(rec)); got != 0 {
		t.Fatalf("sent %d I-frames before XID completed, want 0 (gated)", got)
	}
	rsp := ax25.XIDParams{Modulo: 128, SREJ: ax25.SREJSingle, IFieldLenRxBytes: 128, WindowRx: 127}
	xf := mkFrame(ax25.XID, "N0CALL-2", "KU0HN-10", pf, resp)
	xf.Info = rsp.Encode(false)
	tbl.OnFrame(0, xf)
	got := iframes(rec)
	if len(got) != 8 {
		t.Fatalf("after XID response sent %d I-frames, want 8 (1024 split into 128-byte frames)", len(got))
	}
	for i, f := range got {
		if len(f.Info) != 128 {
			t.Fatalf("frame %d Info len = %d, want 128", i, len(f.Info))
		}
	}
}

// TestXIDGateAnswerer: same hold on an incoming SABME link — data queued
// before the peer's XID command arrives must wait, then drain at the caps
// the command carries.
func TestXIDGateAnswerer(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	setV22(tbl, 0)
	setSREJ(tbl, 0, true)
	tbl.params[0].MaxWindow = 7
	tbl.params[0].Paclen = 1024
	tbl.OnFrame(0, mkFrame(ax25.SABME, "N0CALL-2", "KU0HN-10", pf))
	c := tbl.Get(0, "KU0HN-10", "N0CALL-2")
	if c == nil {
		t.Fatal("setup: no conn")
	}
	rec.sent = nil
	tbl.SendData(c, 0xF0, make([]byte, 256))
	if got := len(iframes(rec)); got != 0 {
		t.Fatalf("sent %d I-frames before XID command, want 0 (gated)", got)
	}
	cmd := ax25.XIDParams{Modulo: 128, SREJ: ax25.SREJSingle, IFieldLenRxBytes: 128, WindowRx: 2}
	xf := mkFrame(ax25.XID, "N0CALL-2", "KU0HN-10", pf)
	xf.Info = cmd.Encode(true)
	tbl.OnFrame(0, xf)
	got := iframes(rec)
	if len(got) != 2 {
		t.Fatalf("after XID command sent %d I-frames, want 2 (window 2)", len(got))
	}
	for i, f := range got {
		if len(f.Info) != 128 {
			t.Fatalf("frame %d Info len = %d, want 128", i, len(f.Info))
		}
	}
}

// TestXIDGateExpiresWithoutXID: a peer that never completes XID must not
// stall the link forever — after the frack-scaled deadline, data drains at
// the port defaults (exactly today's behavior, one bounded delay later).
func TestXIDGateExpiresWithoutXID(t *testing.T) {
	tbl, rec, clk := newHarness(1200)
	setV22(tbl, 0)
	setSREJ(tbl, 0, true)
	tbl.params[0].Paclen = 1024
	c, _ := tbl.Connect(0, "KU0HN-10", "N0CALL-2", nil)
	tbl.OnFrame(0, mkFrame(ax25.UA, "N0CALL-2", "KU0HN-10", pf, resp))
	rec.sent = nil
	tbl.SendData(c, 0xF0, make([]byte, 256))
	if got := len(iframes(rec)); got != 0 {
		t.Fatalf("sent %d I-frames before deadline, want 0 (gated)", got)
	}
	clk.advance(10 * time.Second) // past the frack-scaled (3s) deadline
	got := iframes(rec)
	if len(got) != 1 {
		t.Fatalf("after deadline sent %d I-frames, want 1", len(got))
	}
	if len(got[0].Info) != 256 {
		t.Fatalf("Info len = %d, want 256 (port paclen)", len(got[0].Info))
	}
}

// TestXIDGateClearedOnXIDRejection: a DM answering our XID releases the hold
// and keeps the connection (the existing xidPending DM path), so data flows
// at defaults instead of wedging.
func TestXIDGateClearedOnXIDRejection(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	setV22(tbl, 0)
	setSREJ(tbl, 0, true)
	tbl.params[0].Paclen = 1024
	c, _ := tbl.Connect(0, "KU0HN-10", "N0CALL-2", nil)
	tbl.OnFrame(0, mkFrame(ax25.UA, "N0CALL-2", "KU0HN-10", pf, resp))
	rec.sent = nil
	tbl.SendData(c, 0xF0, make([]byte, 256))
	if got := len(iframes(rec)); got != 0 {
		t.Fatalf("sent %d I-frames before XID rejection, want 0 (gated)", got)
	}
	tbl.OnFrame(0, mkFrame(ax25.DM, "N0CALL-2", "KU0HN-10", pf, resp))
	if c.State != Connected {
		t.Fatalf("conn State = %v after XID DM, want Connected", c.State)
	}
	if got := len(iframes(rec)); got != 1 {
		t.Fatalf("after XID rejection sent %d I-frames, want 1 at defaults", got)
	}
}

// TestSendDataEmptyStillSendsIFrame: a zero-length payload is a valid empty
// I-frame; draining it (including through the split loop) must not drop it.
func TestSendDataEmptyStillSendsIFrame(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	c := connect(t, tbl, rec)
	tbl.SendData(c, 0xF0, nil)
	got := iframes(rec)
	if len(got) != 1 {
		t.Fatalf("sent %d I-frames for empty payload, want 1", len(got))
	}
	if len(got[0].Info) != 0 {
		t.Fatalf("empty payload Info len = %d, want 0", len(got[0].Info))
	}
}

// TestXIDSplitPausesAtWindowBound: a pre-negotiation chunk (fragmented at the
// port paclen while gated) must be split at drain time, pause at the
// negotiated window bound, keep its remainder queued, and continue after the
// ack — no bytes lost, no oversize frame sent.
func TestXIDSplitPausesAtWindowBound(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	setV22(tbl, 0)
	setSREJ(tbl, 0, true)
	tbl.params[0].MaxWindow = 7
	tbl.params[0].Paclen = 1024
	tbl.OnFrame(0, mkFrame(ax25.SABME, "N0CALL-2", "KU0HN-10", pf))
	c := tbl.Get(0, "KU0HN-10", "N0CALL-2")
	if c == nil {
		t.Fatal("setup: no conn")
	}
	rec.sent = nil
	// Queue while gated: fragmented at the port paclen into ONE 512-byte chunk.
	tbl.SendData(c, 0xF0, make([]byte, 512))
	if got := len(iframes(rec)); got != 0 {
		t.Fatalf("sent %d I-frames before XID, want 0 (gated)", got)
	}
	// The XID caps the I-field at 128 and the window at 2: the drain splits
	// the queued chunk, sends two frames, and keeps the remainder queued.
	cmd := ax25.XIDParams{Modulo: 128, SREJ: ax25.SREJSingle, IFieldLenRxBytes: 128, WindowRx: 2}
	xf := mkFrame(ax25.XID, "N0CALL-2", "KU0HN-10", pf)
	xf.Info = cmd.Encode(true)
	tbl.OnFrame(0, xf)
	got := iframes(rec)
	if len(got) != 2 || len(got[0].Info) != 128 || len(got[1].Info) != 128 {
		t.Fatalf("first burst lens = %v, want [128 128] (window 2)", lens(got))
	}
	if o := tbl.Outstanding(c); o != 3 { // 2 unacked + 1 remainder chunk queued
		t.Fatalf("Outstanding after first burst = %d, want 3", o)
	}
	// Ack both: the remaining 256 bytes continue splitting, not vanish.
	rec.sent = nil
	tbl.OnFrame(0, mkFrame(ax25.RR, "N0CALL-2", "KU0HN-10", resp, nr(2)))
	got = iframes(rec)
	if len(got) != 2 || len(got[0].Info) != 128 || len(got[1].Info) != 128 {
		t.Fatalf("second burst lens = %v, want [128 128]", lens(got))
	}
	if o := tbl.Outstanding(c); o != 2 { // 2 unacked, queue empty
		t.Fatalf("Outstanding after second burst = %d, want 2", o)
	}
}

// lens returns the Info lengths of recorded I-frames (test helper).
func lens(frames []*ax25.Frame) []int {
	out := make([]int, len(frames))
	for i, f := range frames {
		out[i] = len(f.Info)
	}
	return out
}

// TestSABMERetransmitDoesNotDoubleIndicate is the regression test for the
// double-session bug: the repeater was identifying, Direwolf could not key so it
// cached our first UA for ~10s, the peer's T1 fired and it retransmitted the
// SABME. A bare retransmit before any data must be re-answered with a UA but
// must NOT fire a second Connected (which made RMS Packet open a second B2F
// session on the one address pair).
func TestSABMERetransmitDoesNotDoubleIndicate(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	setV22(tbl, 0)
	tbl.OnFrame(0, mkFrame(ax25.SABME, "N0CALL-2", "KU0HN-10", pf))
	tbl.OnFrame(0, mkFrame(ax25.SABME, "N0CALL-2", "KU0HN-10", pf)) // retransmit

	if len(rec.connected) != 1 {
		t.Fatalf("connected = %v, want exactly one indication for a bare retransmit", rec.connected)
	}
	if rec.disconnected != 0 {
		t.Fatalf("disconnected = %d, want 0 (no session was replaced)", rec.disconnected)
	}
	if ua := countType(rec, ax25.UA); ua != 2 {
		t.Fatalf("UAs = %d, want 2 (both SABMEs must be answered)", ua)
	}
	if c := tbl.Get(0, "KU0HN-10", "N0CALL-2"); c == nil || c.State != Connected {
		t.Fatalf("conn = %+v, want still Connected", c)
	}
}

// TestSABMERetransmitAfterBannerDoesNotDoubleIndicate reproduces the live
// W8HHF-11 failure: tncd answers the SABME and immediately pushes banner
// I-frames (sendSeq advances), but the peer never heard the UA and retransmits
// the SABME. recvSeq is still 0 (the peer has delivered nothing), so this is a
// connect retransmit, not a reconnect: tncd must re-answer the UA but must NOT
// fire a second Connected (which made RMS emit a second [WL2K-...] banner
// mid-stream and the client bail). It must also NOT re-push the banner on the
// SABME itself — that duplicate is what the peer re-delivers after its reset;
// T1 retransmission redelivers the unacked banner instead. (Gating on sendSeq==0
// was the first cut's bug; re-pushing the banner per SABME was the second.)
func TestSABMERetransmitAfterBannerDoesNotDoubleIndicate(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	setV22(tbl, 0)
	tbl.OnFrame(0, mkFrame(ax25.SABME, "N0CALL-2", "KU0HN-10", pf))
	c := tbl.Get(0, "KU0HN-10", "N0CALL-2")
	// Server pushes its login banner -> I-frames go out, sendSeq advances.
	tbl.SendData(c, 0xF0, []byte("[WL2K-5.0-B2FWIHJM$]"))
	tbl.SendData(c, 0xF0, []byte(";PQ: 12345678"))
	if c.sendSeq == 0 {
		t.Fatal("precondition: banner should have advanced sendSeq")
	}
	iBefore := countType(rec, ax25.I)
	// Peer never heard the UA; it retransmits the SABME. recvSeq is still 0.
	tbl.OnFrame(0, mkFrame(ax25.SABME, "N0CALL-2", "KU0HN-10", pf))

	if len(rec.connected) != 1 {
		t.Fatalf("connected = %v, want exactly ONE indication (retransmit, not reconnect)", rec.connected)
	}
	if rec.disconnected != 0 {
		t.Fatalf("disconnected = %d, want 0", rec.disconnected)
	}
	if ua := countType(rec, ax25.UA); ua != 2 {
		t.Fatalf("UAs = %d, want 2 (both SABMEs answered)", ua)
	}
	if iAfter := countType(rec, ax25.I); iAfter != iBefore {
		t.Fatalf("I-frames before=%d after=%d: the banner must NOT be re-pushed on the SABME retransmit (T1 redelivers it)", iBefore, iAfter)
	}
	if c.recvSeq != 0 {
		t.Fatalf("recvSeq = %d, want 0", c.recvSeq)
	}
}

// TestSABMERetransmitStormDoesNotRepushBanner is the regression test for the
// 2026-11-20 W8HHF-11 failure. On a laggy/contended link (a live WIRES-X net plus
// the HRI-200 Analog<->Digital switch latency) the peer re-sends SABME several
// times before it registers our UA, and each SABME resets its V(R). tncd must
// answer every one with a UA, but must NOT re-push the banner per SABME: that
// burst of duplicate banner copies is what the peer re-delivers after each reset,
// reproducing "Got unexpected protocol line" one layer below the double-session
// bug. The banner goes out once on connect; unacked, it is redelivered by T1 (not
// by each incoming SABME), so no new I-frames appear across the storm.
func TestSABMERetransmitStormDoesNotRepushBanner(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	setV22(tbl, 0)
	tbl.OnFrame(0, mkFrame(ax25.SABME, "N0CALL-2", "KU0HN-10", pf))
	c := tbl.Get(0, "KU0HN-10", "N0CALL-2")
	// Server pushes its login banner once -> I-frames go out, sendSeq advances.
	tbl.SendData(c, 0xF0, []byte("[WL2K-5.0-B2FWIHJM$]"))
	tbl.SendData(c, 0xF0, []byte(";PQ: 12345678"))
	bannerIs := countType(rec, ax25.I)
	if bannerIs == 0 {
		t.Fatal("precondition: banner I-frames should have gone out")
	}
	// Three more SABME retransmits over a laggy link; the peer has delivered no
	// I-frame, so recvSeq stays 0 and every one is a connect retransmit.
	for i := 0; i < 3; i++ {
		tbl.OnFrame(0, mkFrame(ax25.SABME, "N0CALL-2", "KU0HN-10", pf))
	}

	if len(rec.connected) != 1 {
		t.Fatalf("connected = %v, want exactly one (a storm of retransmits, not reconnects)", rec.connected)
	}
	if rec.disconnected != 0 {
		t.Fatalf("disconnected = %d, want 0", rec.disconnected)
	}
	if ua := countType(rec, ax25.UA); ua != 4 {
		t.Fatalf("UAs = %d, want 4 (initial SABME + 3 retransmits all answered)", ua)
	}
	if iAfter := countType(rec, ax25.I); iAfter != bannerIs {
		t.Fatalf("I-frames = %d, want %d: the banner must not be re-pushed per SABME (T1 redelivers)", iAfter, bannerIs)
	}
	if c.recvSeq != 0 {
		t.Fatalf("recvSeq = %d, want 0", c.recvSeq)
	}
}

// TestSABMRetransmitDoesNotDoubleIndicate is the mod-8 mirror.
func TestSABMRetransmitDoesNotDoubleIndicate(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	tbl.OnFrame(0, mkFrame(ax25.SABM, "N0CALL-2", "KU0HN-10", pf))
	tbl.OnFrame(0, mkFrame(ax25.SABM, "N0CALL-2", "KU0HN-10", pf)) // retransmit

	if len(rec.connected) != 1 {
		t.Fatalf("connected = %v, want exactly one indication", rec.connected)
	}
	if rec.disconnected != 0 {
		t.Fatalf("disconnected = %d, want 0", rec.disconnected)
	}
	if ua := countType(rec, ax25.UA); ua != 2 {
		t.Fatalf("UAs = %d, want 2", ua)
	}
}

// TestSABMReconnectAfterDataReindicates: once an I-frame has moved, a fresh
// SABM is a genuine reconnect, not a retransmit. The client must be told the
// old session ended (Disconnected) and the new one began (Connected), and the
// sequence state must reset.
func TestSABMReconnectAfterDataReindicates(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	tbl.OnFrame(0, mkFrame(ax25.SABM, "N0CALL-2", "KU0HN-10", pf))
	// Peer sends one I-frame: recvSeq moves off zero, so data has flowed.
	tbl.OnFrame(0, mkFrame(ax25.I, "N0CALL-2", "KU0HN-10", ns(0), nr(0), info([]byte("hi"))))
	c := tbl.Get(0, "KU0HN-10", "N0CALL-2")
	if c == nil || c.recvSeq != 1 {
		t.Fatalf("after I-frame: conn=%+v (recvSeq should be 1)", c)
	}
	c.Owner = "client"                                             // the frontend owns it; signalReplacedSession gates on this
	tbl.OnFrame(0, mkFrame(ax25.SABM, "N0CALL-2", "KU0HN-10", pf)) // reconnect

	if len(rec.connected) != 2 {
		t.Fatalf("connected = %v, want two indications (reconnect re-indicates)", rec.connected)
	}
	if rec.disconnected != 1 {
		t.Fatalf("disconnected = %d, want 1 (old session was replaced)", rec.disconnected)
	}
	if c.recvSeq != 0 || c.sendSeq != 0 {
		t.Fatalf("after reconnect: sendSeq=%d recvSeq=%d, want both reset to 0", c.sendSeq, c.recvSeq)
	}
}

// TestSABMAfterSABMEFallbackIsRetransmitNotReconnect: a mod-128 session followed
// by a mod-8 SABM with NO data in flight (recvSeq==0) is the peer doing the
// standard v2.2→v2.0 fallback — it missed our UA and is re-sending its connect as
// SABM. It is NOT a renegotiation. Re-indicating here (as the code once did,
// gating the retransmit-dedup on the modulo matching) opened a fresh B2F session
// on every fallback, and a deaf peer flipping SABME/SABM piled up sessions until
// RMS's streams were exhausted — the 2026-11-24 W8HHF-10 wedge. So: adopt mod-8,
// re-answer the UA, but DO NOT re-indicate and DO NOT tear down.
func TestSABMAfterSABMEFallbackIsRetransmitNotReconnect(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	setV22(tbl, 0)
	tbl.OnFrame(0, mkFrame(ax25.SABME, "N0CALL-2", "KU0HN-10", pf)) // mod-128
	c := tbl.Get(0, "KU0HN-10", "N0CALL-2")
	if c == nil || c.modulo != 128 {
		t.Fatalf("after SABME: conn=%+v, want modulo 128", c)
	}
	tbl.OnFrame(0, mkFrame(ax25.SABM, "N0CALL-2", "KU0HN-10", pf)) // downgrade to mod-8

	if len(rec.connected) != 1 {
		t.Fatalf("connected = %v, want ONE indication (fallback is a retransmit, not a reconnect)", rec.connected)
	}
	if rec.disconnected != 0 {
		t.Fatalf("disconnected = %d, want 0 (no session to tear down — no data moved)", rec.disconnected)
	}
	if c.modulo != 8 {
		t.Fatalf("modulo = %d after SABM, want 8 (fallback adopted)", c.modulo)
	}
	if n := countType(rec, ax25.UA); n != 2 {
		t.Fatalf("UA count = %d, want 2 (one per SABME/SABM — peer must still be answered)", n)
	}
}

// TestSABMFallbackWithBannerOutstandingFoldsSendWindow is the nasty corner the
// bare modulo swap left open: the peer misses our UA AND falls back
// SABME→SABM while the banner is still unacked. The stored retransmitBuf raws
// were encoded mod-128 and retransmitRange parses them with the CURRENT modulo
// — a mod-128 control byte misparses under mod-8 — and the peer, still in its
// connect-retransmit state, has V(R)=0 and expects our data from N(S)=0. So the
// unacked payloads must come back as fresh mod-8 I-frames from N(S)=0, exactly
// once per modulo change, with the session still indicated only once.
func TestSABMFallbackWithBannerOutstandingFoldsSendWindow(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	setV22(tbl, 0)
	tbl.OnFrame(0, mkFrame(ax25.SABME, "N0CALL-2", "KU0HN-10", pf))
	c := tbl.Get(0, "KU0HN-10", "N0CALL-2")
	banner := "[WL2K-5.0-B2FWIHJM$]\r"
	tbl.SendData(c, 0xF0, []byte(banner))
	if c.sendSeq == 0 || c.modulo != 128 {
		t.Fatalf("precondition: sendSeq=%d modulo=%d, want >0 and 128", c.sendSeq, c.modulo)
	}
	sentAfterBanner := len(rec.sent)

	// Peer missed the UA and downgrades to SABM (mod-8).
	tbl.OnFrame(0, mkFrame(ax25.SABM, "N0CALL-2", "KU0HN-10", pf))

	if len(rec.connected) != 1 {
		t.Fatalf("connected = %v, want ONE indication (fallback is a retransmit)", rec.connected)
	}
	if n := countType(rec, ax25.UA); n != 2 {
		t.Fatalf("UA count = %d, want 2", n)
	}
	if c.modulo != 8 {
		t.Fatalf("modulo = %d, want 8 (fallback adopted)", c.modulo)
	}
	// Exactly one fresh re-delivery, from N(S)=0, encoded mod-8.
	var fresh []*ax25.Frame
	for _, f := range rec.sent[sentAfterBanner:] {
		if f.Type == ax25.I {
			fresh = append(fresh, f)
		}
	}
	if len(fresh) != 1 {
		t.Fatalf("I-frames re-sent after fallback = %d, want exactly 1 (the banner, re-delivered once)", len(fresh))
	}
	if fresh[0].NS != 0 || int(fresh[0].Modulo) != 8 {
		t.Fatalf("re-sent frame NS=%d modulo=%d, want N(S)=0 under mod-8", fresh[0].NS, fresh[0].Modulo)
	}
	if string(fresh[0].Info) != banner {
		t.Fatalf("re-sent payload = %q, want the full banner %q", string(fresh[0].Info), banner)
	}
	if c.recvSeq != 0 {
		t.Fatalf("recvSeq = %d, want 0", c.recvSeq)
	}
}

// TestSABMRetransmitAfterFoldDoesNotRepush: after the fold re-delivered the
// banner, further same-modulo SABM retransmits must NOT re-push it — the
// modulo-change guard keeps the storm case bounded. T1, not the SABM, is the
// retransmission path.
func TestSABMRetransmitAfterFoldDoesNotRepush(t *testing.T) {
	tbl, rec, _ := newHarness(1200)
	setV22(tbl, 0)
	tbl.OnFrame(0, mkFrame(ax25.SABME, "N0CALL-2", "KU0HN-10", pf))
	c := tbl.Get(0, "KU0HN-10", "N0CALL-2")
	tbl.SendData(c, 0xF0, []byte("[WL2K-5.0-B2FWIHJM$]\r"))
	tbl.OnFrame(0, mkFrame(ax25.SABM, "N0CALL-2", "KU0HN-10", pf)) // fold re-delivers
	iframesFolded := countType(rec, ax25.I)
	if iframesFolded == 0 {
		t.Fatal("precondition: fold should have re-delivered the banner")
	}
	// Two more SABMs at the same (now mod-8) modulo: retransmits, not a flip.
	tbl.OnFrame(0, mkFrame(ax25.SABM, "N0CALL-2", "KU0HN-10", pf))
	tbl.OnFrame(0, mkFrame(ax25.SABM, "N0CALL-2", "KU0HN-10", pf))

	if n := countType(rec, ax25.I); n != iframesFolded {
		t.Fatalf("I-frames = %d after same-modulo retransmits, want %d (no re-push per SABM)", n, iframesFolded)
	}
	if n := countType(rec, ax25.UA); n != 4 {
		t.Fatalf("UA count = %d, want 4 (the SABME plus every SABM answered)", n)
	}
}

// TestT1RetransmissionWorksAfterFold: the whole point of the fold — after
// adopting mod-8 with an unacked mod-128 banner, the data-phase T1 must be able
// to retransmit the re-queued frames. Under the bare modulo swap,
// retransmitRange would parse the stored mod-128 raws under mod-8 and stall.
func TestT1RetransmissionWorksAfterFold(t *testing.T) {
	tbl, rec, clk := newHarness(1200)
	setV22(tbl, 0)
	tbl.OnFrame(0, mkFrame(ax25.SABME, "N0CALL-2", "KU0HN-10", pf))
	c := tbl.Get(0, "KU0HN-10", "N0CALL-2")
	tbl.SendData(c, 0xF0, []byte("[WL2K-5.0-B2FWIHJM$]\r"))
	tbl.OnFrame(0, mkFrame(ax25.SABM, "N0CALL-2", "KU0HN-10", pf)) // fold
	folded := countType(rec, ax25.I)
	if folded == 0 {
		t.Fatal("precondition: fold should have re-delivered the banner")
	}
	// Data-phase T1: poll #1 sends only an RR enquiry, poll #2 retransmits.
	// t1Value doubles between polls (Karn), so advance one T1 at a time.
	for polls := 0; countType(rec, ax25.I) == folded && polls < 4; polls++ {
		clk.advance(c.t1Value + time.Second)
	}
	if n := countType(rec, ax25.I); n <= folded {
		t.Fatalf("I-frames = %d after T1 retransmit polls, want > %d — T1 retransmission stalled after the fold", n, folded)
	}
	// The retransmitted frames are still the banner, from N(S)=0, mod-8.
	var retrans []*ax25.Frame
	for _, f := range rec.sent {
		if f.Type == ax25.I {
			retrans = append(retrans, f)
		}
	}
	last := retrans[len(retrans)-1]
	if last.NS != 0 || int(last.Modulo) != 8 || string(last.Info) != "[WL2K-5.0-B2FWIHJM$]\r" {
		t.Fatalf("last retransmitted frame: NS=%d modulo=%d info=%q, want the banner from N(S)=0 mod-8",
			last.NS, last.Modulo, string(last.Info))
	}
}
