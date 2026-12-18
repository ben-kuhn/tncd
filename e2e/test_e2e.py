"""End-to-end integration tests using Direwolf and PAT."""

import asyncio
import json
import os
import re
import shutil
import sys
import socket
import subprocess
import threading
import time
import urllib.request
from pathlib import Path

import pytest

from conftest import tncd_command


pytestmark = [
    pytest.mark.skipif(
        not shutil.which("direwolf"), reason="direwolf not installed"
    ),
    pytest.mark.skipif(
        not shutil.which("pw-link"), reason="pipewire not available"
    ),
]

needs_pat = pytest.mark.skipif(
    not shutil.which("pat"), reason="pat not installed"
)


def free_port():
    """Return a free TCP port in the range Direwolf accepts (1024-49151)."""
    import random
    while True:
        port = random.randint(10000, 49151)
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
            try:
                s.bind(("127.0.0.1", port))
                return port
            except OSError:
                continue


def wait_for_port(port, host="127.0.0.1", timeout=60.0):
    """Block until a TCP port is accepting connections."""
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        try:
            with socket.create_connection((host, port), timeout=0.5):
                return True
        except OSError:
            time.sleep(0.1)
    raise TimeoutError(f"Port {port} not ready after {timeout}s")


# PW_TIMEOUT bounds every pw-* control call (pw-dump/pw-cli/pw-metadata/pw-link).
# These are round-trips against the running PipeWire daemon, and under a heavily
# loaded box (a full nix build can push load past 20) a client's first connection
# or a metadata mutation can take multiple seconds. 5s timeouts turned the
# harness into a load detector — every fixture errored before any test ran —
# while the audio assertions themselves already tolerate (and detect) real
# glitching. 30s keeps the harness usable on a busy box without masking
# failures: a call that still has not completed in 30s is a real problem.
PW_TIMEOUT = 30


def kill_proc(proc):
    """Terminate a subprocess, escalating to SIGKILL if needed."""
    if proc.poll() is not None:
        return
    proc.terminate()
    try:
        proc.wait(timeout=5)
    except subprocess.TimeoutExpired:
        proc.kill()
        proc.wait(timeout=5)


def get_pw_ports(pid):
    """Find PipeWire port IDs for a Direwolf process by its PID.

    Returns dict with:
      - 'tx_output': playback output port ID (TX audio out, first channel)
      - 'rx_input': capture input port ID (RX audio in)
      - 'all': list of all port IDs (for disconnecting defaults)

    PipeWire object hierarchy: Client (has PID) → Node (has client.id) → Port (has node.id)
    Direwolf creates two nodes:
      - alsa_playback.direwolf: output_FL, output_FR (TX audio)
      - alsa_capture.direwolf: input_MONO (RX audio), monitor_MONO
    """
    result = subprocess.run(
        ["pw-dump"], capture_output=True, text=True, timeout=PW_TIMEOUT,
    )
    data = json.loads(result.stdout)

    # Find client IDs belonging to this PID
    client_ids = set()
    for obj in data:
        props = obj.get("info", {}).get("props", {})
        if (props.get("application.process.id") == pid
                and obj.get("type") == "PipeWire:Interface:Client"):
            client_ids.add(obj["id"])

    # Find node IDs and their names belonging to those clients
    nodes = {}  # node_id -> node_name
    for obj in data:
        props = obj.get("info", {}).get("props", {})
        if (props.get("client.id") in client_ids
                and obj.get("type") == "PipeWire:Interface:Node"):
            nodes[obj["id"]] = props.get("node.name", "")

    # Find relevant ports
    tx_output = None
    rx_input = None
    all_ports = []
    for obj in data:
        if obj.get("type") != "PipeWire:Interface:Port":
            continue
        props = obj.get("info", {}).get("props", {})
        node_id = props.get("node.id")
        if node_id not in nodes:
            continue
        port_id = obj["id"]
        port_name = props.get("port.name", "")
        node_name = nodes[node_id]
        all_ports.append(port_id)

        # TX: first output channel from playback node
        if "playback" in node_name and port_name == "output_FL":
            tx_output = port_id
        # RX: input from capture node (input_MONO with ADEVICE default,
        # input_FL when addressed as an explicit pipewire:NODE device)
        if "capture" in node_name and port_name in ("input_MONO", "input_FL"):
            rx_input = port_id

    return {"tx_output": tx_output, "rx_input": rx_input, "all": all_ports}


def pw_disconnect_links(port_ids, pw_data):
    """Disconnect all PipeWire links involving the given port IDs."""
    port_set = set(port_ids)
    for obj in pw_data:
        if obj.get("type") != "PipeWire:Interface:Link":
            continue
        props = obj.get("info", {}).get("props", {})
        out_port = props.get("link.output.port")
        in_port = props.get("link.input.port")
        if out_port in port_set or in_port in port_set:
            link_id = obj["id"]
            subprocess.run(
                ["pw-link", "-d", str(link_id)],
                capture_output=True, timeout=PW_TIMEOUT,
            )


def pw_set_capture_volume(pid, volume, pw_data):
    """Set the capture node volume for a Direwolf process.

    This ensures the audio level Direwolf receives is appropriate for
    AFSK demodulation (~50 on Direwolf's scale).
    """
    client_ids = set()
    for obj in pw_data:
        props = obj.get("info", {}).get("props", {})
        if (props.get("application.process.id") == pid
                and obj.get("type") == "PipeWire:Interface:Client"):
            client_ids.add(obj["id"])

    for obj in pw_data:
        if obj.get("type") != "PipeWire:Interface:Node":
            continue
        props = obj.get("info", {}).get("props", {})
        if (props.get("client.id") in client_ids
                and "capture" in props.get("node.name", "")):
            subprocess.run(
                ["pw-cli", "s", str(obj["id"]),
                 "Props", f"{{ channelVolumes: [{volume}] }}"],
                capture_output=True, timeout=PW_TIMEOUT,
            )


def pw_configure_for_test():
    """Configure PipeWire settings for reliable AFSK audio.

    Ensures 44100 Hz is in the allowed rates and the quantum is large
    enough for clean resampling.  Saves original settings for restore.
    Returns a dict of original settings.
    """
    result = subprocess.run(
        ["pw-metadata", "-n", "settings"],
        capture_output=True, text=True, timeout=PW_TIMEOUT,
    )
    original = {}
    for line in result.stdout.splitlines():
        for key in ("clock.allowed-rates", "clock.quantum",
                     "clock.min-quantum", "clock.max-quantum"):
            if f"key:'{key}'" in line:
                # Extract value between value:' and ' type:
                m = re.search(r"value:'(.+?)'\s+type:", line)
                if m:
                    original[key] = m.group(1)

    settings = {
        "clock.allowed-rates": "[ 44100, 48000 ]",
        "clock.quantum": "1024",
        "clock.min-quantum": "256",
        "clock.max-quantum": "8192",
    }
    for key, value in settings.items():
        subprocess.run(
            ["pw-metadata", "-n", "settings", "0", key, value],
            capture_output=True, timeout=PW_TIMEOUT,
        )

    return original


