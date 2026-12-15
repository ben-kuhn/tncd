# Host TX Pacing for Large Frames Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Make tncd's KISS TX pacer size its lead budget from the port's configured `paclen` instead of the hard-coded 256-byte assumption, so a host using large frames or a large window cannot hand the TNC a burst larger than it can drain through its serial/USB receive buffer.

**Architecture:** All host-side, no on-air protocol change. The existing `tx_pacing` feature already bounds the estimated air time outstanding at the TNC; the missing piece is that `kiss.Params` / `pacer` have no notion of the port's actual maximum frame size. Add a per-port max-frame budget to `kiss.Params`, resolve it from `config.Port.Paclen` in the bridge, and verify the pacing window with large frames.

**Tech Stack:** Go 1.24+ (`CGO_ENABLED=0`), existing `kiss/pacing_test.go`, `kiss/port_test.go`, `internal/bridge/bridge_test.go`, `internal/config` tests.

## Background

- `config.Port.Paclen` is already per-port and defaults to `0` meaning **256** (`internal/config/config.go`; example in `internal/config/example.ini`). `ax25/l2.DeriveParams` resolves it for L2 timers but the bridge only passes it to L2.
- `kiss.Params` currently has `OTABaud` but no max-frame field (`kiss/params.go`).
- `pacer.maxPacedFrameBytes` is hard-coded to `256 + 20` (`kiss/pacing.go`), and `maxLead()` uses that fixed value regardless of the port's actual PACLEN.
- `kiss.Port.writerLoop` is already paced per KISS frame and wraps writes in `txWriteTimeout` (currently 10s); `Port.Send` queues up to 64 frames.
- The target TNC can now carry 1 KiB AX.25 frames (and has a 1 KiB USB ring), so a 256-byte lead budget is the wrong size. With `paclen = 1024`, the pacer must treat roughly a 1 KiB frame as the unit of outstanding air time, not 276 bytes.
- The pacer keeps one max frame of air-time lead, i.e. one frame in flight plus one staged at the TNC. That matches the target TNC's two-slot frame pool, but it does not replace firmware endpoint flow control for a ring smaller than two KISS-wrapped max frames.

> This is open-loop host pacing. tncd cannot observe the TNC's serial ring occupancy; it prevents the host from intentionally running far ahead of the estimated air time. Firmware endpoint flow control/NAK is a separate firmware-side change.

---

### Task 1: Make the pacing budget frame-size aware

**Files:**
- Modify: `kiss/params.go`
- Modify: `kiss/pacing.go`
- Test: `kiss/pacing_test.go`

**Interfaces:**
- `Params` gains a per-port maximum frame size field, e.g. `MaxFrameBytes int`. Zero keeps the legacy `defaultMaxPacedFrameBytes = 256 + 20` default so existing callers/tests are unchanged.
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

Expected: `TestPacerUsesConfiguredMaxFrameBytes` FAIL (the large lead still uses the old 276-byte budget); `TestPacerBoundsLargeFrameBacklog` FAIL on the second frame (the old 1.84s lead budget delays it, because it is sized for 276 bytes rather than a 1 KiB frame).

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

Replace references to the old package-level constant where the test needs the configured frame size with `pc.maxFrameBytes` (or the default constant for default-behavior tests). Do not change the test timing tolerances unless the expected value changed.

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
- Modify: `internal/bridge/bridge.go` (`connectPort`, `connectPortWithBackoff`)
- Test: `internal/bridge/bridge_test.go`
- Possibly expose a shared helper from `ax25/l2/l2.go` if the existing `ax25Overhead` constant should be reused rather than duplicated

**Interfaces:**
- A single bridge helper, e.g. `kissParams(pc config.Port) kiss.Params`, builds the KISS parameters for a port:
  - copies `pc.KISS`;
  - when `pc.TXPacing` is true, sets `OTABaud` and sets `MaxFrameBytes` from the resolved PACLEN;
  - `Paclen <= 0` resolves to **256** (the config default);
  - the max-frame value includes the AX.25 overhead used for timing (the current `ax25/l2` convention is `Paclen + 20`; avoid two independent magic numbers if practical).
- Both `connectPort` and `connectPortWithBackoff` use the helper, so reconnect cannot lose the pacing budget.

- [ ] **Step 1: Write a test proving per-port PACLEN reaches kiss.Params**

Add a bridge test that constructs a `config.Port{TXPacing: true, OTABaudrate: 1200, Paclen: 1024, KISS: kiss.Params{...}}` and asserts the resolved KISS params contain the expected `MaxFrameBytes` (for example `1024 + 20`), and that a port with `Paclen: 0` resolves to the 256 default (`256 + 20`). If the helper is unexported, test it in package `bridge`; if testing through `connectPort`, use the existing fake transport/reconnect fixtures.

Also cover `TXPacing: false`: `MaxFrameBytes` must not affect behavior because the pacer is disabled (`OTABaud` stays unset/zero as today).

- [ ] **Step 2: Run to verify the new bridge test fails**

Run: `CGO_ENABLED=0 go test ./internal/bridge/ -run 'Pacing|Paclen' -v`

Expected: the new max-frame assertion FAIL before the helper is wired.

