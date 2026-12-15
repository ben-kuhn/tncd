# Large Frames and Windows (TX Pacing + AX.25 v2.2 Window/Frame Support) — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Make tncd carry the full AX.25 v2.2 data phase — large (paclen-sized up to 1 KiB) I-frames and large (up to 127-frame, mod-128) windows — safely, now that SREJ is implemented. Concretely:

1. Size the KISS TX pacer's lead budget from the port's configured `paclen` instead of the hard-coded 256-byte assumption, so a host using large frames cannot hand the TNC a burst larger than it can drain (and does not starve the TNC between frames).
2. Let `[ax25]`/per-port `max_window` exceed 7 on v2.2 (mod-128) links — today the config clamps every link to a window of 7, which is a v2.0/mod-8 limit.
3. Fix the T1 estimator's floor-vs-ceiling conflict that large frames/windows make reachable.
4. Honor the peer's XID-advertised receive limits (window size, I-field length) for our TX — and gate the first data drain on XID completion, because the negotiation lands one RF round trip after the client starts pushing data and an early oversize frame can never be retransmitted smaller.

**Architecture:** All host-side, no on-air protocol change beyond what v2.2 already defines (XID already negotiated for SREJ). The existing `tx_pacing` feature already bounds the estimated air time outstanding at the TNC; the missing pieces are that `kiss.Params`/`pacer` have no notion of the port's maximum frame size, `[ax25] max_window` cannot express a mod-128 window, the RTT estimator can clamp T1 below its own link-derived floor, and negotiated XID limits are advertised but never consumed for TX.

**Tech Stack:** Go 1.24+ (`CGO_ENABLED=0`; `nix build nixpkgs#go` provides the toolchain if `go` is not on `PATH`). Existing test homes: `kiss/pacing_test.go`, `kiss/port_test.go`, `internal/bridge/bridge_test.go`, `ax25/l2/l2_test.go`, `internal/config` tests.

## Background

