#!/usr/bin/env python3
"""Exercise the ovs-ovn entrypoints with a shared host runtime and Pod-local startup state."""

from contextlib import ExitStack
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import time
import unittest

IMAGES = Path(__file__).resolve().parents[1] / "dist/images"


class OVSComponentLifecycleTest(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.processes = self.enterContext(ExitStack())
        self.bin = self.root / "bin"
        self.run = self.root / "run"
        self.startup = self.root / "startup"
        self.config = self.root / "config"
        self.events = self.root / "events"
        for directory in (self.bin, self.run, self.startup, self.config):
            directory.mkdir()
        (self.config / "conf.db").touch()
        self.events.touch()

        for name in ("ovs-appctl", "iptables", "ovsdb-client"):
            (self.bin / name).symlink_to(shutil.which("true"))
        self.stub("ovs-vsctl", '''
case "$*" in
  *"external_ids:ovn-ipsec-protection-mark") echo '[]' ;;
  *"ovn-remote=tcp:sb.test:6642"*) echo sb-address >> "$EVENTS" ;;
esac
''')
        self.stub("ovs-ctl", '''
case "$*" in
  "restart --no-ovs-vswitchd"*) echo ovsdb-server >> "$EVENTS"; echo "$TEST_PROCESS_PID" > "$RUNTIME/ovsdb-server.pid" ;;
  "restart --no-ovsdb-server"*) echo ovs-vswitchd >> "$EVENTS"; echo "$TEST_PROCESS_PID" > "$RUNTIME/ovs-vswitchd.pid" ;;
  *" stop") echo "stop $1" >> "$EVENTS" ;;
esac
''')
        self.stub("ovn-ctl", '''
case "${*: -1}" in
  restart_controller) echo ovn-controller >> "$EVENTS"; echo "$TEST_PROCESS_PID" > "$RUNTIME/ovn-controller.pid" ;;
  status_controller) test -f "$RUNTIME/ovn-controller.pid" ;;
esac
''')
        self.stub("grace_stop_ovn_controller", 'echo "stop ovn-controller" >> "$EVENTS"')
        self.stub("kubectl", '''
case "$*" in
  *generateName*) echo ovs-ovn- ;;
  *controller-revision-hash*) echo oldhash ;;
  *"--ignore-not-found"*) echo 4 ;;
  *"--no-headers"*) echo "ovs-ovn-newhash daemonset.apps/ovs-ovn $LATEST_REVISION" ;;
  *) exit 1 ;;
esac
''')
        self.stub("tail", "exec sleep 60")
        self.script = self.root / "start-ovs.sh"
        self.probe = self.root / "ovs-healthcheck.sh"
        for script in (self.script, self.probe):
            source = (IMAGES / script.name).read_text()
            for original, replacement in {
                "/usr/share/openvswitch/scripts/": f"{self.bin}/",
                "/usr/share/ovn/scripts/": f"{self.bin}/",
                "/etc/openvswitch/": f"{self.config}/",
                "/var/run/openvswitch": str(self.run),
                "/var/run/ovn": str(self.run),
                "/run/kube-ovn-ovs-startup": str(self.startup),
                "/kube-ovn/ovn-db-ssl-options.sh": str(IMAGES / "ovn-db-ssl-options.sh"),
            }.items():
                source = source.replace(original, replacement)
            if script == self.script:
                source = source.replace("set -euo pipefail", "set -euo pipefail\nexport TEST_PROCESS_PID=$BASHPID", 1)
            script.write_text(source)
        self.env = dict(os.environ, PATH=f"{self.bin}:{os.environ['PATH']}", EVENTS=str(self.events),
                        RUNTIME=str(self.run), HW_OFFLOAD="false", ENABLE_SSL="false",
                        ENABLE_OVN_IPSEC="false", POD_NAME="ovs-ovn-pod", POD_NAMESPACE="kube-system",
                        NODE_NAME="worker", OVN_SB_ADDR="tcp:sb.test:6642")

    def stub(self, name, script):
        binary = self.bin / name
        binary.write_text("#!/usr/bin/env bash\nset -euo pipefail\n" + script)
        binary.chmod(0o755)

    def start(self, component, revision=4):
        process = self.processes.enter_context(subprocess.Popen(
            ["bash", self.script, component], env=dict(self.env, LATEST_REVISION=str(revision)),
            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        ))
        self.processes.callback(self.stop, process)
        return process

    def stop(self, process):
        if process.poll() is None:
            process.terminate()
        self.assertEqual(process.wait(timeout=10), 0)

    def wait_ready(self, component):
        deadline = time.monotonic() + 10
        while time.monotonic() < deadline:
            result = subprocess.run(["bash", self.probe, component, "readiness"], env=self.env,
                                    stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=5)
            if result.returncode == 0:
                return
            time.sleep(0.05)
        self.fail(f"{component} did not become ready. Events: {self.events.read_text()}")

    def test_starts_in_dependency_order_and_restarts_only_the_controller(self):
        controller = self.start("ovn-controller")
        switch = self.start("ovs-vswitchd")
        self.assertEqual(self.events.read_text(), "")
        db = self.start("ovsdb-server", revision=5)
        self.wait_ready("ovn-controller")
        self.assertEqual(self.events.read_text().splitlines(),
                         ["ovsdb-server", "ovs-vswitchd", "sb-address", "ovn-controller"])

        self.stop(controller)
        controller = self.start("ovn-controller")
        self.wait_ready("ovn-controller")
        self.assertEqual(self.events.read_text().splitlines()[4:],
                         ["stop ovn-controller", "sb-address", "ovn-controller"])
        self.assertIsNone(switch.poll())
        self.assertIsNone(db.poll())
        self.wait_ready("ovs-vswitchd")
        self.wait_ready("ovsdb-server")

        self.stop(db)
        self.assertNotIn("stop --no-ovs-vswitchd", self.events.read_text())


if __name__ == "__main__":
    unittest.main()
