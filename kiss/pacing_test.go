package kiss

import (
	"io"
	"net"
	"testing"
	"time"
)

func intp(v int) *int { return &v }

func TestPacerDisabledByDefault(t *testing.T) {
	pc := newPacer(Params{})
	if pc.enabled() {
		t.Fatal("zero-value Params must not pace")
	}
	// A disabled pacer must never delay, however much it is handed.
	now := time.Now()
	for i := 0; i < 100; i++ {
		if d := pc.delayFor(300, now); d != 0 {
			t.Fatalf("frame %d: disabled pacer returned delay %v", i, d)
		}
	}
}

func TestPacerAirTime(t *testing.T) {
	// 1200 baud, no TXDELAY: 120 bytes = 960 bits = 800ms.
	pc := newPacer(Params{OTABaud: 1200})
	if got := pc.airTime(120); got < 790*time.Millisecond || got > 810*time.Millisecond {
		t.Errorf("airTime(120 bytes @1200) = %v, want ~800ms", got)
	}
	// 9600 baud is 8x faster.
	fast := newPacer(Params{OTABaud: 9600})
	if got := fast.airTime(120); got < 95*time.Millisecond || got > 105*time.Millisecond {
		t.Errorf("airTime(120 bytes @9600) = %v, want ~100ms", got)
	}
	// TXDELAY is charged per transmission: 30 units = 300ms.
	withDelay := newPacer(Params{OTABaud: 1200, TXDelay: intp(30)})
	if got := withDelay.airTime(120) - pc.airTime(120); got < 295*time.Millisecond || got > 305*time.Millisecond {
		t.Errorf("TXDELAY contributed %v, want ~300ms", got)
	}
}

// The first frames onto an idle channel must go out immediately -- pacing caps
// the backlog, it does not add latency to a link that is keeping up.
func TestPacerIdleChannelDoesNotDelay(t *testing.T) {
	pc := newPacer(Params{OTABaud: 1200})
	now := time.Now()
	if d := pc.delayFor(120, now); d != 0 {
		t.Fatalf("first frame delayed by %v, want 0", d)
	}
	// Still within the one-frame lead budget.
	if d := pc.delayFor(120, now); d != 0 {
		t.Fatalf("second frame delayed by %v, want 0 (inside lead budget)", d)
	}
}

// The configured max frame sizes the lead budget; zero keeps the legacy
// 256+20 behavior for existing callers.
func TestPacerUsesConfiguredMaxFrameBytes(t *testing.T) {
	small := newPacer(Params{OTABaud: 1200})
	large := newPacer(Params{OTABaud: 1200, MaxFrameBytes: 1024 + 20})
	if got, want := small.maxLead(), small.airTime(256+20); got < want-10*time.Millisecond || got > want+10*time.Millisecond {
		t.Fatalf("default maxLead = %v, want airTime(276) = %v", got, want)
	}
	if got, want := large.maxLead(), large.airTime(1024+20); got < want-10*time.Millisecond || got > want+10*time.Millisecond {
		t.Fatalf("large maxLead = %v, want airTime(1044) = %v", got, want)
	}
}

// A 1 KiB frame must be paced as one 1 KiB frame, not against the legacy
// 276-byte lead budget: the first two fit the one-frame lead, the third waits.
func TestPacerBoundsLargeFrameBacklog(t *testing.T) {
	pc := newPacer(Params{OTABaud: 1200, MaxFrameBytes: 1024 + 20})
	now := time.Now()
	const frameBytes = 1024 + 20
	if d := pc.delayFor(frameBytes, now); d != 0 {
		t.Fatalf("first large frame delayed by %v, want 0", d)
	}
	if d := pc.delayFor(frameBytes, now); d != 0 {
		t.Fatalf("second large frame delayed by %v, want 0", d)
	}
	if d := pc.delayFor(frameBytes, now); d <= 0 {
		t.Fatalf("third large frame accepted immediately; backlog is unbounded")
	}
}

// The point of the change: a burst cannot be handed over faster than the
// channel drains, so the backlog at the TNC stays bounded.
func TestPacerBoundsOutstandingAirTime(t *testing.T) {
	pc := newPacer(Params{OTABaud: 1200})
	lead := pc.maxLead()
	now := time.Now()

	// Hand over a long burst of full-size frames as fast as possible,
	// honouring each returned delay by advancing the clock.
	for i := 0; i < 20; i++ {
		wait := pc.delayFor(pc.maxFrameBytes, now)
		now = now.Add(wait)
		// At the moment of the write, the outstanding air time may never
		// exceed the lead budget by more than the frame we are about to add.
		if outstanding := pc.avail.Sub(now); outstanding > lead+pc.airTime(pc.maxFrameBytes) {
			t.Fatalf("frame %d: %v of air time outstanding, budget is %v",
				i, outstanding, lead)
		}
	}
}

// Without pacing, 20 full-size frames at 1200 baud would be handed over in
// microseconds. With it, the elapsed time must approach the real air time.
func TestPacerBurstTakesAirTime(t *testing.T) {
	pc := newPacer(Params{OTABaud: 1200})
	start := time.Now()
	now := start
	const frames = 20
	for i := 0; i < frames; i++ {
		now = now.Add(pc.delayFor(pc.maxFrameBytes, now))
	}
	elapsed := now.Sub(start)
	air := time.Duration(frames) * pc.airTime(pc.maxFrameBytes)
	// Allow the one-frame lead budget plus the final frame still in flight.
	if elapsed < air-2*pc.airTime(pc.maxFrameBytes)-pc.maxLead() {
		t.Fatalf("burst of %d frames handed over in %v, but needs ~%v of air time",
			frames, elapsed, air)
	}
}

