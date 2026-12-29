#!/usr/bin/env python3
"""Check the conntrack flush of offline load balancer backends (ct_flush_offline).

For non-template load balancers with options:ct_flush_offline=true,
ovn-northd publishes the backends that the LB action leaves out in the
Southbound Load_Balancer options:offline_backends, in the same transaction
as the logical flows that leave them out.  These are the backends that
their health check reports as offline, and the backends without a valid
"ip_port_mappings" entry, whether the VIP is health checked or the load
balancer is distributed.

ovn-controller flushes the conntrack entries of the (VIP, backend) pairs
that newly appear in that list.  Packets can hit stale datapath flows until
the datapath flow cache has been revalidated, so it flushes them again 2,
4, 8, 16, 32, 64 and 96 seconds after the switch acknowledged the new
flows, each delay counted from the acknowledgement of the previous flush.

- Schedule end (known limitation): a conntrack entry that a stale datapath
  flow recreates after the last step keeps the flow on the offline backend
  until the entry expires, which the packets of the flow keep postponing.
- New backends: a backend that the load balancer did not have before is
  not flushed when it is listed offline, e.g. a new backend without
  "ip_port_mappings" entry.
- Reconnect: after a reconnect to the switch, the schedule resumes at its
  current step once the reinstalled flows are acknowledged, also when the
  flush of that step was sent but not acknowledged.
- Cancellation: queued flushes are cancelled at any step once no load
  balancer lists the backend offline and one uses it online: the backend
  comes back online, the load balancer loses the option, or another load
  balancer, new or not, uses it.
- Removal: queued flushes are kept if no load balancer uses the backend
  anymore (removed from the VIP, load balancer deleted), because removing
  a backend does not flush its conntrack entries.
- "ct_flush": while a load balancer lists the backend offline, the
  "ct_flush" option of another load balancer that uses it does not cancel
  the queued flushes either, and a 5-tuple that it removes in the same
  engine run is flushed once.
- Engine: a due delayed flush is sent only after ovn-controller has
  processed the current Southbound state, so a recovery that was already
  received cancels it, even if ovn-controller was paused past the
  deadline.
- Deduplication: a 5-tuple is flushed once per step, also when two load
  balancers list it in schedules that are due together.

One simulated chassis runs ovs-vswitchd with the dummy datapath and
ovn-controller.  The flushes are observed through the ofctrl debug log,
and packets injected into the dummy datapath check the conntrack entries.
"""

import json
import os
from pathlib import Path
import re
import signal
import struct
import subprocess
import tempfile
import time

UDP = 17
BACKENDS = {
    # name: (IPv4 address, IPv6 address)
    "b1": ("10.0.0.2", "fd10::2"),
    "b2": ("10.0.0.3", "fd10::3"),
    "b3": ("10.0.0.4", "fd10::4"),
}
BACKEND_PORT = 5353
VIP_PORT = 53
VIP = "172.16.0.10"


def vipKey(ip, port):
    return f"[{ip}]:{port}" if ":" in ip else f"{ip}:{port}"


FLUSH = "Flushing CT for 5-tuple"
FLUSH_AGAIN = "Flushing CT again"
# ovn-controller flushes again after each of these delays, the first one
# counted from the acknowledgement of the flows sent with the first flush,
# the next ones from the acknowledgement of the previous delayed flush.
FLUSH_AGAIN_DELAYS = (2.0, 2.0, 4.0, 8.0, 16.0, 32.0, 32.0)
FLUSH_AGAIN_DELAY = FLUSH_AGAIN_DELAYS[0]
# Margin for the late side of the schedule.
SCHEDULE_SLACK = 3.0


def flushAgainMessage(step):
    return f"{FLUSH_AGAIN} (step {step}/{len(FLUSH_AGAIN_DELAYS)}) for 5-tuple"


# Any delayed flush: step, number of steps and 5-tuple.
FLUSH_AGAIN_PATTERN = re.compile(rf"{FLUSH_AGAIN} \(step (\d+)/(\d+)\) for 5-tuple: (.*)$")


# The first delayed flush, which the Checker tracks.
FIRST_AGAIN = flushAgainMessage(1)


def parseAgain(message):
    """Return the step and the 5-tuple of the delayed flush log message
    'message'.  Fails on a message that does not parse, or whose step is
    not one of the schedule."""
    steps = len(FLUSH_AGAIN_DELAYS)
    match = FLUSH_AGAIN_PATTERN.search(message)
    if not match:
        raise AssertionError(f"Unexpected delayed CT flush log line: {message}")
    index, total = int(match.group(1)), int(match.group(2))
    if total != steps or not 1 <= index <= steps:
        raise AssertionError(f"Delayed CT flush outside of the {steps} steps of the "
                             f"schedule: {message}")
    return index, match.group(3)


def flushLine(vip, backend):
    return (f"{FLUSH}: vip={vip}:{VIP_PORT}, "
            f"backend={backend}:{BACKEND_PORT}, protocol={UDP}")


def againLine(line, step=1):
    """Return the log line of the delayed flush 'step' of the flush 'line'."""
    return line.replace(FLUSH, flushAgainMessage(step))


# offline_backends of the "flush" load balancer while only b1 is offline.
FLUSH_B1_OFFLINE = "172.16.0.10:53=10.0.0.2:5353,[fd00::10]:53=[fd10::2]:5353"
B1_FLUSHES = [flushLine(VIP, "10.0.0.2"), flushLine("fd00::10", "fd10::2"),
              flushLine("172.16.0.40", "10.0.0.2")]
# Flushes of b1 while only the "flush" load balancer lists it.
FLUSH_ONLY_B1 = [flushLine(VIP, "10.0.0.2"), flushLine("fd00::10", "fd10::2")]


def checksum(data):
    if len(data) % 2:
        data += b"\0"
    total = sum(struct.unpack(f"!{len(data) // 2}H", data))
    while total >> 16:
        total = (total & 0xffff) + (total >> 16)
    return ~total & 0xffff


def udpPacket(src, dst, sport, dport, dstMac):
    """Return the hex string of an Ethernet/IPv4/UDP packet."""
    payload = b"ct-flush-offline"
    udp = struct.pack("!HHHH", sport, dport, 8 + len(payload), 0) + payload
    ip = struct.pack("!BBHHHBBH4s4s", 0x45, 0, 20 + len(udp), 0, 0, 64, UDP, 0,
                     bytes(map(int, src.split("."))), bytes(map(int, dst.split("."))))
    ip = ip[:10] + struct.pack("!H", checksum(ip)) + ip[12:]
    eth = bytes.fromhex(dstMac.replace(":", "") + "000000000064" + "0800")
    return (eth + ip + udp).hex()


