#!/usr/bin/env python3
"""Check that northd omits LB affinity flows of backends left out of the LB action."""

import os
import re
from pathlib import Path
import subprocess
import tempfile
import time

AFFINITY_TIMEOUT = "60"
BACKENDS = {
    # name: (port, IPv4 backend, IPv6 backend)
    "b1": ("p1", "10.0.0.2", "fd10::2"),
    "b2": ("p2", "20.0.0.2", "fd20::2"),
}
HC_VIP4, HC_VIP6 = "172.16.0.10", "fd00::10"
PLAIN_VIP4, PLAIN_VIP6 = "172.16.0.20", "fd00::20"


def vipKey(vip, port=80):
    return f"[{vip}]:{port}" if ":" in vip else f"{vip}:{port}"


def backendList(family):
    return ",".join(vipKey(value[family]) for value in BACKENDS.values())


def createTopology(nb, sb):
    sb("chassis-add", "hv1", "geneve", "127.0.0.1")
    nb("lr-add", "R1", "--", "set", "Logical_Router", "R1", "options:chassis=hv1")
    for index, (port, ip4, ip6) in enumerate(BACKENDS.values()):
        switch, net = f"S{index}", ip4.rsplit(".", 1)[0]
        net6 = ip6.rsplit(":", 1)[0]
        nb("lrp-add", "R1", f"R1-{switch}", f"02:ac:10:01:0{index}:01",
           f"{net}.1/24", f"{net6}:1/64", "--",
           "ls-add", switch, "--", "lsp-add-router-port", switch, f"{switch}-R1", f"R1-{switch}")
        nb("lsp-add", switch, port, "--", "lsp-set-addresses", port,
           f"00:00:00:00:0{index}:02 {ip4} {ip6}")
        sb("lsp-bind", port, "hv1")
        sb("set", "Port_Binding", port, "up=true")
    for name, vip4, vip6 in (("hc", HC_VIP4, HC_VIP6), ("plain", PLAIN_VIP4, PLAIN_VIP6)):
        for family, vip in ((1, vip4), (2, vip6)):
            lb = f"{name}{4 if family == 1 else 6}"
            nb("lb-add", lb, vipKey(vip), backendList(family), "tcp", "--",
               "set", "Load_Balancer", lb, "options:affinity_timeout=" + AFFINITY_TIMEOUT, "--",
               "ls-lb-add", "S0", lb, "--", "lr-lb-add", "R1", lb)
    # Health-checked load balancer without affinity.
    nb("lb-add", "noaff4", vipKey("172.16.0.30"), backendList(1), "tcp", "--",
       "ls-lb-add", "S0", "noaff4", "--", "lr-lb-add", "R1", "noaff4")
    for lb, vip, family in (("hc4", HC_VIP4, 1), ("hc6", HC_VIP6, 2), ("noaff4", "172.16.0.30", 1)):
        for port, *ips in BACKENDS.values():
            ip = ips[family - 1]
            source = ip.rsplit(".", 1)[0] + ".254" if family == 1 else f"[{ip.rsplit(':', 1)[0]}:254]"
            key = f'"[{ip}]"' if family == 2 else ip
            nb("set", "Load_Balancer", lb, f'ip_port_mappings:{key}="{port}:{source}"')
        nb("--", "--id=@hc", "create", "Load_Balancer_Health_Check", f'vip="{vipKey(vip)}"',
           "--", "add", "Load_Balancer", lb, "health_check", "@hc")
    nb("--wait=sb", "sync")


def monitorUuids(sb, ip):
    output = sb("--bare", "--columns=_uuid", "find", "Service_Monitor", f'ip="{ip}"')
    return output.split()


def setStatus(sb, ip, status):
    uuids = monitorUuids(sb, ip)
    if not uuids:
        raise AssertionError(f"No Service_Monitor for backend {ip}")
    for uuid in uuids:
        sb("set", "Service_Monitor", uuid, "status=" + status)