// End-to-end through writerLoop: a paced port must not dump a burst into the
// transport at once, and an unpaced port must.
func TestPortPacingSpreadsBurst(t *testing.T) {
	// 1200 baud: each 120-byte frame is ~820ms of air and the lead budget is
	// one full-size frame (~1.84s), so a five-frame burst must be held back.
	const burst = 5
	paced := func(ota int) time.Duration {
		a, b := net.Pipe()
		p := NewPort(0, &pipeTransport{c: a}, Params{OTABaud: ota},
			func(RXFrame) {}, func(int) {})
		if err := p.Start(); err != nil {
			t.Fatal(err)
		}
		defer p.Close()

		payload := make([]byte, 120)
		start := time.Now()
		for i := 0; i < burst; i++ {
			p.Send(payload)
		}
		// Drain until every KISS frame has been read off the wire. Count
		// delimiters, not bytes: a KISS frame is longer than its payload, so
		// a byte count is satisfied before the last frame arrives. Each frame
		// is bracketed by a leading and trailing FEND.
		buf := make([]byte, 4096)
		var delims int
		b.SetReadDeadline(time.Now().Add(10 * time.Second))
		for delims < 2*burst {
			n, err := b.Read(buf)
			for _, c := range buf[:n] {
				if c == FEND {
					delims++
				}
			}
			if err != nil && err != io.EOF {
				t.Fatalf("read: %v", err)
			}
			if n == 0 {
				break
			}
		}
		return time.Since(start)
	}

	unpacedElapsed := paced(0)
	if unpacedElapsed > 2*time.Second {
		t.Fatalf("unpaced burst took %v, expected it to be prompt", unpacedElapsed)
	}

	pacedElapsed := paced(1200)
	// The first two frames go immediately (inside the lead budget); the rest
	// must wait. Expect hundreds of milliseconds, not microseconds.
	if pacedElapsed < 200*time.Millisecond {
		t.Fatalf("paced burst took %v, expected pacing to hold frames back", pacedElapsed)
	}
	if pacedElapsed <= unpacedElapsed {
		t.Fatalf("paced burst (%v) was not slower than unpaced (%v)",
			pacedElapsed, unpacedElapsed)
	}
}

// Teardown must not wait out a pacing delay.
func TestPortPacingAbortsOnClose(t *testing.T) {
	a, _ := net.Pipe()
	// 50 baud: a single frame is many seconds of "air time", so the writer
	// loop is certain to be sitting in a pacing delay.
	p := NewPort(0, &pipeTransport{c: a}, Params{OTABaud: 50},
		func(RXFrame) {}, func(int) {})
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, 120)
	for i := 0; i < 8; i++ {
		p.Send(payload)
	}
	done := make(chan struct{})
	go func() { p.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close blocked on a pacing delay")
	}
}

// The default path is unchanged: a port with no MaxFrameBytes keeps the
// legacy 276-byte lead budget, while an explicitly configured size uses it.
func TestPacerDefaultBudgetUnchanged(t *testing.T) {
	def := newPacer(Params{OTABaud: 1200})
	if got, want := def.maxLead(), def.airTime(256+20); got != want {
		t.Fatalf("default maxLead = %v, want %v", got, want)
	}
	big := newPacer(Params{OTABaud: 1200, MaxFrameBytes: 1024 + 20})
	if got, want := big.maxLead(), big.airTime(1024+20); got != want {
		t.Fatalf("configured maxLead = %v, want %v", got, want)
	}
}

// End-to-end through writerLoop with 1 KiB frames: the configured budget lets
// the first two frames go immediately (one in flight, one staged) and holds
// the rest back for their air time, while an unpaced port dumps the burst.
func TestPortPacingLargeFrameBurst(t *testing.T) {
	const burst = 4
	const baud = 38400
	const payloadLen = 1024
	paced := func(ota int) time.Duration {
		a, b := net.Pipe()
		p := NewPort(0, &pipeTransport{c: a},
			Params{OTABaud: ota, MaxFrameBytes: 1024 + 20},
			func(RXFrame) {}, func(int) {})
		if err := p.Start(); err != nil {
			t.Fatal(err)
		}
		defer p.Close()

		payload := make([]byte, payloadLen)
		start := time.Now()
		for i := 0; i < burst; i++ {
			p.Send(payload)
		}
		buf := make([]byte, 4096)
		var delims int
		b.SetReadDeadline(time.Now().Add(10 * time.Second))
		for delims < 2*burst {
			n, err := b.Read(buf)
			for _, c := range buf[:n] {
				if c == FEND {
					delims++
				}
			}
			if err != nil && err != io.EOF {
				t.Fatalf("read: %v", err)
			}
			if n == 0 {
				break
			}
		}
		return time.Since(start)
	}

	unpaced := paced(0)
	if unpaced > 2*time.Second {
		t.Fatalf("unpaced large-frame burst took %v, expected prompt", unpaced)
	}

	pc := newPacer(Params{OTABaud: baud, MaxFrameBytes: 1024 + 20})
	want := time.Duration(burst-2) * pc.airTime(1024 + 20)
	pacedElapsed := paced(baud)
	if pacedElapsed < want/2 {
		t.Fatalf("paced large-frame burst took %v, want >= ~%v (frames not held back)",
			pacedElapsed, want)
	}
	if pacedElapsed > want*3+2*time.Second {
		t.Fatalf("paced large-frame burst took %v, want ~%v", pacedElapsed, want)
	}
	if pacedElapsed <= unpaced {
		t.Fatalf("paced burst (%v) was not slower than unpaced (%v)",
			pacedElapsed, unpaced)
	}
}
