#!/usr/bin/env python3
"""Check router and virtual port ARP/ND with flood suppression using the built OVN binaries."""

from ipaddress import IPv6Address
import os
import re
from pathlib import Path
import subprocess
import tempfile
import time


def arp(target, source="192.0.2.1", port="localnet.ext", mac="00:00:00:00:00:01"):
    return (
        f'inport == "{port}" && eth.src == {mac} && '
        "eth.dst == ff:ff:ff:ff:ff:ff && arp.op == 1 && "
        f"arp.spa == {source} && arp.tpa == {target} && arp.sha == {mac} && "
        "arp.tha == 00:00:00:00:00:00"
    )


def neighborSolicitation(target, source="2001:db8:1::1", port="localnet.ext",
                         mac="00:00:00:00:00:01"):
    suffix = IPv6Address(target).packed[-3:]
    multicast = IPv6Address(int(IPv6Address("ff02::1:ff00:0")) | int.from_bytes(suffix, "big"))
    return (
        f'inport == "{port}" && eth.src == {mac} && '
        f"eth.dst == 33:33:ff:{suffix.hex(':')} && "
        f"ip6.src == {source} && ip6.dst == {multicast} && "
        "ip.ttl == 255 && icmp6.type == 135 && icmp6.code == 0 && "
        f"nd.target == {target} && nd.sll == {mac}"
    )


def createTopology(nb, sb):
    sb("chassis-add", "gw", "geneve", "192.0.2.10", "--",
       "set", "Chassis", "gw", "other_config:vip-request-localnet-v2=true")
    nb("ls-add", "ext", "--", "lsp-add", "ext", "localnet.ext", "--",
       "lsp-set-type", "localnet.ext", "localnet", "--",
       "lsp-set-addresses", "localnet.ext", "unknown", "--",
       "lsp-set-options", "localnet.ext", "network_name=physnet")
    nb("lr-add", "hub", "--", "lrp-add", "hub", "hub-ext",
       "00:00:00:00:01:01", "192.0.2.2/24", "2001:db8:1::2/64", "--",
       "lrp-set-gateway-chassis", "hub-ext", "gw", "100", "--",
       "lsp-add", "ext", "ext-hub", "--", "lsp-set-type", "ext-hub", "router", "--",
       "lsp-set-addresses", "ext-hub", "router", "--",
       "lsp-set-options", "ext-hub", "router-port=hub-ext")
    nb("lsp-add", "ext", "vif", "--", "lsp-set-addresses", "vif",
       "00:00:00:00:03:03 192.0.2.30", "--", "set", "Logical_Switch_Port", "vif", "up=true")
    addVif(nb, "requester", "00:00:00:00:04:04", "192.0.2.40 2001:db8:1::40")
    addVif(nb, "parent", "00:00:00:00:05:05", "192.0.2.50 2001:db8:1::50",
           "192.0.2.210 2001:db8:1::210")
    for kind, external, internal in (
        ("snat", "192.0.2.100", "10.0.0.0/24"),
        ("dnat", "192.0.2.110", "10.0.0.10"),
        ("dnat_and_snat", "192.0.2.111", "10.0.0.11"),
        ("snat", "2001:db8:1::100", "fd10::/64"),
    ):
        nb("lr-nat-add", "hub", kind, external, internal)
    for name, vip, backend in (
        ("lb4", "192.0.2.120:80", "10.0.0.20:80"),
        ("lb6", "[2001:db8:1::120]:80", "[fd10::20]:80"),
    ):
        nb("lb-add", name, vip, backend, "tcp", "--", "lr-lb-add", "hub", name)