- [ ] **Step 3: Implement the bridge helper and use it in both connect paths**

In `internal/bridge/bridge.go`:
- Factor the duplicated `params := pc.KISS` / `if pc.TXPacing { params.OTABaud = ... }` blocks into `kissParams`.
- Resolve the per-port PACLEN using the same default rule as `l2.DeriveParams` (`paclen <= 0` → 256) and the same AX.25 overhead convention as the timer calculation.
- Set `params.MaxFrameBytes` when pacing is enabled. If `pc.TXPacing` is false, leave the pacer disabled exactly as before.
- Use the helper from both `connectPort` and `connectPortWithBackoff`.

- [ ] **Step 4: Check the config surface**

Confirm `internal/config` already parses per-port `paclen` and defaults it to `0` (meaning 256). If validation is missing for negative values, resolve/treat `<= 0` as the default at the bridge boundary rather than changing existing config semantics. Add a config comment only if the new pacing behavior needs to be documented there.

- [ ] **Step 5: Run bridge/config tests**

Run: `CGO_ENABLED=0 go test ./internal/bridge/ ./internal/config/ -v`

Expected: PASS, including existing reconnect tests.

- [ ] **Step 6: Commit**

```bash
git add internal/bridge/bridge.go internal/bridge/bridge_test.go
git commit -m "fix(bridge): pass per-port paclen to TX pacing"
```

---

### Task 3: Add serial-buffer regression coverage for large-frame bursts

**Files:**
- Test: `kiss/pacing_test.go` and/or `kiss/port_test.go`

**Interfaces:**
- No new production API. This task uses the existing `pipeTransport`/`Port` test fixtures and the new `MaxFrameBytes` budget to prove a large-frame burst is spread instead of written all at once.

- [ ] **Step 1: Add a writerLoop test with large frames**

Add a test like `TestPortPacingLargeFrameBurst` using a `net.Pipe()` transport and a baud rate high enough to keep the test fast (e.g. `OTABaud: 9600` or higher), `MaxFrameBytes: 1024 + 20`, and four payloads of ~1 KiB. Verify:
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

### Task 4: Document the PACLEN pacing behavior

**Files:**
- Modify: `README.md` (TX Pacing section)
- Modify: `internal/config/example.ini` (paclen / tx_pacing comments)

- [ ] **Step 1: Update README TX Pacing**

In the TX Pacing section, clarify that the lead budget is one maximum-size frame for the port's configured `paclen` (default 256 when unset), and that `tx_pacing = false` disables pacing per port. Note that the pacer bounds estimated air time; it does not inspect the TNC's serial ring or provide feedback flow control.

- [ ] **Step 2: Update example.ini comments**

Next to `paclen` / `tx_pacing`, note that the pacer uses `paclen` as the maximum frame size (default 256) and that a larger PACLEN requires matching `ota_baudrate` and TNC buffer capacity.

- [ ] **Step 3: Run markdown/config sanity checks**

Run: `CGO_ENABLED=0 go test ./...` and verify `tncd check -c internal/config/example.ini` (or the repository's existing config-check command) still accepts the example.

- [ ] **Step 4: Commit**

```bash
git add README.md internal/config/example.ini
git commit -m "docs: describe PACLEN-aware TX pacing"
```

---

### Acceptance Criteria

- Default behavior is unchanged for `Paclen` unset/256: the lead budget remains the existing 276-byte frame.
- A port configured with `Paclen: 1024` hands at most two max-size frames to the TNC before the pacer starts delaying; the third waits for the outstanding estimated air time to fall back within one max frame. This matches the intended one-in-flight + one-staged pipeline and prevents the host from dumping a whole window into the serial buffer.
- Both initial connection and reconnect use the per-port PACLEN-derived `MaxFrameBytes`.
- `tx_pacing = false` remains an explicit unpaced escape hatch.
- All Go tests pass, including existing pacing, port, bridge, reconnect, and config tests.
- Documentation accurately describes the open-loop nature of pacing.

### Out of Scope / Follow-ups

- **Firmware endpoint flow control (USB OUT NAK / backpressure):** not part of this plan. The TNC currently exposes a 1 KiB USB ring; host pacing is the first line of defense. The pacer deliberately keeps one max-size frame in flight plus one staged (matching the TNC's two-slot pool); if a TNC ring cannot absorb two KISS-wrapped max frames, endpoint flow control or a smaller PACLEN is still required.
- **Changing `txWriteTimeout` or `txCh` depth:** keep the existing 10-second write safety bound and 64-frame queue unless a configured max frame at a supported baud genuinely exceeds the timeout in a future requirement.
- **IL2P on-air coding overhead:** tncd paces from KISS/AX.25 frame length. If IL2P is enabled on the TNC, the encoded on-air frame is larger; a future follow-up may expose a conservative pacing-overhead setting or TNC framing awareness. This does not affect the serial byte count and is not required to fix host-to-TNC buffering.
- **Per-TNC ring sizes:** tncd cannot know the TNC's serial buffer depth. The plan ensures the lead budget follows the configured PACLEN; an operator must keep `paclen` within the TNC's supported frame and buffer size.