def lflows(sb, datapath, vips):
    """Return the LB related logical flows of datapath that reference one of vips."""
    stages = ("_lb_aff_check", "_lb_aff_learn", "ls_in_lb ", "lr_in_dnat ")
    lines = set()
    for line in sb("lflow-list", datapath).splitlines():
        if not any(stage in line for stage in stages):
            continue
        if any(f" {vip}" in line or f'"{vip}' in line or f"[{vip}]" in line for vip in vips):
            lines.add(re.sub(r"table=\d+ *\(", "table=(", line).strip())
    return lines


def affinityFlows(flows, backend):
    """Return the per-backend affinity and affinity learn flows of backend."""
    return {
        line for line in flows
        if ("priority=150" in line or "_lb_aff_learn" in line)
        and (f'backend = "{vipKey(backend)}"' in line or f"== {backend} " in line)
    }


def waitFor(description, condition, timeout=10):
    deadline = time.monotonic() + timeout
    while True:
        result = condition()
        if result is True:
            return
        if time.monotonic() > deadline:
            raise AssertionError(f"Timed out waiting for {description}:\n{result}")
        time.sleep(0.1)


def regularFlows(flows):
    """Return the regular (non affinity) LB flows."""
    return {line for line in flows if "priority=120" in line and "ct_lb_mark(backends=" in line}


def offlineFlows(flows, offline):
    """Return flows transformed to the expected flows with backends offline.

    The affinity and affinity learn flows of the offline backends are dropped
    and the backend list of the regular LB flows only keeps online backends.
    """
    result = set(flows)
    for backend in offline:
        result -= affinityFlows(flows, backend)
    for family in (1, 2):
        full = "ct_lb_mark(backends=" + backendList(family) + ");"
        kept = "ct_lb_mark(backends=" + ",".join(
            vipKey(value[family]) for value in BACKENDS.values() if value[family] not in offline
        ) + ");"
        for line in regularFlows(flows):
            if full in line:
                result.discard(line)
                result.add(line.replace(full, kept))
    return result


def checkControls(online, plain, noaff, datapaths, hcVips, plainVips):
    for dp in datapaths:
        for vip in hcVips:
            checks = [line for line in online[dp] if "aff_check" in line and f"{vip} " in line]
            assert len(checks) == 1, (dp, vip, sorted(online[dp]))
        for flows, vips in ((online[dp], hcVips), (plain[dp], plainVips), (noaff[dp], ("172.16.0.30",))):
            regular = regularFlows(flows)
            fullLists = ["ct_lb_mark(backends=" + backendList(2 if ":" in vip else 1) + ");" for vip in vips]
            if len(regular) != len(vips) or not all(any(full in line for line in regular) for full in fullLists):
                raise AssertionError(f"{dp}: missing regular LB flows for {vips}:\n" + "\n".join(sorted(flows)))
        if regularFlows(noaff[dp]) != noaff[dp]:
            raise AssertionError(f"LB without affinity got affinity flows:\n{sorted(noaff[dp])}")
        for _, ip4, ip6 in BACKENDS.values():
            for backend in (ip4, ip6):
                assert len(affinityFlows(plain[dp], backend)) == 2, (dp, backend, sorted(plain[dp]))


