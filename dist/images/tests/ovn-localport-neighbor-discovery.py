#!/usr/bin/env python3
"""Exercise the packaged localport neighbor-discovery exception with a dummy OVS datapath."""

import argparse
import json
import os
from pathlib import Path
import re
import shutil
import socket
import struct
import subprocess
import tempfile
import time


def start_daemon(name, directory, env, *args):
    # Release images set file capabilities on OVS daemons. Executing those
    # files with an empty capability bounding set fails before main(). Run
    # identical binary contents without copying the security.capability xattr.
    executable = directory / name
    source = shutil.which(name, path=env.get("PATH"))
    if source is None:
        raise FileNotFoundError("daemon not found in PATH: " + name)
    shutil.copyfile(source, executable)
    executable.chmod(0o755)
    with (directory / (name + ".log")).open("w") as log:
        return subprocess.Popen([str(executable), *args], env=env, stdout=log, stderr=log)


def frames(path):
    if not path.exists():
        return []
    data = path.read_bytes()
    if len(data) < 24:
        return []
    byte_order = "<" if data[:4] in (b"\xd4\xc3\xb2\xa1", b"\x4d\x3c\xb2\xa1") else ">"
    result = []
    offset = 24
    while offset + 16 <= len(data):
        length = struct.unpack_from(byte_order + "I", data, offset + 8)[0]
        if offset + 16 + length > len(data):
            break
        result.append(data[offset + 16:offset + 16 + length].hex())
        offset += 16 + length
    return result


def icmpv6_frame(dst_mac, src_mac, src_ip, dst_ip, icmp_type, target):
    icmp = (struct.pack("!BBHI", icmp_type, 0, 0, 0) +
            socket.inet_pton(socket.AF_INET6, target))
    ipv6 = struct.pack("!IHBB16s16s", 0x60000000, len(icmp), 58, 255,
                       socket.inet_pton(socket.AF_INET6, src_ip),
                       socket.inet_pton(socket.AF_INET6, dst_ip))
    return (bytes.fromhex(dst_mac + src_mac) + struct.pack("!H", 0x86DD) +
            ipv6 + icmp).hex()


class TestEnvironment:
    def __init__(self, directory):
        self.directory = Path(directory)
        self.env = dict(os.environ, OVN_RUNDIR=str(self.directory), OVS_RUNDIR=str(self.directory))
        self.database = "unix:" + str(self.directory / "db.sock")
        self.processes = []

    def run(self, *args):
        return subprocess.check_output(args, env=self.env, text=True, stderr=subprocess.STDOUT, timeout=20)

    def start(self, name, *args):
        self.processes.append(start_daemon(name, self.directory, self.env, *args))

    def wait(self, description, condition):
        deadline = time.monotonic() + 20
        while True:
            if any(process.poll() is not None for process in self.processes):
                raise RuntimeError("a daemon exited while waiting for " + description)
            if condition():
                return
            if time.monotonic() >= deadline:
                raise AssertionError("timed out waiting for " + description)
            time.sleep(0.05)

    def nb(self, *args):
        return self.run("ovn-nbctl", "--timeout=10", "--db=" + self.database, *args)

    def sb(self, *args):
        return self.run("ovn-sbctl", "--timeout=10", "--db=" + self.database, *args)

    def ovs(self, *args):
        return self.run("ovs-vsctl", "--no-wait", "--timeout=10", "--db=" + self.database, *args)

    def flows(self, table):
        return self.run("ovs-ofctl", "dump-flows", "br-int", "table=" + str(table))

    def counter(self, priority):
        all_flows = self.run("ovs-ofctl", "dump-flows", "br-int")
        return sum(int(re.search(r"n_packets=(\d+)", line).group(1))
                   for line in all_flows.splitlines()
                   if re.search(r"priority=" + str(priority) + r"(?:,|\s)", line))

    def inject(self, interface, packet):
        self.run("ovs-appctl", "-t", str(self.directory / "vswitchd.ctl"),
                 "netdev-dummy/receive", interface, packet)

    def captured(self, path, packet):
        # A datapath can pad short Ethernet frames to the minimum wire length.
        return any(frame.startswith(packet) for frame in frames(path))

    def dump_diagnostics(self):
        for table in (0, 47, 65):
            try:
                print(self.flows(table), flush=True)
            except (OSError, subprocess.SubprocessError) as error:
                print("OpenFlow diagnostics unavailable: " + str(error), flush=True)
        for log in self.directory.glob("*.log"):
            print(log.name + ":\n" + log.read_text(), flush=True)

    def stop(self):
        for process in reversed(self.processes):
            if process.poll() is not None:
                continue
            process.terminate()
            try:
                process.wait(timeout=5)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait()