class Env:
    def __init__(self, directory):
        self.dir = Path(directory)
        self.env = dict(os.environ, OVN_RUNDIR=str(self.dir), OVS_RUNDIR=str(self.dir),
                        OVS_DBDIR=str(self.dir), OVS_LOGDIR=str(self.dir),
                        OVN_LOGDIR=str(self.dir))
        self.ovnDb = "unix:" + str(self.dir / "ovn.sock")
        self.ovsDb = "unix:" + str(self.dir / "ovs.sock")
        self.processes = {}
        self.controllerLogs = []

    def run(self, *args):
        return subprocess.check_output(args, env=self.env, text=True,
                                       stderr=subprocess.STDOUT, timeout=20)

    def start(self, name, binary, *args):
        log = self.dir / (name + ".log")
        with log.open("a") as output:
            self.processes[name] = subprocess.Popen([binary, *args], env=self.env,
                                                    stdout=output, stderr=output)
        return log

    def stop(self, name):
        process = self.processes.pop(name)
        if process.poll() is None:
            process.terminate()
            try:
                process.wait(timeout=5)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait()

    def stopAll(self):
        for name in reversed(list(self.processes)):
            self.stop(name)

    def waitSocket(self, name, socket):
        deadline = time.monotonic() + 10
        while not (self.dir / socket).exists():
            if self.processes[name].poll() is not None or time.monotonic() > deadline:
                raise RuntimeError(f"{name} did not create {socket}")
            time.sleep(0.05)

    def nb(self, *args):
        return self.run("ovn-nbctl", "--timeout=10", "--db=" + self.ovnDb, *args)

    def sb(self, *args):
        return self.run("ovn-sbctl", "--timeout=10", "--db=" + self.ovnDb, *args)

    def vs(self, *args):
        return self.run("ovs-vsctl", "--timeout=10", "--db=" + self.ovsDb, *args)

    def startController(self):
        name = f"ovn-controller-{len(self.controllerLogs)}"
        log = self.start(name, "ovn-controller", self.ovsDb,
                         "--unixctl=" + str(self.dir / "controller.ctl"),
                         "-vofctrl:dbg",
                         "-vPATTERN:console:%D{%Y-%m-%dT%H:%M:%S.###Z}|%r|%05N|%c%T|%p|%m")
        self.controllerLogs.append((name, log))

    def checkAgainFlushes(self):
        """Check the step of every delayed CT flush logged by any
        ovn-controller, also before a restart, and return their number."""
        count = 0
        for _, log in self.controllerLogs:
            for line in log.read_text().splitlines():
                if FLUSH_AGAIN in line:
                    parseAgain(line.split("|")[-1])
                    count += 1
        return count

    def flushes(self, message=FLUSH, timestamps=False):
        """Return the CT flush log lines of the running ovn-controller,
        optionally as (time, line) pairs.  The time is the monotonic time
        of ovn-controller, in seconds since it started.  Fails if any
        delayed CT flush that any ovn-controller logged has a step that is
        not one of the schedule, whatever 'message'."""
        self.checkAgainFlushes()
        _, log = self.controllerLogs[-1]
        lines = [line.split("|") for line in log.read_text().splitlines() if message in line]
        if timestamps:
            return [(int(line[1]) / 1000, line[-1]) for line in lines]
        return [line[-1] for line in lines]

    def startVswitchd(self):
        self.start("ovs-vswitchd", "ovs-vswitchd", "--enable-dummy=override", self.ovsDb,
                   "--unixctl=" + str(self.dir / "vswitchd.ctl"))

    def vswitchd(self, *args):
        return self.run("ovs-appctl", "-t", str(self.dir / "vswitchd.ctl"), *args)

    def controller(self, *args):
        return self.run("ovn-appctl", "-t", str(self.dir / "controller.ctl"), *args)

    def setup(self):
        schemas = Path(self.env.get("OVN_PKGDATADIR", "/usr/share/ovn"))
        ovsSchemas = Path(self.env.get("OVS_PKGDATADIR", "/usr/share/openvswitch"))
        for name in ("nb", "sb"):
            self.run("ovsdb-tool", "create", str(self.dir / (name + ".db")),
                     str(schemas / ("ovn-" + name + ".ovsschema")))
        self.run("ovsdb-tool", "create", str(self.dir / "conf.db"),
                 str(ovsSchemas / "vswitch.ovsschema"))
        self.start("ovsdb-server-ovn", "ovsdb-server", "--remote=punix:" + str(self.dir / "ovn.sock"),
                   "--unixctl=" + str(self.dir / "ovn-db.ctl"),
                   str(self.dir / "nb.db"), str(self.dir / "sb.db"))
        self.start("ovsdb-server-ovs", "ovsdb-server", "--remote=punix:" + str(self.dir / "ovs.sock"),
                   "--unixctl=" + str(self.dir / "ovs-db.ctl"), str(self.dir / "conf.db"))
        self.waitSocket("ovsdb-server-ovn", "ovn.sock")
        self.waitSocket("ovsdb-server-ovs", "ovs.sock")
        self.nb("init")
        self.sb("init")
        self.vs("--no-wait", "init")
        self.start("ovn-northd", "ovn-northd", "--ovnnb-db=" + self.ovnDb,
                   "--ovnsb-db=" + self.ovnDb, "--unixctl=" + str(self.dir / "northd.ctl"))
        self.startVswitchd()
        self.vs("set", "Open_vSwitch", ".", "external-ids:system-id=hv1",
                "external-ids:ovn-remote=" + self.ovnDb, "external-ids:ovn-encap-type=geneve",
                "external-ids:ovn-encap-ip=127.0.0.1", "--",
                "add-br", "br-int", "--", "set", "Bridge", "br-int", "fail-mode=secure",
                "other-config:disable-in-band=true")
        self.startController()


def createTopology(env):
    nb = env.nb
    nb("ls-add", "sw", "--", "lsp-add", "sw", "client", "--",
       "lsp-set-addresses", "client", "00:00:00:00:00:64 10.0.0.100 fd10::100")
    # The backend ports are bound to a chassis without ovn-controller, so
    # that no health check probes run and the test owns the Service_Monitor
    # status.  northd resets monitors of unbound ports to offline.
    env.sb("chassis-add", "hv2", "geneve", "127.0.0.2")
    for index, (name, (ip4, ip6)) in enumerate(BACKENDS.items()):
        nb("--wait=sb", "lsp-add", "sw", name, "--", "lsp-set-addresses", name,
           f"00:00:00:00:00:0{index + 2} {ip4} {ip6}")
        env.sb("lsp-bind", name, "hv2", "--", "set", "Port_Binding", name, "up=true")
    env.vs("add-port", "br-int", "client", "--",
           "set", "Interface", "client", "external_ids:iface-id=client")
    # flush4/6: VIPs with the option.  plain: same backends without the
    # option.  other: option set, but without backend b1.
    addLb(env, "flush", ("172.16.0.10", "fd00::10"), ("b1", "b2"), True)
    addLb(env, "plain", ("172.16.0.20",), ("b1", "b2"), False)
    addLb(env, "other", ("172.16.0.30",), ("b2",), True)
    nb("--wait=hv", "sync")

    def clientUp():
        up = env.sb("--bare", "--columns=up", "find", "Port_Binding", "logical_port=client")
        return up.strip() == "true" or "client port is down"

    waitFor("client port up", clientUp)


def addLb(env, lb, vips, backends, ctFlushOffline, ports=None):
    """Add a load balancer whose health checks map the IP addresses of
    'backends' to their logical ports, or to the ports of 'ports'
    ({backend: port}) if set."""
    nb = env.nb
    ports = ports or {}
    for vip in vips:
        family = 1 if ":" in vip else 0
        members = ",".join(vipKey(BACKENDS[b][family], BACKEND_PORT) for b in backends)
        nb("lb-add", lb, vipKey(vip, VIP_PORT), members, "udp")
        for backend in backends:
            ip = BACKENDS[backend][family]
            key, source = (f'"[{ip}]"', "[fd10::254]") if family else (ip, "10.0.0.254")
            port = ports.get(backend, backend)
            nb("set", "Load_Balancer", lb, f'ip_port_mappings:{key}="{port}:{source}"')
        nb("--", "--id=@hc", "create", "Load_Balancer_Health_Check",
           f'vip="{vipKey(vip, VIP_PORT)}"', "--", "add", "Load_Balancer", lb, "health_check", "@hc")
    if ctFlushOffline:
        nb("set", "Load_Balancer", lb, "options:ct_flush_offline=true")
    # Wait until northd published the load balancer to the Southbound
    # database, which the checks then query.
    nb("--wait=sb", "ls-lb-add", "sw", lb)


def waitFor(description, condition, timeout=10):
    deadline = time.monotonic() + timeout
    while True:
        result = condition()
        if result is True:
            return
        if time.monotonic() > deadline:
            raise AssertionError(f"Timed out waiting for {description}: {result}")
        time.sleep(0.1)


def sbOptions(env, lb):
    """Return the options of the Southbound load balancer 'lb', or None if
    northd did not publish it (yet)."""
    output = env.sb("--format=json", "--columns=options", "find", "Load_Balancer", f"name={lb}")
    rows = json.loads(output)["data"]
    if len(rows) > 1:
        raise AssertionError(f"{len(rows)} Southbound load balancers {lb}: {output}")
    return dict(rows[0][0][1]) if rows else None


def offlineMatches(env, offline):
    """Return True if the Southbound offline_backends option of each load
    balancer matches 'offline' ({lb: value}), else what differs."""
    for lb, wanted in offline.items():
        options = sbOptions(env, lb)
        if options is None:
            return f"{lb}: not in the Southbound database"
        value = options.get("offline_backends")
        if value != wanted:
            return f"{lb}: offline_backends={value!r}, expected {wanted!r}"
    return True


def setStatus(env, status):
    """Set the Service_Monitor status of backend ports ({name: status}) in one
    transaction."""
    args = []
    for backend, value in status.items():
        uuids = env.sb("--bare", "--columns=_uuid", "find", "Service_Monitor",
                       f"logical_port={backend}").split()
        if not uuids:
            raise AssertionError(f"No Service_Monitor for {backend}")
        for uuid in uuids:
            args += ["--", "set", "Service_Monitor", uuid, "status=" + value]
    env.sb(*args[1:])


def waitOnline(env):
    """Wait until northd cleared offline_backends of the load balancers that listed b1."""
    waitFor("b1 back online", lambda: offlineMatches(env, {"flush": None, "late": None}))


def dbTransactions(path):
    """Return the transactions of a standalone OVSDB file: its records are
    an 'OVSDB JSON' header line and a JSON line each; the first record is
    the schema."""
    lines = path.read_text().splitlines()
    return [json.loads(line) for line in lines[1::2]][1:]