def pw_restore_settings(original=None):
    """Reset PipeWire clock settings to the system defaults.

    Deletes the runtime overrides applied by pw_configure_for_test() so
    PipeWire falls back to its configured default.clock.* values.  We
    deliberately do NOT replay a captured snapshot for the quantum keys:
    replaying a snapshot taken while the graph was already in a bad state
    would re-break audio.

    EXCEPTION — clock.allowed-rates must never be deleted.  PipeWire's
    settings-metadata handler (src/pipewire/settings.c, 1.6.12 through
    current master) NULL-guards every other clock.* key with
    ``value ? atoi(value) : 0``, but the clock.allowed-rates branch calls
    parse_uint32_array(value) unconditionally, and that strlen()s its
    argument.  A metadata DELETE — which pw-metadata -d sends as a
    NULL-valued set_property — therefore SIGSEGVs the daemon.  Every e2e
    session that reached this restore killed pipewire: restart loop, a
    ~100MB core dump per crash (the I/O stalls), and every audio client —
    the desktop's browser included — stalled on reconnect (the periodic
    freezes).  So the pre-test value captured by pw_configure_for_test()
    is replayed instead: same end state, no crash.  With no capture,
    leave the key alone rather than send the crashing delete.
    """
    for key in ("clock.quantum", "clock.min-quantum", "clock.max-quantum"):
        subprocess.run(
            ["pw-metadata", "-n", "settings", "-d", "0", key],
            capture_output=True, timeout=PW_TIMEOUT,
        )
    if original and original.get("clock.allowed-rates"):
        subprocess.run(
            ["pw-metadata", "-n", "settings", "0",
             "clock.allowed-rates", original["clock.allowed-rates"]],
            capture_output=True, timeout=PW_TIMEOUT,
        )