def prepare_environment(env, check_dnat_mac_rewrite):
    schemas = Path(env.env.get("OVN_PKGDATADIR", "/usr/share/ovn"))
    ovs_schema = Path(env.env.get("OVS_PKGDATADIR", "/usr/share/openvswitch"))
    for name in ("nb", "sb"):
        env.run("ovsdb-tool", "create", str(env.directory / (name + ".db")),
                str(schemas / ("ovn-" + name + ".ovsschema")))
    env.run("ovsdb-tool", "create", str(env.directory / "ovs.db"), str(ovs_schema / "vswitch.ovsschema"))
    env.start("ovsdb-server", "--remote=punix:" + str(env.directory / "db.sock"),
              "--unixctl=" + str(env.directory / "db.ctl"),
              *(str(env.directory / (name + ".db")) for name in ("nb", "sb", "ovs")))
    env.wait("OVSDB socket", lambda: (env.directory / "db.sock").exists())
    env.nb("init")
    env.sb("init")
    env.ovs("init")
    env.ovs("set", "Open_vSwitch", ".", "external_ids:system-id=localport-test",
            "external_ids:ovn-remote=" + env.database,
            "external_ids:ovn-encap-type=geneve", "external_ids:ovn-encap-ip=127.0.0.1",
            "external_ids:ovn-bridge-mappings=phys:br-phys,isolated:br-isolated")
    for bridge in ("br-int", "br-phys", "br-isolated"):
        env.ovs("add-br", bridge, "--", "set", "Bridge", bridge, "datapath_type=dummy")
    env.ovs("set-fail-mode", "br-int", "secure")

    wire = env.directory / "wire.pcap"
    speaker = env.directory / "speaker.pcap"
    env.ovs("add-port", "br-phys", "wire0", "--", "set", "Interface", "wire0",
            "type=dummy", "options:tx_pcap=" + str(wire))
    env.ovs("add-port", "br-int", "mlb0", "--", "set", "Interface", "mlb0",
            "type=dummy", "external_ids:iface-id=speaker", "options:tx_pcap=" + str(speaker))
    env.ovs("add-port", "br-int", "backend0", "--", "set", "Interface", "backend0",
            "type=dummy", "external_ids:iface-id=backend")
    env.start("ovs-vswitchd", "--enable-dummy=override", "--unixctl=" + str(env.directory / "vswitchd.ctl"), env.database)
    env.start("ovn-northd", "--ovnnb-db=" + env.database, "--ovnsb-db=" + env.database,
              "--unixctl=" + str(env.directory / "northd.ctl"))
    env.start("ovn-controller", "--unixctl=" + str(env.directory / "controller.ctl"), env.database)
    env.nb("ls-add", "underlay", "--", "lsp-add", "underlay", "speaker", "--",
           "lsp-set-type", "speaker", "localport", "--", "lsp-set-addresses", "speaker", "unknown", "--",
           "lsp-add", "underlay", "localnet", "--", "lsp-set-type", "localnet", "localnet", "--",
           "lsp-set-addresses", "localnet", "unknown", "--", "lsp-set-options", "localnet", "network_name=phys", "--",
           "lsp-add", "underlay", "backend", "--", "lsp-set-addresses", "backend", "02:00:00:00:00:02 192.0.2.2")
    if check_dnat_mac_rewrite:
        env.nb("set", "NB_Global", ".", "options:ls_dnat_mod_dl_dst=true")
    env.wait("backend binding", lambda: env.nb("lsp-get-up", "backend").strip() == "up")
    env.nb("--wait=hv", "sync")
    if check_dnat_mac_rewrite:
        actions = json.loads(env.sb("--format=json", "--columns=actions", "list", "Logical_Flow"))["data"]
        assert ['eth.dst = 02:00:00:00:00:02; outport = "backend"; output;'] in actions, "missing underlay DNAT MAC rewrite"
    return wire, speaker