class Checker:
    def __init__(self, env):
        self.env = env
        self.seen = 0
        self.seenAgain = 0

    def expect(self, description, offline, flushes, again=True):
        """Wait until SB offline_backends of each LB match 'offline' and check
        that exactly 'flushes' CT flushes happened since the last check, each
        flushed again at the first step of the schedule unless 'again' is
        false.  The later steps are checked separately, as they take long."""
        env = self.env
        waitFor(description, lambda: offlineMatches(env, offline))
        env.nb("--wait=hv", "sync")
        # A second sync makes sure that a late flush would have been logged.
        env.nb("--wait=hv", "sync")
        current = env.flushes()
        new = current[self.seen:]
        self.seen = len(current)
        if sorted(new) != sorted(flushes):
            raise AssertionError(f"{description}: unexpected CT flushes:\n"
                                 + "\n".join(["got:", *new, "expected:", *flushes]))
        self.expectAgain(description, flushes if again else [])
        suffix = ", each flushed again (first step)" if flushes and again else ""
        print(f"PASS: {description}: {len(flushes)} CT flush(es){suffix}", flush=True)

    def expectAgain(self, description, flushes):
        """Wait for the first delayed flush of exactly 'flushes'."""
        env = self.env
        wanted = sorted(againLine(line) for line in flushes)

        def again():
            new = sorted(env.flushes(FIRST_AGAIN)[self.seenAgain:])
            return new == wanted or f"got {new}, expected {wanted}"

        if wanted:
            waitFor(f"{description}: delayed CT flushes", again, timeout=FLUSH_AGAIN_DELAY + 8)
        else:
            result = again()
            if result is not True:
                raise AssertionError(f"{description}: unexpected delayed CT flushes: {result}")
        self.seenAgain += len(wanted)

    def recompute(self, status, offline, description):
        """Change the status while ovn-controller is paused, then let it
        process the change with a full engine recompute."""
        env = self.env
        env.controller("debug/pause")
        setStatus(env, status)
        waitFor(description, lambda: offlineMatches(env, offline))
        env.controller("inc-engine/recompute")
        env.controller("debug/resume")

    def restart(self):
        self.env.stop(self.env.controllerLogs[-1][0])
        self.env.startController()
        self.seen = 0
        self.seenAgain = 0


def checkSameTransaction(env, lb, value, vip, action):
    """Check that northd wrote 'value' to the SB option in the transaction
    that also wrote the logical flow of 'vip' with LB action 'action'."""
    lbUuid = env.sb("--bare", "--columns=_uuid", "find", "Load_Balancer", f"name={lb}").strip()
    for txn in reversed(dbTransactions(env.dir / "sb.db")):
        row = txn.get("Load_Balancer", {}).get(lbUuid)
        if not row or "options" not in row:
            continue
        if ["offline_backends", value] not in row["options"][1]:
            continue
        flows = [flow for flow in txn.get("Logical_Flow", {}).values()
                 if flow and action in flow.get("actions", "") and vip in flow.get("actions", "")]
        if not flows:
            raise AssertionError(f"{lb}: offline_backends={value} was written without the "
                                 f"LB flow '{action}':\n{json.dumps(txn, indent=1)}")
        print(f"PASS: {lb}: offline_backends and LB flows written in one SB transaction", flush=True)
        return
    raise AssertionError(f"No SB transaction wrote {lb} offline_backends={value}")


def checkFlush(env):
    check = Checker(env)
    none = {"flush": None, "plain": None, "other": None}

    # northd creates monitors as offline: the LBs are first seen with all
    # their backends offline, which does not flush.
    initial = dict(none, flush="172.16.0.10:53=10.0.0.2:5353,172.16.0.10:53=10.0.0.3:5353,"
                   "[fd00::10]:53=[fd10::2]:5353,[fd00::10]:53=[fd10::3]:5353",
                   other="172.16.0.30:53=10.0.0.3:5353")
    check.expect("new LBs with initial offline status", initial, [])
    setStatus(env, {"b1": "online", "b2": "online"})
    check.expect("initial offline -> online", none, [])
    assert sbOptions(env, "flush").get("ct_flush_offline") == "true"

    setStatus(env, {"b1": "offline"})
    check.expect("b1 online -> offline", dict(none, flush=FLUSH_B1_OFFLINE), FLUSH_ONLY_B1)
    checkSameTransaction(env, "flush", FLUSH_B1_OFFLINE, "172.16.0.10",
                         "ct_lb_mark(backends=10.0.0.3:5353)")

    setStatus(env, {"b1": "offline"})
    check.expect("b1 offline -> offline", dict(none, flush=FLUSH_B1_OFFLINE), [])

    setStatus(env, {"b2": "offline"})
    both = ("172.16.0.10:53=10.0.0.2:5353,172.16.0.10:53=10.0.0.3:5353,"
            "[fd00::10]:53=[fd10::2]:5353,[fd00::10]:53=[fd10::3]:5353")
    check.expect("b2 online -> offline", dict(none, flush=both, other="172.16.0.30:53=10.0.0.3:5353"),
                 [flushLine("172.16.0.10", "10.0.0.3"), flushLine("fd00::10", "fd10::3"),
                  flushLine("172.16.0.30", "10.0.0.3")])

    setStatus(env, {"b1": "online", "b2": "online"})
    check.expect("b1 and b2 offline -> online", none, [])

    setStatus(env, {"b1": "offline"})
    check.expect("b1 online -> offline again", dict(none, flush=FLUSH_B1_OFFLINE), FLUSH_ONLY_B1)

    check.restart()
    check.expect("ovn-controller restart with b1 offline", dict(none, flush=FLUSH_B1_OFFLINE), [])
    setStatus(env, {"b1": "online"})
    check.expect("b1 offline -> online after restart", none, [])
    setStatus(env, {"b1": "offline"})
    check.expect("b1 online -> offline after restart", dict(none, flush=FLUSH_B1_OFFLINE),
                 FLUSH_ONLY_B1)

    check.recompute({"b1": "online"}, none, "b1 offline -> online")
    check.expect("b1 offline -> online with engine recompute", none, [])
    check.recompute({"b1": "offline"}, dict(none, flush=FLUSH_B1_OFFLINE), "b1 online -> offline")
    check.expect("b1 online -> offline with engine recompute",
                 dict(none, flush=FLUSH_B1_OFFLINE), FLUSH_ONLY_B1)

    env.nb("remove", "Load_Balancer", "flush", "options", "ct_flush_offline")
    check.expect("option removed", none, [])
    setStatus(env, {"b1": "online"})
    check.expect("b1 offline -> online without option", none, [])
    setStatus(env, {"b1": "offline"})
    check.expect("b1 online -> offline without option", none, [])
    env.nb("set", "Load_Balancer", "flush", "options:ct_flush_offline=true")
    check.expect("option set with b1 already offline", dict(none, flush=FLUSH_B1_OFFLINE), [])
    setStatus(env, {"b1": "online"})
    check.expect("b1 offline -> online with option", none, [])

    setStatus(env, {"b1": "offline"})
    check.expect("b1 online -> offline with option", dict(none, flush=FLUSH_B1_OFFLINE),
                 FLUSH_ONLY_B1)
    addLb(env, "late", ("172.16.0.40",), ("b1", "b2"), True)
    check.expect("new LB with b1 already offline",
                 dict(none, flush=FLUSH_B1_OFFLINE, late="172.16.0.40:53=10.0.0.2:5353"), [])
    setStatus(env, {"b1": "online"})
    check.expect("b1 offline -> online with new LB", dict(none, late=None), [])

    # A backend whose health check is new starts offline, without flush.
    # Online -> unknown does not flush.  Unknown -> offline does, because
    # northd keeps backends with unknown status in the LB action.
    fresh = "172.16.0.50:53=10.0.0.4:5353,[fd00::50]:53=[fd10::4]:5353"
    addLb(env, "fresh", ("172.16.0.50", "fd00::50"), ("b3",), True)
    check.expect("new health-checked backend", dict(none, fresh=fresh), [])
    setStatus(env, {"b3": "online"})
    check.expect("b3 initial offline -> online", dict(none, fresh=None), [])
    for ip in BACKENDS["b3"]:
        for uuid in env.sb("--bare", "--columns=_uuid", "find", "Service_Monitor",
                           f'ip="{ip}"').split():
            env.sb("clear", "Service_Monitor", uuid, "status")
    check.expect("b3 online -> unknown", dict(none, fresh=None), [])
    setStatus(env, {"b3": "offline"})
    check.expect("b3 unknown -> offline", dict(none, fresh=fresh),
                 [flushLine("172.16.0.50", "10.0.0.4"), flushLine("fd00::50", "fd10::4")])
    return check, dict(none, fresh=fresh)


def checkRepeatedBackend(env, check, base):
    """A backend listed twice in a VIP is flushed once, and once again at the
    first step of the schedule."""
    addLb(env, "dup", ("172.16.0.60",), ("b1", "b1", "b2"), True)
    vips = env.nb("--bare", "--columns=vips", "find", "Load_Balancer", "name=dup")
    assert vips.count("10.0.0.2:5353") == 2, vips
    check.expect("new LB with a repeated backend", base, [])
    setStatus(env, {"b1": "offline"})
    check.expect("repeated b1 online -> offline",
                 dict(base, flush=FLUSH_B1_OFFLINE, late="172.16.0.40:53=10.0.0.2:5353",
                      dup="172.16.0.60:53=10.0.0.2:5353"),
                 [flushLine("172.16.0.10", "10.0.0.2"), flushLine("fd00::10", "fd10::2"),
                  flushLine("172.16.0.40", "10.0.0.2"), flushLine("172.16.0.60", "10.0.0.2")])
    setStatus(env, {"b1": "online"})
    check.expect("repeated b1 offline -> online", dict(base, late=None, dup=None), [])
    env.nb("lb-del", "dup")
    return dict(base, late=None)


def b1Offline(base):
    return dict(base, flush=FLUSH_B1_OFFLINE,
                late="172.16.0.40:53=10.0.0.2:5353")