def pw_loopback_pair(name):
    """Create a virtual sink/source pair via pw-loopback.

    Returns (proc, src_node, sink_node) where src_node/sink_node are the
    PipeWire node names a Direwolf instance should open for RX/TX audio.
    The pair is a pure in-memory loopback — no real audio device involved.
    """
    src = f"tncd-e2e-{name}-src"
    sink = f"tncd-e2e-{name}-sink"
    proc = subprocess.Popen(
        ["pw-loopback",
         "--capture-props",
         f"{{media.class=Audio/Source node.name={src}}}",
         "--playback-props",
         f"{{media.class=Audio/Sink node.name={sink}}}"],
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    deadline = time.monotonic() + PW_TIMEOUT
    while time.monotonic() < deadline:
        result = subprocess.run(
            ["pw-cli", "ls", "Node"],
            capture_output=True, text=True, timeout=PW_TIMEOUT,
        )
        if f'node.name = "{src}"' in result.stdout and \
           f'node.name = "{sink}"' in result.stdout:
            return proc, src, sink
        time.sleep(0.2)
    kill_proc(proc)
    raise RuntimeError(f"pw-loopback pair {name} did not appear in PipeWire")


def pw_crosslink(pid_a, pid_b):
    """Cross-link two Direwolf instances' audio via PipeWire.

    Disconnects both from default audio devices, then directly links:
      - Direwolf-A TX output → Direwolf-B RX input
      - Direwolf-B TX output → Direwolf-A RX input

    Also sets capture volumes for proper AFSK demodulation.
    Returns empty list (no cleanup needed for direct links).
    """
    ports_a = get_pw_ports(pid_a)
    ports_b = get_pw_ports(pid_b)

    if not ports_a["tx_output"] or not ports_a["rx_input"]:
        raise RuntimeError(
            f"Direwolf PID {pid_a} missing PipeWire ports: {ports_a}"
        )
    if not ports_b["tx_output"] or not ports_b["rx_input"]:
        raise RuntimeError(
            f"Direwolf PID {pid_b} missing PipeWire ports: {ports_b}"
        )

    # Get full pw-dump data for finding links and setting volumes
    result = subprocess.run(
        ["pw-dump"], capture_output=True, text=True, timeout=PW_TIMEOUT,
    )
    pw_data = json.loads(result.stdout)

    # Disconnect all existing links for both processes
    pw_disconnect_links(ports_a["all"] + ports_b["all"], pw_data)

    # Cross-link: A TX → B RX
    subprocess.run(
        ["pw-link", str(ports_a["tx_output"]), str(ports_b["rx_input"])],
        capture_output=True, timeout=PW_TIMEOUT, check=True,
    )

    # Cross-link: B TX → A RX
    subprocess.run(
        ["pw-link", str(ports_b["tx_output"]), str(ports_a["rx_input"])],
        capture_output=True, timeout=PW_TIMEOUT, check=True,
    )

    # Set capture volumes for ~50 audio level on Direwolf's scale
    # Volume 0.25 ≈ audio level 50
    pw_set_capture_volume(pid_a, 0.25, pw_data)
    pw_set_capture_volume(pid_b, 0.25, pw_data)

    return []


def write_direwolf_config(path, mycall, agwport=0, kissport=0,
                          src_node=None, sink_node=None):
    """Write a Direwolf configuration file.

    Audio is a virtual sink/source pair (created by pw_loopback_pair())
    addressed explicitly via ``ADEVICE pipewire:NODE=...`` so the test never
    touches real audio devices.  Cross-linking of the two instances is
    handled by pw_crosslink() after both are started.
    """
    adev = "default"
    if src_node and sink_node:
        adev = f"pipewire:NODE={src_node} pipewire:NODE={sink_node}"
    lines = [
        f"ADEVICE {adev}",
        "ACHANNELS 1",
        "ARATE 44100",
        f"MYCALL {mycall}",
        "MODEM 1200",
        # Disable default ports first (port 0), then set desired port
        "AGWPORT 0",
    ]
    if agwport:
        lines.append(f"AGWPORT {agwport}")
    lines.append("KISSPORT 0")
    if kissport:
        lines.append(f"KISSPORT {kissport}")
    lines.extend([
        "FULLDUP ON",
        "TXDELAY 10",
        "TXTAIL 5",
        "SLOTTIME 10",
        "PERSIST 63",
    ])
    Path(path).write_text("\n".join(lines) + "\n")


def parse_direwolf_pty(proc, timeout=10.0):
    """Read Direwolf stdout until the PTY path is found.

    Returns the PTY device path (e.g., /dev/pts/3).
    """
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        line = proc.stdout.readline()
        if not line:
            time.sleep(0.1)
            continue
        line = line.decode(errors="replace").strip()
        m = re.search(r"Virtual KISS TNC is available on (/dev/pts/\d+)", line)
        if m:
            return m.group(1)
    raise TimeoutError("Direwolf did not report PTY path")


@pytest.fixture()
def direwolf_pair(tmp_path, request):
    """Start a pair of Direwolf instances with audio cross-linked via PipeWire.

    The fixture parameter 'kiss_mode' controls how Direwolf-A exposes KISS:
      - "tcp": KISS TCP port (default)
      - "pty": KISS pseudo-TTY

    Yields a dict with:
      - kiss_port_a: KISS TCP port for Direwolf-A (0 if PTY mode)
      - kiss_pty_a: PTY device path for Direwolf-A (None if TCP mode)
      - agwpe_port_b: AGWPE port for Direwolf-B
      - proc_a: Direwolf-A subprocess
      - proc_b: Direwolf-B subprocess
    """
    # Configure PipeWire for reliable AFSK audio
    pw_original = pw_configure_for_test()
    kiss_mode = getattr(request, "param", "tcp")

    agwpe_port_b = free_port()
    kiss_port_a = free_port() if kiss_mode == "tcp" else 0
    kiss_pty = kiss_mode == "pty"

    # Virtual sink/source pairs so the test never touches real audio devices.
    loop_a, src_a, sink_a = pw_loopback_pair("a")
    loop_b, src_b, sink_b = pw_loopback_pair("b")

    conf_a = tmp_path / "direwolf-a.conf"
    conf_b = tmp_path / "direwolf-b.conf"

    write_direwolf_config(conf_a, "N0CALL-1", agwport=0, kissport=kiss_port_a,
                          src_node=src_a, sink_node=sink_a)
    write_direwolf_config(conf_b, "N0CALL-2", agwport=agwpe_port_b, kissport=0,
                          src_node=src_b, sink_node=sink_b)

    # Log files to avoid stdout pipe buffer blocking Direwolf
    log_a = open(tmp_path / "direwolf-a.log", "w+b")
    log_b = open(tmp_path / "direwolf-b.log", "w+b")

    # Start Direwolf-A
    cmd_a = ["direwolf", "-c", str(conf_a), "-t", "0"]
    if kiss_pty:
        cmd_a.append("-p")

    # PTY mode needs stdout=PIPE so we can parse the PTY path
    proc_a = subprocess.Popen(
        cmd_a,
        stdout=subprocess.PIPE if kiss_pty else log_a,
        stderr=subprocess.STDOUT,
    )

    # Start Direwolf-B — log to file, we'll read it for APRS validation
    proc_b = subprocess.Popen(
        ["direwolf", "-c", str(conf_b), "-t", "0"],
        stdout=log_b,
        stderr=subprocess.STDOUT,
    )

    sink_ids = []
    try:
        # Wait for readiness
        pty_path = None
        if kiss_pty:
            pty_path = parse_direwolf_pty(proc_a)
        elif kiss_port_a:
            wait_for_port(kiss_port_a)

        wait_for_port(agwpe_port_b)

        # Give PipeWire time to register both Direwolf nodes
        time.sleep(1.0)

        # Cross-link audio via virtual sinks for isolation
        sink_ids = pw_crosslink(proc_a.pid, proc_b.pid)

        yield {
            "agwpe_port_b": agwpe_port_b,
            "kiss_port_a": kiss_port_a,
            "kiss_pty_a": pty_path,
            "proc_a": proc_a,
            "proc_b": proc_b,
            "log_b_path": tmp_path / "direwolf-b.log",
        }
    finally:
        kill_proc(proc_a)
        kill_proc(proc_b)
        # Clean up the virtual sink/source pairs and pw-loopback processes
        kill_proc(loop_a)
        kill_proc(loop_b)
        for lb in sink_ids:
            kill_proc(lb)
        pw_restore_settings(pw_original)
        log_a.close()
        log_b.close()


def write_tncd_config(path, agwpe_port, kiss_type, kiss_host=None,
                      kiss_port=None, kiss_device=None, callsign="N0CALL-1",
                      ax25_version=None, api_port=None, full_duplex=1):
    """Write a tncd INI configuration file.

    ax25_version: if "2.0" or "2.2", adds ``ax25_version = <value>`` to the
    [client] section.  Omitted (None) leaves tncd at its compiled default.

    api_port: if set, appends an [api] section enabling the HTTP API on
    127.0.0.1 at the given port.

    TX pacing (kiss/pacing.go) is on by default, as it is in production. Set
    the environment variable TNCD_E2E_TX_PACING=false to run the suite with it
    disabled -- that is how paced and unpaced throughput get compared on the
    same audio path without editing any test body.
    """
    lines = [
        "[server]",
        "listen_host = 127.0.0.1",
        f"listen_port = {agwpe_port}",
        f"callsign = {callsign}",
        "",
        "[client]",
        f"type = {kiss_type}",
    ]
    if kiss_type == "tcp":
        lines.append(f"host = {kiss_host}")
        lines.append(f"port = {kiss_port}")
    elif kiss_type == "serial":
        lines.append(f"device = {kiss_device}")
        lines.append("serial_baudrate = 9600")
    if ax25_version is not None:
        lines.append(f"ax25_version = {ax25_version}")
    pacing = os.environ.get("TNCD_E2E_TX_PACING")
    if pacing is not None:
        lines.append(f"tx_pacing = {pacing}")
    lines.extend([
        "",
        "[kiss]",
        "tx_delay = 10",
        "persistence = 63",
        "slot_time = 10",
        "tx_tail = 5",
        f"full_duplex = {full_duplex}",
    ])
    if api_port is not None:
        lines.extend([
            "",
            "[api]",
            "enabled = true",
            "listen_host = 127.0.0.1",
            f"listen_port = {api_port}",
        ])
    Path(path).write_text("\n".join(lines) + "\n")


@pytest.fixture()
def tncd_instance(direwolf_pair, tmp_path):
    """Start tncd connected to Direwolf-A's KISS interface.

    Yields a dict with:
      - agwpe_port: tncd's AGWPE listen port
      - api_port: tncd's HTTP API port
      - proc: tncd subprocess
    """
    agwpe_port = free_port()
    api_port = free_port()
    config_path = tmp_path / "tncd.ini"

    # Env overrides let the sustained-upload repro match OTA conditions
    # (v2.0 mod-8 + half-duplex) without affecting other tests.
    _ver = "2.0" if os.environ.get("TNCD_E2E_V20") else None
    _fdx = 0 if os.environ.get("TNCD_E2E_HALFDUPLEX") else 1
    if direwolf_pair["kiss_pty_a"]:
        write_tncd_config(
            config_path, agwpe_port, "serial",
            kiss_device=direwolf_pair["kiss_pty_a"],
            api_port=api_port, ax25_version=_ver, full_duplex=_fdx,
        )
    else:
        write_tncd_config(
            config_path, agwpe_port, "tcp",
            kiss_host="127.0.0.1",
            kiss_port=direwolf_pair["kiss_port_a"],
            api_port=api_port, ax25_version=_ver, full_duplex=_fdx,
        )

    tncd_log_path = tmp_path / "tncd.log"
    tncd_log = open(tncd_log_path, "w+b")
    proc = subprocess.Popen(
        tncd_command() + ["-v", "-c", str(config_path)],
        stdout=tncd_log,
        stderr=subprocess.STDOUT,
    )

    try:
        wait_for_port(agwpe_port)
        wait_for_port(api_port)
        yield {
            "agwpe_port": agwpe_port,
            "api_port": api_port,
            "proc": proc,
            "log_path": tncd_log_path,
        }
    finally:
        kill_proc(proc)
        tncd_log.close()


@pytest.fixture()
def direwolf_pair_agwpe(tmp_path):
    """Start two Direwolf instances both with native AGWPE, no KISS.

    Used to validate audio path and PAT config without tncd.
    """
    pw_original = pw_configure_for_test()
    agwpe_port_a = free_port()
    agwpe_port_b = free_port()

    loop_a, src_a, sink_a = pw_loopback_pair("a")
    loop_b, src_b, sink_b = pw_loopback_pair("b")

    conf_a = tmp_path / "direwolf-a.conf"
    conf_b = tmp_path / "direwolf-b.conf"

    write_direwolf_config(conf_a, "N0CALL-1", agwport=agwpe_port_a, kissport=0,
                          src_node=src_a, sink_node=sink_a)
    write_direwolf_config(conf_b, "N0CALL-2", agwport=agwpe_port_b, kissport=0,
                          src_node=src_b, sink_node=sink_b)

    log_a = open(tmp_path / "direwolf-a.log", "w+b")
    log_b = open(tmp_path / "direwolf-b.log", "w+b")

    proc_a = subprocess.Popen(
        ["direwolf", "-c", str(conf_a), "-t", "0"],
        stdout=log_a, stderr=subprocess.STDOUT,
    )
    proc_b = subprocess.Popen(
        ["direwolf", "-c", str(conf_b), "-t", "0"],
        stdout=log_b, stderr=subprocess.STDOUT,
    )

    sink_ids = []
    try:
        wait_for_port(agwpe_port_a)
        wait_for_port(agwpe_port_b)
        time.sleep(1.0)
        sink_ids = pw_crosslink(proc_a.pid, proc_b.pid)

        yield {
            "agwpe_port_a": agwpe_port_a,
            "agwpe_port_b": agwpe_port_b,
            "proc_a": proc_a,
            "proc_b": proc_b,
            "log_a_path": tmp_path / "direwolf-a.log",
            "log_b_path": tmp_path / "direwolf-b.log",
        }
    finally:
        kill_proc(proc_a)
        kill_proc(proc_b)
        kill_proc(loop_a)
        kill_proc(loop_b)
        for lb in sink_ids:
            kill_proc(lb)
        pw_restore_settings(pw_original)
        log_a.close()
        log_b.close()


@pytest.fixture()
def pat_pair_agwpe(direwolf_pair_agwpe, tmp_path):
    """Two PAT instances both using Direwolf native AGWPE (no tncd)."""
    dw = direwolf_pair_agwpe
    config_dir_a = tmp_path / "pat-a" / "config"
    config_dir_b = tmp_path / "pat-b" / "config"
    mbox_a = tmp_path / "pat-a" / "mailbox"
    mbox_b = tmp_path / "pat-b" / "mailbox"

    config_dir_a.mkdir(parents=True)
    config_dir_b.mkdir(parents=True)
    mbox_a.mkdir(parents=True)
    mbox_b.mkdir(parents=True)

    write_pat_config(config_dir_a, mbox_a, "N0CALL-1", "AA00aa",
                     f"127.0.0.1:{dw['agwpe_port_a']}")
    write_pat_config(config_dir_b, mbox_b, "N0CALL-2", "AA00ab",
                     f"127.0.0.1:{dw['agwpe_port_b']}")

    yield {
        "config_a": str(config_dir_a / "config.json"),
        "mbox_a": str(mbox_a),
        "config_b": str(config_dir_b / "config.json"),
        "mbox_b": str(mbox_b),
        "call_a": "N0CALL-1",
        "call_b": "N0CALL-2",
        "dw": dw,
    }


class TestAudioValidation:
    """Validate PipeWire audio path and PAT config using native AGWPE only."""

    @needs_pat
    def test_p2p_native_agwpe(self, pat_pair_agwpe, tmp_path):
        """P2P message via Direwolf native AGWPE on both sides (no tncd)."""
        pp = pat_pair_agwpe

        # Small attachment to keep transfer short
        attachment_data = os.urandom(1024)
        attachment_file = tmp_path / "test_attachment.bin"
        attachment_file.write_bytes(attachment_data)

        # Start PAT-B listening
        listener_b = pat_listen(pp["config_b"], pp["mbox_b"], pp["call_b"])
        try:
            # Allow listener to register and settle
            time.sleep(3.0)

            pat_compose_and_send(
                config_path=pp["config_a"],
                mbox_path=pp["mbox_a"],
                from_call=pp["call_a"],
                to_call=pp["call_b"],
                subject="Audio validation",
                body="Testing audio path",
                attachment_path=attachment_file,
                timeout=120,
            )
            time.sleep(5.0)
        finally:
            kill_proc(listener_b)

        # Check Direwolf logs for diagnosis
        log_a = Path(pp["dw"]["log_a_path"]).read_text(errors="replace")
        log_b = Path(pp["dw"]["log_b_path"]).read_text(errors="replace")
        print("=== Direwolf-A log ===")
        print(log_a[-2000:])
        print("=== Direwolf-B log ===")
        print(log_b[-2000:])

        msgs = find_received_messages(pp["mbox_b"], pp["call_b"])
        assert len(msgs) > 0, "PAT-B did not receive any messages"


class TestDirewolfFixture:
    def test_direwolf_pair_starts(self, direwolf_pair):
        """Both Direwolf instances should be running after audio cross-link."""
        assert direwolf_pair["proc_a"].poll() is None
        assert direwolf_pair["proc_b"].poll() is None
        assert direwolf_pair["agwpe_port_b"] > 0


class TestTncdFixture:
    def test_tncd_accepts_connections(self, tncd_instance):
        """tncd should accept TCP connections on its AGWPE port."""
        port = tncd_instance["agwpe_port"]
        with socket.create_connection(("127.0.0.1", port), timeout=5):
            pass  # Connection succeeded


class TestAPRS:
    """Test APRS/UI frame forwarding through tncd."""

    def test_aprs_packets(self, tncd_instance, direwolf_pair):
        """Send APRS position, message, and telemetry through tncd,
        verify Direwolf-B decodes them."""
        import threading
        from emulator_agwpe import AGWPEClientEmulator, create_agwpe_frame

        agwpe_port = tncd_instance["agwpe_port"]
        log_b_path = direwolf_pair["log_b_path"]

        # Send APRS packets through tncd
        async def send_packets():
            client = AGWPEClientEmulator("127.0.0.1", agwpe_port)
            await client.connect()

            # Register callsign first (X frame)
            reg = create_agwpe_frame(0, ord(b'X'), 'N0CALL-1', '', b'')
            client.writer.write(reg)
            await client.writer.drain()
            await client.receive(timeout=2.0)

            # Allow audio link to settle
            await asyncio.sleep(3.0)

            # Position report
            await client.send_unproto(
                "N0CALL-1", "APRS",
                b"!4903.50N/07201.75W-Test Position",
            )
            await asyncio.sleep(5.0)

            # Message
            await client.send_unproto(
                "N0CALL-1", "APRS",
                b":BLN1     :Test E2E message",
            )
            await asyncio.sleep(5.0)

            # Telemetry
            await client.send_unproto(
                "N0CALL-1", "APRS",
                b"T#001,100,200,300,400,500,10000000",
            )
            await asyncio.sleep(5.0)

            await client.close()

        asyncio.run(send_packets())

        # Read Direwolf-B's log and verify packets arrived
        log_content = Path(log_b_path).read_text(errors="replace")

        assert "4903.50N" in log_content, (
            f"Position packet not found in Direwolf-B output:\n{log_content}"
        )
        assert "BLN1" in log_content, (
            f"Message packet not found in Direwolf-B output:\n{log_content}"
        )
        assert "T#001" in log_content, (
            f"Telemetry packet not found in Direwolf-B output:\n{log_content}"
        )


def write_pat_config(config_dir, mailbox_dir, mycall, locator, agwpe_addr):
    """Write a minimal PAT configuration file."""
    config = {
        "mycall": mycall,
        "secure_login_password": "TESTPASSWORD",
        "locator": locator,
        "service_codes": ["PUBLIC"],
        "http_addr": f"127.0.0.1:{free_port()}",
        "motd": [],
        "connect_aliases": {},
        "listen": [],
        "ax25": {
            "engine": "agwpe",
            "beacon": {"every": 0, "message": "", "destination": ""},
        },
        "agwpe": {"addr": agwpe_addr, "radio_port": 0},
    }
    config_path = Path(config_dir) / "config.json"
    config_path.write_text(json.dumps(config, indent=2))


@pytest.fixture()
def pat_pair(tncd_instance, direwolf_pair, tmp_path):
    """Set up two PAT instances with isolated configs and mailboxes.

    PAT-A connects to tncd's AGWPE port.
    PAT-B connects to Direwolf-B's native AGWPE port.

    Yields a dict with config paths, mailbox paths, and callsigns.
    """
    config_dir_a = tmp_path / "pat-a" / "config"
    config_dir_b = tmp_path / "pat-b" / "config"
    mbox_a = tmp_path / "pat-a" / "mailbox"
    mbox_b = tmp_path / "pat-b" / "mailbox"

    config_dir_a.mkdir(parents=True)
    config_dir_b.mkdir(parents=True)
    mbox_a.mkdir(parents=True)
    mbox_b.mkdir(parents=True)

    tncd_agwpe = f"127.0.0.1:{tncd_instance['agwpe_port']}"
    dw_b_agwpe = f"127.0.0.1:{direwolf_pair['agwpe_port_b']}"

    write_pat_config(config_dir_a, mbox_a, "N0CALL-1", "AA00aa", tncd_agwpe)
    write_pat_config(config_dir_b, mbox_b, "N0CALL-2", "AA00ab", dw_b_agwpe)

    yield {
        "config_a": str(config_dir_a / "config.json"),
        "mbox_a": str(mbox_a),
        "config_b": str(config_dir_b / "config.json"),
        "mbox_b": str(mbox_b),
        "call_a": "N0CALL-1",
        "call_b": "N0CALL-2",
    }


def pat_compose_and_send(config_path, mbox_path, from_call, to_call,
                         subject, body, attachment_path, timeout=180):
    """Compose a PAT message and send it via AGWPE connect."""
    pat_base = ["pat", "--config", config_path, "--mbox", mbox_path,
                "--mycall", from_call]

    # Compose the message
    compose_cmd = pat_base + [
        "compose",
        "--subject", subject,
        "--p2p-only",
    ]
    if attachment_path:
        compose_cmd.extend(["--attachment", str(attachment_path)])
    compose_cmd.append(to_call)

    result = subprocess.run(
        compose_cmd,
        input=body,
        capture_output=True, text=True, timeout=30,
    )
    if result.returncode != 0:
        raise RuntimeError(
            f"pat compose failed: {result.stderr}\n{result.stdout}"
        )

    # Connect and send — pipe "c\n" to stdin to auto-confirm the
    # Winlink account activation prompt that PAT shows for unknown callsigns
    connect_cmd = pat_base + [
        "--send-only",
        "connect", f"ax25+agwpe:///{to_call}",
    ]
    result = subprocess.run(
        connect_cmd,
        input="c\n",
        capture_output=True, text=True, timeout=timeout,
    )
    if result.returncode != 0:
        raise RuntimeError(
            f"pat connect failed: {result.stderr}\n{result.stdout}"
        )


def find_received_messages(mbox_path, callsign):
    """List message files in PAT's inbox for a given callsign."""
    inbox = Path(mbox_path) / callsign / "in"
    if not inbox.exists():
        return []
    return sorted(inbox.iterdir())


class TestPATFixture:
    @needs_pat
    def test_pat_config_valid(self, pat_pair):
        """PAT should accept the generated config files."""
        result = subprocess.run(
            ["pat", "--config", pat_pair["config_a"],
             "--mbox", pat_pair["mbox_a"], "env"],
            capture_output=True, text=True, timeout=10,
        )
        assert result.returncode == 0
        assert "N0CALL-1" in result.stdout


def pat_listen(config_path, mbox_path, mycall):
    """Start PAT in listen mode to accept incoming P2P connections.

    Returns the subprocess. Caller must kill_proc() when done.
    """
    proc = subprocess.Popen(
        ["pat", "--config", config_path, "--mbox", mbox_path,
         "--mycall", mycall, "--listen", "ax25", "interactive"],
        stdin=subprocess.PIPE,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
    )
    # Auto-confirm the Winlink account activation prompt
    try:
        proc.stdin.write(b"c\n")
        proc.stdin.flush()
    except BrokenPipeError:
        pass
    # Give PAT time to register with AGWPE and start listening
    time.sleep(3.0)
    return proc


def _run_p2p_test(pat_pair, tmp_path, attachment_size=1024):
    """Shared implementation for connected-mode P2P tests."""
    attachment_data = os.urandom(attachment_size)
    attachment_file = tmp_path / "test_attachment.bin"
    attachment_file.write_bytes(attachment_data)

    # --- A → B ---
    listener_b = pat_listen(
        pat_pair["config_b"], pat_pair["mbox_b"], pat_pair["call_b"],
    )
    try:
        pat_compose_and_send(
            config_path=pat_pair["config_a"],
            mbox_path=pat_pair["mbox_a"],
            from_call=pat_pair["call_a"],
            to_call=pat_pair["call_b"],
            subject="Test A to B",
            body="E2E test message from A to B",
            attachment_path=attachment_file,
            timeout=180,
        )
        time.sleep(5.0)
    finally:
        kill_proc(listener_b)

    msgs_b = find_received_messages(pat_pair["mbox_b"], pat_pair["call_b"])
    assert len(msgs_b) > 0, "PAT-B did not receive any messages"

    # --- B → A ---
    listener_a = pat_listen(
        pat_pair["config_a"], pat_pair["mbox_a"], pat_pair["call_a"],
    )
    try:
        pat_compose_and_send(
            config_path=pat_pair["config_b"],
            mbox_path=pat_pair["mbox_b"],
            from_call=pat_pair["call_b"],
            to_call=pat_pair["call_a"],
            subject="Test B to A",
            body="E2E test message from B to A",
            attachment_path=attachment_file,
            timeout=180,
        )
        time.sleep(5.0)
    finally:
        kill_proc(listener_a)

    msgs_a = find_received_messages(pat_pair["mbox_a"], pat_pair["call_a"])
    assert len(msgs_a) > 0, "PAT-A did not receive any messages"


def _api_get(port, path):
    """Fetch a JSON endpoint from the tncd HTTP API."""
    with urllib.request.urlopen(
            f"http://127.0.0.1:{port}{path}", timeout=5) as r:
        return json.load(r)


def _sse_first_event(port, timeout=10):
    """Read the SSE stream and return the first (event_type, data) pair."""
    with urllib.request.urlopen(
            f"http://127.0.0.1:{port}/api/events", timeout=timeout) as r:
        etype = None
        for raw in r:
            line = raw.decode().rstrip("\r\n")
            if line.startswith("event: "):
                etype = line[len("event: "):]
            elif line.startswith("data: ") and etype:
                return etype, json.loads(line[len("data: "):])
    return None, None


class TestConnectedModeKISSTCP:
    """Connected-mode P2P messaging over KISS TCP."""

    @needs_pat
    def test_p2p_message_both_directions(self, pat_pair, tmp_path):
        """Send a P2P message with attachment in both directions."""
        _run_p2p_test(pat_pair, tmp_path)


class TestSustainedUpload:
    """Repro for the OTA sustained-upload pacing stall (radio-free loopback).

    tncd (A side) uploads a 10KB incompressible attachment to Direwolf-B over
    the 1200-baud audio loopback. If tncd's outbound pacing stalls the way it
    did OTA (window not streaming after acks; 'Y' outstanding frozen), the
    transfer will not complete.
    """

    @needs_pat
    def test_10kb_p2p_upload_a_to_b(self, pat_pair, tncd_instance, tmp_path):
        attachment_file = tmp_path / "stress10k.bin"
        attachment_file.write_bytes(os.urandom(10240))

        listener_b = pat_listen(
            pat_pair["config_b"], pat_pair["mbox_b"], pat_pair["call_b"],
        )
        t0 = time.time()
        err = None
        try:
            pat_compose_and_send(
                config_path=pat_pair["config_a"],
                mbox_path=pat_pair["mbox_a"],
                from_call=pat_pair["call_a"],
                to_call=pat_pair["call_b"],
                subject="10KB upload stall repro",
                body="sustained upload pacing test",
                attachment_path=attachment_file,
                timeout=300,
            )
        except Exception as e:  # noqa: BLE001 - want the diagnostics either way
            err = e
        finally:
            elapsed = time.time() - t0
            time.sleep(3.0)
            kill_proc(listener_b)

        log_path = tncd_instance.get("log_path")
        if log_path and Path(log_path).exists():
            lines = Path(log_path).read_text(errors="replace").splitlines()
            print(f"\n=== elapsed {elapsed:.0f}s; tncd log {len(lines)} lines, last 80 ===")
            for ln in lines[-80:]:
                print(ln)
        if err:
            print(f"\n=== pat send raised: {err}")

        msgs_b = find_received_messages(pat_pair["mbox_b"], pat_pair["call_b"])
        assert len(msgs_b) > 0, "PAT-B did not receive the 10KB message (upload stalled)"

    @needs_pat
    def test_p2p_api_reflects_live_session(self, pat_pair, tncd_instance,
                                           tmp_path):
        """API endpoints reflect a live PAT P2P session through tncd.

        After a successful A-to-B message transfer (which exercises SABM/UA,
        I-frames, RR ACKs, and DISC), assert that:
          - /api/status shows port 0 online with nonzero frame counters
          - /api/connections is polled in the background during the live
            session and must show at least one 'connected' entry in-window
          - /api/events yields at least one rx/tx/connect/disconnect event
        """
        api_port = tncd_instance["api_port"]

        attachment_data = os.urandom(512)
        attachment_file = tmp_path / "api_test_attachment.bin"
        attachment_file.write_bytes(attachment_data)

        # Start PAT-B listening so a live AX.25 connection will form
        listener_b = pat_listen(
            pat_pair["config_b"], pat_pair["mbox_b"], pat_pair["call_b"],
        )
        try:
            # Kick off the SSE reader in a thread before traffic flows so it
            # can capture events generated during the connection setup.
            sse_result = [None, None]
            sse_done = threading.Event()

            def _sse_reader():
                try:
                    etype, edata = _sse_first_event(api_port, timeout=120)
                    sse_result[0] = etype
                    sse_result[1] = edata
                except Exception as e:
                    print(f"SSE reader error: {e}", file=sys.stderr)
                finally:
                    sse_done.set()

            sse_thread = threading.Thread(target=_sse_reader, daemon=True)
            sse_thread.start()

            # Poll /api/connections in the background during the live session
            # so we can assert a 'connected' entry was visible in-window.
            conn_saw_connected = threading.Event()

            def _conn_poller():
                deadline = time.monotonic() + 240
                while time.monotonic() < deadline:
                    try:
                        resp = _api_get(api_port, "/api/connections")
                        if any(
                            c.get("state") == "connected"
                            for c in resp.get("connections", [])
                        ):
                            conn_saw_connected.set()
                            return
                    except Exception:
                        pass
                    time.sleep(0.5)

            conn_thread = threading.Thread(target=_conn_poller, daemon=True)
            conn_thread.start()

            # Send the message — this opens and closes an AX.25 connection
            pat_compose_and_send(
                config_path=pat_pair["config_a"],
                mbox_path=pat_pair["mbox_a"],
                from_call=pat_pair["call_a"],
                to_call=pat_pair["call_b"],
                subject="API e2e test",
                body="Testing API reflects live session",
                attachment_path=attachment_file,
                timeout=180,
            )

            # Brief pause so tncd can process the final frames before we query
            time.sleep(2.0)

            # Assert /api/status shows port online with traffic
            status = _api_get(api_port, "/api/status")
            assert status["ports"][0]["online"] is True
            assert (
                status["ports"][0]["rx_frames"] > 0
                or status["ports"][0]["tx_frames"] > 0
            ), f"Expected nonzero frame counters: {status}"

            # Assert /api/connections showed a live 'connected' entry in-window
            # during the session (polled by the background thread above).
            conns = _api_get(api_port, "/api/connections")
            assert isinstance(conns["connections"], list), conns
            assert conn_saw_connected.is_set(), (
                f"/api/connections never showed state='connected' during the "
                f"session; final snapshot: {conns}"
            )

        finally:
            kill_proc(listener_b)

        # Wait for the SSE reader to capture at least one event (it was
        # running during the live session)
        sse_done.wait(timeout=5.0)
        assert sse_result[0] in ("rx", "tx", "connect", "disconnect"), (
            f"Expected rx/tx/connect/disconnect SSE event, got: {sse_result[0]}"
        )


# --- KISS PTY fixtures and tests ---

@pytest.fixture()
def direwolf_pair_pty(tmp_path):
    """Start a pair of Direwolf instances with KISS PTY on Direwolf-A."""
    pw_original = pw_configure_for_test()

    agwpe_port_b = free_port()

    loop_a, src_a, sink_a = pw_loopback_pair("a")
    loop_b, src_b, sink_b = pw_loopback_pair("b")

    conf_a = tmp_path / "direwolf-a.conf"
    conf_b = tmp_path / "direwolf-b.conf"

    write_direwolf_config(conf_a, "N0CALL-1", agwport=0, kissport=0,
                          src_node=src_a, sink_node=sink_a)
    write_direwolf_config(conf_b, "N0CALL-2", agwport=agwpe_port_b, kissport=0,
                          src_node=src_b, sink_node=sink_b)

    log_a = open(tmp_path / "direwolf-a.log", "w+b")
    log_b = open(tmp_path / "direwolf-b.log", "w+b")

    # Direwolf-A with -p flag for KISS PTY; needs stdout=PIPE to read PTY path
    proc_a = subprocess.Popen(
        ["direwolf", "-c", str(conf_a), "-t", "0", "-p"],
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
    )

    proc_b = subprocess.Popen(
        ["direwolf", "-c", str(conf_b), "-t", "0"],
        stdout=log_b,
        stderr=subprocess.STDOUT,
    )

    sink_ids = []
    try:
        pty_path = parse_direwolf_pty(proc_a)
        wait_for_port(agwpe_port_b)
        time.sleep(1.0)
        sink_ids = pw_crosslink(proc_a.pid, proc_b.pid)

        yield {
            "agwpe_port_b": agwpe_port_b,
            "kiss_port_a": 0,
            "kiss_pty_a": pty_path,
            "proc_a": proc_a,
            "proc_b": proc_b,
            "log_b_path": tmp_path / "direwolf-b.log",
        }
    finally:
        kill_proc(proc_a)
        kill_proc(proc_b)
        kill_proc(loop_a)
        kill_proc(loop_b)
        for lb in sink_ids:
            kill_proc(lb)
        pw_restore_settings(pw_original)
        log_a.close()
        log_b.close()


@pytest.fixture()
def tncd_instance_pty(direwolf_pair_pty, tmp_path):
    """Start tncd connected to Direwolf-A's KISS PTY."""
    agwpe_port = free_port()
    config_path = tmp_path / "tncd.ini"

    write_tncd_config(
        config_path, agwpe_port, "serial",
        kiss_device=direwolf_pair_pty["kiss_pty_a"],
    )

    proc = subprocess.Popen(
        tncd_command() + ["-c", str(config_path)],
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
    )

    try:
        wait_for_port(agwpe_port)
        yield {
            "agwpe_port": agwpe_port,
            "proc": proc,
        }
    finally:
        kill_proc(proc)


@pytest.fixture()
def pat_pair_pty(tncd_instance_pty, direwolf_pair_pty, tmp_path):
    """PAT pair for KISS PTY tests: PAT-A via tncd, PAT-B via Direwolf-B AGWPE."""
    config_dir_a = tmp_path / "pat-a" / "config"
    config_dir_b = tmp_path / "pat-b" / "config"
    mbox_a = tmp_path / "pat-a" / "mailbox"
    mbox_b = tmp_path / "pat-b" / "mailbox"

    config_dir_a.mkdir(parents=True)
    config_dir_b.mkdir(parents=True)
    mbox_a.mkdir(parents=True)
    mbox_b.mkdir(parents=True)

    tncd_agwpe = f"127.0.0.1:{tncd_instance_pty['agwpe_port']}"
    dw_b_agwpe = f"127.0.0.1:{direwolf_pair_pty['agwpe_port_b']}"

    write_pat_config(config_dir_a, mbox_a, "N0CALL-1", "AA00aa", tncd_agwpe)
    write_pat_config(config_dir_b, mbox_b, "N0CALL-2", "AA00ab", dw_b_agwpe)

    yield {
        "config_a": str(config_dir_a / "config.json"),
        "mbox_a": str(mbox_a),
        "config_b": str(config_dir_b / "config.json"),
        "mbox_b": str(mbox_b),
        "call_a": "N0CALL-1",
        "call_b": "N0CALL-2",
    }


class TestConnectedModeKISSPTY:
    """Connected-mode P2P messaging over KISS serial (pseudo-TTY)."""

    @needs_pat
    def test_p2p_message_both_directions(self, pat_pair_pty, tmp_path):
        """Send a P2P message with attachment in both directions via KISS PTY."""
        _run_p2p_test(pat_pair_pty, tmp_path)


# --- Multi-port tests ---

def write_tncd_multiport_config(path, agwpe_port, ports):
    """Write a tncd INI config with multiple [client.N] sections.

    ports: list of dicts with keys type, host, port (for TCP).
    """
    lines = [
        "[server]",
        "listen_host = 127.0.0.1",
        f"listen_port = {agwpe_port}",
        "callsign = N0CALL-1",
        "",
    ]
    for i, p in enumerate(ports):
        lines.append(f"[client.{i}]")
        if p.get('name'):
            lines.append(f"name = {p['name']}")
        lines.append(f"type = {p['type']}")
        if p['type'] == 'tcp':
            lines.append(f"host = {p['host']}")
            lines.append(f"port = {p['port']}")
        lines.append("ota_baudrate = 1200")
        lines.append("")
    Path(path).write_text("\n".join(lines) + "\n")


@pytest.fixture()
def multiport_direwolf_pair(tmp_path):
    """Start two Direwolf instances with KISS TCP, cross-linked via PipeWire.

    Yields dict with kiss_port_a, kiss_port_b, and log paths.
    Both are audio-cross-linked so packets sent via one are received by the other.
    """
    pw_original = pw_configure_for_test()

    kiss_port_a = free_port()
    kiss_port_b = free_port()

    loop_a, src_a, sink_a = pw_loopback_pair("a")
    loop_b, src_b, sink_b = pw_loopback_pair("b")

    conf_a = tmp_path / "direwolf-a.conf"
    conf_b = tmp_path / "direwolf-b.conf"

    write_direwolf_config(conf_a, "N0CALL-1", agwport=0, kissport=kiss_port_a,
                          src_node=src_a, sink_node=sink_a)
    write_direwolf_config(conf_b, "N0CALL-2", agwport=0, kissport=kiss_port_b,
                          src_node=src_b, sink_node=sink_b)

    log_a = open(tmp_path / "direwolf-a.log", "w+b")
    log_b = open(tmp_path / "direwolf-b.log", "w+b")

    proc_a = subprocess.Popen(
        ["direwolf", "-c", str(conf_a), "-t", "0"],
        stdout=log_a, stderr=subprocess.STDOUT,
    )
    proc_b = subprocess.Popen(
        ["direwolf", "-c", str(conf_b), "-t", "0"],
        stdout=log_b, stderr=subprocess.STDOUT,
    )

    sink_ids = []
    try:
        wait_for_port(kiss_port_a)
        wait_for_port(kiss_port_b)
        time.sleep(1.0)
        sink_ids = pw_crosslink(proc_a.pid, proc_b.pid)

        yield {
            "kiss_port_a": kiss_port_a,
            "kiss_port_b": kiss_port_b,
            "proc_a": proc_a,
            "proc_b": proc_b,
            "log_a_path": tmp_path / "direwolf-a.log",
            "log_b_path": tmp_path / "direwolf-b.log",
        }
    finally:
        kill_proc(proc_a)
        kill_proc(proc_b)
        kill_proc(loop_a)
        kill_proc(loop_b)
        for lb in sink_ids:
            kill_proc(lb)
        pw_restore_settings(pw_original)
        log_a.close()
        log_b.close()


@pytest.fixture()
def tncd_multiport(multiport_direwolf_pair, tmp_path):
    """Start tncd with 2 ports: port 0 → Direwolf-A, port 1 → Direwolf-B.

    Yields dict with agwpe_port, proc, and direwolf info.
    """
    dw = multiport_direwolf_pair
    agwpe_port = free_port()
    config_path = tmp_path / "tncd-multiport.ini"

    write_tncd_multiport_config(config_path, agwpe_port, [
        {'type': 'tcp', 'host': '127.0.0.1', 'port': dw['kiss_port_a'],
         'name': 'Direwolf-A'},
        {'type': 'tcp', 'host': '127.0.0.1', 'port': dw['kiss_port_b'],
         'name': 'Direwolf-B'},
    ])

    proc = subprocess.Popen(
        tncd_command() + ["-c", str(config_path)],
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
    )

    try:
        wait_for_port(agwpe_port)
        yield {
            "agwpe_port": agwpe_port,
            "proc": proc,
            "dw": dw,
        }
    finally:
        kill_proc(proc)


class TestMultiPort:
    """Test multi-port configuration with two KISS TCP Direwolf instances."""

    def test_g_frame_reports_two_ports(self, tncd_multiport):
        """G frame should report 2 ports with configured names."""
        from emulator_agwpe import AGWPEClientEmulator, create_agwpe_frame

        agwpe_port = tncd_multiport["agwpe_port"]

        async def query_ports():
            client = AGWPEClientEmulator("127.0.0.1", agwpe_port)
            await client.connect()

            # Send G frame (port info request)
            g_frame = create_agwpe_frame(0, ord('G'), '', '', b'')
            client.writer.write(g_frame)
            await client.writer.drain()

            resp = await client.receive(timeout=5.0)
            await client.close()
            return resp

        resp = asyncio.run(query_ports())
        assert resp is not None, "No G frame response received"
        assert resp['type'] == 'G'
        payload_str = resp['data'].split(b'\x00')[0].decode()
        assert payload_str == '2;Direwolf-A;Direwolf-B;'

    def test_ui_frame_routes_to_correct_port(self, tncd_multiport):
        """UI frame on port 0 goes to Direwolf-A, port 1 goes to Direwolf-B."""
        from emulator_agwpe import AGWPEClientEmulator, create_agwpe_frame

        agwpe_port = tncd_multiport["agwpe_port"]
        dw = tncd_multiport["dw"]

        async def send_on_ports():
            client = AGWPEClientEmulator("127.0.0.1", agwpe_port)
            await client.connect()

            # Register callsign
            reg = create_agwpe_frame(0, ord('X'), 'N0CALL-1', '', b'')
            client.writer.write(reg)
            await client.writer.drain()
            await client.receive(timeout=2.0)

            # Wait for audio to settle
            await asyncio.sleep(3.0)

            # Send APRS on port 0 (should go via Direwolf-A)
            frame0 = create_agwpe_frame(0, ord('M'), 'N0CALL-1', 'APRS',
                                        b'!0000.00N/00000.00W-PORT0MARKER')
            client.writer.write(frame0)
            await client.writer.drain()
            await asyncio.sleep(5.0)

            # Send APRS on port 1 (should go via Direwolf-B)
            frame1 = create_agwpe_frame(1, ord('M'), 'N0CALL-1', 'APRS',
                                        b'!0000.00N/00000.00W-PORT1MARKER')
            client.writer.write(frame1)
            await client.writer.drain()
            await asyncio.sleep(5.0)

            await client.close()

        asyncio.run(send_on_ports())

        # Since Direwolf-A and B are cross-linked:
        # - PORT0MARKER sent via Direwolf-A → received by Direwolf-B
        # - PORT1MARKER sent via Direwolf-B → received by Direwolf-A
        log_a = Path(dw["log_a_path"]).read_text(errors="replace")
        log_b = Path(dw["log_b_path"]).read_text(errors="replace")

        print("=== Direwolf-A log (tail) ===")
        print(log_a[-2000:])
        print("=== Direwolf-B log (tail) ===")
        print(log_b[-2000:])

        # PORT0MARKER was sent from Direwolf-A, so Direwolf-B should receive it
        assert "PORT0MARKER" in log_b, (
            "PORT0MARKER not found in Direwolf-B log — port 0 routing failed"
        )
        # PORT1MARKER was sent from Direwolf-B, so Direwolf-A should receive it
        assert "PORT1MARKER" in log_a, (
            "PORT1MARKER not found in Direwolf-A log — port 1 routing failed"
        )