def assert_drop(env, interface, packet, output, priority, description, error):
    before = env.counter(priority)
    env.inject(interface, packet)
    env.wait(description + " drop", lambda: env.counter(priority) > before)
    assert not env.captured(output, packet), error


def check_discovery_exchange(env, wire, speaker):
    garp = "ffffffffffff02000000000108060001080006040001020000000001c0000264000000000000c0000264"
    assert_drop(env, "mlb0", garp, wire, 160,
                "default localport ARP", "default localport leaked ARP to localnet")
    print("PASS: default unknown localport suppresses physical ARP", flush=True)

    env.nb("set", "Logical_Switch_Port", "speaker", "options:localnet-neighbor-discovery-only=true")
    env.nb("--wait=hv", "sync")
    allowed = (
        ("mlb0", wire, garp, "outbound ARP"),
        ("mlb0", wire, "02000000000302000000000108060001080006040002020000000001c0000264020000000003c0000203", "outbound ARP reply"),
        ("wire0", speaker, "ffffffffffff02000000000308060001080006040001020000000003c0000203000000000000c0000264", "inbound ARP"),
        ("mlb0", wire, icmpv6_frame("3333ff000003", "020000000001", "fd00::1", "ff02::1:ff00:3", 135, "fd00::3"), "outbound IPv6 Neighbor Solicitation"),
        ("mlb0", wire, icmpv6_frame("020000000003", "020000000001", "fd00::3", "fd00::1", 136, "fd00::1"), "outbound IPv6 Neighbor Advertisement"),
        ("wire0", speaker, icmpv6_frame("020000000001", "020000000003", "fd00::3", "fd00::1", 135, "fd00::1"), "inbound IPv6 Neighbor Solicitation"),
        ("wire0", speaker, icmpv6_frame("020000000001", "020000000003", "fd00::1", "fd00::3", 136, "fd00::3"), "inbound IPv6 Neighbor Advertisement"),
    )
    for interface, output, packet, description in allowed:
        env.inject(interface, packet)
        env.wait(description, lambda output=output, packet=packet: env.captured(output, packet))
    print("PASS: opted-in localport exchanges ARP and IPv6 Neighbor Discovery", flush=True)


def check_non_discovery_drops(env, wire, speaker):
    assert_drop(env, "mlb0", "0200000000030200000000010800450000140000000040010000c0000264c0000203",
                wire, 190, "outbound IP", "speaker emitted IP to localnet")
    assert_drop(env, "wire0", "0200000000010200000000030800450000140000000040010000c0000203c0000264",
                speaker, 110, "inbound IP", "unknown IP reached the speaker")
    assert_drop(env, "mlb0", icmpv6_frame("020000000003", "020000000001", "fd00::1", "fd00::3", 128, "fd00::3"),
                wire, 190, "outbound IPv6", "speaker emitted non-ND IPv6 to localnet")
    assert_drop(env, "wire0", icmpv6_frame("020000000001", "020000000003", "fd00::3", "fd00::1", 128, "fd00::1"),
                speaker, 110, "inbound IPv6", "non-ND IPv6 reached the speaker")
    print("PASS: actual IPv4 and IPv6 frames hit the drop rules in both directions", flush=True)