def checkUnmappedBackend(env, check, base):
    """A backend of a health checked VIP without "ip_port_mappings" entry is
    not health checked itself, so northd leaves it out of the LB action and
    publishes it offline.  A backend added to the VIP without mapping is not
    flushed, as the load balancer never sent traffic to it.  A backend that
    loses its mapping is flushed, although its Service_Monitor, which other
    load balancers share, is online.  Once the mapping is back, the backend
    is online again and the rest of the schedule is cancelled.  Unmapped
    backends of a distributed load balancer are listed offline even without
    a health check, so adding one does not flush them."""
    case = "unmapped backend"
    vip, b1, b2, b3 = "172.16.0.100", *(BACKENDS[b][0] for b in ("b1", "b2", "b3"))
    line = flushLine(vip, b1)
    entry = f"{vip}:{VIP_PORT}={{}}:{BACKEND_PORT}".format
    addLb(env, "mapped", (vip,), ("b1", "b2"), True)
    check.expect(f"{case}: new LB", dict(base, mapped=None), [])

    members = ",".join(vipKey(ip, BACKEND_PORT) for ip in (b1, b2, b3))
    env.nb("set", "Load_Balancer", "mapped", f'vips:"{vipKey(vip, VIP_PORT)}"="{members}"')
    check.expect(f"{case}: new backend b3 without mapping", dict(base, mapped=entry(b3)), [])

    mark = againMark(env)
    env.nb("remove", "Load_Balancer", "mapped", "ip_port_mappings", b1)
    offline = ",".join((entry(b1), entry(b3)))
    check.expect(f"{case}: mapping of b1 removed", dict(base, mapped=offline), [line])
    # Restore the mapping after the third delayed flush, which leaves eight
    # seconds before the fourth one is due.
    waitFor(f"{case}: delayed CT flush of step 3", lambda: bool(againFlushes(env, mark, [line], 3)),
            timeout=FLUSH_AGAIN_DELAYS[1] + FLUSH_AGAIN_DELAYS[2] + 8)
    env.nb("set", "Load_Balancer", "mapped", f'ip_port_mappings:{b1}="b1:10.0.0.254"')
    check.expect(f"{case}: mapping of b1 restored", dict(base, mapped=entry(b3)), [], again=False)
    processed = time.monotonic()
    steps = [step for _, step, _ in againFlushes(env, mark, [line])]
    if steps != [1, 2, 3]:
        raise AssertionError(f"{case}: delayed CT flush steps {steps} before the mapping was "
                             "restored, expected 1..3; the environment is too slow for this check")
    # Wait well past the time the fourth delayed flush was due.
    time.sleep(max(0, processed + FLUSH_AGAIN_DELAYS[3] + SCHEDULE_SLACK - time.monotonic()))
    later = [text for _, step, text in againFlushes(env, mark, [line]) if step > 3]
    if later:
        raise AssertionError(f"{case}: CT flushed again after the mapping was restored:\n"
                             + "\n".join(later))
    print(f"PASS: {case}: no delayed CT flush after the mapping was restored", flush=True)
    checkSameTransaction(env, "mapped", offline, vip, f"ct_lb_mark(backends={b2}:{BACKEND_PORT})")

    env.nb("lb-del", "mapped")
    check.expect(f"{case}: LB deleted", base, [], again=False)

    # A distributed load balancer leaves unmapped backends out of its LB
    # action even without a health check.  northd lists them offline from
    # the start, and adding a health check does not flush them.
    case = "distributed LB"
    vip = "172.16.0.110"
    offline = f"{vip}:{VIP_PORT}={b2}:{BACKEND_PORT}"
    env.nb("lb-add", "dist", vipKey(vip, VIP_PORT),
           ",".join(vipKey(ip, BACKEND_PORT) for ip in (b1, b2)), "udp", "--",
           "set", "Load_Balancer", "dist", "options:distributed=true",
           "options:ct_flush_offline=true", f'ip_port_mappings:{b1}="b1:10.0.0.254"')
    env.nb("--wait=sb", "ls-lb-add", "sw", "dist")
    check.expect(f"{case}: new LB without health check", dict(base, dist=offline), [])
    env.nb("--", "--id=@hc", "create", "Load_Balancer_Health_Check",
           f'vip="{vipKey(vip, VIP_PORT)}"', "--", "add", "Load_Balancer", "dist", "health_check", "@hc")
    check.expect(f"{case}: health check added", dict(base, dist=offline), [])
    env.nb("lb-del", "dist")
    check.expect(f"{case}: LB deleted", base, [], again=False)


def send(env, sport):
    env.vswitchd("netdev-dummy/receive", "client",
                 udpPacket("10.0.0.100", VIP, sport, VIP_PORT, "00:00:00:00:00:02"))


def backendOf(env, sport):
    """Return the backend of the conntrack entry of the flow, or None."""
    for line in env.vswitchd("dpctl/dump-conntrack").splitlines():
        if f"dst={VIP}," in line and f"sport={sport}," in line:
            return line.split("reply=(src=")[1].split(",")[0]
    return None


def waitBackend(env, sport, wanted):
    def condition():
        backend = backendOf(env, sport)
        return backend == wanted or f"conntrack backend is {backend}"
    waitFor(f"flow from port {sport} on {wanted}", condition)


def findPort(env, ports, backend):
    """Return a client port of 'ports' that the load balancer sends to 'backend'."""
    for sport in ports:
        send(env, sport)
        waitFor(f"conntrack entry of port {sport}", lambda: backendOf(env, sport) is not None)
        if backendOf(env, sport) == backend:
            return sport
    raise AssertionError(f"No client port is load balanced to {backend}")


def waitFirstFlush(env, check):
    waitFor("first CT flush of b1", lambda: len(env.flushes()) >= check.seen + len(B1_FLUSHES) or
            f"{len(env.flushes()) - check.seen} of {len(B1_FLUSHES)} CT flushes")


def checkWarmCache(env, check, base):
    """A packet that hits a stale datapath flow right after the first flush
    recreates the conntrack entry to the offline backend.  The first delayed
    flush removes it, and the next packet goes to a healthy backend.

    The stale datapath flows are kept by pausing the OVS revalidators until
    after the first flush, which makes the race deterministic."""
    b1, b2 = BACKENDS["b1"][0], BACKENDS["b2"][0]

    # Warm the datapath flow cache with a few more packets of a flow to b1.
    sport = findPort(env, range(40000, 40100), b1)
    for _ in range(3):
        send(env, sport)
    waitBackend(env, sport, b1)

    env.vswitchd("revalidator/pause")
    try:
        setStatus(env, {"b1": "offline"})
        waitFirstFlush(env, check)
        firstFlush = env.flushes(timestamps=True)[-1][0]
        waitBackend(env, sport, None)
        # The stale datapath flow sends the next packet to b1 again.
        send(env, sport)
        waitBackend(env, sport, b1)
        if env.flushes(FIRST_AGAIN)[check.seenAgain:]:
            raise AssertionError("The delayed CT flush happened before the revalidators "
                                 "were resumed; the environment is too slow for this check")
    finally:
        env.vswitchd("revalidator/resume")
    print(f"PASS: warm cache: stale datapath flow recreated the conntrack entry to {b1}",
          flush=True)

    check.expect("warm cache b1 online -> offline", b1Offline(base), B1_FLUSHES)
    waitBackend(env, sport, None)
    send(env, sport)
    waitBackend(env, sport, b2)
    again = [when for when, line in env.flushes(FIRST_AGAIN, timestamps=True)
             if againLine(flushLine(VIP, b1)) in line][-1]
    # The switch acknowledged the flows after the first flush was logged.
    if again - firstFlush < FLUSH_AGAIN_DELAY:
        raise AssertionError(f"CT flushed again after {again - firstFlush:.3f}s, "
                             f"expected {FLUSH_AGAIN_DELAY}s")
    print(f"PASS: warm cache: flow moved to {b2} after the delayed CT flush "
          f"({again - firstFlush:.3f}s)", flush=True)


def checkFastRecovery(env, check, base):
    """A backend that comes back online before the first delayed flush keeps
    the connections established after its recovery: the whole schedule is
    cancelled.

    The client port of the connection is chosen while the backend is still
    online, so that nothing has to be searched between the recovery and the
    time the first delayed flush would have been due; the same 5-tuple is load
    balanced to the same backend again after the recovery."""
    b1 = BACKENDS["b1"][0]
    setStatus(env, {"b1": "online"})
    check.expect("b1 offline -> online before fast recovery", base, [])
    sport = findPort(env, range(41000, 41100), b1)

    setStatus(env, {"b1": "offline"})
    waitFirstFlush(env, check)
    flushed = time.monotonic()
    waitBackend(env, sport, None)
    setStatus(env, {"b1": "online"})
    waitOnline(env)
    env.nb("--wait=hv", "sync")
    # ovn-controller processed the recovery, which cancels the delayed flushes
    # unless the first one was already sent.
    if env.flushes(FIRST_AGAIN)[check.seenAgain:]:
        raise AssertionError("b1 recovered after the delayed CT flush was sent; "
                             "the environment is too slow for this check")
    # The datapath flows of the port may still use the flows installed
    # while b1 was offline: wait until a revalidation round that started
    # after the recovery completed.
    env.vswitchd("revalidator/wait")
    env.vswitchd("revalidator/wait")
    send(env, sport)
    waitBackend(env, sport, b1)
    # Wait well past the time the first delayed flush was due.
    time.sleep(max(0, flushed + FLUSH_AGAIN_DELAY + 1.5 - time.monotonic()))
    check.expect("b1 online -> offline -> online within the CT flush delay", base,
                 B1_FLUSHES, again=False)
    if backendOf(env, sport) != b1:
        raise AssertionError(f"fast recovery: conntrack entry to {b1} was flushed: "
                             f"backend is {backendOf(env, sport)}")
    print(f"PASS: fast recovery: new conntrack entry to {b1} kept", flush=True)