- `config.Port.Paclen` is already per-port and defaults to `0` meaning **256** (`internal/config/config.go`; example in `internal/config/example.ini`). `ax25/l2.DeriveParams` resolves it for L2 timers but the bridge only passes it to L2.
- `kiss.Params` currently has `OTABaud` but no max-frame field (`kiss/params.go`).
- `pacer.maxPacedFrameBytes` is hard-coded to `256 + 20` (`kiss/pacing.go`), and `maxLead()` uses that fixed value regardless of the port's actual PACLEN.
- `kiss.Port.writerLoop` is already paced per KISS frame and wraps writes in `txWriteTimeout` (currently 10s); `Port.Send` queues up to 64 frames. **Important:** the pacing sleep happens *before* the write-slot acquisition, outside `txWriteTimeout` — a long pacing delay never trips the write bound. Do not "fix" this; it is deliberate.
- The hard-coded 256-byte lead budget is the wrong size for a large-frame port, in two directions:
  - **Overflow:** with `paclen = 1024` the pacer's one-frame budget lets two ~1 KiB KISS frames land back-to-back at the TNC's serial ring (deliberate; matches the TNC's two-slot frame pool — see Out of Scope).
  - **Starvation (the sharper one today):** the current budget is 1.84s of air time at 1200 baud — only ~27% of one 1 KiB frame's ~7s. The pacer hands the *next* frame over only when the outstanding air time falls under 1.84s, so the TNC is always running on a sliver of margin instead of having the next frame staged in its second pool slot. Over a jittery Bluetooth link (write latency in the hundreds of ms to seconds), the TNC runs dry between frames. The pacer must treat roughly a 1 KiB frame as the unit of outstanding air time.

#### Verified TNC-side assumptions (UV-K3 v3 and DM-32 firmware trees, 2026-12-15)

Both radios' KISS TNC work was reviewed in `~/dev/uvk5_v3-tnc` (uncommitted working tree) and `~/dev/DM32-nxdn-p25` (committed state + the uncommitted `PLAN-kiss-v22-window.md` on `kiss-speed-il2p`). The host-side plan is checked against them:

- **Quansheng UV-K3 v3 (uncommitted tree):** `FRAME_MAX = 1124` — 10 addresses, 2-octet mod-128 control, PID, **1024-byte info**, FCS and KISS margin. PACLEN above 1024 is **dropped** (`nLost`; the README says so explicitly). The frame pool is **2 slots** shared TX/RX ("a pipeline, not a fixed window buffer"): windows *stream* through the slots as they free, verified in the firmware's own tests with a 63-frame v2.2 window and 8-frame single-keyup bursts. The USB CDC ring **stays 1 KiB** and is drained every 104 µs; when both slots are full the host's bytes wait in the ring and the ring **can lap if the host outruns the TNC** (the firmware detects and counts it). IL2P is capped by its 10-bit payload length (~1023 bytes of AX.25 frame) — a 1024-byte info field "is one byte beyond" and is not representable, so 1 KiB frames require IL2P off. 1200 baud AFSK only.
- **Baofeng DM-32 (committed today):** the transparent TNC is a **256-byte-info** device: `AX25_INFO_MAX = 256`, 8-slot pool of ~380-byte slots, 480-byte tone buffer; mod-128 two-byte control fields pass (the committed `kiss-ax25-v22.patch` widened `AX25_FRAME_MAX` for that), but larger info fields do not fit. Drops are counted in `host_dropped`.
- **Baofeng DM-32 (uncommitted plan):** `PLAN-kiss-v22-window.md` replaces the 8-slot pool with a byte-limited queue in the 10.5 KB DMR replay workspace: `AX25_TNC_INFO_MAX = 1024` (`AX25_TNC_FRAME_MAX` 1097, tone buffer 1536), **no frame-count window limit** — 9 × 1 KiB records or 127 × 64-byte records fit whole, and larger volumes "stream while the host paces itself". Its own words: **"Host pacing is cooperative; KISS has no flow control"** — a host that blasts a full maximum-size window overflows the queue and the drops are counted. IL2P is again capped near 1023 ("use FEC Off for the largest frames"). 1 KiB frames are for USB serial and KISS-over-TCP only (the UDP path is limited to 600-byte IP frames).
- **Neither radio supports 2 KiB frames.** Both cap at a 1024-byte info field (and both drop oversize frames by counter, not by error). tncd's own ceilings are higher (KISS RX decodes to 8192; XID encodes to 8191), so `paclen = 2048` remains legal in tncd for a future TNC — but today it would mean every I-frame is silently dropped by both radios.
- **Consequence for this plan:** the pacer's one-max-frame lead budget (at most one frame in flight plus one staged) is *exactly* the UV-K3's two-slot pool design and comfortably inside the DM-32's 9-record queue. Conversely, `tx_pacing = false` plus a large window is a *supported tncd configuration that these radios cannot survive* — the UV-K3's 1 KiB ring laps (corrupting the KISS byte stream) and the DM-32's queue drops. The docs task must say so.
- **Window ceiling:** `[ax25] max_window` is clamped 1..7 at load (`internal/config/config.go`, `MaxWindow int // default 3, clamped 1..7`). AX.25 v2.0/mod-8 caps the window at 7, but v2.2/SABME (mod-128) links may use up to 127. With the clamp, "large windows" is impossible no matter what the L2 engine supports — and the engine already handles arbitrary windows (`drainOutbound`, `dispatchI` gap checks, SREJ buffering all use `PortParams.MaxWindow` generically; `retransmitBuf`/`rxBuf` are keyed mod 128).
- **T1 estimator latent bug:** `updateSRTT` applies a flat 60s ceiling *after* the link-derived floor, and `t1Expired`'s Karn backoff caps at a flat 60s. When the floor exceeds 60s the estimator clamps T1 back *below the floor* — violating the invariant `TestT1FloorRespectsLinkSpeed`/`TestSRTTNeverSinksBelowTheLinkFloor` exist to protect (retransmit into still-draining in-flight data; that is the exact upload-corruption class the T1Floor fix addressed). Today no shipped config reaches floor > 60s (7-frame window of 256-byte frames at 300 baud ≈ 52.5s), but `paclen = 1024` at 300 baud (floor ≈ 195s) is *already configurable*, and any large window at 1200 baud makes it routine. This must be fixed before raising the window clamp.
- **XID negotiation is half-wired:** `dispatchXID` parses the peer's `WindowRx` and `IFieldLenRxBytes` but only uses them to (a) lower our *advertised* RX window and (b) negotiate SREJ. Our TX window and fragment size are never capped by the peer's advertised *receive* limits. With window ≤ 7 everywhere that was harmless (every peer accepts 7); with windows up to 127, a peer advertising WindowRx=7 would silently discard every frame beyond its window (gap > their window) while we keep transmitting — wasted air and REJ storms. Honoring the peer's limits is the "windows" half of v2.2 done correctly.
- XID encoding widths are already sufficient: `IFieldLenRx` is carried as 16-bit bits (max 8191 bytes) and `WindowRx` as one byte (max 255) — `ax25/xid.go`. KISS RX caps frames at `MaxFrameSize = 8192` (`kiss/framing.go`), comfortably above a 1 KiB paclen frame plus overhead. The AGWPE `'D'` handler passes payloads to `l2.SendData` intact, which fragments at the port's paclen — large client payloads already work end-to-end in the data path.
- **Negotiation timing race (applies even after the XID caps are consumed):** XID completes a full RF round trip *after* the link is up. `dispatchUA` fires the `Connected` hook (the AGWPE `'C'` frame) and sends our XID command in the same event; the peer's XID response arrives ~1 RTT later (~1-2 s at 1200 baud). A client that pushes data immediately after `'C'` (PAT does) has its payload fragmented at the *port's* paclen in `SendData` and drained to the air before the peer's limits can possibly be known. Worse, `retransmitBuf` stores whole frames, so retransmission replays the same oversize bytes forever — against a peer with a smaller I-field limit those early frames can never be delivered, and the connection dies via N2. Fragment size is decided once, at enqueue; the negotiation must therefore gate the *drain*, and the drain must be able to split already-queued chunks. See Task 7.

> This is open-loop host pacing. tncd cannot observe the TNC's serial ring occupancy; it prevents the host from intentionally running far ahead of the estimated air time. Firmware endpoint flow control/NAK is a separate firmware-side change.

> Baseline: `CGO_ENABLED=0 go test ./...` is green on `main` (verified before writing this plan). Every task below starts red and ends green.

---

### Task 1: Make the pacing budget frame-size aware

**Files:**
- Modify: `kiss/params.go`
- Modify: `kiss/pacing.go`
- Test: `kiss/pacing_test.go`

**Interfaces:**
- `Params` gains a per-port maximum frame size field, `MaxFrameBytes int`. Zero keeps the legacy `defaultMaxPacedFrameBytes = 256 + 20` default so existing callers/tests are unchanged.
- `newPacer(Params)` stores the effective max frame bytes; `pacer.maxLead()` uses that value instead of the fixed constant.
- `writerLoop` still calls `pacer.delayFor(len(frame), time.Now())`; `delayFor` already charges each frame's actual byte count.

- [ ] **Step 1: Add a failing test for the configured max frame**

In `kiss/pacing_test.go`, keep the existing tests (update references to the old constant as needed) and add:

```go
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
```

- [ ] **Step 2: Add a new large-frame pacing test**

Add a synthetic-clock test (no sleeps) using 1 KiB-sized frames:

```go
func TestPacerBoundsLargeFrameBacklog(t *testing.T) {
	pc := newPacer(Params{OTABaud: 1200, MaxFrameBytes: 1024 + 20})
	now := time.Now()
	const frameBytes = 1024 + 20
	// The first two max-size frames fit within the one-frame lead budget:
	// one is in flight and one is staged at the TNC.
	if d := pc.delayFor(frameBytes, now); d != 0 {
		t.Fatalf("first large frame delayed by %v, want 0", d)
	}
	if d := pc.delayFor(frameBytes, now); d != 0 {
		t.Fatalf("second large frame delayed by %v, want 0", d)
	}
	// The third must wait until the outstanding lead is back within one frame.
	if d := pc.delayFor(frameBytes, now); d <= 0 {
		t.Fatalf("third large frame accepted immediately; backlog is unbounded")
	}
}
```

- [ ] **Step 3: Run to verify the new tests fail**

Run: `CGO_ENABLED=0 go test ./kiss/ -run 'ConfiguredMaxFrame|LargeFrameBacklog' -v`

Expected: `TestPacerUsesConfiguredMaxFrameBytes` FAILs on the `large` assertion only (the `small` half already passes pre-fix because `maxLead()` today equals `airTime(276)`); `TestPacerBoundsLargeFrameBacklog` FAILs on the second frame (the old 1.84s lead budget delays it ~5.1s, because it is sized for 276 bytes rather than a 1 KiB frame).

- [ ] **Step 4: Implement `Params.MaxFrameBytes` and `pacer.maxFrameBytes`**

In `kiss/params.go` document the new field:

```go
	// MaxFrameBytes is the largest KISS/AX.25 frame handed to the transport,
	// in bytes, used to size the TX pacing lead budget. <=0 keeps the legacy
	// 256 + 20 default.
	MaxFrameBytes int
```

In `kiss/pacing.go`:
- Rename/keep the legacy constant as `defaultMaxPacedFrameBytes = 256 + 20`.
- Add `maxFrameBytes int` to `pacer`.
- In `newPacer`, use `p.MaxFrameBytes` when positive, otherwise the legacy default.
- Change `maxLead()` to `return pc.airTime(pc.maxFrameBytes)`.
- Update the comment that describes the lead budget to say it is one configured maximum-size frame, not a fixed 256-byte frame.

- [ ] **Step 5: Update existing tests to use the pacer's effective budget**

Replace references to the old package-level constant where the test needs the configured frame size with `pc.maxFrameBytes` (or the default constant for default-behavior tests). `TestPacerBoundsOutstandingAirTime` and `TestPacerBurstTakesAirTime` both reference `maxPacedFrameBytes` and must follow the rename. Do not change the test timing tolerances unless the expected value changed.

- [ ] **Step 6: Run the kiss tests**

Run: `CGO_ENABLED=0 go test ./kiss/ -v`

Expected: all existing pacing tests and the new tests PASS.

- [ ] **Step 7: Commit**

```bash
git add kiss/params.go kiss/pacing.go kiss/pacing_test.go
git commit -m "feat(kiss): size TX pacing lead budget from max frame bytes"
```

---

### Task 2: Resolve per-port PACLEN and pass it through both bridge connect paths

**Files:**
- Modify: `ax25/l2/l2.go` (export the overhead constant only)
- Modify: `internal/bridge/bridge.go` (`connectPort`, `connectPortWithBackoff`)
- Test: `internal/bridge/bridge_test.go`

**Interfaces:**
- `ax25/l2` exports its overhead constant (rename `ax25Overhead` → `Ax25Overhead`, value 20) so the bridge does not invent a second magic number. `kiss` keeps its own `defaultMaxPacedFrameBytes` (with a comment pointing at `l2.Ax25Overhead`) because `kiss` must not import `ax25/l2`.
- A single bridge helper, `kissParams(pc config.Port) kiss.Params`, builds the KISS parameters for a port:
  - copies `pc.KISS`;
  - resolves the effective PACLEN: `paclen := pc.Paclen; if paclen <= 0 { paclen = 256 }` (same rule as `l2.DeriveParams`);
  - always sets `MaxFrameBytes = paclen + l2pkg.Ax25Overhead` (harmless when pacing is off — the pacer only reads it when enabled — and keeps both connect paths identical);
  - sets `OTABaud = pc.OTABaudrate` only when `pc.TXPacing` is true (pacing disabled exactly as today).
- Both `connectPort` and `connectPortWithBackoff` use the helper, so reconnect cannot lose the pacing budget.

- [ ] **Step 1: Export the AX.25 overhead constant from ax25/l2**

In `ax25/l2/l2.go`, rename `ax25Overhead` to `Ax25Overhead` (update its two in-package uses: `DeriveParams` and the `portParams` fallback doc if it mentions it; grep for `ax25Overhead` to catch every use). Run `CGO_ENABLED=0 go test ./ax25/...` — must PASS (pure rename).

- [ ] **Step 2: Write a test proving per-port PACLEN reaches kiss.Params**

Add a bridge test (package `bridge`, testing the unexported helper directly):

```go
func TestKissParamsResolvesPaclen(t *testing.T) {
	// Configured paclen sizes the pacing budget (paclen + AX.25 overhead).
	got := kissParams(config.Port{TXPacing: true, OTABaudrate: 1200, Paclen: 1024})
	if want := 1024 + l2pkg.Ax25Overhead; got.MaxFrameBytes != want {
		t.Fatalf("MaxFrameBytes = %d, want %d", got.MaxFrameBytes, want)
	}
	if got.OTABaud != 1200 {
		t.Fatalf("OTABaud = %d, want 1200", got.OTABaud)
	}
	// Paclen 0/unset resolves to the 256 default.
	def := kissParams(config.Port{TXPacing: true, OTABaudrate: 1200, Paclen: 0})
	if want := 256 + l2pkg.Ax25Overhead; def.MaxFrameBytes != want {
		t.Fatalf("default MaxFrameBytes = %d, want %d", def.MaxFrameBytes, want)
	}
	// TXPacing off: OTABaud stays 0 (pacer disabled) exactly as before.
	off := kissParams(config.Port{TXPacing: false, OTABaudrate: 1200, Paclen: 1024})
	if off.OTABaud != 0 {
		t.Fatalf("OTABaud = %d with pacing off, want 0", off.OTABaud)
	}
}
```

- [ ] **Step 3: Run to verify the new bridge test fails**

Run: `CGO_ENABLED=0 go test ./internal/bridge/ -run 'KissParams' -v`

Expected: FAIL (compile error — `kissParams` does not exist yet).

- [ ] **Step 4: Implement the bridge helper and use it in both connect paths**

In `internal/bridge/bridge.go`:
- Add `kissParams` per the interface above.
- Replace the duplicated `params := pc.KISS` / `if pc.TXPacing { params.OTABaud = ... }` blocks in both `connectPort` and `connectPortWithBackoff` with `params := kissParams(pc)`.

- [ ] **Step 5: Check the config surface**

Confirm `internal/config` already parses per-port `paclen` and defaults it to `0` (meaning 256) — it does. Negative values resolve to the 256 default at the bridge boundary (`paclen <= 0`), matching `l2.DeriveParams`; do not change existing config semantics. No config change in this task.

- [ ] **Step 6: Run bridge/config tests**

Run: `CGO_ENABLED=0 go test ./internal/bridge/ ./internal/config/ ./ax25/... -v`

Expected: PASS, including existing reconnect tests.

- [ ] **Step 7: Commit**

```bash
git add ax25/l2/l2.go internal/bridge/bridge.go internal/bridge/bridge_test.go
git commit -m "fix(bridge): pass per-port paclen to TX pacing"
```

---

### Task 3: Add serial-buffer regression coverage for large-frame bursts

**Files:**
- Test: `kiss/pacing_test.go` and/or `kiss/port_test.go`

**Interfaces:**
- No new production API. This task uses the existing `pipeTransport`/`Port` test fixtures and the new `MaxFrameBytes` budget to prove a large-frame burst is spread instead of written all at once.

- [ ] **Step 1: Add a writerLoop test with large frames**

Add a test like `TestPortPacingLargeFrameBurst` using a `net.Pipe()` transport and a baud rate high enough to keep the test fast (e.g. `OTABaud: 9600`), `MaxFrameBytes: 1024 + 20`, and four payloads of ~1 KiB. Verify:
  - the transport receives the first frames promptly (within the lead budget);
  - the later frames are delayed relative to an unpaced control;
  - the total elapsed time is bounded by the predicted air time, not sub-millisecond.

Use the existing `TestPortPacingSpreadsBurst` structure but make the assertions based on `pc.maxLead()`/`airTime` and the configured max frame, not the old 256-byte constant. Keep test durations short (a few hundred ms at 9600 baud) and preserve `TestPortPacingAbortsOnClose`.

- [ ] **Step 2: Add a regression assertion for the default path**

Ensure a port with no `MaxFrameBytes` still uses the legacy 276-byte lead budget, and a port with `Paclen` configured uses its configured size. This guards against accidentally changing the default behavior for existing 256-byte users.

- [ ] **Step 3: Run the full Go test suite**

Run: `CGO_ENABLED=0 go test ./...`

Expected: PASS.

- [ ] **Step 4: Commit**

```bash
git add kiss/pacing_test.go kiss/port_test.go
git commit -m "test(kiss): cover large-frame TX pacing burst"
```

---

### Task 4: Fix the T1 estimator's floor-vs-ceiling conflict

`updateSRTT` and `t1Expired` clamp T1 at a flat 60s ceiling *unconditionally*, even when the link-derived floor is higher, so a large-paclen/large-window link gets its T1 clamped back below the time it physically takes to drain its own window — the retransmit-into-in-flight-data class of bug the floor was introduced to prevent. This is independently reachable today (`paclen = 1024` at 300 baud, window 7 → floor ≈ 195s) and becomes routine with large windows, so it must land before Task 5 raises the window clamp.

**Files:**
- Modify: `ax25/l2/l2.go` (`updateSRTT`, `t1Expired`)
- Test: `ax25/l2/l2_test.go`

**Interfaces:**
- In `updateSRTT`: the 60s ceiling applies only when the floor is below it. When `t1Floor >= t1Ceil`, the estimate is `max(srtt + 4*rttvar, t1Floor)` with no upper clamp (a link that physically needs > 60s per window must not be clamped under that; the estimate knows better than a flat constant).
- In `t1Expired`'s Karn backoff: the backoff cap becomes `max(t1Ceil, pp.T1Floor)`, and backoff is monotone — never shrinks the running timer. Rule:

```go
	prev := c.t1Value
	c.t1Value *= 2
	cap := t1Ceil
	if pp.T1Floor > cap {
		cap = pp.T1Floor
	}
	if prev >= cap {
		// Already at or beyond the cap: stop growing, do not shrink.
		c.t1Value = prev
	} else if c.t1Value > cap {
		c.t1Value = cap
	}
```

- Behavior for every existing (floor < 60s) configuration is bit-for-bit unchanged.

- [ ] **Step 1: Add a failing estimator test**

In `ax25/l2/l2_test.go` (next to `TestSRTTNeverSinksBelowTheLinkFloor`), using `DeriveParams(300, 7, 10, 180, 1024)` — 1 KiB frames at 300 baud, floor ≈ 195s:

```go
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
		t.Fatalf("t1Value = %v, want >= floor %v (ceiling must not cut below the floor)", c.t1Value, params.T1Floor)
	}
}
```

- [ ] **Step 2: Add a failing backoff test**

```go
// TestT1BackoffNeverShrinksBelowRunningValue: doubling a T1 above the flat
// ceiling must not clamp it back DOWN — backoff grows the timer or freezes it.
func TestT1BackoffNeverShrinksBelowRunningValue(t *testing.T) {
	params := DeriveParams(300, 7, 10, 180, 1024) // floor ≈ 195s, T1 ≈ 393s
	tbl := NewTable(newFakeClock(), Hooks{SendAX25: func(int, *ax25.Frame) {}}, []PortParams{params})
	c := newConn(0, "KU0HN", "N0CALL")
	c.State = Connected
	c.t1Value = params.T1
	tbl.t1Expired(c) // poll #1: also doubles T1 under today's code
	if c.t1Value < params.T1 {
		t.Fatalf("after T1 expiry, t1Value = %v, want >= running value %v", c.t1Value, params.T1)
	}
}
```

- [ ] **Step 3: Run to verify both fail**

Run: `CGO_ENABLED=0 go test ./ax25/l2/ -run 'CeilingNeverCuts|BackoffNeverShrinks' -v`

Expected: both FAIL — the estimator returns 60s (clamped below the 195s floor), and the backoff collapses T1 from 393s to 60s.

- [ ] **Step 4: Implement the two fixes**

In `updateSRTT`, replace the unconditional ceiling with a conditional one:

```go
	t1 := c.srtt + 4*c.rttvar
	if t1 < t1Floor {
		t1 = t1Floor
	}
	// The ceiling only applies below the floor: when the link physically
	// needs more than t1Ceil per window, clamping to t1Ceil would put T1
	// back under the floor the estimator exists to enforce.
	if t1Floor < t1Ceil && t1 > t1Ceil {
		t1 = t1Ceil
	}
	c.t1Value = t1
```

In `t1Expired`'s Karn backoff block, apply the monotone rule from the Interfaces section above. Update the surrounding comments to say the cap is `max(t1Ceil, T1Floor)` and never shrinks the running timer.

- [ ] **Step 5: Run the l2 suite**

Run: `CGO_ENABLED=0 go test ./ax25/l2/ -v`

Expected: all PASS, including `TestT1FloorRespectsLinkSpeed`, `TestSRTTNeverSinksBelowTheLinkFloor`, and the two new tests. Existing low-floor configs are provably unchanged (the new branches only engage when `T1Floor >= 60s`, which no default config reaches).

- [ ] **Step 6: Commit**

```bash
git add ax25/l2/l2.go ax25/l2/l2_test.go
git commit -m "fix(l2): T1 ceiling must never cut below the link-derived floor"
```

---

### Task 5: Allow large windows on v2.2 ports (per-port `max_window`)

Today `[ax25] max_window` is clamped 1..7 — a mod-8 limit applied to every link. AX.25 v2.2/SABME (mod-128) links may use up to 127. The L2 engine already handles arbitrary windows; only the config surface and the bridge's `DeriveParams` call need to change.

**TNC interop (verified):** both radios *stream* windows rather than buffering them whole — the UV-K3 v3 through its 2-slot pool (firmware-tested with a 63-frame window), the DM-32 through its planned byte-limited queue (127 short frames fit whole; larger byte volumes stream). Neither imposes a frame-count window limit, but both **require TX pacing to do it**: unpaced, the UV-K3's 1 KiB USB ring laps and the DM-32's queue drops. tncd's pacer supplies that pacing; `tx_pacing = false` plus a large window must be documented as unsupported on these TNCs (Task 8).

**Files:**
- Modify: `internal/config/config.go` (clamp, per-port key, resolution, validation)
- Modify: `internal/config/example.ini`
- Modify: `internal/bridge/bridge.go` (`Start`: per-port window into `DeriveParams`)
- Test: `internal/config` tests, `internal/bridge/bridge_test.go`

**Interfaces:**
- `[ax25] max_window`: clamp widens from `1..7` to `1..127` (global default; mod-8 safety is enforced per port, not globally).
- `[client.N]` gains an optional `max_window` key (add to `knownClientKeys`): per-port override, `0`/absent = use the `[ax25]` value.
- `config.Port` gains `MaxWindow int` — documented as the *resolved effective* window (override else global), validated against the port's `ax25_version`:
  - `ax25_version = 2.0` and effective > 7 → **config load error** (a mod-8 window above 7 is protocol nonsense; error loudly rather than silently clamp);
  - effective > 127 → **config load error**;
  - `ax25_version = 2.2` accepts 1..127.
- Bridge: a helper `l2ParamsFor(cfg *config.Config, i int) l2pkg.PortParams` builds one port's L2 params (the exact block currently inline in `Start`: `DeriveParams(p.OTABaudrate, p.MaxWindow, ...)` + `T1Setup` + `AX25Version` + `SREJ`), and `Start` uses it per port so the window is per-port instead of the shared `b.cfg.AX25.MaxWindow`.
- Note: `DeriveParams` already scales `T1`, `T1Floor`, and `T2` from `window × frameTime`, so timers follow large windows automatically — no timer math changes here (Task 4 already fixed the one place that math could go wrong).

- [ ] **Step 1: Add failing config tests**

In `internal/config` tests: write a temp INI with `[ax25] max_window = 127`, `[client.0]` a v2.2 port, and `[client.1]` a v2.2 port with `max_window = 7`. After `Load`:
  - `Ports[0].MaxWindow == 127` (inherits global);
  - `Ports[1].MaxWindow == 7` (per-port override);
  - a second INI with `[client.0] ax25_version = 2.0` and the same global 127 → `Load` returns an error naming `max_window`;
  - a third with `max_window = 200` on a v2.2 port → `Load` returns an error (out of range 1..127).

- [ ] **Step 2: Run to verify the config tests fail**

Run: `CGO_ENABLED=0 go test ./internal/config/ -run 'MaxWindow' -v`

Expected: FAIL — `Port.MaxWindow` does not exist / 127 is clamped to 7 today.

- [ ] **Step 3: Implement the config surface**

In `internal/config/config.go`:
- Widen the `[ax25]` clamp to `1..127` (update the `AX25.MaxWindow` doc comment: "default 3, clamped 1..127; mod-8 ports may not exceed 7 — enforced per port at load").
- Add `"max_window"` to `knownClientKeys`.
- Parse per-port: `portMaxWindow := getInt(s, "max_window", 0)`; resolve `effective := portMaxWindow; if effective == 0 { effective = maxWindow }`.
- Validate per the Interfaces section; store `MaxWindow: effective` in the `Port` struct with the "resolved effective window" doc comment.

- [ ] **Step 4: Add a failing bridge test for per-port window resolution**

Add to `internal/bridge/bridge_test.go`:

```go
func TestL2ParamsUsePerPortWindow(t *testing.T) {
	cfg := &config.Config{
		AX25: config.AX25{MaxWindow: 127, N2Retry: 10, T3Timeout: 180, Frack: 3},
	}
	cfg.Ports = append(cfg.Ports, config.Port{
		Type: "tcp", Host: "h", TCPPort: 1, OTABaudrate: 9600, Paclen: 1024,
		AX25Version: 22, SREJ: true, MaxWindow: 127,
	}, config.Port{
		Type: "tcp", Host: "h", TCPPort: 2, OTABaudrate: 1200, Paclen: 0,
		AX25Version: 20, SREJ: false, MaxWindow: 7,
	})
	p0 := l2ParamsFor(cfg, 0)
	if p0.MaxWindow != 127 {
		t.Fatalf("port 0 MaxWindow = %d, want 127", p0.MaxWindow)
	}
	if p0.Paclen != 1024 || p0.AX25Version != 22 || !p0.SREJ {
		t.Fatalf("port 0 params = %+v", p0)
	}
	p1 := l2ParamsFor(cfg, 1)
	if p1.MaxWindow != 7 {
		t.Fatalf("port 1 MaxWindow = %d, want 7", p1.MaxWindow)
	}
	if p1.Paclen != 256 { // resolved default
		t.Fatalf("port 1 Paclen = %d, want 256", p1.Paclen)
	}
}
```

(Adjust field setup to whatever `config.Port` requires to be constructible in tests; the assertions are the contract.)

- [ ] **Step 5: Run to verify the bridge test fails**

Run: `CGO_ENABLED=0 go test ./internal/bridge/ -run 'L2Params' -v`

Expected: FAIL (compile error — `l2ParamsFor` does not exist).

- [ ] **Step 6: Implement `l2ParamsFor` and use it in Start**

In `internal/bridge/bridge.go`:
- Add `l2ParamsFor(cfg *config.Config, i int) l2pkg.PortParams` containing exactly the per-port block currently inline in `Start` (`DeriveParams(p.OTABaudrate, p.MaxWindow, cfg.AX25.N2Retry, cfg.AX25.T3Timeout, p.Paclen)` then `T1Setup` from `cfg.AX25.Frack`, `AX25Version`, `SREJ`). The only behavioral change: `DeriveParams` receives `p.MaxWindow` (per-port resolved) instead of `cfg.AX25.MaxWindow`.
- `Start` loops `params[i] = l2ParamsFor(b.cfg, i)`.

- [ ] **Step 7: Run the full suite**

Run: `CGO_ENABLED=0 go test ./...`

Expected: PASS — existing bridge/config tests used windows ≤ 7, which remain valid under the widened clamp.

- [ ] **Step 8: Commit**

```bash
git add internal/config/config.go internal/config/example.ini internal/bridge/bridge.go internal/bridge/bridge_test.go
git commit -m "feat(config): per-port max_window up to 127 on v2.2 (mod-128) links"
```

---

### Task 6: Honor the peer's XID-advertised receive limits for our TX

tncd already parses the peer's XID `WindowRx` (their receive window) and `IFieldLenRxBytes` (their max I-field) but only uses them to lower our *advertised* RX window and negotiate SREJ. Our own TX ignores them. Harmless while every link's window is ≤ 7; data-losing once Task 5 allows 127 (frames beyond the peer's window are discarded by the peer). Both directions must be wired: the XID *command* we receive (we are the answerer) and the XID *response* we receive (we initiated).

**Files:**
- Modify: `ax25/l2/conn.go` (two fields + reset)
- Modify: `ax25/l2/l2.go` (`dispatchXID`, `drainOutbound`, `SendData`)
- Test: `ax25/l2/l2_test.go`

**Interfaces:**
- `Conn` gains two unexported fields:

```go
	// Peer-advertised receive limits from XID (0 = unset, use port params).
	// Our TX window and I-frame info size are bounded by what the peer says it
	// can RECEIVE, not by our own port defaults.
	txWindow  int
	txMaxInfo int
```

- `resetSeqs` clears both (a fresh SABM/SABME resets negotiated limits; a later XID re-learns them).
- `dispatchXID`, immediately after a successful `ParseXID` and before the command/response role split, records them for both roles:

```go
	if their.WindowRx > 0 {
		c.txWindow = their.WindowRx
	}
	if their.IFieldLenRxBytes > 0 {
		c.txMaxInfo = their.IFieldLenRxBytes
	}
```

- Two small resolvers, used everywhere the port params were used for TX sizing:

```go
// txWindowFor returns the effective TX window: the peer's XID-advertised
// receive window when set (never above the port's own window), else the port's.
func (t *Table) txWindowFor(c *Conn) int {
	pp := t.portParams(c.Port)
	if c.txWindow > 0 && c.txWindow < pp.MaxWindow {
		return c.txWindow
	}
	return pp.MaxWindow
}

// txMaxInfoFor returns the effective max I-frame info size for TX: the peer's
// XID-advertised receive I-field length when set (never above the port's
// paclen), else the port's paclen (resolved default 256 as today).
func (t *Table) txMaxInfoFor(c *Conn) int {
	pp := t.portParams(c.Port)
	if c.txMaxInfo > 0 && c.txMaxInfo < pp.Paclen {
		return c.txMaxInfo
	}
	return pp.Paclen
}
```

- `drainOutbound` uses `window := t.txWindowFor(c)` and `maxInfo := t.txMaxInfoFor(c)` (both replacing the direct `pp.MaxWindow`/`pp.Paclen` reads; keep the existing `maxInfo <= 0 → maxIFrameInfo` fallback). `SendData` fragments at `t.txMaxInfoFor(c)` instead of `pp.Paclen`.
- Our advertised RX values in XID responses are unchanged (the existing "keep the lower value" behavior mirrors Dire Wolf; see Out of Scope).

- [ ] **Step 1: Add failing tests**

In `ax25/l2/l2_test.go`, model on the existing XID tests (`TestXID*` in the SREJ suite build a mod-128 conn and dispatch an XID command via `OnFrame`):

```go
// TestXIDPeerWindowCapsOurTX: the peer's advertised WindowRx bounds our
// outstanding frames, so a window-127 port does not overrun a window-2 peer.
func TestXIDPeerWindowCapsOurTX(t *testing.T) {
	// Table with params[0].MaxWindow = 127, SREJ on, mod-128 conn CONNECTED.
	// Dispatch an XID command advertising WindowRx = 2.
	// SendData 5 distinct paclen-sized chunks; only 2 I-frames may be sent
	// (drainOutbound stops at the negotiated window), and both XID roles must
	// work: repeat with an XID *response* to our own XID command and assert
	// the same cap.
}

// TestXIDPeerPaclenCapsOurTXInfo: the peer's advertised IFieldLenRxBytes
// bounds our fragment size — SendData of 250 bytes with their 100-byte limit
// fragments 100+100+50, not paclen-sized chunks.
func TestXIDPeerPaclenCapsOurTXInfo(t *testing.T) {
	// Same harness; XID with IFieldLenRxBytes = 100; SendData(conn, 0xF0,
	// make([]byte, 250)); assert the queued I-frames' Info lengths are
	// 100, 100, 50.
}
```

Follow the existing XID tests' frame-building helpers exactly (they construct `ax25.XIDParams{...}` and `.Encode(true/false)`); the assertions above are the contract.

- [ ] **Step 2: Run to verify both fail**

Run: `CGO_ENABLED=0 go test ./ax25/l2/ -run 'XIDPeer' -v`

Expected: FAIL (compile error — `txWindow`/`txMaxInfo` do not exist), or, if fields are added first, behavioral FAIL (5 frames sent, paclen-sized chunks).

- [ ] **Step 3: Implement per the Interfaces section**

Add the `Conn` fields and `resetSeqs` clears; add `txWindowFor`/`txMaxInfoFor`; record the peer's limits in `dispatchXID` before the role split; switch `drainOutbound` and `SendData` to the resolvers.

- [ ] **Step 4: Run the l2 suite**

Run: `CGO_ENABLED=0 go test ./ax25/l2/ -v`

Expected: all PASS, including the existing SREJ/XID suite (existing fixtures advertise WindowRx 7 against port windows of 7 — capped at 7 either way, no behavioral change) and the two new tests.

- [ ] **Step 5: Commit**

```bash
git add ax25/l2/conn.go ax25/l2/l2.go ax25/l2/l2_test.go
git commit -m "feat(l2): cap our TX window and I-field size to the peer's XID limits"
```

---

### Task 7: Gate early TX on XID completion

Task 6 caps our TX once the peer's limits are known — but the client's first data is queued (and fragmented, at the *port's* paclen) up to one RF round trip *before* the XID exchange can complete. Because `retransmitBuf` replays whole frames, those pre-negotiation chunks can never be delivered to a smaller-limit peer: the transfer stalls and N2 tears the link down. Fix both halves: hold the drain until XID completes (or a bounded deadline passes), and let `drainOutbound` split queued chunks that exceed the *effective* max info size when the drain is released.

**Files:**
- Modify: `ax25/l2/conn.go` (fields + reset)
- Modify: `ax25/l2/l2.go` (`dispatchUA`, `dispatchSABME`, `dispatchXID`, `dispatchDM`/`dispatchFRMR` XID-reject branches, `drainOutbound`, `remove`)
- Test: `ax25/l2/l2_test.go`

**Interfaces:**
- `Conn` gains:

```go
	// txHold defers the first data drain until the XID exchange completes
	// (or gives up): the peer's advertised receive limits arrive ~1 RTT after
	// the link is up, and frames fragmented at our port default before then
	// could never be delivered to a smaller-limit peer — retransmitBuf
	// replays whole frames, so their size is decided once, here.
	txHold      bool
	txHoldTimer *engine.Timer
```

- A helper arms it where a mod-128/SREJ link becomes established — the same two places the XID exchange is expected: `dispatchUA`'s Connecting branch (initiator, next to `sendXIDCommand`) and `dispatchSABME`'s accept (answerer — the peer, as initiator, sends its XID command within a round trip):

```go
// startTXHold defers the first drain until the XID exchange resolves. The
// deadline is the connection-phase patience knob (frack, digi-scaled): one
// short XID frame on an idle link; expiry releases the hold and proceeds at
// port defaults, so a peer that never sends XID is delayed by one bounded
// interval, never stalled.
```

- Cleared (with timer cancelled) by: `dispatchXID` in **both** roles (right after recording the Task 6 caps); `dispatchDM`/`dispatchFRMR`'s `xidPending` branches (peer rejects XID → proceed at defaults, connection kept); timer expiry (stale-guarded closure, like `t1`: clears the flag and calls `drainOutbound`); `resetSeqs`/`remove` (a re-established conn re-arms via the establishment points).
- `drainOutbound` gains two changes:
  1. first line: `if c.txHold { return }` (next to the `remoteBusy` check);
  2. the send loop splits a coalesced chunk that exceeds the **effective** `maxInfo` (from `t.txMaxInfoFor(c)`): emit successive `maxInfo`-sized frames with their own NS until the remainder fits. Without this, chunks queued before negotiation (fragmented at the port paclen by `SendData`) would drain oversize the moment the gate lifts. The existing window check stays inside the loop, so a split pauses at the window bound exactly like any other burst.
- No gate on mod-8 links or v2.2 ports with `srej = false`: no XID exchange is expected there, so there is nothing to wait for (unchanged behavior; see Out of Scope).
- UA/RR/other supervisory frames are NOT held — only I-frame data.

- [ ] **Step 1: Add a failing initiator-path test**

Model on the existing SREJ/XID harness (`newHarness`, `setV22`, `mkFrame`):

```go
// TestXIDGateHoldsDataUntilNegotiated: the client's first data is queued
// ~1 RTT before the peer's XID response can arrive. The drain must hold
// until the exchange completes, then send at the NEGOTIATED size — a frame
// fragmented at our 1024 port default must never go on the air to a
// 128-byte peer, because retransmission can never shrink it.
func TestXIDGateHoldsDataUntilNegotiated(t *testing.T) {
	// v2.2 + SREJ port (paclen 1024). Connect (SABME), deliver UA.
	// SendData(conn, 0xF0, make([]byte, 1024)); assert zero I-frames sent.
	// Dispatch the XID response advertising IFieldLenRxBytes = 128.
	// Assert data now drains and every sent I-frame's Info is <= 128 bytes
	// (the gate released AND the queued 1024-chunk was split at drain time).
}
```

- [ ] **Step 2: Add failing answerer-path and fallback tests**

```go
// TestXIDGateAnswerer: same hold on an incoming SABME link — data queued
// before the peer's XID command arrives must wait, then drain at the caps
// the command carries.
func TestXIDGateAnswerer(t *testing.T) {
	// Incoming SABME on a v2.2/SREJ port; SendData; assert nothing sent;
	// dispatch XID command with WindowRx/IFieldLenRxBytes limits; assert
	// drain at those limits.
}

// TestXIDGateExpiresWithoutXID: a peer that never completes XID must not
// stall the link forever — after the frack-scaled deadline, data drains at
// the port defaults (exactly today's behavior, one bounded delay later).
func TestXIDGateExpiresWithoutXID(t *testing.T) {
	// Connect, SendData, advance the fake clock past setupT1; assert the
	// queued data drains at the port paclen.
}

// TestXIDGateClearedOnXIDRejection: a DM answering our XID releases the hold
// and keeps the connection (the existing xidPending DM path), so data flows
// at defaults instead of wedging.
func TestXIDGateClearedOnXIDRejection(t *testing.T) {
	// Connect (XID sent), dispatch DM; assert conn still Connected, hold
	// released, queued data drains.
}
```

- [ ] **Step 3: Run to verify all four fail**

Run: `CGO_ENABLED=0 go test ./ax25/l2/ -run 'XIDGate' -v`

Expected: FAIL — today the first data drains immediately at the port paclen (nothing holds it), and queued chunks are never split.

- [ ] **Step 4: Implement per the Interfaces section**

`Conn` fields + `resetSeqs`/`remove` handling; `startTXHold` with the stale-guarded deadline timer; gate at `dispatchUA` (initiator) and `dispatchSABME` (answerer); clear at `dispatchXID` (both roles), the DM/FRMR `xidPending` branches, and timer expiry; `drainOutbound` hold + drain-time splitting against `t.txMaxInfoFor(c)`.

- [ ] **Step 5: Run the l2 suite**

Run: `CGO_ENABLED=0 go test ./ax25/l2/ -v`

Expected: all PASS — in particular the existing SREJ/XID suite (the gate only delays the first drain by ≤ the deadline; no existing test asserts data-on-the-air within the pre-XID window except via paths that also complete XID first — if any does, extend it to complete the XID exchange rather than weakening the gate).

- [ ] **Step 6: Commit**

```bash
git add ax25/l2/conn.go ax25/l2/l2.go ax25/l2/l2_test.go
git commit -m "fix(l2): gate first TX on XID completion and split pre-negotiation chunks"
```

---

### Task 8: Documentation and stale-size comments

**Files:**
- Modify: `internal/frontend/agwpe/handler.go` (one log message)
- Modify: `ax25/l2/l2.go` (two stale comments)
- Modify: `README.md` (TX Pacing + AX.25 window sections)
- Modify: `internal/config/example.ini` (`paclen`, `tx_pacing`, `max_window` comments)

- [ ] **Step 1: Fix stale "256/128-byte" wording in code comments and logs**

- `internal/frontend/agwpe/handler.go` `'D'` queue-full log: "dropped %d of the payload's 256-byte chunks" → "dropped %d paclen-sized chunks" (the chunk size has been the port's paclen since the N1 feature; the log text lies).
- `ax25/l2/l2.go` `SendData` doc: "fragments payload into ≤128-byte chunks" → "into ≤paclen-byte chunks".
- `ax25/l2/l2.go` `drainOutbound` doc: "Coalesces adjacent same-PID chunks up to 256 bytes" → "up to the port's effective max info size".
- No behavior changes in this step — comments and one log string only.

- [ ] **Step 2: Update README TX Pacing**

In the TX Pacing section, clarify that the lead budget is one maximum-size frame for the port's configured `paclen` (default 256 when unset), and that `tx_pacing = false` disables pacing per port. Note that the pacer bounds estimated air time; it does not inspect the TNC's serial ring or provide feedback flow control.

- [ ] **Step 3: Document window sizing, TNC frame capacities, and pacing requirements in README and example.ini**

- README (the AX.25 feature list / config reference): `[ax25] max_window` is the global default (1..127) and `[client.N] max_window` overrides it per port; v2.0 (mod-8) ports are held to the spec limit of 7 and reject more at `tncd check`; large windows are a v2.2/mod-128 feature and only make sense on links fast enough to drain them (T1 scales with window × frame time — see the T1 section).
- README and example.ini, a short "matching the TNC" note: `paclen` must not exceed the TNC's frame capacity — **UV-K3 v3: 1024 (oversize frames are dropped by the TNC, counted in its own loss counter); DM-32 firmware as of 2.1.0: 256 (larger I-fields do not fit its buffers); a future DM-32 build raises it to 1024.** With IL2P framing enabled on the TNC, the largest representable frame is ~1023 bytes of AX.25 — keep `paclen` at ~1000 or less, or turn FEC off.
- README TX Pacing section, one sentence: with large frames or windows, `tx_pacing` must stay on — the KISS TNCs in the field buffer at most a few frames (the UV-K3 v3 keeps a two-slot pool and a 1 KiB USB ring; the DM-32 counts queue drops), so an unpaced full-window burst is dropped or corrupted at the TNC, not throttled.
- example.ini, next to `paclen` / `tx_pacing`: note that the pacer uses `paclen` as the maximum frame size (default 256) and that a larger PACLEN requires matching `ota_baudrate` and TNC buffer capacity.
- example.ini, new commented `# max_window = N` line in `[client.0]` (per-port override; v2.2 links may use up to 127, v2.0 links max 7).

- [ ] **Step 4: Run sanity checks**

Run: `CGO_ENABLED=0 go test ./...` and `CGO_ENABLED=0 go run ./cmd/tncd check -c internal/config/example.ini`

Expected: tests PASS and the example config still validates.

- [ ] **Step 5: Commit**

```bash
git add internal/frontend/agwpe/handler.go ax25/l2/l2.go README.md internal/config/example.ini
git commit -m "docs: PACLEN-aware TX pacing, per-port windows, and honest chunk-size comments"
```

---

### Acceptance Criteria

**Pacing (Tasks 1-3):**
- Default behavior is unchanged for `Paclen` unset/256: the lead budget remains the existing 276-byte frame.
- A port configured with `Paclen: 1024` hands at most two max-size frames to the TNC before the pacer starts delaying; the third waits for the outstanding estimated air time to fall back within one max frame. This matches the intended one-in-flight + one-staged pipeline and prevents the host from dumping a whole window into the serial buffer — while keeping enough margin that a jittery Bluetooth link no longer risks running the TNC dry between 1 KiB frames.
- Both initial connection and reconnect use the per-port PACLEN-derived `MaxFrameBytes`.
- `tx_pacing = false` remains an explicit unpaced escape hatch.

**T1 estimator (Task 4):**
- With any `T1Floor < 60s` configuration, `updateSRTT` and Karn backoff behave exactly as before.
- With `T1Floor >= 60s` (large paclen on slow links, large windows), T1 never drops below the floor, and backoff never shrinks the running timer.

**Windows (Task 5):**
- `[ax25] max_window` accepts 1..127; `[client.N] max_window` overrides per port; both initial connect and the resolved `Port.MaxWindow` feed `DeriveParams`.
- A v2.0 port with an effective window above 7 fails at config load with an error naming `max_window`; a v2.2 port accepts up to 127.
- T1/T1Floor/T2 scale with window × frame time via the existing `DeriveParams` math.

**XID limits (Tasks 6-7):**
- Our TX window and fragment size are capped by the peer's advertised `WindowRx`/`IFieldLenRxBytes` from XID in both roles (command received as answerer, response received as initiator), reset on re-establishment.
- No I-frame goes on the air before the XID exchange completes on a mod-128/SREJ link (or its bounded deadline expires): the client's pre-negotiation payload is held in the outbound queue, then split to the negotiated size at drain time. A peer that rejects or never answers XID is delayed by the frack-scaled deadline and then proceeds at port defaults — never stalled.
- Advertising/negotiating SREJ is unchanged; links whose peers send no XID behave exactly as before.

**General:**
- All Go tests pass, including existing pacing, port, bridge, reconnect, L2 regression, and config tests.
- Documentation accurately describes the open-loop nature of pacing, the per-port window surface, the estimator's floor rule, and the verified TNC-side capacities (UV-K3 v3: paclen ≤ 1024, two-slot streaming pool, 1 KiB ring; DM-32 today: paclen ≤ 256 until its queued-TNC firmware lands) so operators can match `paclen` and `max_window` to their radio.
- **Release gate:** do NOT cut a release or tag until large-frame and large-window operation has been tested OTA on real hardware (per the repo release checklist step 3). Unit tests and the firmware cross-check are not a substitute for on-air validation.

### Out of Scope / Follow-ups

- **Firmware endpoint flow control (USB OUT NAK / backpressure):** not part of this plan, and now verified against both firmware trees rather than assumed. Neither radio implements KISS-level flow control: the UV-K3 v3 lets the host block in its **1 KiB** USB ring when its 2-slot pool is full, but the ring *laps* (and the corruption is only counted, not prevented) if the host sustains writes faster than the pool drains; the DM-32 (today and in the uncommitted queue plan) simply **drops** with a `host_dropped` counter. Both firmware designs explicitly assume cooperative host pacing — the DM-32 plan states "Host pacing is cooperative; KISS has no flow control." tncd's pacer is that cooperation; firmware-side backpressure remains a follow-up on the radio side.
- **Firmware frame-capacity changes:** the DM-32's 1 KiB-frame queue (uncommitted `PLAN-kiss-v22-window.md`: byte-limited queue in the 10.5 KB DMR replay workspace, tone buffer 1536, KISS-over-TCP streaming fix) is firmware work tracked in that repo, not here. tncd needs no change for it — `paclen` is already per-port — but operators must keep `paclen` within the TNC's actual capacity until it lands (256 on a current DM-32).
- **Changing `txWriteTimeout` or `txCh` depth:** keep the existing 10-second write safety bound and 64-frame queue. The pacing sleep is deliberately outside the write timeout (a long pace never trips it); a configured max frame at a supported baud does not change that.
- **IL2P on-air coding overhead:** tncd paces from KISS/AX.25 frame length. If IL2P is enabled on the TNC, the encoded on-air frame is larger **and the payload is smaller**: IL2P's 10-bit payload length caps it near 1023 bytes of AX.25 frame on both radios, so a 1024-byte info field is not representable and is dropped by the TNC — with IL2P on, keep `paclen` at ~1000 or less, or turn FEC off (both radios' own docs say the same). A future follow-up may expose a conservative pacing-overhead setting or TNC framing awareness. This does not affect the serial byte count and is not required to fix host-to-TNC buffering.
- **Per-TNC ring sizes:** tncd cannot observe a TNC's buffer occupancy, so the lead budget follows the configured PACLEN and the operator must keep `paclen` within the TNC's actual frame and buffer capacity (the "Verified TNC-side assumptions" table above records the two known radios; other TNCs need the same check by hand).
- **Multi-SREJ and RNR-driven host backpressure:** single-SREJ (separate SREJ frames) is the negotiated mode and stays; the X.25-style multi-SREJ packed info field and RNR-triggered TX queue management are future work.
- **XID answerer advertising a lowered RX window:** the existing "keep the lower value" behavior mirrors Dire Wolf and is left alone.
- **No-negotiation links:** v2.0 (mod-8) and v2.2-with-`srej=false` links never exchange XID (the initiator only sends it for SREJ), so the peer's limits are unknowable there — operators must set `paclen`/`max_window` to match the peer manually, as they do today. The gate is tied to the SREJ/mod-128 condition precisely because that is where an XID exchange exists to wait for.
- **Mid-connection XID re-negotiation:** a second XID arriving mid-session updates the caps (Task 6 records whatever the last exchange said), but frames already sent keep their size — AX.25 sequence numbers make in-flight re-fragmentation impossible. Not a real scenario today (no implementation re-XIDs mid-session); noted so the asymmetry is deliberate.
- **e2e/OTA validation:** the e2e harness runs at default paclen/window; large-frame and large-window behavior against real TNCs is covered by the release checklist's step 3 (hardware OTA round-trip; see `docs/superpowers/specs/phase3.5-ota-checklist.md` for the SREJ precedent). No e2e code changes in this plan.