def checkAffinity(nb, sb):
    datapaths = ("S0", "R1")
    hcVips = (HC_VIP4, HC_VIP6)
    plainVips = (PLAIN_VIP4, PLAIN_VIP6)
    noaffVips = ("172.16.0.30",)

    def snapshot(vips):
        nb("--wait=sb", "sync")
        return {dp: lflows(sb, dp, vips) for dp in datapaths}

    for _, ip4, ip6 in BACKENDS.values():
        setStatus(sb, ip4, "online")
        setStatus(sb, ip6, "online")

    def allOnline():
        flows = snapshot(hcVips)
        for dp in datapaths:
            for _, ip4, ip6 in BACKENDS.values():
                for backend in (ip4, ip6):
                    found = affinityFlows(flows[dp], backend)
                    if len(found) != 2:
                        return f"{dp} {backend}: {sorted(found)}\n" + "\n".join(sorted(flows[dp]))
        return True

    waitFor("affinity flows of online backends", allOnline)
    online = snapshot(hcVips)
    plain = snapshot(plainVips)
    noaff = snapshot(noaffVips)
    checkControls(online, plain, noaff, datapaths, hcVips, plainVips)
    print("PASS: online health-checked backends have affinity and affinity learn flows", flush=True)

    offlinePort, off4, off6 = BACKENDS["b1"]
    wantedOffline = {dp: offlineFlows(online[dp], (off4, off6)) for dp in datapaths}
    wantedNoaff = {dp: offlineFlows(noaff[dp], (off4, off6)) for dp in datapaths}
    for dp in datapaths:
        # Sanity check of the transformation itself: 4 affinity flows dropped,
        # both regular flows rewritten, the rest untouched.
        assert len(online[dp] - wantedOffline[dp]) == 6, (dp, sorted(online[dp] - wantedOffline[dp]))
        assert len(wantedOffline[dp] - online[dp]) == 2, (dp, sorted(wantedOffline[dp] - online[dp]))
        assert wantedNoaff[dp] != noaff[dp] and len(wantedNoaff[dp]) == 1, (dp, sorted(wantedNoaff[dp]))

    def diff(flows, wanted):
        return "\n".join(["unexpected:", *sorted(flows - wanted), "missing:", *sorted(wanted - flows)])

    for status in ("offline", "online", "offline", "online"):
        setStatus(sb, off4, status)
        setStatus(sb, off6, status)
        wanted = online if status == "online" else wantedOffline
        wantedControl = noaff if status == "online" else wantedNoaff

        def expected():
            flows, control = snapshot(hcVips), snapshot(noaffVips)
            for dp in datapaths:
                if flows[dp] != wanted[dp]:
                    return f"{dp} affinity LB:\n" + diff(flows[dp], wanted[dp])
                if control[dp] != wantedControl[dp]:
                    return f"{dp} LB without affinity:\n" + diff(control[dp], wantedControl[dp])
            return True

        waitFor(f"LB flows with backend {status}", expected)
        if snapshot(plainVips) != plain:
            raise AssertionError("Flows of the load balancers without health check changed")
        print(f"PASS: {offlinePort} {status}: LB flows of switch and router pipelines are "
              "updated, other load balancers unchanged", flush=True)

    # A backend of a health checked VIP without "ip_port_mappings" entry is
    # not health checked itself, so northd leaves it out of the LB action,
    # and of the affinity flows, although its Service_Monitor, which the
    # noaff4 load balancer shares, is online.
    unmappedPort, unmapped, _ = BACKENDS["b2"]
    wantedUnmapped = {dp: offlineFlows(online[dp], (unmapped,)) for dp in datapaths}
    for mapped in (False, True):
        if mapped:
            source = unmapped.rsplit(".", 1)[0] + ".254"
            nb("set", "Load_Balancer", "hc4", f'ip_port_mappings:{unmapped}="{unmappedPort}:{source}"')
        else:
            nb("remove", "Load_Balancer", "hc4", "ip_port_mappings", unmapped)
        wanted = online if mapped else wantedUnmapped

        def expectedMapping():
            flows = snapshot(hcVips)
            for dp in datapaths:
                if flows[dp] != wanted[dp]:
                    return f"{dp} affinity LB:\n" + diff(flows[dp], wanted[dp])
            return True

        state = "mapped again" if mapped else "unmapped"
        waitFor(f"LB flows with backend {unmapped} {state}", expectedMapping)
        if snapshot(noaffVips) != noaff or snapshot(plainVips) != plain:
            raise AssertionError("Flows of the other load balancers changed")
        print(f"PASS: {unmappedPort} {state}: LB and affinity flows of switch and router "
              "pipelines are updated, other load balancers unchanged", flush=True)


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
        checkAffinity(nb, sb)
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
    with tempfile.TemporaryDirectory(prefix="ovn-lb-affinity-") as directory:
        runTest(directory)