def checkPausedRecovery(env, check, base):
    """The backend comes back online while ovn-controller is paused, before
    the first delayed flush is due, and ovn-controller resumes after it was
    due.  The engine processes the recovery before the delayed flush is
    sent, so the schedule is cancelled and the conntrack entry to the
    backend is kept.

    The entry is created through a stale datapath flow, by pausing the OVS
    revalidators, because the installed flows leave the offline backend
    out until ovn-controller resumes."""
    b1 = BACKENDS["b1"][0]
    sport = findPort(env, range(42000, 42100), b1)
    for _ in range(3):
        send(env, sport)
    waitBackend(env, sport, b1)

    env.vswitchd("revalidator/pause")
    try:
        setStatus(env, {"b1": "offline"})
        waitFirstFlush(env, check)
        # Once the hypervisor caught up, the switch acknowledged the flows
        # and the first delayed flush is due at the latest
        # 'FLUSH_AGAIN_DELAY' seconds later.
        env.nb("--wait=hv", "sync")
        acked = time.monotonic()
        env.controller("debug/pause")
        if env.flushes(FIRST_AGAIN)[check.seenAgain:]:
            raise AssertionError("CT flushed again before ovn-controller was paused; "
                                 "the environment is too slow for this check")
        waitBackend(env, sport, None)
        send(env, sport)
        waitBackend(env, sport, b1)
    finally:
        env.vswitchd("revalidator/resume")

    try:
        setStatus(env, {"b1": "online"})
        waitOnline(env)
        time.sleep(max(0, acked + FLUSH_AGAIN_DELAY + 1 - time.monotonic()))
    finally:
        env.controller("debug/resume")
    check.expect("b1 online -> offline -> online while ovn-controller is paused", base,
                 B1_FLUSHES, again=False)
    if backendOf(env, sport) != b1:
        raise AssertionError(f"paused recovery: conntrack entry to {b1} was flushed: "
                             f"backend is {backendOf(env, sport)}")
    print(f"PASS: paused recovery: conntrack entry to {b1} kept", flush=True)


def checkDelayFromAck(env, check, base, reconnect):
    """The delay of the first delayed flush starts when the switch
    acknowledges the flows sent with the first flush, or, after a
    reconnection, when the reinstalled flows are acknowledged."""
    case = "reconnect" if reconnect else "backpressure"
    if reconnect:
        setStatus(env, {"b1": "online"})
        check.expect(f"b1 offline -> online before {case}", base, [])

    blocked = FLUSH_AGAIN_DELAY + 1
    vswitchd = env.processes["ovs-vswitchd"]
    vswitchd.send_signal(signal.SIGSTOP)
    try:
        setStatus(env, {"b1": "offline"})
        waitFirstFlush(env, check)
        time.sleep(blocked)
        if env.flushes(FIRST_AGAIN)[check.seenAgain:]:
            raise AssertionError(f"{case}: CT flushed again before the switch "
                                 "acknowledged the flows")
    finally:
        if reconnect:
            restartVswitchd(env)
        else:
            vswitchd.send_signal(signal.SIGCONT)

    check.expect(f"b1 online -> offline with {case}", b1Offline(base), B1_FLUSHES)
    # The switch came back at least 'blocked' seconds after the first flush
    # was logged, both times being taken from the ovn-controller log.
    first = min(when for when, _ in env.flushes(timestamps=True)[-len(B1_FLUSHES):])
    again = min(when for when, _ in env.flushes(FIRST_AGAIN, timestamps=True)[-len(B1_FLUSHES):])
    if again - first < blocked + FLUSH_AGAIN_DELAY:
        raise AssertionError(f"{case}: CT flushed again {again - first:.3f}s after the first "
                             f"flush, expected at least {blocked + FLUSH_AGAIN_DELAY}s")
    print(f"PASS: {case}: CT flushed again {again - first:.3f}s after the first flush, "
          f"with the switch blocked for {blocked}s", flush=True)


def restartVswitchd(env):
    vswitchd = env.processes.pop("ovs-vswitchd")
    vswitchd.kill()
    vswitchd.wait()
    env.startVswitchd()


def againMark(env):
    """Return the number of delayed CT flushes logged so far."""
    return len(env.flushes(FLUSH_AGAIN))


def againFlushes(env, mark, flushes, step=None):
    """Return the (time, step, line) of the delayed flushes of the 5-tuples
    of 'flushes' logged after the first 'mark' delayed flushes, only of
    'step' if set.  The step and the 5-tuple are parsed from each logged
    delayed flush; fails on any delayed flush whose step is not one of the
    schedule."""
    tuples = {line.split(": ", 1)[1] for line in flushes}
    result = []
    for when, line in env.flushes(FLUSH_AGAIN, timestamps=True)[mark:]:
        index, flushed = parseAgain(line)
        if flushed not in tuples:
            continue
        if step in (None, index):
            result.append((when, index, line))
    return result


def waitAgain(env, mark, step, description, timeout):
    """Wait until the delayed flush 'step' of b1 was logged after 'mark'."""
    def condition():
        count = len(againFlushes(env, mark, B1_FLUSHES, step))
        return count >= len(B1_FLUSHES) or f"{count} of {len(B1_FLUSHES)} CT flushes"
    waitFor(f"{description}: delayed CT flushes of step {step}", condition, timeout=timeout)


# The acknowledgement of the delayed flushes of a step, logged by ofctrl.
FLUSH_AGAIN_ACK = re.compile(r"Flushed CT again \(step (\d+)/\d+\) for (\d+) 5-tuple\(s\): "
                             r"barrier reply xid=(0x[0-9a-f]+)$")


def logLines(env):
    """Return the log lines of the running ovn-controller."""
    return env.controllerLogs[-1][1].read_text().splitlines()


def stepAckXid(env, since, step):
    """Return the xid of the barrier reply that acknowledged the delayed CT
    flushes of 'step' of b1, logged by the running ovn-controller after its
    first 'since' log lines, or None if it was not logged yet.  The
    flushes are logged when they are sent, before their barrier, so the
    acknowledgement is the first one of 'step' for all these 5-tuples that
    is logged after them."""
    lines = [line.split("|")[-1] for line in logLines(env)[since:]]
    wanted = {againLine(line, step) for line in B1_FLUSHES}
    logged = [index for index, line in enumerate(lines) if line in wanted]
    if len(logged) != len(B1_FLUSHES):
        return None
    for line in lines[logged[-1] + 1:]:
        match = FLUSH_AGAIN_ACK.search(line)
        if match and int(match.group(1)) == step and int(match.group(2)) >= len(B1_FLUSHES):
            return match.group(3)
    return None


def waitStepAck(env, since, step, description):
    """Wait until the running ovn-controller logged the barrier reply that
    acknowledged the delayed CT flushes of 'step' of b1, after its first
    'since' log lines, and return its xid."""
    waitFor(f"{description}: barrier reply of step {step}",
            lambda: stepAckXid(env, since, step) is not None or f"step {step} not acknowledged yet",
            timeout=FLUSH_AGAIN_DELAYS[step - 1] + 8)
    return stepAckXid(env, since, step)


def checkDisconnectAfterAck(env, check, base):
    """The connection to the switch drops after the switch acknowledged the
    first delayed flush, and after the second one was sent, but before the
    switch acknowledged it.  Once the reconnected switch acknowledged the
    flows installed again, the schedule resumes at the second step: its
    flush is sent again after its delay and the third step follows.  The
    schedule neither restarts nor skips a step.

    The switch is stopped once ovn-controller logged the barrier reply that
    acknowledged the first delayed flush."""
    case = "disconnect after ack"
    count = len(B1_FLUSHES)
    setStatus(env, {"b1": "online"})
    check.expect(f"b1 offline -> online before {case}", base, [])

    mark = againMark(env)
    since = len(logLines(env))
    setStatus(env, {"b1": "offline"})
    check.expect(f"b1 online -> offline with {case}", b1Offline(base), B1_FLUSHES)
    xid = waitStepAck(env, since, 1, case)
    print(f"PASS: {case}: ovn-controller handled the barrier reply (xid={xid}) of the "
          "first delayed CT flush before the switch was stopped", flush=True)
    vswitchd = env.processes["ovs-vswitchd"]
    vswitchd.send_signal(signal.SIGSTOP)
    try:
        if againFlushes(env, mark, B1_FLUSHES, 2):
            raise AssertionError(f"{case}: CT flushed again (step 2) before the switch was "
                                 "stopped; the environment is too slow for this check")
        # The stopped switch never acknowledges the second delayed flush.
        waitAgain(env, mark, 2, f"{case}: stopped switch", FLUSH_AGAIN_DELAYS[1] + 8)
        lost = againFlushes(env, mark, B1_FLUSHES, 2)
    finally:
        restartVswitchd(env)

    waitAgain(env, mark, 3, case, FLUSH_AGAIN_DELAYS[1] + FLUSH_AGAIN_DELAYS[2] + 20)
    flushes = againFlushes(env, mark, B1_FLUSHES)
    steps = [step for _, step, _ in flushes]
    if steps != [1] * count + [2] * (2 * count) + [3] * count:
        raise AssertionError(f"{case}: unexpected delayed CT flush steps {steps}, expected "
                             "step 1, step 2 lost, step 2 again, step 3")
    lostAt = max(when for when, _, _ in lost)
    resent = [when for when, _, _ in flushes[2 * count:3 * count]]
    third = min(when for when, _, _ in flushes[3 * count:])
    # The switch was restarted after the lost flushes were logged.
    if min(resent) - lostAt < FLUSH_AGAIN_DELAYS[1]:
        raise AssertionError(f"{case}: step 2 sent again {min(resent) - lostAt:.3f}s after the "
                             f"lost flush, expected at least {FLUSH_AGAIN_DELAYS[1]}s")
    if third - max(resent) < FLUSH_AGAIN_DELAYS[2]:
        raise AssertionError(f"{case}: step 3 sent {third - max(resent):.3f}s after step 2, "
                             f"expected at least {FLUSH_AGAIN_DELAYS[2]}s")
    print(f"PASS: {case}: step 2 sent again {min(resent) - lostAt:.3f}s after the lost "
          f"flush, step 3 {third - max(resent):.3f}s later", flush=True)