def checkFlooding(nb, trace):
    def expect(packet, text, present=True):
        output = trace(packet)
        if (text in output) != present:
            raise AssertionError(f"Expected {text!r} present={present}:\n{output}")
        return output

    # Keep northd running: option changes must replace old flows, not just
    # produce the right result after a daemon restart.
    for snoop in ("false", "true"):
        nb("set", "Logical_Switch", "ext", "other_config:mcast_snoop=" + snoop)
        for flood in ("unset", "false", "true", "false"):
            if flood == "unset":
                nb("remove", "NB_Global", ".", "options", "bcast_arp_nd_req_flood")
            else:
                nb("set", "NB_Global", ".", "options:bcast_arp_nd_req_flood=" + flood)
            nb("--wait=sb", "sync")
            for target in ("100", "110", "111", "120", "2", "30"):
                expect(arp("192.0.2." + target), "arp.op = 2;")
            expect(arp("192.0.2.100", source="0.0.0.0"), "arp.op = 2;")
            expect(arp("192.0.2.100").replace(
                "eth.dst == ff:ff:ff:ff:ff:ff", "eth.dst == 00:00:00:00:01:01"
            ), "arp.op = 2;")
            for target in ("100", "120"):
                expect(neighborSolicitation("2001:db8:1::" + target), "nd_na {")
            garp = expect(
                arp("192.0.2.100", source="192.0.2.100", port="ext-hub",
                    mac="00:00:00:00:01:01"),
                'outport = "_MC_flood_l2";',
            )
            if flood != "true" and not any(
                "ls_in_l2_lkup" in line and "priority 105" in line
                for line in garp.splitlines()
            ):
                raise AssertionError(f"GARP did not use priority 105:\n{garp}")
            unknown = (
                arp("192.0.2.200", source="0.0.0.0"),
                arp("192.0.2.200", source="0.0.0.0", port="vif", mac="00:00:00:00:03:03"),
                arp("192.0.2.200", source="192.0.2.2", port="ext-hub", mac="00:00:00:00:01:01"),
                neighborSolicitation("2001:db8:1::200"),
            )
            for packet in unknown:
                output = trace(packet)
                if flood == "true":
                    assert 'outport = "_MC_flood' in output, output
                else:
                    assert 'outport = "_MC_unknown";' in output, output
                    assert 'outport = "_MC_flood' not in output, output
            if flood != "true":
                expect(arp("192.0.2.100") + " && flags[1] == 1",
                       'ingress(dp="hub"', present=False)
            print(f"PASS: router ARP/ND, GARP and probes: snooping={snoop}, flood={flood}", flush=True)


    # Without unknown ports the suppression rule must not affect the switch.
    nb("lsp-del", "localnet.ext", "--", "lsp-add", "ext", "peer", "--",
       "lsp-set-addresses", "peer", "00:00:00:00:00:01 192.0.2.1", "--",
       "set", "Logical_Switch_Port", "peer", "up=true", "--",
       "set", "NB_Global", ".", "options:bcast_arp_nd_req_flood=false")
    nb("--wait=sb", "sync")
    expect(arp("192.0.2.100", port="peer"), "arp.op = 2;")
    expect(arp("192.0.2.200", port="peer"), 'outport = "_MC_flood')
    print("PASS: switch without unknown ports retains native ARP handling", flush=True)


def addVif(nb, name, mac, addresses, vipAddresses=""):
    security = f"{mac} {addresses} {vipAddresses}".rstrip()
    nb("--wait=sb", "lsp-add", "ext", name, "--", "lsp-set-addresses", name, f"{mac} {addresses}",
       "--", "lsp-set-port-security", name, security, "--", "set",
       "Logical_Switch_Port", name, "up=true")


def addVirtualPort(nb, name, address, parents):
    nb("--wait=sb", "lsp-add", "ext", name, "--", "lsp-set-type", name, "virtual",
       "--", "lsp-set-options", name, "virtual-ip=" + address, "virtual-parents=" + parents)


def outputPorts(output):
    return re.findall(r'/\* output to "([^"]+)"', output)