def check_option_removal(env, wire):
    port_key = env.sb("--bare", "--columns=tunnel_key", "find", "Port_Binding", "logical_port=speaker").strip()
    assert not env.sb("--bare", "--columns=_uuid", "find", "FDB", "port_key=" + port_key).strip(), "localport learned an FDB entry"
    env.nb("remove", "Logical_Switch_Port", "speaker", "options", "localnet-neighbor-discovery-only")
    env.nb("--wait=hv", "sync")
    garp = "ffffffffffff02000000000108060001080006040001020000000001c0000264000000000000c0000264"
    count = len(frames(wire))
    before = env.counter(160)
    env.inject("mlb0", garp)
    env.wait("restored localport ARP drop", lambda: env.counter(160) > before)
    assert len(frames(wire)) == count, "removing the option failed to restore suppression"
    print("PASS: no localport FDB learning; removing the option restores suppression", flush=True)


def check_isolated_localport(env):
    # A Cluster-policy announcer may have no backend on this logical switch.
    isolated_wire = env.directory / "isolated-wire.pcap"
    env.ovs("add-port", "br-isolated", "wire1", "--", "set", "Interface", "wire1",
            "type=dummy", "options:tx_pcap=" + str(isolated_wire))
    env.ovs("add-port", "br-int", "mlb1", "--", "set", "Interface", "mlb1",
            "type=dummy", "external_ids:iface-id=isolated-speaker")
    env.nb("ls-add", "isolated", "--", "lsp-add", "isolated", "isolated-speaker", "--",
           "lsp-set-type", "isolated-speaker", "localport", "--",
           "lsp-set-addresses", "isolated-speaker", "unknown", "--",
           "lsp-set-options", "isolated-speaker", "localnet-neighbor-discovery-only=true", "--",
           "lsp-add", "isolated", "isolated-localnet", "--",
           "lsp-set-type", "isolated-localnet", "localnet", "--",
           "lsp-set-addresses", "isolated-localnet", "unknown", "--",
           "lsp-set-options", "isolated-localnet", "network_name=isolated")
    env.nb("--wait=hv", "sync")
    garp = "ffffffffffff02000000000108060001080006040001020000000001c0000264000000000000c0000264"
    env.inject("mlb1", garp)
    env.wait("ARP without a local backend", lambda: env.captured(isolated_wire, garp))
    ns = icmpv6_frame("3333ff000003", "020000000001", "fd00::1", "ff02::1:ff00:3", 135, "fd00::3")
    env.inject("mlb1", ns)
    env.wait("IPv6 Neighbor Solicitation without a local backend", lambda: env.captured(isolated_wire, ns))
    na = icmpv6_frame("020000000003", "020000000001", "fd00::3", "fd00::1", 136, "fd00::1")
    env.inject("mlb1", na)
    env.wait("IPv6 Neighbor Advertisement without a local backend", lambda: env.captured(isolated_wire, na))
    print("PASS: opted-in localport works without a local backend or router port", flush=True)


def run_test(directory, *, check_dnat_mac_rewrite):
    env = TestEnvironment(directory)
    try:
        wire, speaker = prepare_environment(env, check_dnat_mac_rewrite)
        check_discovery_exchange(env, wire, speaker)
        check_non_discovery_drops(env, wire, speaker)
        check_option_removal(env, wire)
        check_isolated_localport(env)
    except Exception as error:
        if isinstance(error, subprocess.CalledProcessError):
            print(error.output, flush=True)
        env.dump_diagnostics()
        raise
    finally:
        env.stop()


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--skip-dnat-mac-rewrite", action="store_true",
                        help="skip the normal base image's northd DNAT flow check")
    args = parser.parse_args()
    with tempfile.TemporaryDirectory(prefix="ovn-localport-") as directory:
        run_test(directory, check_dnat_mac_rewrite=not args.skip_dnat_mac_rewrite)