def checkCancelMidSchedule(env, check, base):
    """The backend comes back online after the third delayed flush: the
    remaining steps of the schedule are cancelled."""
    case = "cancel after step 3"
    setStatus(env, {"b1": "online"})
    check.expect(f"b1 offline -> online before {case}", base, [])

    mark = againMark(env)
    setStatus(env, {"b1": "offline"})
    check.expect(f"b1 online -> offline before {case}", b1Offline(base), B1_FLUSHES)
    waitAgain(env, mark, 3, case, FLUSH_AGAIN_DELAYS[1] + FLUSH_AGAIN_DELAYS[2] + 8)
    third = time.monotonic()
    setStatus(env, {"b1": "online"})
    check.expect(f"b1 offline -> online with {case}", base, [])
    if againFlushes(env, mark, B1_FLUSHES, 4):
        raise AssertionError(f"{case}: CT flushed again (step 4) before the recovery was "
                             "processed; the environment is too slow for this check")
    # Wait well past the time the fourth delayed flush was due.
    time.sleep(max(0, third + FLUSH_AGAIN_DELAYS[3] + SCHEDULE_SLACK - time.monotonic()))
    later = [line for _, step, line in againFlushes(env, mark, B1_FLUSHES) if step > 3]
    if later:
        raise AssertionError(f"{case}: CT flushed again after the schedule was cancelled:\n"
                             + "\n".join(later))
    print(f"PASS: {case}: no delayed CT flush after the recovery", flush=True)


def checkSharedTuple(env, check, base):
    """Two load balancers list the same 5-tuple (same VIP and port, backend
    and protocol) offline in separate flow updates, so ovn-controller keeps
    two schedules for it.  The switch is stopped before the first of these
    flow updates and restarted after both immediate flushes were logged.
    Both schedules then wait for the same reinstalled flows, however slow
    the environment is, and become due together: the 5-tuple is flushed
    once per step.

    The health checks of the backend map it to a different logical port in
    each load balancer, so that each one has its own Service_Monitor."""
    case = "shared 5-tuple"
    vip, b1 = "172.16.0.70", BACKENDS["b1"][0]
    line = flushLine(vip, b1)
    offline = f"{vip}:{VIP_PORT}={b1}:{BACKEND_PORT}"
    lbs = {"shareda": "b1a", "sharedb": "b1b"}
    for port in lbs.values():
        env.nb("--wait=sb", "lsp-add", "sw", port)
        env.sb("lsp-bind", port, "hv2", "--", "set", "Port_Binding", port, "up=true")
    for lb, port in lbs.items():
        addLb(env, lb, (vip,), ("b1",), True, ports={"b1": port})
    check.expect(f"{case}: new LBs", dict(base, shareda=offline, sharedb=offline), [])
    setStatus(env, {"b1a": "online", "b1b": "online"})
    check.expect(f"{case}: initial offline -> online", dict(base, shareda=None, sharedb=None), [])

    mark = againMark(env)
    seen = len(env.flushes())
    # The stopped switch acknowledges neither flow update, so that neither
    # schedule can start, however slow the environment is.
    vswitchd = env.processes["ovs-vswitchd"]
    vswitchd.send_signal(signal.SIGSTOP)
    try:
        setStatus(env, {"b1a": "offline"})
        waitFor(f"{case}: first CT flush", lambda: env.flushes()[seen:] == [line]
                or f"got {env.flushes()[seen:]}")
        setStatus(env, {"b1b": "offline"})
        waitFor(f"{case}: second CT flush", lambda: env.flushes()[seen:] == [line, line]
                or f"got {env.flushes()[seen:]}")
        if againFlushes(env, mark, [line]):
            raise AssertionError(f"{case}: CT flushed again before the switch acknowledged "
                                 "the flows")
    finally:
        # Both schedules wait for the same reinstalled flows.
        restartVswitchd(env)

    steps = 3
    timeout = sum(FLUSH_AGAIN_DELAYS[:steps]) + steps * SCHEDULE_SLACK + 8
    waitFor(f"{case}: delayed CT flushes of step {steps}",
            lambda: bool(againFlushes(env, mark, [line], steps)), timeout=timeout)
    # A duplicate flush would have been logged in the same main loop
    # iteration.
    env.nb("--wait=hv", "sync")
    got = [step for _, step, _ in againFlushes(env, mark, [line])]
    if got != list(range(1, steps + 1)):
        raise AssertionError(f"{case}: delayed CT flush steps {got}, expected each of "
                             f"1..{steps} once")
    check.seen = len(env.flushes())
    check.seenAgain = len(env.flushes(FIRST_AGAIN))

    setStatus(env, {"b1a": "online", "b1b": "online"})
    check.expect(f"{case}: offline -> online", dict(base, shareda=None, sharedb=None), [],
                 again=False)
    for lb in lbs:
        env.nb("lb-del", lb)
    print(f"PASS: {case}: flushed once at each of steps 1..{steps} of two schedules due "
          "together", flush=True)