def checkVirtualPorts(nb, trace):
    requesterMac = "00:00:00:00:04:04"
    backupMac = "00:00:00:00:06:06"
    address4 = "192.0.2.210"
    address6 = "2001:db8:1::210"
    localnet = "localnet.ext"
    vipAddresses = f"{address4} {address6}"
    nb("remove", "NB_Global", ".", "options", "bcast_arp_nd_req_flood")

    targets = (
        (address4, address4, arp(address4, "192.0.2.40", "requester", requesterMac), arp(address4)),
        (address6, IPv6Address(address6).exploded,
         neighborSolicitation(address6, "2001:db8:1::40", "requester", requesterMac),
         neighborSolicitation(address6)),
    )

    def expectOutputs(packet, *ports):
        output = trace(packet)
        actual = outputPorts(output)
        if sorted(actual) != sorted(ports):
            raise AssertionError(f"Expected delivery to {ports}, got {actual}:\n{output}")

    for snoop in ("false", "true"):
        nb("--wait=sb", "set", "Logical_Switch", "ext", "other_config:mcast_snoop=" + snoop)
        for address, equivalent, guestPacket, localnetPacket in targets:
            expectOutputs(guestPacket, localnet)
            addVirtualPort(nb, "vip", address, "parent,missing,parent")
            expectOutputs(guestPacket, "parent", localnet)
            addVirtualPort(nb, "duplicate", equivalent, "backup")
            expectOutputs(guestPacket, "parent", localnet)
            addVif(nb, "backup", backupMac, "192.0.2.60 2001:db8:1::60", vipAddresses)
            expectOutputs(guestPacket, "parent", "backup", localnet)
            expectOutputs(localnetPacket, "parent", "backup")
            nb("--wait=sb", "lsp-set-enabled", "backup", "disabled")
            expectOutputs(guestPacket, "parent", localnet)
            nb("--wait=sb", "lsp-set-enabled", "backup", "enabled")
            expectOutputs(guestPacket, "parent", "backup", localnet)
            nb("--wait=sb", "lsp-set-options", "duplicate", "virtual-ip=" + equivalent,
               "virtual-parents=parent,backup")
            expectOutputs(guestPacket, "parent", "backup", localnet)
            nb("--wait=sb", "lsp-del", "backup")
            expectOutputs(guestPacket, "parent", localnet)
            addVif(nb, "backup", backupMac, "192.0.2.60 2001:db8:1::60", vipAddresses)
            nb("--wait=sb", "lsp-set-options", "duplicate", "virtual-ip=" + equivalent,
               "virtual-parents=backup")
            nb("--wait=sb", "lsp-del", "vip")
            expectOutputs(guestPacket, "backup", localnet)
            nb("--wait=sb", "remove", "Logical_Switch_Port", "duplicate", "options", "virtual-parents")
            expectOutputs(guestPacket, localnet)
            nb("--wait=sb", "lsp-del", "duplicate", "--", "lsp-del", "backup")
        print(f"PASS: exact virtual VIP recipients with shared IPs and parent churn: snooping={snoop}", flush=True)


def checkVirtualRouterPrecedence(nb, sb):
    for address in ("192.0.2.100", "2001:db8:1::100"):
        addVirtualPort(nb, "overlap", address, "parent")
        priorities = {}
        for line in sb("lflow-list", "ext").splitlines():
            if "ls_in_l2_lkup" not in line or f"== {address})" not in line:
                continue
            for port in ("parent", "ext-hub"):
                if f'outport = "{port}"' in line:
                    priorities[port] = int(re.search(r"priority=\s*(\d+)", line).group(1))
        if not 90 < priorities.get("parent", 0) < priorities.get("ext-hub", 0):
            raise AssertionError(f"Expected router priority above virtual VIP {address}: {priorities}")
        nb("--wait=sb", "lsp-del", "overlap")
    print("PASS: router-owned addresses retain higher priority than a virtual VIP", flush=True)


def checkVirtualChassisCompatibility(nb, sb, trace):
    address = "192.0.2.210"
    packet = arp(address, "192.0.2.40", "requester", "00:00:00:00:04:04")
    addVirtualPort(nb, "compat", address, "parent")

    for feature in ("vip-request-localnet-v2", "vip-request-localnet", "vip-request-localnet-v2"):
        sb("clear", "Chassis", "gw", "other_config")
        sb("set", "Chassis", "gw", f"other_config:{feature}=true")
        supported = feature == "vip-request-localnet-v2"
        nb("--wait=sb", "sync")
        output = trace(packet)
        usesUnknownGroup = 'outport = "_MC_unknown";' in output
        if usesUnknownGroup == supported:
            raise AssertionError(f"Unexpected VIP delivery with chassis support={supported}:\n{output}")
        actual = outputPorts(output)
        if sorted(actual) != ["localnet.ext", "parent"]:
            raise AssertionError(f"Unexpected VIP recipients with chassis support={supported}: {actual}")
    nb("--wait=sb", "lsp-del", "compat")
    print("PASS: VIP delivery transitions between legacy and localnet-aware chassis", flush=True)