def checkRemoval(env, check, base):
    """The offline backend is removed from the VIP of its load balancer, or
    the load balancer is deleted, after the first delayed flush: no load
    balancer uses the 5-tuple anymore, and the schedule continues.  Then a
    load balancer uses the 5-tuple online, a new one with the option, or an
    existing one without the option: the remaining steps are cancelled.
    Removing the option while the load balancer still has the backend
    offline makes ovn-controller count it as online for that load balancer,
    so the remaining steps are cancelled too.

    The health checks of the backend map it to a different logical port in
    each load balancer, so that each one has its own Service_Monitor."""
    b1, b2 = BACKENDS["b1"][0], BACKENDS["b2"][0]
    lbs = {"removed": ("172.16.0.80", "b1r"), "deleted": ("172.16.0.81", "b1d"),
           "optout": ("172.16.0.82", "b1o")}
    for _, port in lbs.values():
        env.nb("--wait=sb", "lsp-add", "sw", port)
        env.sb("lsp-bind", port, "hv2", "--", "set", "Port_Binding", port, "up=true")
    for lb, (vip, port) in lbs.items():
        addLb(env, lb, (vip,), ("b1", "b2"), True, ports={"b1": port})
    # The Southbound offline_backends of the load balancers of this check.
    current = {lb: f"{vip}:{VIP_PORT}={b1}:{BACKEND_PORT}" for lb, (vip, _) in lbs.items()}
    check.expect("removal: new LBs", dict(base, **current), [])
    setStatus(env, {port: "online" for _, port in lbs.values()})
    current = dict.fromkeys(lbs)
    check.expect("removal: initial offline -> online", dict(base, **current), [])

    def setOffline(lb, steps):
        """Set the backend of 'lb' offline and wait for the delayed flushes
        of steps 1..'steps'.  Return the mark and the flush line."""
        vip, port = lbs[lb]
        line = flushLine(vip, b1)
        mark = againMark(env)
        setStatus(env, {port: "offline"})
        current[lb] = f"{vip}:{VIP_PORT}={b1}:{BACKEND_PORT}"
        check.expect(f"{lb}: b1 online -> offline", dict(base, **current), [line])
        if steps > 1:
            waitFor(f"{lb}: delayed CT flushes of step {steps}",
                    lambda: bool(againFlushes(env, mark, [line], steps)),
                    timeout=sum(FLUSH_AGAIN_DELAYS[1:steps]) + steps * SCHEDULE_SLACK + 8)
        return mark, line

    def sentSteps(mark, line):
        return [step for _, step, _ in againFlushes(env, mark, [line])]

    def expectContinued(description, mark, line):
        """The change was processed: wait for the delayed flush of step 3,
        which must have been sent after the change."""
        steps = 3
        before = sentSteps(mark, line)
        if steps in before:
            raise AssertionError(f"{description}: CT flushed again (step {steps}) before the "
                                 "change was processed; the environment is too slow for this "
                                 "check")
        waitFor(f"{description}: delayed CT flushes of step {steps}",
                lambda: steps in sentSteps(mark, line),
                timeout=sum(FLUSH_AGAIN_DELAYS[1:steps]) + steps * SCHEDULE_SLACK + 8)
        got = sentSteps(mark, line)
        if got != list(range(1, steps + 1)):
            raise AssertionError(f"{description}: delayed CT flush steps {got}, expected each "
                                 f"of 1..{steps} once")
        print(f"PASS: {description}: schedule continued up to step {steps} after the change "
              f"(steps {before} sent before)", flush=True)

    def expectCancelled(description, mark, line, sent):
        """The change that cancels the schedule after step 'sent' was
        processed: wait well past the time the next step was due, and check
        that no later step was sent."""
        processed = time.monotonic()
        if sentSteps(mark, line) != list(range(1, sent + 1)):
            raise AssertionError(f"{description}: delayed CT flush steps "
                                 f"{sentSteps(mark, line)} before the change was processed, "
                                 f"expected 1..{sent}; the environment is too slow for this "
                                 "check")
        time.sleep(max(0, processed + FLUSH_AGAIN_DELAYS[sent] + SCHEDULE_SLACK
                       - time.monotonic()))
        later = [text for _, step, text in againFlushes(env, mark, [line]) if step > sent]
        if later:
            raise AssertionError(f"{description}: CT flushed again after the schedule was "
                                 "cancelled:\n" + "\n".join(later))
        print(f"PASS: {description}: no delayed CT flush after step {sent}", flush=True)

    # The backend is removed from the VIP, then a new load balancer with the
    # option uses the same 5-tuple online (b1 is online through its own
    # logical port).
    case = "backend removed from the VIP"
    vip = lbs["removed"][0]
    mark, line = setOffline("removed", 1)
    env.nb("set", "Load_Balancer", "removed",
           f'vips:"{vipKey(vip, VIP_PORT)}"="{vipKey(b2, BACKEND_PORT)}"')
    current["removed"] = None
    check.expect(case, dict(base, **current), [], again=False)
    expectContinued(case, mark, line)
    addLb(env, "readded", (vip,), ("b1",), True)
    current["readded"] = None
    check.expect(f"{case}, then new LB with b1 online", dict(base, **current), [])
    expectCancelled(f"{case}, then new LB with b1 online", mark, line, 3)
    for lb in ("removed", "readded"):
        env.nb("lb-del", lb)
        del current[lb]

    # The load balancer is deleted, then the backend is added to an existing
    # load balancer without the option.
    case = "LB deleted"
    vip = lbs["deleted"][0]
    mark, line = setOffline("deleted", 1)
    env.nb("lb-del", "deleted")
    del current["deleted"]
    waitFor(f"{case}: Southbound load balancer deleted",
            lambda: sbOptions(env, "deleted") is None or "still there")
    check.expect(case, dict(base, **current), [], again=False)
    expectContinued(case, mark, line)
    vipColumn = f'"{vipKey(vip, VIP_PORT)}"'
    env.nb("set", "Load_Balancer", "plain", f'vips:{vipColumn}="{vipKey(b1, BACKEND_PORT)}"')
    check.expect(f"{case}, then b1 added to an LB without the option", dict(base, **current), [])
    expectCancelled(f"{case}, then b1 added to an LB without the option", mark, line, 3)
    env.nb("remove", "Load_Balancer", "plain", "vips", vipColumn)

    # The option is removed while the load balancer keeps the backend.
    case = "option removed"
    mark, line = setOffline("optout", 2)
    env.nb("remove", "Load_Balancer", "optout", "options", "ct_flush_offline")
    current["optout"] = None
    check.expect(case, dict(base, **current), [], again=False)
    expectCancelled(case, mark, line, 2)
    env.nb("lb-del", "optout")


def lbDataStats(env):
    """Return the recompute, compute and cancel counters of the lb_data
    engine node of the running ovn-controller."""
    return {stat: int(env.controller("inc-engine/show-stats", "lb_data", stat))
            for stat in ("recompute", "compute", "cancel")}


def checkCtFlushLb(env, check, base):
    """A load balancer with the option lists a 5-tuple offline.  In the same
    engine run, a separate load balancer with "ct_flush" but without
    "ct_flush_offline" changes its backends.  There are three cases:

    - it gains the 5-tuple, processed after the offline change;
    - it gains the 5-tuple, processed before the offline change;
    - it removes the 5-tuple, which is then queued both as offline and as
      removed.

    Gaining the backend drops the queued removal flushes of the backends
    that the "ct_flush" load balancer still has, which must not cancel the
    offline flush.  In each case, the 5-tuple is flushed once, and its
    schedule continues while the first load balancer lists it offline.

    ovn-controller is paused during both changes, so that it processes them
    in one incremental run of the lb_data engine node, in the order of the
    changes.  Each case maps the backend to its own logical port, so that it
    gets its own Service_Monitor instead of inheriting the one of the
    previous case."""
    vip, b1, b2 = "172.16.0.90", BACKENDS["b1"][0], BACKENDS["b2"][0]
    line = flushLine(vip, b1)
    offline = f"{vip}:{VIP_PORT}={b1}:{BACKEND_PORT}"
    vipColumn = f'"{vipKey(vip, VIP_PORT)}"'
    b1Member, b2Member = vipKey(b1, BACKEND_PORT), vipKey(b2, BACKEND_PORT)

    def setOffline(port):
        setStatus(env, {port: "offline"})
        waitFor("b1 offline in offlinelb", lambda: offlineMatches(env, {"offlinelb": offline}))

    def setCtFlushLb(backends):
        env.nb("--wait=sb", "set", "Load_Balancer", "ctflush",
               f'vips:{vipColumn}="{",".join(backends)}"')

    # (case, logical port of b1, backends of the "ct_flush" load balancer
    # before and after the change, whether b1 is set offline first)
    cases = (("ct_flush LB gains the offline 5-tuple, offline first", "b1c1",
              (b2Member,), (b1Member, b2Member), True),
             ("ct_flush LB gains the offline 5-tuple, ct_flush LB first", "b1c2",
              (b2Member,), (b1Member, b2Member), False),
             ("ct_flush LB removes the offline 5-tuple", "b1c3",
              (b1Member, b2Member), (b2Member,), True))
    for case, port, backends, final, offlineFirst in cases:
        env.nb("--wait=sb", "lsp-add", "sw", port)
        env.sb("lsp-bind", port, "hv2", "--", "set", "Port_Binding", port, "up=true")
        addLb(env, "offlinelb", (vip,), ("b1", "b2"), True, ports={"b1": port})
        check.expect(f"{case}: new LB", dict(base, offlinelb=offline), [])
        setStatus(env, {port: "online"})
        check.expect(f"{case}: initial offline -> online", dict(base, offlinelb=None), [])
        env.nb("lb-add", "ctflush", vipKey(vip, VIP_PORT), ",".join(backends), "udp")
        env.nb("set", "Load_Balancer", "ctflush", "options:ct_flush=true")
        env.nb("--wait=sb", "ls-lb-add", "sw", "ctflush")
        check.expect(f"{case}: new ct_flush LB", dict(base, offlinelb=None), [])
        changes = [lambda: setOffline(port), lambda: setCtFlushLb(final)]
        if not offlineFirst:
            changes.reverse()

        mark = againMark(env)
        env.controller("debug/pause")
        try:
            before = lbDataStats(env)
            for change in changes:
                change()
        finally:
            env.controller("debug/resume")
        check.expect(case, dict(base, offlinelb=offline), [line])
        after = lbDataStats(env)
        delta = {stat: after[stat] - before[stat] for stat in after}
        if delta != {"recompute": 0, "compute": 1, "cancel": 0}:
            raise AssertionError(f"{case}: lb_data engine node runs {delta}, expected a "
                                 "single incremental compute that handled both changes")
        waitFor(f"{case}: delayed CT flushes of step 2",
                lambda: bool(againFlushes(env, mark, [line], 2)),
                timeout=FLUSH_AGAIN_DELAYS[1] + SCHEDULE_SLACK + 8)
        got = [step for _, step, _ in againFlushes(env, mark, [line])]
        if got != [1, 2]:
            raise AssertionError(f"{case}: delayed CT flush steps {got}, expected 1 and 2")
        print(f"PASS: {case}: both changes in one lb_data compute, flushed once, schedule "
              "continued up to step 2", flush=True)

        setStatus(env, {port: "online"})
        check.expect(f"{case}: b1 offline -> online", dict(base, offlinelb=None), [],
                     again=False)
        # Deleting the load balancer with "ct_flush" flushes its backends.
        env.nb("lb-del", "ctflush")
        check.expect(f"{case}: ct_flush LB deleted", dict(base, offlinelb=None),
                     [flushLine(vip, member.split(":")[0]) for member in final], again=False)
        env.nb("lb-del", "offlinelb")