def checkVirtualGarp(nb, trace):
    address = "192.0.2.210"
    fromParent = arp(address, address, "parent", "00:00:00:00:05:05")
    fromLocalnet = arp(address, address)
    fromOtherVif = arp(address, address, "vif", "00:00:00:00:03:03")
    addVirtualPort(nb, "announce", address, "parent")

    for snoop in ("false", "true"):
        nb("--wait=sb", "set", "Logical_Switch", "ext", "other_config:mcast_snoop=" + snoop)
        for packet, mustExitLocalnet in ((fromParent, True), (fromLocalnet, False)):
            output = trace(packet)
            ports = outputPorts(output)
            if ports.count("requester") != 1 or ports.count("localnet.ext") != int(mustExitLocalnet):
                raise AssertionError(f"VIP announcement was not delivered correctly:\n{output}")
            if 'outport = "_MC_flood_l2";' not in output:
                raise AssertionError(f"VIP announcement did not use L2 flooding:\n{output}")

        output = trace(fromOtherVif)
        if "requester" in outputPorts(output):
            raise AssertionError(f"A non-parent VIF triggered VIP announcement flooding:\n{output}")

    nb("--wait=sb", "lsp-del", "announce")
    if "requester" in outputPorts(trace(fromParent)):
        raise AssertionError("A removed VIP still triggered announcement flooding")
    print("PASS: virtual IPv4 GARP reaches peers without reflecting to the ingress localnet", flush=True)


def runTest(directory):
    directory = Path(directory)
    env = dict(os.environ, OVN_RUNDIR=str(directory), OVS_RUNDIR=str(directory))
    database = "unix:" + str(directory / "db.sock")
    processes = []

    def run(*args):
        return subprocess.check_output(
            args, env=env, text=True, stderr=subprocess.STDOUT, timeout=20
        )

    def start(name, *args):
        with (directory / (name + ".log")).open("w") as log:
            processes.append(subprocess.Popen(
                [name, *args], env=env, stdout=log, stderr=log
            ))

    def nb(*args):
        return run("ovn-nbctl", "--timeout=10", "--db=" + database, *args)

    def sb(*args):
        return run("ovn-sbctl", "--timeout=10", "--db=" + database, *args)

    def trace(packet):
        return run("ovn-trace", "--db=" + database, "ext", packet)

    try:
        schemas = Path(env.get("OVN_PKGDATADIR", "/usr/share/ovn"))
        for name in ("nb", "sb"):
            run("ovsdb-tool", "create", str(directory / (name + ".db")),
                str(schemas / ("ovn-" + name + ".ovsschema")))
        start("ovsdb-server", "--remote=punix:" + str(directory / "db.sock"),
              "--unixctl=" + str(directory / "db.ctl"),
              str(directory / "nb.db"), str(directory / "sb.db"))
        deadline = time.monotonic() + 10
        while not (directory / "db.sock").exists():
            if processes[0].poll() is not None or time.monotonic() > deadline:
                raise RuntimeError("ovsdb-server did not create its socket")
            time.sleep(0.05)
        nb("init")
        sb("init")
        start("ovn-northd", "--ovnnb-db=" + database, "--ovnsb-db=" + database,
              "--unixctl=" + str(directory / "northd.ctl"))
        createTopology(nb, sb)
        checkVirtualPorts(nb, trace)
        checkVirtualRouterPrecedence(nb, sb)
        checkVirtualChassisCompatibility(nb, sb, trace)
        checkVirtualGarp(nb, trace)
        checkFlooding(nb, trace)
    except Exception as error:
        if isinstance(error, subprocess.CalledProcessError):
            print(error.output, flush=True)
        for log in directory.glob("*.log"):
            print(log.name + ":\n" + log.read_text(), flush=True)
        raise
    finally:
        for process in reversed(processes):
            if process.poll() is None:
                process.terminate()
                try:
                    process.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.wait()


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(prefix="ovn-arp-nd-") as directory:
        runTest(directory)