def checkSchedule(env, check, base):
    """The revalidators stay paused past the first delayed flush, so the stale
    datapath flow recreates the conntrack entry to the offline backend after
    the immediate flush, and again after the first delayed flush removed it.
    Once the revalidators are resumed and have revalidated the datapath flows,
    the second delayed flush removes it, and the next packet goes to a healthy
    backend.  The flushes then follow the whole schedule, and stop after its
    last step."""
    case = "schedule"
    b1, b2 = BACKENDS["b1"][0], BACKENDS["b2"][0]
    count = len(B1_FLUSHES)
    sport = findPort(env, range(43000, 43100), b1)
    for _ in range(3):
        send(env, sport)
    waitBackend(env, sport, b1)

    mark = againMark(env)
    env.vswitchd("revalidator/pause")
    try:
        setStatus(env, {"b1": "offline"})
        waitFirstFlush(env, check)
        firstFlush = env.flushes(timestamps=True)[-1][0]
        waitBackend(env, sport, None)
        # The stale datapath flow sends the next packet to b1 again, before
        # the first delayed flush was even logged.
        send(env, sport)
        waitBackend(env, sport, b1)
        if againFlushes(env, mark, B1_FLUSHES, 1):
            raise AssertionError(f"{case}: CT flushed again (step 1) before the conntrack "
                                 "entry was recreated; the environment is too slow for this "
                                 "check")
        # Nothing else recreates the entry: once it is gone, the switch has
        # processed the first delayed flush.
        waitAgain(env, mark, 1, case, FLUSH_AGAIN_DELAYS[0] + 8)
        waitBackend(env, sport, None)
        # The stale datapath flow sends the packet sent after the first
        # delayed flush to b1 again.
        send(env, sport)
        waitBackend(env, sport, b1)
        if againFlushes(env, mark, B1_FLUSHES, 2):
            raise AssertionError(f"{case}: CT flushed again (step 2) before the revalidators "
                                 "were resumed; the environment is too slow for this check")
    finally:
        env.vswitchd("revalidator/resume")
    print(f"PASS: {case}: stale datapath flow recreated the conntrack entry to {b1} "
          "after the first delayed CT flush", flush=True)

    # revalidator/wait returns once a full revalidation round has run after
    # the call.  The second call returns once a round that started after the
    # resume has completed, so the stale datapath flow no longer sends
    # packets to b1.
    env.vswitchd("revalidator/wait")
    env.vswitchd("revalidator/wait")
    check.expect(f"{case} b1 online -> offline", b1Offline(base), B1_FLUSHES)
    waitAgain(env, mark, 2, case, FLUSH_AGAIN_DELAYS[1] + 8)
    waitBackend(env, sport, None)
    send(env, sport)
    waitBackend(env, sport, b2)
    print(f"PASS: {case}: flow moved to {b2} after the second delayed CT flush", flush=True)

    waitAgain(env, mark, len(FLUSH_AGAIN_DELAYS), case,
              sum(FLUSH_AGAIN_DELAYS[1:]) + len(FLUSH_AGAIN_DELAYS) * SCHEDULE_SLACK)
    last = time.monotonic()
    previous = firstFlush
    for index, delay in enumerate(FLUSH_AGAIN_DELAYS):
        step = index + 1
        flushes = againFlushes(env, mark, B1_FLUSHES, step)
        lines = sorted(line for _, _, line in flushes)
        wanted = sorted(againLine(line, step) for line in B1_FLUSHES)
        if lines != wanted:
            raise AssertionError(f"{case}: unexpected delayed CT flushes of step {step}:\n"
                                 + "\n".join(["got:", *lines, "expected:", *wanted]))
        sent = min(when for when, _, _ in flushes)
        if not delay <= sent - previous <= delay + SCHEDULE_SLACK:
            raise AssertionError(f"{case}: step {step} sent {sent - previous:.3f}s after the "
                                 f"previous flush, expected {delay}s")
        previous = max(when for when, _, _ in flushes)
    # Wait well past the time an eighth delayed flush would be due.  Any
    # delayed flush of these 5-tuples after the last step fails, whatever
    # step it claims.
    time.sleep(max(0, last + FLUSH_AGAIN_DELAYS[-1] + SCHEDULE_SLACK - time.monotonic()))
    flushes = againFlushes(env, mark, B1_FLUSHES)
    after = [line for when, step, line in flushes
             if when > previous or (when == previous and step != len(FLUSH_AGAIN_DELAYS))]
    if after:
        raise AssertionError(f"{case}: CT flushed again after the last step:\n"
                             + "\n".join(after))
    if len(flushes) != count * len(FLUSH_AGAIN_DELAYS):
        raise AssertionError(f"{case}: {len(flushes)} delayed CT flushes, expected "
                             f"{count * len(FLUSH_AGAIN_DELAYS)}")
    print(f"PASS: {case}: {len(FLUSH_AGAIN_DELAYS)} delayed CT flushes, the last one "
          f"{previous - firstFlush:.3f}s after the first flush, then none", flush=True)


def checkScheduleEnd(env, check, base):
    """Known limitation: the schedule ends after its last step.  The
    revalidators stay paused for the whole schedule, so a packet that hits
    the stale datapath flow after the last delayed flush recreates the
    conntrack entry to the offline backend, and nothing flushes it again.
    The flow stays on the offline backend until its conntrack entry
    expires, even after the revalidators have run, and the packets of the
    flow keep postponing that expiry.

    The backends are bound to another chassis and the packets are sent to
    the MAC address of b1, so the test checks the backend of the conntrack
    entry instead of the output port."""
    case = "schedule end"
    b1 = BACKENDS["b1"][0]
    steps = len(FLUSH_AGAIN_DELAYS)
    setStatus(env, {"b1": "online"})
    check.expect(f"b1 offline -> online before {case}", base, [])
    sport = findPort(env, range(44000, 44100), b1)
    for _ in range(3):
        send(env, sport)
    waitBackend(env, sport, b1)

    mark = againMark(env)
    since = len(logLines(env))
    env.vswitchd("revalidator/pause")
    try:
        setStatus(env, {"b1": "offline"})
        check.expect(f"b1 online -> offline with {case}", b1Offline(base), B1_FLUSHES)
        waitAgain(env, mark, steps, case,
                  sum(FLUSH_AGAIN_DELAYS[1:]) + steps * SCHEDULE_SLACK)
        waitStepAck(env, since, steps, case)
        waitBackend(env, sport, None)
        # The switch processed the last delayed flush: the stale datapath
        # flow sends the next packet to b1 again.
        send(env, sport)
        waitBackend(env, sport, b1)
        # Keep the conntrack entry alive until well past the time an eighth
        # delayed flush would be due.
        deadline = time.monotonic() + FLUSH_AGAIN_DELAYS[-1] + SCHEDULE_SLACK
        while time.monotonic() < deadline:
            time.sleep(5)
            send(env, sport)
            if backendOf(env, sport) != b1:
                raise AssertionError(f"{case}: conntrack entry to {b1} removed after the "
                                     f"last step: backend is {backendOf(env, sport)}")
    finally:
        env.vswitchd("revalidator/resume")
    flushes = againFlushes(env, mark, B1_FLUSHES)
    if len(flushes) != len(B1_FLUSHES) * steps:
        raise AssertionError(f"{case}: {len(flushes)} delayed CT flushes, expected "
                             f"{len(B1_FLUSHES) * steps}")
    print(f"PASS: {case}: conntrack entry to {b1} recreated after the last delayed CT "
          "flush is not flushed again", flush=True)

    # Once a revalidation round that started after the resume completed,
    # new packets of the flow still use its conntrack entry to b1.
    env.vswitchd("revalidator/wait")
    env.vswitchd("revalidator/wait")
    send(env, sport)
    time.sleep(1)
    if backendOf(env, sport) != b1:
        raise AssertionError(f"{case}: flow left {b1} after revalidation: backend is "
                             f"{backendOf(env, sport)}")
    print(f"PASS: {case}: flow stays on the offline backend {b1} after revalidation",
          flush=True)

    setStatus(env, {"b1": "online"})
    check.expect(f"b1 offline -> online after {case}", base, [])


def main():
    with tempfile.TemporaryDirectory(prefix="ovn-lb-ct-flush-") as directory:
        env = Env(directory)
        try:
            env.setup()
            createTopology(env)
            check, base = checkFlush(env)
            base = checkRepeatedBackend(env, check, base)
            checkUnmappedBackend(env, check, base)
            checkWarmCache(env, check, base)
            checkFastRecovery(env, check, base)
            checkPausedRecovery(env, check, base)
            checkDelayFromAck(env, check, base, reconnect=False)
            checkDelayFromAck(env, check, base, reconnect=True)
            checkDisconnectAfterAck(env, check, base)
            checkCancelMidSchedule(env, check, base)
            checkSharedTuple(env, check, base)
            checkRemoval(env, check, base)
            checkCtFlushLb(env, check, base)
            checkSchedule(env, check, base)
            checkScheduleEnd(env, check, base)
            count = env.checkAgainFlushes()
            print(f"PASS: all {count} delayed CT flushes of all ovn-controller runs at a step "
                  f"of the {len(FLUSH_AGAIN_DELAYS)}-step schedule", flush=True)
        except Exception as error:
            if isinstance(error, subprocess.CalledProcessError):
                print(error.output, flush=True)
            for table in ("Service_Monitor", "Load_Balancer"):
                try:
                    print(env.sb("list", table), flush=True)
                except subprocess.CalledProcessError:
                    pass
            for log in sorted(env.dir.glob("*.log")):
                print(log.name + ":\n" + log.read_text()[-20000:], flush=True)
            raise
        finally:
            env.stopAll()


if __name__ == "__main__":
    main()
