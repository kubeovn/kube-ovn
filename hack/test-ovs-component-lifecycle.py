#!/usr/bin/env python3
"""Exercise the ovs-ovn entrypoints with a shared host runtime and Pod-local startup state."""

from contextlib import ExitStack
import fcntl
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import time
import unittest

import yaml

IMAGES = Path(__file__).resolve().parents[1] / "dist/images"


class OVSComponentLifecycleTest(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.processes = self.enterContext(ExitStack())
        self.bin = self.root / "bin"
        self.run = self.root / "run"
        self.startup = self.root / "startup"
        self.config = self.root / "config"
        self.logs = self.root / "logs"
        self.events = self.root / "events"
        self.watcher_log = self.root / "watchers"
        for directory in (self.bin, self.run, self.startup, self.config, self.logs):
            directory.mkdir()
        (self.config / "conf.db").touch()
        self.events.touch()
        self.watcher_log.touch()
        self._write_stubs()
        self._render_entrypoints()
        self._set_env()

    def _write_stubs(self):
        for name in ("iptables",):
            (self.bin / name).symlink_to(shutil.which("true"))
        self.stub("ovsdb-client", 'test -f "$RUNTIME/ovsdb-server.pid"')
        self.stub("ovs-appctl", '''
case "$*" in
  *"vlog/set"*) exit 0 ;;
  *"-t ovs-vswitchd version"*) test -f "$RUNTIME/ovs-vswitchd.pid" ;;
  *"-t ovsdb-server version"*) test -f "$RUNTIME/ovsdb-server.pid" ;;
  *"ovn-controller."*".ctl version"*) test -f "$RUNTIME/ovn-controller.pid" ;;
  *) exit 1 ;;
esac
''')
        self.stub("ovn-appctl", '''
case "$*" in
  *"ovn-controller."*".ctl version"*) test -f "$RUNTIME/ovn-controller.pid" ;;
  *) exit 1 ;;
esac
''')
        self.stub("ovs-vsctl", '''
owner=
for arg in "$@"; do
  case "$arg" in external_ids:kube-ovn-*-config-owner=*) owner=${arg#*=} ;; esac
done
case "$*" in
  *"external_ids:ovn-ipsec-protection-mark") echo '[]' ;;
  *"ovn-remote=tcp:sb.test:6642"*) echo sb-address >> "$EVENTS" ;;
  *" get Open_vSwitch . "*"other_config:hw-offload"*)
    printf '%s\\n' "$(cat "$RUNTIME/ovs-vswitchd.config-owner" 2>/dev/null || true)" \
      "${HW_OFFLOAD:-false}" "${TUNNEL_TYPE:-geneve}" ;;
  *" get Open_vSwitch . "*"external_ids:ovn-remote"*)
    printf '%s\\n' "$(cat "$RUNTIME/ovn-controller.config-owner" 2>/dev/null || true)" \
      "${OVN_SB_ADDR:-}" "${OVN_REMOTE_PROBE_INTERVAL:-10000}" \
      "${OVN_REMOTE_OPENFLOW_INTERVAL:-180}" true "${TUNNEL_TYPE:-geneve}" "${NODE_NAME:-worker}" ;;
  *"external_ids:kube-ovn-ovs-config-owner="*) printf '%s\\n' "$owner" > "$RUNTIME/ovs-vswitchd.config-owner" ;;
  *"external_ids:kube-ovn-ovn-controller-config-owner="*) printf '%s\\n' "$owner" > "$RUNTIME/ovn-controller.config-owner" ;;
  *" get Open_vSwitch . external_ids:kube-ovn-ovs-config-owner"*) cat "$RUNTIME/ovs-vswitchd.config-owner" 2>/dev/null || true ;;
  *" get Open_vSwitch . external_ids:kube-ovn-ovn-controller-config-owner"*) cat "$RUNTIME/ovn-controller.config-owner" 2>/dev/null || true ;;
esac
''')
        self.stub("ovs-ctl", '''
if [[ -e "${FAIL_RESTART_FILE:-}" ]]; then
  exit 1
fi
if [[ -e "${RESTART_DELAY_FILE:-}" && "$*" == "restart --no-ovsdb-server"* ]]; then
  touch "$RESTART_BEGAN_FILE"
  sleep 1
fi
case "$*" in
  "restart --no-ovs-vswitchd"*) echo ovsdb-server >> "$EVENTS"; echo "$TEST_PROCESS_PID" > "$RUNTIME/ovsdb-server.pid"; [[ -z "${TEST_OWNER_FILE:-}" ]] || echo "$POD_NAME" > "$RUNTIME/ovsdb-server.owner" ;;
  "restart --no-ovsdb-server"*) echo ovs-vswitchd >> "$EVENTS"; echo "$TEST_PROCESS_PID" > "$RUNTIME/ovs-vswitchd.pid"; [[ -z "${TEST_OWNER_FILE:-}" ]] || echo "$POD_NAME" > "$RUNTIME/ovs-vswitchd.owner" ;;
  *" stop") echo "stop $1" >> "$EVENTS" ;;
esac
''')
        self.stub("ovn-ctl", '''
case "${*: -1}" in
  restart_controller) echo ovn-controller >> "$EVENTS"; echo "$TEST_PROCESS_PID" > "$RUNTIME/ovn-controller.pid"; [[ -z "${TEST_OWNER_FILE:-}" ]] || echo "$POD_NAME" > "$RUNTIME/ovn-controller.owner" ;;
  status_controller) test -f "$RUNTIME/ovn-controller.pid" ;;
esac
''')
        self.stub("grace_stop_ovn_controller", 'echo "stop ovn-controller" >> "$EVENTS"')
        self.stub("kubectl", '''
case "$*" in
  *"get pod -l app=ovs"*) echo "candidate-pod|oldhash|Running||False" ;;
  *generateName*) echo ovs-ovn- ;;
  *controller-revision-hash*) echo oldhash ;;
  *"get daemonset ovs-ovn"*) echo ds-uid ;;
  *"--ignore-not-found"*) echo "${CURRENT_REVISION:-4}|ds-uid" ;;
  *"get controllerrevision -o jsonpath="*)
    latest=${LATEST_REVISION:-4}
    [[ -z "${LATEST_REVISION_FILE:-}" ]] || latest=$(cat "$LATEST_REVISION_FILE")
    current=${CURRENT_REVISION:-4}
    echo "ovs-ovn-oldhash|ds-uid|$current"
    if [[ "$latest" != "$current" ]]; then
      echo "ovs-ovn-newhash|ds-uid|$latest"
    fi
    ;;
  *) exit 1 ;;
esac
''')
        self.stub("tail", '''
if [[ "$1" == "-6" ]]; then
  exec /usr/bin/tail "$@"
fi
exec sleep 60
''')
        self.tls_watcher = self.root / "kube-ovn-tls-reload.sh"
        self.tls_watcher.write_text('''#!/usr/bin/env bash
if [[ "${2:-}" == baseline ]]; then
  exit 0
fi
echo $$ >> "$WATCHER_LOG"
exec sleep 60
''')
        self.tls_watcher.chmod(0o755)

    def _render_entrypoints(self):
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
                "/kube-ovn/kube-ovn-tls-reload.sh": str(self.tls_watcher),
                "/var/log/ovn": str(self.logs / "ovn"),
                "/var/log/openvswitch": str(self.logs / "openvswitch"),
            }.items():
                source = source.replace(original, replacement)
            if script == self.script:
                source = source.replace("set -euo pipefail", "set -euo pipefail\nif [[ -z \"${TEST_PROCESS_PID:-}\" ]]; then export TEST_PROCESS_PID=$BASHPID; fi", 1)
            if script == self.script:
                source = source.replace(
                    '  self_cgroup=$(cat /proc/self/cgroup 2>/dev/null) || return 1\n'
                    '  owner_cgroup=$(cat "/proc/$pid/cgroup" 2>/dev/null) || return 1\n'
                    '  [[ "$self_cgroup" == "$owner_cgroup" ]]',
                    '  if [[ -n "${TEST_OWNER_FILE:-}" ]]; then\n'
                    '    [[ $(cat "$TEST_OWNER_FILE" 2>/dev/null) == "$POD_NAME" ]]\n'
                    '  else\n'
                    '    self_cgroup=$(cat /proc/self/cgroup 2>/dev/null) || return 1\n'
                    '    owner_cgroup=$(cat "/proc/$pid/cgroup" 2>/dev/null) || return 1\n'
                    '    [[ "$self_cgroup" == "$owner_cgroup" ]]\n'
                    '  fi',
                )
            else:
                source = source.replace(
                    '  self_cgroup=$(cat /proc/self/cgroup 2>/dev/null) || return 1\n'
                    '  owner_cgroup=$(cat "/proc/$pid/cgroup" 2>/dev/null) || return 1\n'
                    '  if [[ "$self_cgroup" != "$owner_cgroup" ]]; then\n'
                    '    return 1\n'
                    '  fi\n'
                    '  checked_pid=$pid',
                    '  if [[ -n "${TEST_OWNER_FILE:-}" ]]; then\n'
                    '    [[ $(cat "$TEST_OWNER_FILE" 2>/dev/null) == "$POD_NAME" ]] || return 1\n'
                    '  else\n'
                    '    self_cgroup=$(cat /proc/self/cgroup 2>/dev/null) || return 1\n'
                    '    owner_cgroup=$(cat "/proc/$pid/cgroup" 2>/dev/null) || return 1\n'
                    '    [[ "$self_cgroup" == "$owner_cgroup" ]] || return 1\n'
                    '  fi\n'
                    '  checked_pid=$pid',
                )
            script.write_text(source)

    def _set_env(self):
        self.env = dict(os.environ, PATH=f"{self.bin}:{os.environ['PATH']}", EVENTS=str(self.events),
                        RUNTIME=str(self.run), HW_OFFLOAD="false", ENABLE_SSL="false",
                        ENABLE_OVN_IPSEC="false", POD_NAME="ovs-ovn-pod", POD_NAMESPACE="kube-system",
                        NODE_NAME="worker", OVN_SB_ADDR="tcp:sb.test:6642",
                        FAIL_RESTART_FILE=str(self.root / "fail-restart"), WATCHER_LOG=str(self.watcher_log))
        self.env["RESTART_DELAY_FILE"] = str(self.root / "restart-delay")
        self.env["RESTART_BEGAN_FILE"] = str(self.root / "restart-began")

    def stub(self, name, script):
        binary = self.bin / name
        binary.write_text("#!/usr/bin/env bash\nset -euo pipefail\n" + script)
        binary.chmod(0o755)

    def start(self, component, revision=4, check=True, env=None):
        process_env = dict(self.env, CURRENT_REVISION=str(revision), LATEST_REVISION=str(revision))
        if env:
            process_env.update(env)
        process = self.processes.enter_context(subprocess.Popen(
            ["bash", self.script, component], env=process_env,
            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        ))
        self.processes.callback(self.stop if check else self.terminate, process)
        return process

    def wait_for_events(self, expected):
        deadline = time.monotonic() + 10
        while time.monotonic() < deadline:
            lines = self.events.read_text().splitlines()
            if expected in lines:
                return lines
            time.sleep(0.05)
        self.fail(f"event {expected!r} not recorded. Events: {self.events.read_text()}")

    def stop(self, process):
        if process.poll() is None:
            process.terminate()
        self.assertEqual(process.wait(timeout=10), 0)

    def terminate(self, process):
        if process.poll() is None:
            process.terminate()
        process.wait(timeout=10)

    def wait_ready(self, component, env=None):
        probe_env = dict(self.env)
        if env:
            probe_env.update(env)
        deadline = time.monotonic() + 10
        while time.monotonic() < deadline:
            result = subprocess.run(["bash", self.probe, component, "readiness"], env=probe_env,
                                    stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=5)
            if result.returncode == 0:
                return
            time.sleep(0.05)
        self.fail(f"{component} did not become ready. Events: {self.events.read_text()}")

    def test_starts_in_dependency_order_and_restarts_only_the_controller(self):
        controller = self.start("ovn-controller")
        switch = self.start("ovs-vswitchd")
        self.assertEqual(self.events.read_text(), "")
        latest_file = self.root / "db-latest-revision"
        latest_file.write_text("4\n")
        db = self.start("ovsdb-server", env={"LATEST_REVISION_FILE": str(latest_file)})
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

        latest_file.write_text("5\n")
        self.stop(db)
        self.assertNotIn("stop --no-ovs-vswitchd", self.events.read_text())

    def test_switch_preparation_waits_for_database(self):
        self.stub("ovs-vsctl", '''
owner=
for arg in "$@"; do
  case "$arg" in external_ids:kube-ovn-*-config-owner=*) owner=${arg#*=} ;; esac
done
case "$*" in
  *"other_config:hw-offload="*) echo configure-switch >> "$EVENTS" ;;
  *" get Open_vSwitch . "*"other_config:hw-offload"*)
    printf '%s\\n' "$(cat "$RUNTIME/ovs-vswitchd.config-owner" 2>/dev/null || true)" false geneve ;;
  *"external_ids:ovn-ipsec-protection-mark"*) echo '[]' ;;
  *"external_ids:kube-ovn-ovs-config-owner="*) printf '%s\\n' "$owner" > "$RUNTIME/ovs-vswitchd.config-owner" ;;
  *" get Open_vSwitch . external_ids:kube-ovn-ovs-config-owner"*) cat "$RUNTIME/ovs-vswitchd.config-owner" 2>/dev/null || true ;;
esac
''')
        switch = self.start("ovs-vswitchd")
        time.sleep(0.5)
        self.assertIsNone(switch.poll())
        self.assertNotIn("configure-switch", self.events.read_text().splitlines())
        (self.startup / "ovsdb-server").touch()
        (self.startup / "ovsdb-server.dependency-ready").touch()
        (self.run / "ovsdb-server.pid").touch()
        self.wait_ready("ovs-vswitchd")
        self.assertIn("configure-switch", self.events.read_text().splitlines())

    def test_controller_waits_for_fresh_dependency_ownership_marker(self):
        (self.run / "ovs-vswitchd.pid").write_text(f"{os.getpid()}\n")
        (self.startup / "ovs-vswitchd").touch()
        controller = self.start("ovn-controller", check=False)
        time.sleep(0.5)
        self.assertNotIn("ovn-controller", self.events.read_text().splitlines())
        (self.startup / "ovs-vswitchd.dependency-ready").touch()
        self.wait_for_events("ovn-controller")
        self.assertIsNone(controller.poll())

    def test_superseded_prepare_mode_skips_configuration(self):
        self.stub("ovs-vsctl", 'echo configure-switch >> "$EVENTS"')
        (self.run / "ovs-vswitchd.pid").touch()
        result = subprocess.run([
            "flock", "--close", "--timeout", "20", str(self.run / "ovs-vswitchd.kube-ovn.lock"),
            "bash", str(self.script), "ovs-vswitchd", "__prepare_component",
        ], env=dict(self.env, POD_NAME="old-pod", CURRENT_REVISION="4", LATEST_REVISION="5"),
            capture_output=True, text=True, timeout=10)
        self.assertEqual(10, result.returncode, result.stderr)
        self.assertNotIn("configure-switch", self.events.read_text().splitlines())
        restarted = subprocess.run([
            "flock", "--close", "--timeout", "20", str(self.run / "ovs-vswitchd.kube-ovn.lock"),
            "bash", str(self.script), "ovs-vswitchd", "__monitor_restart",
        ], env=dict(self.env, POD_NAME="old-pod", CURRENT_REVISION="4", LATEST_REVISION="4"),
            capture_output=True, text=True, timeout=10)
        self.assertEqual(3, restarted.returncode, restarted.stderr)
        self.assertNotIn("ovs-vswitchd", self.events.read_text().splitlines())

    def test_cold_start_continues_when_revision_api_is_unavailable(self):
        (self.bin / "kubectl").write_text("#!/usr/bin/env bash\nexit 1\n")
        (self.bin / "kubectl").chmod(0o755)
        db = self.start("ovsdb-server")
        switch = self.start("ovs-vswitchd")
        controller = self.start("ovn-controller")
        for component in ("ovsdb-server", "ovs-vswitchd", "ovn-controller"):
            self.wait_ready(component)
        self.assertIsNone(db.poll())
        self.assertIsNone(switch.poll())
        self.assertIsNone(controller.poll())

    def test_controller_validates_tls_before_mutating_ovsdb(self):
        env = dict(self.env, ENABLE_SSL="true", TLS_CURVE_PREFERENCES="P-256,",
                   CURRENT_REVISION="4", LATEST_REVISION="4")
        result = subprocess.run([
            "flock", "--close", "--timeout", "20", str(self.run / "ovn-controller.kube-ovn.lock"),
            "bash", self.script, "ovn-controller", "__monitor_restart",
        ], env=env,
                                capture_output=True, text=True, timeout=10)
        self.assertNotEqual(0, result.returncode)
        self.assertIn("TLS_CURVE_PREFERENCES contains an empty value", result.stderr)
        self.assertNotIn("sb-address", self.events.read_text().splitlines())

    def test_switch_and_database_probes_ignore_controller_tls_settings(self):
        db = self.start("ovsdb-server")
        switch = self.start("ovs-vswitchd")
        self.wait_ready("ovsdb-server")
        self.wait_ready("ovs-vswitchd")
        probe_env = dict(self.env, ENABLE_SSL="true", TLS_CURVE_PREFERENCES="P-256,")
        for component in ("ovsdb-server", "ovs-vswitchd"):
            with self.subTest(component=component):
                result = subprocess.run(["bash", self.probe, component, "readiness"], env=probe_env,
                                        capture_output=True, text=True, timeout=10)
                self.assertEqual(0, result.returncode, result.stderr)
        self.assertIsNone(db.poll())
        self.assertIsNone(switch.poll())

    def test_owned_switch_requires_matching_configuration_owner(self):
        db = self.start("ovsdb-server")
        switch = self.start("ovs-vswitchd")
        self.wait_ready("ovsdb-server")
        self.wait_ready("ovs-vswitchd")
        owner_file = self.run / "ovs-vswitchd.config-owner"
        owner_file.write_text("foreign-pod\n")
        foreign = subprocess.run(["bash", self.probe, "ovs-vswitchd", "readiness"], env=self.env,
                                 capture_output=True, text=True, timeout=10)
        self.assertNotEqual(0, foreign.returncode,
                            "a locally owned switch with foreign configuration must not be Ready")
        owner_file.write_text(self.env["POD_NAME"] + "\n")
        owned = subprocess.run(["bash", self.probe, "ovs-vswitchd", "readiness"], env=self.env,
                               capture_output=True, text=True, timeout=10)
        self.assertEqual(0, owned.returncode, owned.stderr)
        pending = self.startup / "ovs-vswitchd.restore-pending"
        pending.touch()
        restoring = subprocess.run(["bash", self.probe, "ovs-vswitchd", "readiness"], env=self.env,
                                   capture_output=True, text=True, timeout=10)
        self.assertNotEqual(0, restoring.returncode,
                            "readiness must wait for an interrupted bridge restoration")
        pending.unlink()
        owner_file.write_text(f"legacy-{self.env['POD_NAME']}\n")
        legacy = subprocess.run(["bash", self.probe, "ovs-vswitchd", "readiness"], env=self.env,
                                capture_output=True, text=True, timeout=10)
        self.assertNotEqual(0, legacy.returncode,
                            "a split Pod must not accept legacy ownership written by another instance")
        self.assertIsNone(db.poll())
        self.assertIsNone(switch.poll())

    def test_configuration_status_detects_effective_value_drift(self):
        bin_dir = self.root / "configuration-drift-bin"
        bin_dir.mkdir()
        ovs_vsctl = bin_dir / "ovs-vsctl"
        ovs_vsctl.write_text('''#!/usr/bin/env bash
case "$*" in
  *" get Open_vSwitch . "*"other_config:hw-offload"*)
    printf '%s\\n' "$POD_NAME" "${DRIFT_HW_OFFLOAD:-false}" "${TUNNEL_TYPE:-geneve}" ;;
  *" get Open_vSwitch . "*"external_ids:ovn-remote"*)
    printf '%s\\n' "$POD_NAME" "${DRIFT_REMOTE:-tcp:sb.test:6642}" 10000 180 true geneve "${DRIFT_HOSTNAME-worker}" ;;
  *) exit 2 ;;
esac
''')
        ovs_vsctl.chmod(0o755)
        env = dict(self.env, PATH=f"{bin_dir}:{self.env['PATH']}", HW_OFFLOAD="false",
                   TUNNEL_TYPE="geneve", OVN_SB_ADDR="tcp:sb.test:6642")
        healthy = subprocess.run(["bash", self.script, "ovs-vswitchd", "__configuration_status"],
                                 env=env, capture_output=True, text=True, timeout=10)
        self.assertEqual(0, healthy.returncode, healthy.stderr)
        for component, drift_env, value in (
            ("ovs-vswitchd", "DRIFT_HW_OFFLOAD", "true"),
            ("ovn-controller", "DRIFT_REMOTE", "tcp:other.test:6642"),
        ):
            with self.subTest(component=component):
                drifted = subprocess.run(
                    ["bash", self.script, component, "__configuration_status"],
                    env=dict(env, **{drift_env: value}), capture_output=True, text=True, timeout=10,
                )
                self.assertNotEqual(0, drifted.returncode,
                                    "effective configuration drift must require reconciliation")
        missing_key = subprocess.run(
            ["bash", self.script, "ovn-controller", "__configuration_status"],
            env=dict(env, DRIFT_HOSTNAME=""), capture_output=True, text=True, timeout=10,
        )
        self.assertEqual(1, missing_key.returncode,
                         "a missing configuration key must be repairable drift, not a query error")

    def test_legacy_noarg_healthcheck_requires_all_daemons(self):
        for pid_file in ("ovsdb-server.pid", "ovs-vswitchd.pid", "ovn-controller.pid"):
            (self.run / pid_file).write_text(f"{os.getpid()}\n")
        owned = subprocess.run(["bash", self.probe], env=self.env,
                               capture_output=True, text=True, timeout=10)
        self.assertEqual(0, owned.returncode, owned.stderr)
        (self.run / "ovn-controller.pid").write_text("999\n")
        foreign = subprocess.run(["bash", self.probe], env=self.env,
                                 capture_output=True, text=True, timeout=10)
        self.assertNotEqual(0, foreign.returncode,
                            "legacy readiness and liveness must require all daemons in this container")
        cat_bin = self.root / "legacy-health-cat"
        cat_bin.mkdir()
        cat = cat_bin / "cat"
        cat.write_text('''#!/usr/bin/env bash
case "$1" in
  /proc/self/cgroup) echo self-cgroup ;;
  /proc/999/cgroup) echo foreign-cgroup ;;
  *) exec /bin/cat "$@" ;;
esac
''')
        cat.chmod(0o755)
        probe_env = dict(self.env, PATH=f"{cat_bin}:{self.env['PATH']}",
                         CURRENT_REVISION="4", LATEST_REVISION="5")
        superseded = subprocess.run(["bash", self.probe], env=probe_env,
                                    capture_output=True, text=True, timeout=10)
        self.assertEqual(0, superseded.returncode, superseded.stderr)
        returning = subprocess.run(["bash", self.probe],
                                   env=dict(probe_env, LATEST_REVISION="4"),
                                   capture_output=True, text=True, timeout=10)
        self.assertNotEqual(0, returning.returncode,
                            "a returning current legacy Pod must reclaim its daemons")

    def test_legacy_superseded_startup_stays_passive_with_healthy_daemons(self):
        source = (IMAGES / "start-ovs-legacy.sh").read_text()
        functions = source[source.index("function shared_daemons_healthy"):source.index("function quit")]
        functions = functions.replace("/usr/share/ovn/scripts/", f"{self.bin}/")
        functions = functions.replace("/usr/share/openvswitch/scripts/", f"{self.bin}/")
        functions = functions.replace("/var/run/ovn", str(self.run))
        functions = functions.replace("/kube-ovn/start-ovs.sh", str(self.script))
        for pid_file in ("ovsdb-server.pid", "ovs-vswitchd.pid", "ovn-controller.pid"):
            (self.run / pid_file).write_text(f"{os.getpid()}\n")
        script = "set -euo pipefail\n" + functions + "\nlegacy_startup_should_stay_passive\n"
        superseded = subprocess.run(
            ["bash", "-c", script],
            env=dict(self.env, CURRENT_REVISION="4", LATEST_REVISION="5"),
            capture_output=True, text=True, timeout=10,
        )
        self.assertEqual(0, superseded.returncode, superseded.stderr)
        current = subprocess.run(
            ["bash", "-c", script],
            env=dict(self.env, CURRENT_REVISION="4", LATEST_REVISION="4"),
            capture_output=True, text=True, timeout=10,
        )
        self.assertNotEqual(0, current.returncode)

    def test_unresponsive_controller_fails_probe_and_watchdog(self):
        self.start("ovsdb-server")
        self.start("ovs-vswitchd")
        controller = self.start("ovn-controller")
        self.wait_ready("ovn-controller")
        self.stub("ovn-appctl", '''
case "$*" in
  *"ovn-controller."*".ctl version"*) exit 1 ;;
  *) exit 1 ;;
esac
''')
        probe = subprocess.run(["bash", self.probe, "ovn-controller", "readiness"], env=self.env,
                               capture_output=True, text=True, timeout=10)
        self.assertNotEqual(0, probe.returncode, "a hung controller must fail readiness")

        before = self.events.read_text().splitlines().count("ovn-controller")
        result = subprocess.run([
            "flock", "--close", "--timeout", "20", str(self.run / "ovn-controller.kube-ovn.lock"),
            "bash", self.script, "ovn-controller", "__monitor_restart",
        ], env=dict(self.env, CURRENT_REVISION="4", LATEST_REVISION="4"),
            capture_output=True, text=True, timeout=15)
        self.assertEqual(0, result.returncode, result.stderr)
        self.assertGreater(self.events.read_text().splitlines().count("ovn-controller"), before,
                           "the watchdog must restart an unresponsive controller")
        self.assertIsNone(controller.poll())

    def test_current_owners_reconcile_configuration_after_replacement(self):
        for component in ("ovs-vswitchd", "ovn-controller"):
            with self.subTest(component=component):
                events = self.root / f"reconcile-events-{component}"
                state = self.run / f"{component}.config-owner"
                owner_file = self.root / f"owner-{component}"
                component_bin = self.root / f"reconcile-bin-{component}"
                component_bin.mkdir()
                component_ovs_vsctl = component_bin / "ovs-vsctl"
                component_ovs_vsctl.write_text('''#!/usr/bin/env bash
set -euo pipefail
owner=
for arg in "$@"; do
  case "$arg" in external_ids:kube-ovn-*-config-owner=*) owner=${arg#*=} ;; esac
done
case "$*" in
  *"external_ids:ovn-ipsec-protection-mark") echo '[]' ;;
  *"ovn-remote=tcp:sb.test:6642"*) echo sb-address >> "$EVENTS" ;;
  *" get Open_vSwitch . "*"other_config:hw-offload"*)
    printf '%s\\n' "$(cat "$STATE" 2>/dev/null || true)" "${HW_OFFLOAD:-false}" "${TUNNEL_TYPE:-geneve}" ;;
  *" get Open_vSwitch . "*"external_ids:ovn-remote"*)
    printf '%s\\n' "$(cat "$STATE" 2>/dev/null || true)" "${OVN_SB_ADDR:-}" \
      "${OVN_REMOTE_PROBE_INTERVAL:-10000}" "${OVN_REMOTE_OPENFLOW_INTERVAL:-180}" \
      true "${TUNNEL_TYPE:-geneve}" "${NODE_NAME:-worker}" ;;
  *"external_ids:kube-ovn-ovs-config-owner="*) printf '%s\\n' "$owner" > "$STATE"; echo configure-switch >> "$EVENTS" ;;
  *"external_ids:kube-ovn-ovn-controller-config-owner="*) printf '%s\\n' "$owner" > "$STATE" ;;
  *" get Open_vSwitch . external_ids:kube-ovn-ovs-config-owner"*) cat "$STATE" 2>/dev/null || true ;;
  *" get Open_vSwitch . external_ids:kube-ovn-ovn-controller-config-owner"*) cat "$STATE" 2>/dev/null || true ;;
esac
''')
                component_ovs_vsctl.chmod(0o755)
                env = dict(self.env, EVENTS=str(events), STATE=str(state), TEST_OWNER_FILE=str(owner_file),
                           PATH=f"{component_bin}:{self.env['PATH']}")
                owner_file.write_text(self.env["POD_NAME"] + "\n")
                if component == "ovs-vswitchd":
                    db = self.start("ovsdb-server", check=False)
                    self.wait_ready("ovsdb-server")
                    self.processes.callback(self.terminate, db)
                process = self.start(component, env=env)
                self.wait_ready(component)
                state.write_text("replacement-pod\n")
                deadline = time.monotonic() + 10
                marker = "configure-switch" if component == "ovs-vswitchd" else "sb-address"
                while events.read_text().splitlines().count(marker) < 2:
                    if time.monotonic() >= deadline:
                        self.fail(f"{component} did not reconcile configuration: {events.read_text()}")
                    time.sleep(0.05)
                self.assertEqual(self.env["POD_NAME"], state.read_text().strip())
                self.assertIsNone(process.poll())

    def test_superseded_pod_recovers_when_no_successor_is_running(self):
        self.stub("kubectl", '''
case "$*" in
  *generateName*) echo ovs-ovn- ;;
  *controller-revision-hash*) echo oldhash ;;
  *"get daemonset ovs-ovn"*) echo ds-uid ;;
  *"--ignore-not-found"*) echo "4|ds-uid" ;;
  *"get controllerrevision -o jsonpath="*)
    echo "ovs-ovn-oldhash|ds-uid|4"
    echo "ovs-ovn-newhash|ds-uid|5"
    ;;
  *".spec.nodeName"*) echo worker ;;
  *) exit 1 ;;
esac
''')
        db = self.start("ovsdb-server", revision=4, env={
            "POD_NAME": "candidate-pod", "CURRENT_REVISION": "4", "LATEST_REVISION": "5",
        })
        self.wait_ready("ovsdb-server")
        self.assertIn("ovsdb-server", self.events.read_text().splitlines())
        self.assertIsNone(db.poll())

    def test_superseded_pod_defers_to_ready_successor(self):
        self.stub("kubectl", '''
case "$*" in
  *"get pod -l app=ovs"*)
    echo "candidate-pod|oldhash|Running||False"
    echo "successor-pod|newhash|Running||True"
    ;;
  *generateName*) echo ovs-ovn- ;;
  *controller-revision-hash*) echo oldhash ;;
  *"get daemonset ovs-ovn"*) echo ds-uid ;;
  *"--ignore-not-found"*) echo "4|ds-uid" ;;
  *"get controllerrevision -o jsonpath="*)
    echo "ovs-ovn-oldhash|ds-uid|4"
    echo "ovs-ovn-newhash|ds-uid|5"
    ;;
  *".spec.nodeName"*) echo worker ;;
  *) exit 1 ;;
esac
''')
        candidate = self.start("ovsdb-server", revision=4, env={
            "POD_NAME": "candidate-pod", "CURRENT_REVISION": "4", "LATEST_REVISION": "5",
        })
        deadline = time.monotonic() + 10
        while not (self.startup / "ovsdb-server").exists():
            if time.monotonic() >= deadline:
                self.fail("candidate did not finish ownership decision")
            time.sleep(0.05)
        self.assertNotIn("ovsdb-server", self.events.read_text().splitlines())
        self.assertIsNone(candidate.poll())

    def test_watchdog_restarts_a_component_lost_during_takeover(self):
        db = self.start("ovsdb-server")
        switch = self.start("ovs-vswitchd")
        controller = self.start("ovn-controller")
        self.wait_ready("ovsdb-server")
        self.wait_ready("ovs-vswitchd")
        self.wait_ready("ovn-controller")

        before = self.events.read_text().splitlines().count("ovs-vswitchd")
        (self.run / "ovs-vswitchd.pid").unlink()
        deadline = time.monotonic() + 10
        while self.events.read_text().splitlines().count("ovs-vswitchd") <= before:
            if time.monotonic() >= deadline:
                self.fail(f"watchdog did not restart ovs-vswitchd. Events: {self.events.read_text()}")
            time.sleep(0.05)

        self.assertIsNone(db.poll())
        self.assertIsNone(switch.poll())
        self.assertIsNone(controller.poll())
        self.wait_ready("ovs-vswitchd")

    def test_tls_watcher_is_reused_across_controller_recovery(self):
        db = self.start("ovsdb-server", env={"ENABLE_SSL": "true"})
        switch = self.start("ovs-vswitchd", env={"ENABLE_SSL": "true"})
        controller = self.start("ovn-controller", env={"ENABLE_SSL": "true"})
        self.wait_ready("ovsdb-server")
        self.wait_ready("ovs-vswitchd")
        self.wait_ready("ovn-controller")
        deadline = time.monotonic() + 10
        while not self.watcher_log.read_text().splitlines():
            if time.monotonic() >= deadline:
                self.fail("TLS watcher did not start")
            time.sleep(0.05)
        self.assertEqual(1, len(self.watcher_log.read_text().splitlines()))

        for _ in range(2):
            before = self.events.read_text().splitlines().count("ovn-controller")
            (self.run / "ovn-controller.pid").unlink()
            deadline = time.monotonic() + 10
            while self.events.read_text().splitlines().count("ovn-controller") <= before:
                if time.monotonic() >= deadline:
                    self.fail("controller recovery did not finish")
                time.sleep(0.05)
        self.assertEqual(1, len(self.watcher_log.read_text().splitlines()))
        self.assertIsNone(db.poll())
        self.assertIsNone(switch.poll())
        self.assertIsNone(controller.poll())

    def test_tls_change_during_controller_start_is_reloaded(self):
        tls_dir = self.root / "live-tls"
        tls_dir.mkdir()
        for name in ("cacert", "cert", "key"):
            (tls_dir / name).write_text("old")
        hash_file = self.root / "live-tls-hash"
        reload_script = self.root / "live-tls-reload.sh"
        source = (IMAGES / "kube-ovn-tls-reload.sh").read_text()
        for old, new in {
            "/kube-ovn/ovn-db-ssl-options.sh": str(IMAGES / "ovn-db-ssl-options.sh"),
            "/var/run/ovn": str(self.run),
            "/run/kube-ovn-ovs-startup": str(self.startup),
            "/usr/share/ovn/scripts/ovn-ctl": str(self.bin / "ovn-ctl"),
        }.items():
            source = source.replace(old, new)
        reload_script.write_text(source)
        delayed_reload = self.root / "delayed-tls-reload.sh"
        delayed_reload.write_text(f'''#!/usr/bin/env bash
if [[ "${{2:-}}" == baseline ]]; then
  exec bash "{reload_script}" "$@"
fi
sleep 2
exec bash "{reload_script}" "$@"
''')
        delayed_reload.chmod(0o755)
        start_script = self.root / "live-start-ovs.sh"
        start_script.write_text(self.script.read_text().replace(str(self.tls_watcher), str(delayed_reload)))
        hold_file = self.root / "hold-controller-restart"
        hold_file.touch()
        self.stub("ovn-ctl", '''
case "${*: -1}" in
  restart_controller)
    echo "started-$(cat "$TLS_DIR/cert")" >> "$EVENTS"
    echo "$TEST_PROCESS_PID" > "$RUNTIME/ovn-controller.pid"
    if [[ -e "$HOLD_FILE" ]]; then
      rm -f "$HOLD_FILE"
      sleep 1
    fi
    ;;
  status_controller) test -f "$RUNTIME/ovn-controller.pid" ;;
esac
''')
        (self.run / "ovs-vswitchd.pid").touch()
        controller = self.processes.enter_context(subprocess.Popen([
            "bash", str(start_script), "ovn-controller",
        ], env=dict(self.env, ENABLE_SSL="true", TLS_DIR=str(tls_dir), TLS_HASH_FILE=str(hash_file),
                    TLS_LOCK_FILE=str(self.root / "live-tls-lock"), TLS_RELOAD_INTERVAL="0.1",
                    HOLD_FILE=str(hold_file)), stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL))
        self.processes.callback(self.stop, controller)
        time.sleep(0.2)
        (self.startup / "ovs-vswitchd").touch()
        (self.startup / "ovs-vswitchd.dependency-ready").touch()
        self.wait_for_events("started-old")
        (tls_dir / "cert").write_text("new")
        self.wait_for_events("started-new")
        self.assertIsNone(controller.poll())

    def test_tls_reload_does_not_restart_during_uninstall(self):
        tls_dir = self.root / "tls"
        tls_dir.mkdir()
        for name in ("cacert", "cert", "key"):
            (tls_dir / name).write_text(name)
        run_dir = self.root / "tls-run"
        run_dir.mkdir()
        (run_dir / "ovn-controller.pid").write_text(f"{os.getpid()}\n")
        hash_file = self.root / "tls-hash"
        hash_file.write_text("previous\n")
        ctl = self.bin / "real-ovn-ctl"
        ctl.write_text('''#!/usr/bin/env bash
echo "$*" >> "$CTL_EVENTS"
''')
        ctl.chmod(0o755)
        script = self.root / "real-kube-ovn-tls-reload.sh"
        source = (IMAGES / "kube-ovn-tls-reload.sh").read_text()
        source = source.replace("/kube-ovn/ovn-db-ssl-options.sh", str(IMAGES / "ovn-db-ssl-options.sh"))
        source = source.replace("/var/run/ovn", str(run_dir))
        source = source.replace("/run/kube-ovn-ovs-startup", str(self.startup))
        source = source.replace("/usr/share/ovn/scripts/ovn-ctl", str(ctl))
        script.write_text(source)
        (self.startup / "uninstalling").touch()
        ctl_events = self.root / "ctl-events"
        env = dict(self.env, ENABLE_SSL="true", TLS_DIR=str(tls_dir), TLS_HASH_FILE=str(hash_file),
                   TLS_LOCK_FILE=str(self.root / "tls-lock"), OVN_CTL=str(ctl), CTL_EVENTS=str(ctl_events))

        once = subprocess.run(["bash", script, "ovs", "once"], env=env,
                              capture_output=True, text=True, timeout=10)
        self.assertNotEqual(0, once.returncode)
        loop = subprocess.run(["bash", script, "ovs"], env=env,
                              capture_output=True, text=True, timeout=10)
        self.assertEqual(0, loop.returncode, loop.stderr)
        self.assertFalse(ctl_events.exists(), "TLS watcher restarted the controller during uninstall")

    def test_tls_reload_skips_a_controller_owned_by_another_container(self):
        tls_dir = self.root / "foreign-tls"
        tls_dir.mkdir()
        for name in ("cacert", "cert", "key"):
            (tls_dir / name).write_text(name)
        (self.run / "ovn-controller.pid").write_text(f"{os.getpid()}\n")
        hash_file = self.root / "foreign-tls-hash"
        hash_file.write_text("previous\n")
        self.stub("cat", '''
case "$1" in
  /proc/self/cgroup) echo self-cgroup ;;
  /proc/*/cgroup) echo foreign-cgroup ;;
  *) exec /bin/cat "$@" ;;
esac
''')
        ctl = self.bin / "foreign-ovn-ctl"
        ctl.write_text('''#!/usr/bin/env bash
echo "$*" >> "$CTL_EVENTS"
''')
        ctl.chmod(0o755)
        script = self.root / "foreign-tls-reload.sh"
        source = (IMAGES / "kube-ovn-tls-reload.sh").read_text()
        for old, new in {
            "/kube-ovn/ovn-db-ssl-options.sh": str(IMAGES / "ovn-db-ssl-options.sh"),
            "/var/run/ovn": str(self.run),
            "/run/kube-ovn-ovs-startup": str(self.startup),
            "/usr/share/ovn/scripts/ovn-ctl": str(ctl),
        }.items():
            source = source.replace(old, new)
        script.write_text(source)
        ctl_events = self.root / "foreign-ctl-events"
        env = dict(self.env, ENABLE_SSL="true", TLS_DIR=str(tls_dir), TLS_HASH_FILE=str(hash_file),
                   TLS_LOCK_FILE=str(self.root / "foreign-tls-lock"), OVN_CTL=str(ctl),
                   CTL_EVENTS=str(ctl_events), KUBE_OVN_SPLIT_OVS="true")
        result = subprocess.run(["bash", script, "ovs", "once"], env=env,
                                capture_output=True, text=True, timeout=10)
        self.assertNotEqual(0, result.returncode)
        self.assertFalse(ctl_events.exists(), "TLS reload bypassed shared controller ownership")

        legacy = (IMAGES / "start-ovs-legacy.sh").read_text()
        self.assertIn("KUBE_OVN_SPLIT_OVS=true bash /kube-ovn/kube-ovn-tls-reload.sh ovs &", legacy)

    def test_watchdog_revalidates_ownership_under_the_lock(self):
        owner_file = self.run / "ovs-vswitchd.owner"
        db = self.start("ovsdb-server", revision=5)
        new = self.start("ovs-vswitchd", revision=5, env={
            "POD_NAME": "new-pod", "CURRENT_REVISION": "5", "TEST_OWNER_FILE": str(owner_file),
        })
        self.wait_ready("ovsdb-server")
        self.wait_ready("ovs-vswitchd", {"POD_NAME": "new-pod", "TEST_OWNER_FILE": str(owner_file)})
        self.assertEqual("new-pod", owner_file.read_text().strip())
        before = self.events.read_text().splitlines().count("ovs-vswitchd")

        def run_restart(current_revision):
            return subprocess.run([
                "flock", "--close", "--timeout", "20", str(self.run / "ovs-vswitchd.kube-ovn.lock"),
                "bash", str(self.script), "ovs-vswitchd", "__monitor_restart",
            ], env=dict(
                self.env, POD_NAME="old-pod", TEST_OWNER_FILE=str(owner_file),
                CURRENT_REVISION=str(current_revision), LATEST_REVISION="5",
                TEST_PROCESS_PID=(self.run / "ovs-vswitchd.pid").read_text().strip(),
            ), capture_output=True, text=True, timeout=20)

        superseded = run_restart(4)
        self.assertEqual(0, superseded.returncode, superseded.stderr)
        self.assertEqual("new-pod", owner_file.read_text().strip())
        self.assertEqual(before, self.events.read_text().splitlines().count("ovs-vswitchd"))

        (self.startup / "ovs-vswitchd.prepared").write_text("oldhash")
        (self.run / "ovs-vswitchd.config-owner").write_text("old-pod")
        rollback = run_restart(5)
        self.assertEqual(0, rollback.returncode, rollback.stderr)
        self.assertEqual("old-pod", owner_file.read_text().strip())
        self.assertEqual(before + 1, self.events.read_text().splitlines().count("ovs-vswitchd"))
        self.assertIsNone(db.poll())
        self.assertIsNone(new.poll())

    def test_surge_restores_standby_supervisor_marker(self):
        latest_file = self.root / "surge-latest"
        latest_file.write_text("4\n")
        owner_file = self.run / "ovs-vswitchd.owner"
        db = self.start("ovsdb-server")
        switch = self.start("ovs-vswitchd", revision=4, env={
            "LATEST_REVISION_FILE": str(latest_file), "TEST_OWNER_FILE": str(owner_file),
        })
        self.wait_ready("ovsdb-server")
        self.wait_ready("ovs-vswitchd")
        self.assertIsNone(db.poll())

        lock_file = self.run / "ovs-vswitchd.kube-ovn.lock"
        with lock_file.open("w") as held_lock:
            fcntl.flock(held_lock, fcntl.LOCK_EX)
            (self.run / "ovs-vswitchd.pid").unlink()
            deadline = time.monotonic() + 10
            while (self.startup / "ovs-vswitchd").exists():
                if time.monotonic() >= deadline:
                    self.fail("old switch supervisor did not withdraw its marker")
                time.sleep(0.05)
            latest_file.write_text("5\n")
            owner_file.write_text("new-pod\n")
            (self.run / "ovs-vswitchd.pid").write_text(f"{os.getpid()}\n")

        deadline = time.monotonic() + 10
        while not (self.startup / "ovs-vswitchd").exists():
            if time.monotonic() >= deadline:
                self.fail("healthy superseded supervisor did not restore its startup marker")
            time.sleep(0.05)
        deadline = time.monotonic() + 10
        while (self.startup / "ovs-vswitchd.dependency-ready").exists():
            if time.monotonic() >= deadline:
                self.fail("superseded supervisor retained its dependency-ready marker")
            time.sleep(0.05)
        probe_env = dict(self.env, CURRENT_REVISION="4", LATEST_REVISION="5",
                         TEST_OWNER_FILE=str(owner_file))
        probe = subprocess.run(["bash", self.probe, "ovs-vswitchd", "readiness"], env=probe_env,
                               capture_output=True, text=True, timeout=10)
        self.assertNotEqual(0, probe.returncode,
                            "restoring the supervisor marker must not make a non-owning Pod Ready")
        self.assertIsNone(switch.poll())
        self.assertIsNone(db.poll())

    def test_provider_bridge_restore_retries_after_cleanup_barrier(self):
        source = (IMAGES / "start-ovs.sh").read_text()
        restore = source[source.index("function restoreProviderBridgeDefaultFlow"):source.index("function prepare_vswitchd")]
        startup = self.root / "bridge-startup"
        startup.mkdir()
        uninstalling = startup / "uninstalling"
        pending = startup / "ovs-vswitchd.restore-pending"
        added = self.root / "bridge-flow-added"
        script = f'''set -euo pipefail
startup_dir={startup}
function timeout() {{ shift; "$@"; }}
function sleep() {{ :; }}
function ovs-vsctl() {{
  case "$*" in
    *external-ids:ovn-bridge-mappings*) echo '"net1:br0"' ;;
    *br-exists*) return 0 ;;
    *wait-until*) return 0 ;;
    *) return 1 ;;
  esac
}}
function ovs-ofctl() {{
  if [[ "$1" == dump-flows ]]; then
    if [[ -e "{added}" ]]; then echo 'priority=0 actions=NORMAL'; else echo 'priority=10 actions=drop'; fi
  else
    touch "{added}"
  fi
}}
{restore}
restoreProviderBridgeDefaultFlow
'''
        uninstalling.touch()
        interrupted = subprocess.run(["bash", "-c", script], capture_output=True, text=True, timeout=10)
        self.assertEqual(0, interrupted.returncode, interrupted.stderr)
        self.assertTrue(pending.exists(), "interrupted restoration must remain pending")
        self.assertFalse(added.exists())

        uninstalling.unlink()
        resumed = subprocess.run(["bash", "-c", script], capture_output=True, text=True, timeout=10)
        self.assertEqual(0, resumed.returncode, resumed.stderr)
        self.assertFalse(pending.exists())
        self.assertTrue(added.exists(), "restoration must retry after the barrier clears")

    def test_pending_bridge_restore_does_not_block_takeover_recovery(self):
        latest_file = self.root / "pending-recovery-latest"
        latest_file.write_text("4\n")
        owner_file = self.run / "ovs-vswitchd.owner"
        db = self.start("ovsdb-server")
        switch = self.start("ovs-vswitchd", env={
            "LATEST_REVISION_FILE": str(latest_file), "TEST_OWNER_FILE": str(owner_file),
        })
        self.wait_ready("ovsdb-server")
        self.wait_ready("ovs-vswitchd")
        (self.startup / "ovs-vswitchd.restore-pending").touch()
        owner_file.write_text("new-pod\n")
        (self.run / "ovs-vswitchd.pid").write_text(f"{os.getpid()}\n")

        deadline = time.monotonic() + 10
        while owner_file.read_text().strip() != self.env["POD_NAME"] or (
            self.startup / "ovs-vswitchd.restore-pending"
        ).exists():
            if time.monotonic() >= deadline:
                self.fail("pending bridge restoration prevented current Pod takeover")
            time.sleep(0.05)
        self.assertIsNone(switch.poll())
        self.assertIsNone(db.poll())

    def test_superseded_ordinary_startup_does_not_take_daemon(self):
        owner_file = self.run / "ovs-vswitchd.owner"
        db = self.start("ovsdb-server", revision=5)
        new = self.start("ovs-vswitchd", revision=5, env={
            "POD_NAME": "new-pod", "CURRENT_REVISION": "5", "TEST_OWNER_FILE": str(owner_file),
        })
        self.wait_ready("ovsdb-server")
        self.wait_ready("ovs-vswitchd", {"POD_NAME": "new-pod", "TEST_OWNER_FILE": str(owner_file)})
        before = self.events.read_text().splitlines().count("ovs-vswitchd")

        old_startup = self.root / "old-startup"
        old_startup.mkdir()
        old_script = self.root / "old-start-ovs.sh"
        old_script.write_text(self.script.read_text().replace(str(self.startup), str(old_startup)))
        old = subprocess.Popen([
            "bash", str(old_script), "ovs-vswitchd",
        ], env=dict(
            self.env, POD_NAME="old-pod", CURRENT_REVISION="4", LATEST_REVISION="5",
            TEST_OWNER_FILE=str(owner_file), TEST_PROCESS_PID=(self.run / "ovs-vswitchd.pid").read_text().strip(),
        ), stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        try:
            time.sleep(0.2)
            (old_startup / "ovsdb-server").touch()
            (old_startup / "ovsdb-server.dependency-ready").touch()
            deadline = time.monotonic() + 10
            while not (old_startup / "ovs-vswitchd").exists():
                if time.monotonic() >= deadline:
                    self.fail("superseded Pod did not finish startup")
                time.sleep(0.05)
            self.assertEqual("new-pod", owner_file.read_text().strip())
            self.assertEqual(before, self.events.read_text().splitlines().count("ovs-vswitchd"))
            probe_env = dict(self.env, POD_NAME="old-pod", CURRENT_REVISION="4", LATEST_REVISION="5",
                             TEST_OWNER_FILE=str(owner_file))
            old_probe = self.root / "old-probe.sh"
            old_probe.write_text(self.probe.read_text().replace(str(self.startup), str(old_startup)))
            standby = subprocess.run(["bash", old_probe, "ovs-vswitchd", "readiness"], env=probe_env,
                                     capture_output=True, text=True, timeout=10)
            self.assertNotEqual(0, standby.returncode,
                                "a superseded Pod must stay live without advertising Ready")
            liveness = subprocess.run(["bash", old_probe, "ovs-vswitchd"], env=probe_env,
                                      capture_output=True, text=True, timeout=10)
            self.assertEqual(0, liveness.returncode, liveness.stderr)
        finally:
            self.terminate(old)
        self.assertIsNone(db.poll())
        self.assertIsNone(new.poll())

    def test_current_owner_readiness_requires_owned_daemon(self):
        owner_file = self.run / "ovsdb-server.owner"
        db = self.start("ovsdb-server", revision=5, env={
            "POD_NAME": "replacement", "CURRENT_REVISION": "5", "TEST_OWNER_FILE": str(owner_file),
        })
        self.wait_ready("ovsdb-server")
        self.assertTrue((self.startup / "ovsdb-server.current-owner").exists())
        owner_file.write_text("foreign-pod\n")
        probe_env = dict(self.env, POD_NAME="replacement", TEST_OWNER_FILE=str(owner_file))
        result = subprocess.run(["bash", self.probe, "ovsdb-server", "readiness"], env=probe_env,
                                capture_output=True, text=True, timeout=10)
        self.assertNotEqual(0, result.returncode, "the current owner must not accept a foreign daemon")
        self.assertIsNone(db.poll())

    def test_returning_current_readiness_requires_reclaim_before_ready(self):
        owner_file = self.run / "ovsdb-server.owner"
        owner_file.write_text("foreign-pod\n")
        (self.run / "ovsdb-server.pid").write_text("42\n")
        (self.startup / "ovsdb-server").touch()
        env = dict(self.env, POD_NAME="returning-pod", CURRENT_REVISION="4",
                   LATEST_REVISION="5", TEST_OWNER_FILE=str(owner_file))
        superseded = subprocess.run(["bash", self.probe, "ovsdb-server", "readiness"], env=env,
                                    capture_output=True, text=True, timeout=10)
        self.assertNotEqual(0, superseded.returncode,
                            "a superseded Pod must not advertise Ready without owning the daemon")
        env["LATEST_REVISION"] = "4"
        returning = subprocess.run(["bash", self.probe, "ovsdb-server", "readiness"], env=env,
                                   capture_output=True, text=True, timeout=10)
        self.assertNotEqual(0, returning.returncode,
                            "a returning current revision must not be ready before reclaiming the daemon")
        liveness = subprocess.run(["bash", self.probe, "ovsdb-server"], env=env,
                                  capture_output=True, text=True, timeout=10)
        self.assertEqual(0, liveness.returncode, "standby liveness must remain independent of ownership")
        owner_file.write_text("returning-pod\n")
        reclaimed = subprocess.run(["bash", self.probe, "ovsdb-server", "readiness"], env=env,
                                   capture_output=True, text=True, timeout=10)
        self.assertEqual(0, reclaimed.returncode, reclaimed.stderr)

    def test_orphaned_revision_keeps_healthy_standby_running(self):
        owner_file = self.run / "ovsdb-server.owner"
        owner_file.write_text("replacement-pod\n")
        (self.run / "ovsdb-server.pid").write_text("42\n")
        self.stub("kubectl", '''
case "$*" in
  *generateName*) echo ovs-ovn- ;;
  *controller-revision-hash*) echo oldhash ;;
  *"get daemonset ovs-ovn"*) : ;;
  *"--ignore-not-found"*) echo "5|old-owner" ;;
  *"get controllerrevision -o jsonpath="*) echo "ovs-ovn-newhash|new-owner|5" ;;
  *) exit 1 ;;
esac
''')
        standby = self.start("ovsdb-server", revision=5, env={
            "POD_NAME": "standby-pod", "CURRENT_REVISION": "5", "TEST_OWNER_FILE": str(owner_file),
        })
        deadline = time.monotonic() + 10
        while not (self.startup / "ovsdb-server").exists():
            if time.monotonic() >= deadline:
                self.fail("standby did not adopt the existing daemon")
            time.sleep(0.05)
        self.assertIsNone(standby.poll())
        probe_env = dict(self.env, POD_NAME="standby-pod", TEST_OWNER_FILE=str(owner_file))
        result = subprocess.run(["bash", self.probe, "ovsdb-server", "readiness"], env=probe_env,
                                capture_output=True, text=True, timeout=10)
        self.assertNotEqual(0, result.returncode,
                            "a healthy standby must not advertise Ready without ownership")
        liveness = subprocess.run(["bash", self.probe, "ovsdb-server"], env=probe_env,
                                  capture_output=True, text=True, timeout=10)
        self.assertEqual(0, liveness.returncode, liveness.stderr)

    def test_recreated_daemonset_revision_does_not_claim_orphan(self):
        owner_file = self.run / "ovsdb-server.owner"
        owner_file.write_text("live-pod\n")
        (self.run / "ovsdb-server.pid").write_text("42\n")
        self.stub("kubectl", '''
case "$*" in
  *generateName*) echo ovs-ovn- ;;
  *controller-revision-hash*) echo oldhash ;;
  *"get daemonset ovs-ovn"*) echo new-owner ;;
  *"--ignore-not-found"*) echo "1|old-owner" ;;
  *"get controllerrevision -o jsonpath="*)
    echo "ovs-ovn-oldhash|old-owner|1"
    echo "ovs-ovn-newhash|new-owner|1"
    ;;
  *) exit 1 ;;
esac
''')
        standby = self.start("ovsdb-server", revision=1, env={
            "POD_NAME": "orphan-pod", "CURRENT_REVISION": "1", "TEST_OWNER_FILE": str(owner_file),
        })
        deadline = time.monotonic() + 10
        while not (self.startup / "ovsdb-server").exists():
            if time.monotonic() >= deadline:
                self.fail("standby did not skip recreated DaemonSet")
            time.sleep(0.05)
        self.assertEqual("live-pod", owner_file.read_text().strip())
        self.assertNotIn("ovsdb-server", self.events.read_text().splitlines())

    def test_watchdog_failure_restarts_the_container(self):
        db = self.start("ovsdb-server")
        switch = self.start("ovs-vswitchd", check=False)
        self.wait_ready("ovsdb-server")
        self.wait_ready("ovs-vswitchd")
        (self.root / "fail-restart").touch()
        (self.run / "ovs-vswitchd.pid").unlink()
        self.assertNotEqual(0, switch.wait(timeout=10))
        self.assertFalse((self.startup / "ovs-vswitchd").exists())
        self.assertIsNone(db.poll())

    def test_locked_recovery_rechecks_unhealthy_owned_daemon(self):
        owner_file = self.root / "unhealthy-owner"
        owner_file.write_text(self.env["POD_NAME"] + "\n")
        (self.startup / "ovs-vswitchd.prepared").write_text("oldhash")
        (self.run / "ovs-vswitchd.config-owner").write_text(self.env["POD_NAME"])
        for component, pid_file, failing_binary in (
            ("ovsdb-server", "ovsdb-server.pid", "ovsdb-client"),
            ("ovs-vswitchd", "ovs-vswitchd.pid", "ovs-appctl"),
        ):
            with self.subTest(component=component):
                before = self.events.read_text().splitlines().count(component)
                (self.run / pid_file).write_text(f"{os.getpid()}\n")
                self.stub(failing_binary, "exit 1")
                result = subprocess.run([
                    "flock", "--close", "--timeout", "20", str(self.run / f"{component}.kube-ovn.lock"),
                    "bash", self.script, component, "__monitor_restart",
                ], env=dict(self.env, CURRENT_REVISION="4", LATEST_REVISION="4",
                            TEST_OWNER_FILE=str(owner_file)),
                    capture_output=True, text=True, timeout=10)
                self.assertEqual(0, result.returncode, result.stderr)
                self.assertGreater(self.events.read_text().splitlines().count(component), before,
                                   f"{component} recovery skipped an owned unhealthy daemon")

    def test_revision_lookup_failure_does_not_publish_readiness(self):
        owner_file = self.run / "ovsdb-server.owner"
        owner_file.write_text("restored-pod\n")
        (self.run / "ovsdb-server.pid").write_text("42\n")
        (self.bin / "kubectl").write_text("#!/usr/bin/env bash\nexit 1\n")
        (self.bin / "kubectl").chmod(0o755)
        candidate = self.start("ovsdb-server", revision=5, check=False, env={
            "POD_NAME": "candidate-pod", "CURRENT_REVISION": "5", "TEST_OWNER_FILE": str(owner_file),
        })
        self.assertNotEqual(0, candidate.wait(timeout=10))
        self.assertFalse((self.startup / "ovsdb-server").exists())
        self.assertEqual("restored-pod", owner_file.read_text().strip())

    def test_dependency_wait_does_not_hold_lock_and_uninstall_cancels(self):
        controller = self.start("ovn-controller")
        time.sleep(0.5)
        with (self.run / "ovn-controller.kube-ovn.lock").open("w") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            fcntl.flock(lock, fcntl.LOCK_UN)
        (self.startup / "uninstalling").touch()
        deadline = time.monotonic() + 10
        while not (self.startup / "ovn-controller").exists():
            if time.monotonic() >= deadline:
                self.fail("uninstall did not cancel the dependency wait")
            time.sleep(0.05)
        self.assertIsNone(controller.poll())
        result = subprocess.run(["bash", self.probe, "ovn-controller"], env=self.env,
                                capture_output=True, text=True, timeout=10)
        self.assertEqual(0, result.returncode, result.stderr)

    def test_dependency_wait_revalidates_revision_before_takeover(self):
        owner_file = self.run / "ovs-vswitchd.owner"
        owner_file.write_text("restored-pod\n")
        (self.run / "ovs-vswitchd.pid").write_text("42\n")
        latest_file = self.root / "latest-revision"
        latest_file.write_text("6\n")
        candidate = self.start("ovs-vswitchd", revision=5, env={
            "POD_NAME": "candidate-pod", "CURRENT_REVISION": "5", "LATEST_REVISION_FILE": str(latest_file),
            "TEST_OWNER_FILE": str(owner_file),
        })
        time.sleep(0.3)
        (self.startup / "ovsdb-server").touch()
        (self.startup / "ovsdb-server.dependency-ready").touch()
        (self.run / "ovsdb-server.pid").touch()
        deadline = time.monotonic() + 10
        while not (self.startup / "ovs-vswitchd").exists():
            if time.monotonic() >= deadline:
                self.fail("dependency wait did not finish")
            time.sleep(0.05)
        self.assertEqual("restored-pod", owner_file.read_text().strip())
        self.assertNotIn("ovs-vswitchd", self.events.read_text().splitlines())
        self.assertIsNone(candidate.poll())

    def test_recovery_withdraws_readiness_until_restart_completes(self):
        db = self.start("ovsdb-server")
        switch = self.start("ovs-vswitchd")
        self.wait_ready("ovsdb-server")
        self.wait_ready("ovs-vswitchd")
        (self.root / "restart-delay").touch()
        (self.run / "ovs-vswitchd.pid").unlink()
        deadline = time.monotonic() + 10
        while not (self.root / "restart-began").exists():
            if time.monotonic() >= deadline:
                self.fail("recovery did not begin")
            time.sleep(0.05)
        result = subprocess.run(["bash", self.probe, "ovs-vswitchd"], env=self.env,
                                capture_output=True, text=True, timeout=10)
        self.assertNotEqual(0, result.returncode, "readiness must fail while recovery is in progress")
        self.wait_ready("ovs-vswitchd")
        self.assertIsNone(db.poll())
        self.assertIsNone(switch.poll())

    def test_recovery_withdraws_readiness_while_waiting_for_lock(self):
        db = self.start("ovsdb-server")
        switch = self.start("ovs-vswitchd")
        self.wait_ready("ovsdb-server")
        self.wait_ready("ovs-vswitchd")
        with (self.run / "ovs-vswitchd.kube-ovn.lock").open("w") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            (self.run / "ovs-vswitchd.pid").unlink()
            time.sleep(2.6)
            result = subprocess.run(["bash", self.probe, "ovs-vswitchd"], env=self.env,
                                    capture_output=True, text=True, timeout=10)
            self.assertNotEqual(0, result.returncode, "queued recovery must withdraw readiness")
            fcntl.flock(lock, fcntl.LOCK_UN)
        self.wait_ready("ovs-vswitchd")
        self.assertIsNone(db.poll())
        self.assertIsNone(switch.poll())

    def test_periodic_revision_lookup_failure_does_not_stay_ready(self):
        owner_file = self.run / "ovsdb-server.owner"
        db = self.start("ovsdb-server", revision=5, check=False, env={
            "POD_NAME": "replacement", "CURRENT_REVISION": "5", "TEST_OWNER_FILE": str(owner_file),
        })
        self.wait_ready("ovsdb-server")
        (self.bin / "kubectl").write_text('''#!/usr/bin/env bash
echo failed >> "$EVENTS"
exit 1
''')
        (self.bin / "kubectl").chmod(0o755)
        owner_file.write_text("foreign-pod\n")
        self.assertNotEqual(0, db.wait(timeout=15))
        result = subprocess.run(["bash", self.probe, "ovsdb-server", "readiness"], env=self.env,
                                capture_output=True, text=True, timeout=10)
        self.assertNotEqual(0, result.returncode)
        self.assertIn("failed", self.events.read_text().splitlines())

    def test_standby_reclaims_after_revision_rolls_back(self):
        owner_file = self.run / "ovsdb-server.owner"
        latest_file = self.root / "rollback-latest"
        latest_file.write_text("4\n")
        db = self.start("ovsdb-server", revision=4, env={
            "POD_NAME": "returning-pod", "CURRENT_REVISION": "4", "LATEST_REVISION_FILE": str(latest_file),
            "TEST_OWNER_FILE": str(owner_file),
        })
        self.wait_ready("ovsdb-server")
        latest_file.write_text("5\n")
        owner_file.write_text("new-owner\n")
        deadline = time.monotonic() + 10
        while (self.startup / "ovsdb-server.current-owner").exists():
            if time.monotonic() >= deadline:
                self.fail("standby did not relinquish the current-owner requirement")
            time.sleep(0.05)
        latest_file.write_text("4\n")
        deadline = time.monotonic() + 10
        while owner_file.read_text().strip() != "returning-pod":
            if time.monotonic() >= deadline:
                self.fail("standby did not reclaim the daemon after rollback")
            time.sleep(0.05)
        self.assertIsNone(db.poll())

    def test_ipsec_wait_does_not_hold_lock_and_uninstall_cancels(self):
        self.stub("ovn-controller", "echo 'IPsec output protection version 1'")
        self.stub("kube-ovn-ipsec", 'echo ipsec-check >> "$EVENTS"; test -e "$ARMED"')
        armed = self.root / "armed"
        ipsec_script = self.root / "ipsec-start-ovs.sh"
        ipsec_script.write_text(self.script.read_text().replace("/kube-ovn/kube-ovn-ipsec", str(self.bin / "kube-ovn-ipsec")))
        db = self.start("ovsdb-server")
        self.wait_ready("ovsdb-server")
        switch = self.processes.enter_context(subprocess.Popen([
            "bash", str(ipsec_script), "ovs-vswitchd",
        ], env=dict(self.env, ENABLE_OVN_IPSEC="true", ARMED=str(armed)),
            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL))
        self.processes.callback(self.stop, switch)
        self.wait_for_events("ipsec-check")
        with (self.run / "ovs-vswitchd.kube-ovn.lock").open("w") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            fcntl.flock(lock, fcntl.LOCK_UN)
        (self.startup / "uninstalling").touch()
        deadline = time.monotonic() + 10
        while not (self.startup / "ovs-vswitchd").exists():
            if time.monotonic() >= deadline:
                self.fail("uninstall did not cancel the IPsec wait")
            time.sleep(0.05)
        self.assertNotIn("ovs-vswitchd", self.events.read_text().splitlines())
        self.assertIsNone(db.poll())
        self.assertIsNone(switch.poll())

    def test_cancelled_recovery_restores_startup_marker_for_rolled_back_pod(self):
        self.stub("ovn-controller", "echo 'IPsec output protection version 1'")
        self.stub("kube-ovn-ipsec", 'echo ipsec-check >> "$EVENTS"; test -e "$ARMED"')
        armed = self.root / "rollback-armed"
        armed.touch()
        ipsec_script = self.root / "rollback-start-ovs.sh"
        ipsec_script.write_text(self.script.read_text().replace(
            "/kube-ovn/kube-ovn-ipsec", str(self.bin / "kube-ovn-ipsec")))
        db = self.start("ovsdb-server")
        self.wait_ready("ovsdb-server")
        switch = self.processes.enter_context(subprocess.Popen([
            "bash", str(ipsec_script), "ovs-vswitchd",
        ], env=dict(self.env, ENABLE_OVN_IPSEC="true", ARMED=str(armed)),
            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL))
        self.processes.callback(self.stop, switch)
        self.wait_ready("ovs-vswitchd")
        pid_file = self.run / "ovs-vswitchd.pid"
        original_pid = pid_file.read_bytes()
        marker = self.startup / "ovs-vswitchd"
        ipsec_checks = self.events.read_text().splitlines().count("ipsec-check")
        armed.unlink()
        pid_file.unlink()
        deadline = time.monotonic() + 10
        while marker.exists():
            if time.monotonic() >= deadline:
                self.fail("watchdog did not begin component recovery")
            time.sleep(0.05)
        deadline = time.monotonic() + 10
        while self.events.read_text().splitlines().count("ipsec-check") <= ipsec_checks:
            if time.monotonic() >= deadline:
                self.fail("recovery did not reach the cancellable IPsec wait")
            time.sleep(0.05)
        pid_file.write_bytes(original_pid)
        uninstall_marker = self.startup / "uninstalling"
        uninstall_marker.touch()
        deadline = time.monotonic() + 10
        while not marker.exists():
            if time.monotonic() >= deadline:
                self.fail("cancelled recovery did not restore the startup marker")
            time.sleep(0.05)
        uninstall_marker.unlink()
        ready = subprocess.run(["bash", self.probe, "ovs-vswitchd", "readiness"],
                               env=self.env, capture_output=True, text=True, timeout=10)
        self.assertEqual(0, ready.returncode, ready.stderr)
        self.assertIsNone(switch.poll())
        self.assertIsNone(db.poll())

    def test_uninstall_suspends_watchdog_and_probe(self):
        uninstall = (IMAGES / "uninstall.sh").read_text()
        self.assertLess(uninstall.index("uninstalling"), uninstall.index("/usr/share/openvswitch/scripts/ovs-ctl stop"))
        self.assertLess(uninstall.index("uninstalling"), uninstall.index("flock --timeout"))
        self.assertIn("ovs-vsctl --timeout=5 --no-wait set", uninstall)
        db = self.start("ovsdb-server")
        switch = self.start("ovs-vswitchd")
        self.wait_ready("ovsdb-server")
        self.wait_ready("ovs-vswitchd")
        before = self.events.read_text().splitlines().count("ovs-vswitchd")
        with (self.run / "ovs-vswitchd.kube-ovn.lock").open("w") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            (self.run / "ovs-vswitchd.pid").unlink()
            time.sleep(2.5)
            (self.startup / "uninstalling").touch()
            fcntl.flock(lock, fcntl.LOCK_UN)
        time.sleep(1)
        self.assertIsNone(switch.poll())
        self.assertEqual(before, self.events.read_text().splitlines().count("ovs-vswitchd"))
        result = subprocess.run(["bash", self.probe, "ovs-vswitchd"], env=self.env,
                                capture_output=True, text=True, timeout=10)
        self.assertEqual(0, result.returncode, result.stderr)
        self.assertIsNone(db.poll())

    def test_uninstall_marker_does_not_publish_startup_or_readiness(self):
        (self.run / "ovsdb-server.pid").write_text(f"{os.getpid()}\n")
        (self.startup / "ovsdb-server").touch()
        (self.startup / "uninstalling").touch()
        liveness = subprocess.run(["bash", self.probe, "ovsdb-server"], env=self.env,
                                  capture_output=True, text=True, timeout=10)
        self.assertEqual(0, liveness.returncode, liveness.stderr)
        for mode in ("startup", "readiness"):
            result = subprocess.run(["bash", self.probe, "ovsdb-server", mode], env=self.env,
                                    capture_output=True, text=True, timeout=10)
            self.assertNotEqual(0, result.returncode,
                                f"uninstall marker must not publish {mode}")

    def test_stale_data_reset_uses_the_validated_controller_pid(self):
        log_dir = self.logs / "ovn"
        log_dir.mkdir()
        (log_dir / "ovn-controller.log").write_text("clustered database server has stale data\n")
        (self.startup / "ovn-controller").touch()
        (self.run / "ovn-controller.config-owner").write_text(self.env["POD_NAME"] + "\n")
        pid = os.getpid()
        (self.run / "ovn-controller.pid").write_text(f"{pid}\n")

        cat_bin = self.root / "cat-bin"
        cat_bin.mkdir()
        cat = cat_bin / "cat"
        cat.write_text(f'''#!/usr/bin/env bash
case "$1" in
  /proc/self/cgroup) echo self-cgroup ;;
  /proc/{pid}/cgroup)
    echo self-cgroup
    echo 999 > "$RUNTIME/ovn-controller.pid"
    ;;
  *) exec /bin/cat "$@" ;;
esac
''')
        cat.chmod(0o755)
        self.stub("ovn-appctl", 'printf "%s\\n" "$*" >> "$EVENTS"')
        env = dict(self.env, PATH=f"{cat_bin}:{self.env['PATH']}")
        result = subprocess.run(["bash", self.probe, "ovn-controller", "readiness"], env=env,
                                capture_output=True, text=True, timeout=10)
        self.assertEqual(result.returncode, 0, result.stderr)
        called = self.events.read_text()
        self.assertIn(f"ovn-controller.{pid}.ctl sb-cluster-state-reset", called)
        self.assertNotIn("ovn-controller.999.ctl", called)

    def test_stale_data_recovery_failure_fails_liveness_and_readiness(self):
        log_dir = self.logs / "ovn"
        log_dir.mkdir()
        (log_dir / "ovn-controller.log").write_text("clustered database server has stale data\n")
        (self.startup / "ovn-controller").touch()
        (self.run / "ovn-controller.pid").write_text(f"{os.getpid()}\n")
        self.stub("ovn-appctl", "exit 1")
        for args in (["ovn-controller"], ["ovn-controller", "readiness"]):
            with self.subTest(args=args):
                result = subprocess.run(["bash", self.probe, *args], env=self.env,
                                        capture_output=True, text=True, timeout=10)
                self.assertNotEqual(0, result.returncode,
                                    "failed stale-SB recovery must fail liveness and readiness")

    def test_pre_upgrade_selects_an_existing_container(self):
        cases = [
            ("ovs-vswitchd\novsdb-server\novn-controller\n",
             "ovs-vswitchd|2026-01-01T00:00:00Z\novsdb-server|2026-01-01T00:00:00Z\n", "ovs-vswitchd"),
            ("openvswitch\n", "openvswitch|2026-01-01T00:00:00Z\n", "openvswitch"),
            ("ovs-vswitchd\novsdb-server\novn-controller\n",
             "ovsdb-server|2026-01-01T00:00:00Z\n", "ovsdb-server"),
        ]
        for containers, statuses, selected in cases:
            with self.subTest(selected=selected):
                bin_dir = self.root / f"pre-upgrade-{selected}"
                bin_dir.mkdir()
                kubectl = bin_dir / "kubectl"
                kubectl.write_text('''#!/usr/bin/env bash
case "$*" in
  *"get pod -l app=ovs"*) echo 'ovs-pod|worker|' ;;
  *"containerStatuses"*) printf '%s' "$STATUSES" ;;
  *"get pod ovs-pod --ignore-not-found -o jsonpath="*) printf '%s' "$CONTAINERS" ;;
  *"get pod ovs-pod -o jsonpath="*) printf '%s' "$CONTAINERS" ;;
  *"get Open_vSwitch . external-ids:ovn-match-northd-version"*)
    printf '%s\\n' "$*" >> "$EVENTS"
    echo true
    ;;
  *" exec "*) printf '%s\\n' "$*" >> "$EVENTS" ;;
esac
''')
                kubectl.chmod(0o755)
                events = self.root / f"pre-upgrade-events-{selected}"
                env = dict(self.env, PATH=f"{bin_dir}:{self.env['PATH']}", CONTAINERS=containers,
                           STATUSES=statuses, EVENTS=str(events))
                subprocess.run(["bash", IMAGES / "pre-upgrade-ovs.sh"], env=env, check=True, capture_output=True, text=True, timeout=10)
                calls = events.read_text()
                self.assertIn(f"-c {selected} -- ovs-vsctl --timeout=10 --no-wait set", calls)
                self.assertIn(f"-c {selected} -- ovs-vsctl --timeout=10 get", calls)

                mixed_bin = self.root / f"pre-upgrade-mixed-{selected}"
                mixed_bin.mkdir()
                mixed_events = self.root / f"pre-upgrade-mixed-events-{selected}"
                mixed_kubectl = mixed_bin / "kubectl"
                mixed_kubectl.write_text('''#!/usr/bin/env bash
case "$*" in
  *"get pod -l app=ovs"*) printf 'gone-pod|worker|\\npending-pod|worker|\\nlegacy-pod|worker|\\n' ;;
  *"get pod gone-pod"*) : ;;
  *"get pod pending-pod"*"containerStatuses"*) : ;;
  *"get pod pending-pod"*) printf 'ovs-vswitchd\\novsdb-server\\novn-controller\\n' ;;
  *"get pod legacy-pod"*"containerStatuses"*) printf 'openvswitch|2026-01-01T00:00:00Z\\n' ;;
  *"get pod legacy-pod"*) printf 'openvswitch\\n' ;;
  *"get Open_vSwitch . external-ids:ovn-match-northd-version"*)
    printf '%s\\n' "$*" >> "$EVENTS"
    echo true
    ;;
  *" exec "*) printf '%s\\n' "$*" >> "$EVENTS" ;;
esac
''')
                mixed_kubectl.chmod(0o755)
                mixed_env = dict(self.env, PATH=f"{mixed_bin}:{self.env['PATH']}", EVENTS=str(mixed_events))
                subprocess.run(["bash", IMAGES / "pre-upgrade-ovs.sh"], env=mixed_env, check=True,
                               capture_output=True, text=True, timeout=10)
                mixed_calls = mixed_events.read_text()
                self.assertIn("-c openvswitch -- ovs-vsctl", mixed_calls)
                self.assertNotIn("pending-pod -c", mixed_calls)

    def test_pre_upgrade_falls_back_to_another_container_in_same_pod(self):
        bin_dir = self.root / "pre-upgrade-container-fallback"
        bin_dir.mkdir()
        events = self.root / "pre-upgrade-container-fallback-events"
        kubectl = bin_dir / "kubectl"
        kubectl.write_text('''#!/usr/bin/env bash
case "$*" in
  *"get pod -l app=ovs"*) echo 'ovs-pod|worker|' ;;
  *"containerStatuses"*) printf 'ovs-vswitchd|2026-01-01T00:00:00Z\\novsdb-server|2026-01-01T00:00:00Z\\n' ;;
  *"get pod ovs-pod"*) printf 'ovs-vswitchd\\novsdb-server\\novn-controller\\n' ;;
  *"get Open_vSwitch . external-ids:ovn-match-northd-version"*)
    printf '%s\\n' "$*" >> "$EVENTS"
    echo true
    ;;
  *" exec "*) printf '%s\\n' "$*" >> "$EVENTS" ;;
esac
case "$*" in
  *"-c ovs-vswitchd -- ovs-vsctl"*) exit 1 ;;
esac
exit 0
''')
        kubectl.chmod(0o755)
        env = dict(self.env, PATH=f"{bin_dir}:{self.env['PATH']}", EVENTS=str(events))
        subprocess.run(["bash", IMAGES / "pre-upgrade-ovs.sh"], env=env, check=True,
                       capture_output=True, text=True, timeout=10)
        calls = events.read_text()
        self.assertIn("-c ovs-vswitchd -- ovs-vsctl", calls)
        self.assertIn("-c ovsdb-server -- ovs-vsctl --timeout=10 --no-wait set", calls)
        self.assertIn("-c ovsdb-server -- ovs-vsctl --timeout=10 get", calls)

    def test_pre_upgrade_rejects_node_with_only_terminating_pods(self):
        bin_dir = self.root / "pre-upgrade-terminating-only"
        bin_dir.mkdir()
        kubectl = bin_dir / "kubectl"
        kubectl.write_text('''#!/usr/bin/env bash
case "$*" in
  *"get pod -l app=ovs"*) echo 'terminating-pod|worker|2026-01-01T00:00:00Z' ;;
  *) exit 1 ;;
esac
''')
        kubectl.chmod(0o755)
        env = dict(self.env, PATH=f"{bin_dir}:{self.env['PATH']}")
        result = subprocess.run(["bash", IMAGES / "pre-upgrade-ovs.sh"], env=env,
                                capture_output=True, text=True, timeout=10)
        self.assertNotEqual(0, result.returncode)
        self.assertIn("all terminating", result.stderr)

    def test_legacy_entrypoint_invalidates_split_configuration_owner(self):
        source = (IMAGES / "start-ovs-legacy.sh").read_text()
        lines = source.splitlines()
        calls = [index for index, line in enumerate(lines)
                 if line == "invalidate_ovs_configuration_owner"]
        first_switch_write = next(index for index, line in enumerate(lines)
                                  if "other_config:n-revalidator-threads" in line)
        controller_write = next(index for index, line in enumerate(lines)
                                if "ovs-vsctl set open . external-ids:ovn-remote=" in line)
        self.assertGreaterEqual(len(calls), 2)
        self.assertLess(calls[0], first_switch_write)
        self.assertTrue(any(first_switch_write < call < controller_write for call in calls))
        self.assertIn('external_ids:kube-ovn-ovs-config-owner="$owner"', source)
        self.assertIn('external_ids:kube-ovn-ovn-controller-config-owner="$owner"', source)

    def test_cleanup_uses_component_container_mounts(self):
        for containers, expected in [
            ("ovs-vswitchd\novsdb-server\novn-controller\n", ["-c ovs-vswitchd"]),
            ("openvswitch\n", []),
        ]:
            with self.subTest(containers=containers):
                bin_dir = self.root / f"cleanup-{len(expected)}"
                bin_dir.mkdir(exist_ok=True)
                events = self.root / f"cleanup-events-{len(expected)}"
                kubectl = bin_dir / "kubectl"
                kubectl.write_text('''#!/usr/bin/env bash
printf '%s\\n' "$*" >> "$EVENTS"
case "$*" in
  *".metadata.deletionTimestamp"*) : ;;
  *"-c ovsdb-server"*) exit 1 ;;
  *"containerStatuses"*)
    if [[ "$*" == *" pending-pod "* ]]; then
      :
    elif [[ "$CONTAINERS" == *openvswitch* ]]; then
      echo 'openvswitch|2026-01-01T00:00:00Z'
    else
      printf 'ovs-vswitchd|2026-01-01T00:00:00Z\\novsdb-server|2026-01-01T00:00:00Z\\n'
    fi ;;
  *"get ds ovs-ovn --ignore-not-found"*) echo ds-uid ;;
  *".spec.nodeName"*) echo worker ;;
  *"get pod -n kube-system -l app=ovs -o jsonpath="*)
    printf '%s\\n' 'ovs-pod|Running|DaemonSet/ovs-ovn/ds-uid,' 'pending-pod|Pending|DaemonSet/ovs-ovn/ds-uid,' 'unrelated-pod|Running|DaemonSet/other/other-uid,' ;;
  *"get controllerrevision -n kube-system -o jsonpath="*)
    printf '%s\\n' 'revision|DaemonSet/ovs-ovn/ds-uid,' 'unrelated-revision|DaemonSet/other/other-uid,' ;;
  *"get pod ovs-pod -o jsonpath="*) printf '%s' "$CONTAINERS" ;;
esac
''')
                kubectl.chmod(0o755)
                sleep = bin_dir / "sleep"
                sleep.write_text("#!/usr/bin/env bash\nexit 0\n")
                sleep.chmod(0o755)
                env = dict(self.env, PATH=f"{bin_dir}:{self.env['PATH']}", CONTAINERS=containers, EVENTS=str(events))
                subprocess.run(["sh", IMAGES / "cleanup.sh"], env=env, check=True, capture_output=True, text=True, timeout=20)
                calls = events.read_text()
                self.assertIn('timeout --kill-after=2s 10s "$ovs_vsctl_bin" "$@"', calls)
                for container in expected:
                    self.assertIn(container, calls)
                if expected:
                    self.assertLess(
                        calls.index("-c ovs-vswitchd -- touch /run/kube-ovn-ovs-startup/uninstalling"),
                        calls.index("-c ovs-vswitchd -- bash -c"),
                    )
                if not expected:
                    self.assertIn("exec -n kube-system ovs-pod -- bash -c", calls)
                self.assertIn("delete --ignore-not-found -n kube-system controllerrevision revision", calls)
                self.assertNotIn("unrelated-pod", calls)
                self.assertNotIn("unrelated-revision", calls)
                orphan = [line for line in calls.splitlines() if "--cascade=orphan" in line]
                self.assertEqual(1, len(orphan))
                self.assertIn(" ds ovs-ovn --cascade=orphan", orphan[0])
                self.assertNotIn("ovs-ovn-dpdk", orphan[0])
                if expected:
                    self.assertLess(
                        calls.index("-c ovs-vswitchd -- touch /run/kube-ovn-ovs-startup/uninstalling"),
                        calls.index("--cascade=orphan"),
                    )
                    self.assertLess(
                        calls.index("-c ovs-vswitchd -- bash -c"),
                        calls.index("delete pod -n kube-system pending-pod --wait=true"),
                    )

    def test_cleanup_aborts_when_ovs_discovery_fails(self):
        bin_dir = self.root / "cleanup-discovery-failure"
        bin_dir.mkdir()
        events = self.root / "cleanup-discovery-events"
        kubectl = bin_dir / "kubectl"
        kubectl.write_text('''#!/usr/bin/env bash
printf '%s\\n' "$*" >> "$EVENTS"
if [[ "$*" == *"get pod -n kube-system -l app=ovs"* ]]; then
  exit 1
fi
exit 0
''')
        kubectl.chmod(0o755)
        sleep = bin_dir / "sleep"
        sleep.write_text("#!/usr/bin/env bash\nexit 0\n")
        sleep.chmod(0o755)
        env = dict(self.env, PATH=f"{bin_dir}:{self.env['PATH']}", EVENTS=str(events))
        result = subprocess.run(["sh", IMAGES / "cleanup.sh"], env=env, capture_output=True, text=True, timeout=20)
        self.assertNotEqual(0, result.returncode)
        self.assertNotIn("uninstall.sh", events.read_text())

    def test_cleanup_retry_uses_persistent_ownership_label(self):
        cleanup = (IMAGES / "cleanup.sh").read_text()
        self.assertNotIn('{"|}{"\\n"}{end}', cleanup)
        bin_dir = self.root / "cleanup-retry"
        bin_dir.mkdir()
        events = self.root / "cleanup-retry-events"
        kubectl = bin_dir / "kubectl"
        kubectl.write_text('''#!/usr/bin/env bash
printf '%s\\n' "$*" >> "$EVENTS"
case "$*" in
  *".metadata.deletionTimestamp"*) : ;;
  *"get ds ovs-ovn --ignore-not-found"*) : ;;
  *"containerStatuses"*) printf 'ovs-vswitchd|2026-01-01T00:00:00Z\\novsdb-server|2026-01-01T00:00:00Z\\n' ;;
  *".spec.nodeName"*) echo worker ;;
  *"get pod -n kube-system -l app=ovs,kube-ovn.io/cleanup=ovs-ovn -o jsonpath="*)
    echo 'owned|Running|' ;;
  *"get pod -n kube-system -l app=ovs -o jsonpath="*)
    printf '%s\\n' 'owned|Running|,' 'unrelated|Running|,' ;;
  *"get controllerrevision -n kube-system -l kube-ovn.io/cleanup=ovs-ovn -o jsonpath="*)
    echo owned-revision ;;
  *"get controllerrevision -n kube-system -o jsonpath="*)
    printf '%s\\n' 'owned-revision|' 'unrelated-revision|' ;;
  *"get pod owned -o jsonpath="*) printf 'ovs-vswitchd\\novsdb-server\\novn-controller\\n' ;;
esac
exit 0
''')
        kubectl.chmod(0o755)
        sleep = bin_dir / "sleep"
        sleep.write_text("#!/usr/bin/env bash\nexit 0\n")
        sleep.chmod(0o755)
        env = dict(self.env, PATH=f"{bin_dir}:{self.env['PATH']}", EVENTS=str(events))
        subprocess.run(["sh", IMAGES / "cleanup.sh"], env=env, check=True,
                       capture_output=True, text=True, timeout=20)
        calls = events.read_text()
        self.assertIn("-c ovs-vswitchd -- bash -c", calls)
        self.assertIn("delete --ignore-not-found -n kube-system controllerrevision owned-revision", calls)
        self.assertNotIn("unrelated", calls)

    def test_cleanup_discovers_replacement_created_while_orphaning(self):
        bin_dir = self.root / "cleanup-replacement"
        bin_dir.mkdir()
        events = self.root / "cleanup-replacement-events"
        kubectl = bin_dir / "kubectl"
        kubectl.write_text('''#!/usr/bin/env bash
printf '%s\\n' "$*" >> "$EVENTS"
case "$*" in
  *".metadata.deletionTimestamp"*) : ;;
  *"get ds ovs-ovn --ignore-not-found"*) echo ds-uid ;;
  *"containerStatuses"*)
    if [[ "$*" == *" initial "* || "$*" == *" replacement "* || "$*" == *" late-replacement "* ]]; then
      printf 'ovs-vswitchd|2026-01-01T00:00:00Z\\novsdb-server|2026-01-01T00:00:00Z\\n'
    fi ;;
  *".spec.nodeName"*)
    case "$*" in
      *"late-replacement"*) echo worker-c ;;
      *"replacement"*) echo worker-b ;;
      *) echo worker-a ;;
    esac ;;
  *"get pod -n kube-system -l app=ovs,component=network,type=infra -o jsonpath="*)
    if [[ -e "$EVENTS.orphaned" ]]; then
      printf '%s\\n' \
        'initial|Running|revhash|DaemonSet/ovs-ovn/ds-uid,|ovs-vswitchd,ovsdb-server,ovn-controller,' \
        'replacement|Running|revhash||ovs-vswitchd,ovsdb-server,ovn-controller,' \
        'late-replacement|Running|latehash||ovs-vswitchd,ovsdb-server,ovn-controller,' \
        'foreign-owner|Running|revhash|DaemonSet/other/other-uid,|ovs-vswitchd,ovsdb-server,ovn-controller,' \
        'foreign-revision|Running|foreignhash||ovs-vswitchd,ovsdb-server,ovn-controller,'
    fi ;;
  *"get pod -n kube-system -l app=ovs,kube-ovn.io/cleanup=ovs-ovn -o jsonpath="*) : ;;
  *"get pod -n kube-system -l app=ovs -o jsonpath="*)
    if [[ -e "$EVENTS.orphaned" ]]; then
      printf '%s\\n' 'initial|Running|DaemonSet/ovs-ovn/ds-uid,' 'replacement|Running|DaemonSet/ovs-ovn/ds-uid,' 'late-replacement|Running|DaemonSet/ovs-ovn/ds-uid,'
    else
      echo 'initial|Running|DaemonSet/ovs-ovn/ds-uid,'
    fi ;;
  *"get controllerrevision -n kube-system -l kube-ovn.io/cleanup=ovs-ovn -o jsonpath="*) : ;;
  *"get controllerrevision -n kube-system -o jsonpath="*)
    echo 'ovs-ovn-revhash|DaemonSet/ovs-ovn/ds-uid,'
    if [[ -e "$EVENTS.orphaned" ]]; then
      echo 'ovs-ovn-latehash||ovs|network|infra|latehash'
      echo 'ovs-ovn-newds|DaemonSet/ovs-ovn/new-owner|ovs|network|infra|newds'
    fi ;;
  *"initial --ignore-not-found -o name"*) echo pod/initial ;;
  *"replacement --ignore-not-found -o name"*) echo pod/replacement ;;
  *"late-replacement --ignore-not-found -o name"*) echo pod/late-replacement ;;
  *"get pod initial -o jsonpath="*|*"get pod replacement -o jsonpath="*|*"get pod late-replacement -o jsonpath="*)
    printf 'ovs-vswitchd\\novsdb-server\\novn-controller\\n' ;;
  *"delete --ignore-not-found -n kube-system ds ovs-ovn --cascade=orphan"*) touch "$EVENTS.orphaned" ;;
esac
exit 0
''')
        kubectl.chmod(0o755)
        sleep = bin_dir / "sleep"
        sleep.write_text("#!/usr/bin/env bash\nexit 0\n")
        sleep.chmod(0o755)
        env = dict(self.env, PATH=f"{bin_dir}:{self.env['PATH']}", EVENTS=str(events))
        subprocess.run(["sh", IMAGES / "cleanup.sh"], env=env, check=True,
                       capture_output=True, text=True, timeout=20)
        calls = events.read_text().splitlines()
        uninstalls = [call for call in calls if "uninstall.sh" in call]
        self.assertEqual(3, len(uninstalls), calls)
        self.assertTrue(any(" replacement -c ovs-vswitchd -- bash -c" in call for call in uninstalls), calls)
        self.assertTrue(any("late-replacement -c ovs-vswitchd -- bash -c" in call for call in uninstalls), calls)
        self.assertFalse(any("foreign-" in call for call in calls), calls)
        self.assertFalse(any("delete" in call and "newds" in call for call in calls), calls)

    def test_cleanup_runs_mixed_node_cleanup_through_split_container_once(self):
        bin_dir = self.root / "cleanup-mixed"
        bin_dir.mkdir()
        events = self.root / "cleanup-mixed-events"
        kubectl = bin_dir / "kubectl"
        kubectl.write_text('''#!/usr/bin/env bash
printf '%s\\n' "$*" >> "$EVENTS"
if [[ "$*" == *"get pod legacy -o jsonpath="* && -e "$EVENTS.legacy-deleted" ]]; then
  exit 1
fi
case "$*" in
  *".metadata.deletionTimestamp"*) : ;;
  *"get ds ovs-ovn --ignore-not-found"*) echo ds-uid ;;
  *"containerStatuses"*)
    if [[ "$*" == *" legacy "* ]]; then
      echo 'openvswitch|2026-01-01T00:00:00Z'
    elif [[ "$*" == *" split "* ]]; then
      printf 'ovs-vswitchd|2026-01-01T00:00:00Z\\novsdb-server|2026-01-01T00:00:00Z\\n'
    fi ;;
  *".spec.nodeName"*) echo worker ;;
  *"get pod -n kube-system -l app=ovs -o jsonpath="*)
    printf '%s\\n' 'legacy|Running|DaemonSet/ovs-ovn/ds-uid,' 'split|Running|DaemonSet/ovs-ovn/ds-uid,' ;;
  *"get controllerrevision -n kube-system -o jsonpath="*) : ;;
  *"get pod legacy -o jsonpath="*) echo openvswitch ;;
  *"get pod split -o jsonpath="*) printf 'ovs-vswitchd\\novsdb-server\\novn-controller\\n' ;;
  *"delete pod -n kube-system legacy --wait=true"*) touch "$EVENTS.legacy-deleted" ;;
esac
exit 0
''')
        kubectl.chmod(0o755)
        sleep = bin_dir / "sleep"
        sleep.write_text("#!/usr/bin/env bash\nexit 0\n")
        sleep.chmod(0o755)
        env = dict(self.env, PATH=f"{bin_dir}:{self.env['PATH']}", EVENTS=str(events))
        subprocess.run(["sh", IMAGES / "cleanup.sh"], env=env, check=True, capture_output=True, text=True, timeout=20)
        calls = events.read_text().splitlines()
        uninstalls = [line for line in calls if "uninstall.sh" in line]
        self.assertEqual(1, len(uninstalls), calls)
        self.assertIn("split -c ovs-vswitchd -- bash -c", uninstalls[0])
        self.assertLess(
            calls.index(uninstalls[0]),
            calls.index("delete pod -n kube-system legacy --wait=true"),
        )

    def test_bounded_uninstall_executes_ovs_vsctl_and_fails_on_timeout(self):
        cleanup = (IMAGES / "cleanup.sh").read_text()
        start = cleanup.index("  bounded_uninstall='") + len("  bounded_uninstall='")
        end = cleanup.index("'\n  if [ \"$cleanup_component\"", start)
        wrapper = cleanup[start:end]

        bin_dir = self.root / "bounded-uninstall-bin"
        bin_dir.mkdir()
        executed = self.root / "bounded-uninstall-executed"
        ovs_vsctl = bin_dir / "ovs-vsctl"
        ovs_vsctl.write_text(f"#!/usr/bin/env bash\ntouch {executed}\n")
        ovs_vsctl.chmod(0o755)
        command = wrapper.replace("bash /kube-ovn/uninstall.sh", "bash -c 'ovs-vsctl --version'")
        env = dict(self.env, PATH=f"{bin_dir}:{self.env['PATH']}")
        success = subprocess.run(["bash", "-c", command], env=env,
                                 capture_output=True, text=True, timeout=10)
        self.assertEqual(0, success.returncode, success.stderr)
        self.assertTrue(executed.exists(), "bounded wrapper must execute the real ovs-vsctl")

        timeout = bin_dir / "timeout"
        timeout.write_text("#!/usr/bin/env bash\nexit 124\n")
        timeout.chmod(0o755)
        failed = subprocess.run(["bash", "-c", command], env=env,
                                capture_output=True, text=True, timeout=10)
        self.assertNotEqual(0, failed.returncode,
                            "a timed-out ovs-vsctl call must fail cleanup")

    def test_cleanup_rollback_preserves_untouched_nodes(self):
        bin_dir = self.root / "cleanup-rollback-scope"
        bin_dir.mkdir()
        events = self.root / "cleanup-rollback-scope-events"
        kubectl = bin_dir / "kubectl"
        kubectl.write_text('''#!/usr/bin/env bash
printf '%s\\n' "$*" >> "$EVENTS"
case "$*" in
  *".metadata.deletionTimestamp"*) : ;;
  *"uninstall.sh"*) exit 1 ;;
  *"containerStatuses"*) printf 'ovs-vswitchd|2026-01-01T00:00:00Z\\novsdb-server|2026-01-01T00:00:00Z\\n' ;;
  *"get ds ovs-ovn --ignore-not-found"*) echo ds-uid ;;
  *".spec.nodeName"*) [[ "$*" == *" failed "* ]] && echo node-a || echo node-b ;;
  *"get pod failed -o jsonpath="*|*"get pod untouched -o jsonpath="*) printf 'ovs-vswitchd\\novsdb-server\\novn-controller\\n' ;;
  *"get pod -n kube-system -l app=ovs -o jsonpath="*)
    printf '%s\\n' 'failed|Running|DaemonSet/ovs-ovn/ds-uid,' 'untouched|Running|DaemonSet/ovs-ovn/ds-uid,' ;;
  *"get controllerrevision -n kube-system -o jsonpath="*) : ;;
  *"uninstalling ]; then echo present; else echo absent; fi"*)
    [[ "$*" == *" failed "* ]] && echo present || echo absent ;;
  *"-c ovs-vswitchd -- rm -f /run/kube-ovn-ovs-startup/uninstalling"*)
    [[ "$*" == *" failed "* ]] && exit 1
    ;;
esac
exit 0
''')
        kubectl.chmod(0o755)
        sleep = bin_dir / "sleep"
        sleep.write_text("#!/usr/bin/env bash\nexit 0\n")
        sleep.chmod(0o755)
        env = dict(self.env, PATH=f"{bin_dir}:{self.env['PATH']}", EVENTS=str(events))
        result = subprocess.run(["sh", IMAGES / "cleanup.sh"], env=env,
                                capture_output=True, text=True, timeout=20)
        self.assertNotEqual(0, result.returncode)
        calls = events.read_text().splitlines()
        self.assertFalse(any("delete pod -n kube-system failed" in call for call in calls), calls)
        self.assertFalse(any("delete pod -n kube-system untouched" in call for call in calls), calls)
        self.assertIn("preserving suspended Pods so cleanup can be retried", result.stderr)

    def test_cleanup_tracks_candidate_before_exec_response(self):
        bin_dir = self.root / "cleanup-ambiguous-mark"
        bin_dir.mkdir()
        events = self.root / "cleanup-ambiguous-mark-events"
        kubectl = bin_dir / "kubectl"
        kubectl.write_text('''#!/usr/bin/env bash
printf '%s\\n' "$*" >> "$EVENTS"
case "$*" in
  *".metadata.deletionTimestamp"*) : ;;
  *"get ds ovs-ovn --ignore-not-found"*) echo ds-uid ;;
  *"containerStatuses"*) printf 'ovs-vswitchd|2026-01-01T00:00:00Z\\novsdb-server|2026-01-01T00:00:00Z\\n' ;;
  *".spec.nodeName"*) echo worker ;;
  *"get pod candidate -o jsonpath="*) printf 'ovs-vswitchd\\novsdb-server\\novn-controller\\n' ;;
  *"get pod -n kube-system -l app=ovs -o jsonpath="*) echo 'candidate|Running|DaemonSet/ovs-ovn/ds-uid,' ;;
  *"get controllerrevision -n kube-system -o jsonpath="*) : ;;
  *"-c ovs-vswitchd -- touch /run/kube-ovn-ovs-startup/uninstalling"*) exit 1 ;;
esac
exit 0
''')
        kubectl.chmod(0o755)
        sleep = bin_dir / "sleep"
        sleep.write_text("#!/usr/bin/env bash\nexit 0\n")
        sleep.chmod(0o755)
        env = dict(self.env, PATH=f"{bin_dir}:{self.env['PATH']}", EVENTS=str(events))
        result = subprocess.run(["sh", IMAGES / "cleanup.sh"], env=env,
                                capture_output=True, text=True, timeout=20)
        self.assertNotEqual(0, result.returncode)
        calls = events.read_text().splitlines()
        touch = next(i for i, call in enumerate(calls)
                     if "-c ovs-vswitchd -- touch /run/kube-ovn-ovs-startup/uninstalling" in call)
        rollback = next(i for i, call in enumerate(calls)
                        if "-c ovs-vswitchd -- rm -f /run/kube-ovn-ovs-startup/uninstalling" in call)
        self.assertLess(touch, rollback)

    def test_legacy_startup_dispatches_to_compatible_entrypoint(self):
        bin_dir = self.root / "legacy-startup-bin"
        bin_dir.mkdir()
        entrypoint = bin_dir / "start-ovs.sh"
        entrypoint.write_text((IMAGES / "start-ovs.sh").read_text())
        events = self.root / "legacy-startup-events"
        legacy = bin_dir / "start-ovs-legacy.sh"
        legacy.write_text('''#!/usr/bin/env bash
printf '%s\\n' "$#" > "$EVENTS"
printf '%s' "$*" >> "$EVENTS"
''')
        legacy.chmod(0o755)
        env = dict(self.env, EVENTS=str(events))
        subprocess.run(["bash", entrypoint], env=env, check=True,
                       capture_output=True, text=True, timeout=10)
        self.assertEqual("0", events.read_text().strip())

    def test_ovs_service_account_can_read_rollout_state(self):
        def assert_rbac(documents, source):
            roles = [doc for doc in documents if doc and doc.get("kind") == "ClusterRole" and
                     doc.get("metadata", {}).get("name") == "system:ovn-ovs"]
            self.assertTrue(roles, source)
            rules = [rule for role in roles for rule in role.get("rules", [])]

            def allows(group, resource, verb):
                return any(group in rule.get("apiGroups", []) and
                           resource in rule.get("resources", []) and
                           verb in rule.get("verbs", []) for rule in rules)

            for verb in ("get", "list"):
                self.assertTrue(allows("", "pods", verb), f"{source}: pods {verb}")
            self.assertTrue(allows("apps", "daemonsets", "get"), f"{source}: daemonsets get")
            self.assertTrue(allows("apps", "controllerrevisions", "get"), f"{source}: revisions get")
            self.assertTrue(allows("apps", "controllerrevisions", "list"), f"{source}: revisions list")

        root = IMAGES.parents[1]
        for chart in ("kube-ovn", "kube-ovn-v2"):
            rendered = subprocess.check_output([
                "helm", "template", "rbac-test", str(root / "charts" / chart),
            ], text=True, stderr=subprocess.DEVNULL)
            assert_rbac(list(yaml.safe_load_all(rendered)), chart)

        installer = (IMAGES / "install.sh").read_text()
        marker = "cat <<EOF > ovn-ovs-sa.yaml\n"
        role_yaml = installer.split(marker, 1)[1].split("\nEOF\n", 1)[0]
        assert_rbac(list(yaml.safe_load_all(role_yaml)), "installer")

        for readme in ("README.md.gotmpl", "README.md"):
            text = (root / "charts" / "kube-ovn-v2" / readme).read_text()
            section = text.split("#### 5. ovs-ovn", 1)[1].split("#### 6.", 1)[0]
            self.assertLess(
                section.index("-s templates/rbac/ovn-CR.yaml"),
                section.index("-s templates/ovs-ovn/ovs-ovn-daemonset.yaml"),
                f"{readme} must update ovn-ovs RBAC before applying split Pods",
            )

    def test_pre_upgrade_hook_selects_available_ovs_container_without_image_script(self):
        root = IMAGES.parents[1]
        rendered = subprocess.check_output([
            "helm", "template", "upgrade-test", str(root / "charts" / "kube-ovn-v2"),
            "--set", "ovsOvn.upgrade.enabled=true",
            "--show-only", "templates/hooks/pre-upgrade-ovs-ovn.yaml",
        ], text=True, stderr=subprocess.DEVNULL)
        job = next(item for item in yaml.safe_load_all(rendered)
                   if item and item.get("kind") == "Job")
        command = job["spec"]["template"]["spec"]["containers"][0]["command"][-1]
        self.assertNotIn("/kube-ovn/pre-upgrade-ovs.sh", command)
        self.assertIn("for candidate in ovs-vswitchd ovsdb-server openvswitch", command)
        self.assertIn('exec "${pod}" -c "${container}"', command)
        self.assertIn("--no-wait set Open_vSwitch", command)
        self.assertIn("get Open_vSwitch . external-ids:ovn-match-northd-version", command)
        self.assertIn('for container in "${candidates[@]}"', command)

        legacy = (root / "charts" / "kube-ovn" / "templates" /
                  "pre-upgrade-ovs-ovn.yaml").read_text()
        self.assertNotIn("bash /kube-ovn/pre-upgrade-ovs.sh", legacy)
        self.assertIn("for candidate in ovs-vswitchd ovsdb-server openvswitch", legacy)
        self.assertIn('for container in "${candidates[@]}"', legacy)

        hook_bin = self.root / "hook-bin"
        hook_bin.mkdir()
        kubectl = hook_bin / "kubectl"
        kubectl.write_text("#!/usr/bin/env bash\necho forbidden >&2\nexit 1\n")
        kubectl.chmod(0o755)
        log_file = self.root / "pre-upgrade-hook.log"
        command = command.replace("/var/log/kube-ovn/pre-upgrade-ovs.log", str(log_file))
        env = dict(self.env, PATH=f"{hook_bin}:{self.env['PATH']}", POD_NAMESPACE="kube-system")
        failed = subprocess.run(["bash", "-eo", "pipefail", "-c", command], env=env,
                                capture_output=True, text=True, timeout=10)
        self.assertNotEqual(0, failed.returncode)
        self.assertIn("failed to list ovs-ovn pods", failed.stdout + failed.stderr)

        kubectl.write_text("#!/usr/bin/env bash\nexit 0\n")
        kubectl.chmod(0o755)
        empty = subprocess.run(["bash", "-eo", "pipefail", "-c", command], env=env,
                               capture_output=True, text=True, timeout=10)
        self.assertEqual(0, empty.returncode, empty.stderr)
        self.assertIn("no ovs-ovn pods found", empty.stdout)

        hook_events = self.root / "pre-upgrade-hook-events"
        kubectl.write_text('''#!/usr/bin/env bash
case "$*" in
  *"get pod -l app=ovs"*) printf 'gone-pod|worker|\\npending-pod|worker|\\nlegacy-pod|worker|\\n' ;;
  *"get pod gone-pod"*) : ;;
  *"get pod pending-pod"*"containerStatuses"*) : ;;
  *"get pod pending-pod"*) printf 'ovs-vswitchd\\novsdb-server\\novn-controller\\n' ;;
  *"get pod legacy-pod"*"containerStatuses"*) printf 'openvswitch|2026-01-01T00:00:00Z\\n' ;;
  *"get pod legacy-pod"*) printf 'openvswitch\\n' ;;
  *"get Open_vSwitch . external-ids:ovn-match-northd-version"*) echo true ;;
  *" exec "*) printf '%s\\n' "$*" >> "$EVENTS" ;;
esac
''')
        kubectl.chmod(0o755)
        env["EVENTS"] = str(hook_events)
        mixed = subprocess.run(["bash", "-eo", "pipefail", "-c", command], env=env,
                               capture_output=True, text=True, timeout=10)
        self.assertEqual(0, mixed.returncode, mixed.stdout + mixed.stderr)
        calls = hook_events.read_text()
        self.assertIn("legacy-pod -c openvswitch -- ovs-vsctl --timeout=10 --no-wait set", calls)
        self.assertNotIn("pending-pod -c", calls)

        kubectl.write_text('''#!/usr/bin/env bash
case "$*" in
  *"get pod -l app=ovs"*) echo 'terminating-pod|worker|2026-01-01T00:00:00Z' ;;
  *) exit 1 ;;
esac
''')
        kubectl.chmod(0o755)
        terminating = subprocess.run(["bash", "-eo", "pipefail", "-c", command], env=env,
                                     capture_output=True, text=True, timeout=10)
        self.assertNotEqual(0, terminating.returncode)
        self.assertIn("all terminating", terminating.stdout + terminating.stderr)

    def test_legacy_compatibility_probe_requires_current_container_ownership(self):
        root = IMAGES.parents[1]
        real_readlink = shutil.which("readlink")
        self.stub("readlink", f'''
case "$1" in
  /proc/self/ns/mnt) echo self-instance ;;
  *) exec {real_readlink} "$@" ;;
esac
''')
        self.stub("cat", '''
case "$1" in
  /proc/self/cgroup) echo self-cgroup ;;
  /proc/111/cgroup) echo "${CGROUP_111:-self-cgroup}" ;;
  /proc/222/cgroup) echo "${CGROUP_222:-self-cgroup}" ;;
  /proc/333/cgroup) echo "${CGROUP_333:-self-cgroup}" ;;
  *) exec /bin/cat "$@" ;;
esac
''')
        self.stub("kubectl", '''
case "$*" in
  *".metadata.deletionTimestamp"*) : ;;
  *".metadata.ownerReferences[0].name"*) echo 'oldhash|ovs-ovn|ds-uid' ;;
  *"get controllerrevision -o"*)
    echo 'ovs-ovn-oldhash|ds-uid|4'
    echo "ovs-ovn-newhash|ds-uid|${LATEST_REVISION:-4}"
    ;;
  *) exit 1 ;;
esac
''')
        healthcheck = self.root / "legacy-healthcheck"
        healthcheck.write_text("#!/usr/bin/env bash\nexit 0\n")
        healthcheck.chmod(0o755)
        for chart in ("kube-ovn", "kube-ovn-v2"):
            with self.subTest(chart=chart):
                rendered = subprocess.check_output([
                    "helm", "template", "probe-test", str(root / "charts" / chart),
                ], text=True, stderr=subprocess.DEVNULL)
                documents = [item for item in yaml.safe_load_all(rendered) if item]
                ovs = next(item for item in documents if item.get("kind") == "DaemonSet" and
                           item["metadata"]["name"] == "ovs-ovn")
                init_command = next(item for item in ovs["spec"]["template"]["spec"]["initContainers"]
                                    if item["name"] == "hostpath-init")["command"][2]
                start_marker = "cat <<'OVS_PROBE_EOF' > /run/kube-ovn-ovs-startup/ovs-probe.sh\n"
                script = init_command.split(start_marker, 1)[1].split("\nOVS_PROBE_EOF", 1)[0]
                script = script.replace("/kube-ovn/start-ovs-legacy.sh", str(self.root / "no-legacy-entrypoint"))
                script = script.replace("/kube-ovn/ovs-healthcheck.sh", str(healthcheck))
                marker = self.root / f"legacy-owner-ready-{chart}"
                script = script.replace("/run/kube-ovn-ovs-startup/legacy-owner-ready", str(marker))
                replacements = {}
                for pid, original in (
                    (111, "/var/run/openvswitch/ovsdb-server.pid"),
                    (222, "/var/run/openvswitch/ovs-vswitchd.pid"),
                    (333, "/var/run/ovn/ovn-controller.pid"),
                ):
                    pid_file = self.root / f"probe-{pid}.pid"
                    pid_file.write_text(f"{pid}\n")
                    replacements[original] = str(pid_file)
                for original, replacement in replacements.items():
                    script = script.replace(original, replacement)
                probe = self.root / f"legacy-probe-{chart}.sh"
                probe.write_text(script)
                probe.chmod(0o755)
                marker.write_text("stale-instance")
                env = dict(self.env, CURRENT_REVISION="4", LATEST_REVISION="4")
                foreign = subprocess.run(["bash", probe, "readiness"],
                                         env=dict(env, CGROUP_222="foreign-cgroup"),
                                         capture_output=True, text=True, timeout=10)
                self.assertNotEqual(0, foreign.returncode)
                owned = subprocess.run(["bash", probe, "readiness"], env=env,
                                       capture_output=True, text=True, timeout=10)
                self.assertEqual(0, owned.returncode, owned.stderr)
                self.assertEqual("self-instance", marker.read_text())
                superseded = subprocess.run(["bash", probe, "readiness"],
                                            env=dict(env, CGROUP_222="foreign-cgroup", LATEST_REVISION="5"),
                                            capture_output=True, text=True, timeout=10)
                self.assertNotEqual(0, superseded.returncode,
                                    "a superseded legacy Pod must not advertise Ready without ownership")
                returning = subprocess.run(["bash", probe, "readiness"],
                                           env=dict(env, CGROUP_222="foreign-cgroup", LATEST_REVISION="4"),
                                           capture_output=True, text=True, timeout=10)
                self.assertNotEqual(0, returning.returncode)
                restart = subprocess.run(["bash", probe, "liveness"],
                                         env=dict(env, CGROUP_222="foreign-cgroup", LATEST_REVISION="4"),
                                         capture_output=True, text=True, timeout=10)
                self.assertNotEqual(0, restart.returncode)
                standby_live = subprocess.run(["bash", probe, "liveness"],
                                              env=dict(env, CGROUP_222="foreign-cgroup", LATEST_REVISION="5"),
                                              capture_output=True, text=True, timeout=10)
                self.assertEqual(0, standby_live.returncode, standby_live.stderr)

    def test_cleanup_preserves_suspended_pods_after_orphaning(self):
        bin_dir = self.root / "cleanup-rollback"
        bin_dir.mkdir()
        events = self.root / "cleanup-rollback-events"
        kubectl = bin_dir / "kubectl"
        kubectl.write_text('''#!/usr/bin/env bash
printf '%s\\n' "$*" >> "$EVENTS"
case "$*" in
  *".metadata.deletionTimestamp"*) : ;;
  *"uninstall.sh"*) exit 1 ;;
  *"containerStatuses"*) printf 'ovs-vswitchd|2026-01-01T00:00:00Z\\novsdb-server|2026-01-01T00:00:00Z\\n' ;;
  *"get ds ovs-ovn --ignore-not-found"*) echo ds-uid ;;
  *".spec.nodeName"*) echo worker ;;
  *"get pod split -o jsonpath="*) printf 'ovs-vswitchd\\novsdb-server\\novn-controller\\n' ;;
  *"get pod -n kube-system -l app=ovs -o jsonpath="*) echo 'split|Running|DaemonSet/ovs-ovn/ds-uid,' ;;
  *"get controllerrevision -n kube-system -o jsonpath="*) : ;;
  *"uninstalling ]; then echo present; else echo absent; fi"*) echo present ;;
  *"-c ovs-vswitchd -- rm -f /run/kube-ovn-ovs-startup/uninstalling"*) exit 1 ;;
esac
exit 0
''')
        kubectl.chmod(0o755)
        sleep = bin_dir / "sleep"
        sleep.write_text("#!/usr/bin/env bash\nexit 0\n")
        sleep.chmod(0o755)
        env = dict(self.env, PATH=f"{bin_dir}:{self.env['PATH']}", EVENTS=str(events))
        result = subprocess.run(["sh", IMAGES / "cleanup.sh"], env=env,
                                capture_output=True, text=True, timeout=20)
        self.assertNotEqual(0, result.returncode)
        calls = events.read_text().splitlines()
        self.assertFalse(any("delete pod -n kube-system split" in call for call in calls), calls)
        self.assertIn("preserving suspended Pods so cleanup can be retried", result.stderr)

    def test_cleanup_replaces_stuck_pod_while_daemonset_still_owns_nodes(self):
        bin_dir = self.root / "cleanup-owner-present"
        bin_dir.mkdir()
        events = self.root / "cleanup-owner-present-events"
        kubectl = bin_dir / "kubectl"
        kubectl.write_text('''#!/usr/bin/env bash
printf '%s\\n' "$*" >> "$EVENTS"
case "$*" in
  *".metadata.deletionTimestamp"*) echo 'ds-uid|' ;;
  *"containerStatuses"*) printf 'ovs-vswitchd|2026-01-01T00:00:00Z\\novsdb-server|2026-01-01T00:00:00Z\\n' ;;
  *"get ds ovs-ovn --ignore-not-found"*) echo ds-uid ;;
  *"delete --ignore-not-found -n kube-system ds ovs-ovn --cascade=orphan"*) exit 1 ;;
  *"get pod stuck -o jsonpath="*) printf 'ovs-vswitchd\\novsdb-server\\novn-controller\\n' ;;
  *"get pod -n kube-system -l app=ovs -o jsonpath="*) echo 'stuck|Running|DaemonSet/ovs-ovn/ds-uid,' ;;
  *"get controllerrevision -n kube-system -o jsonpath="*) : ;;
  *"uninstalling ]; then echo present; else echo absent; fi"*) echo present ;;
  *"-c ovs-vswitchd -- rm -f /run/kube-ovn-ovs-startup/uninstalling"*) exit 1 ;;
esac
exit 0
''')
        kubectl.chmod(0o755)
        sleep = bin_dir / "sleep"
        sleep.write_text("#!/usr/bin/env bash\nexit 0\n")
        sleep.chmod(0o755)
        env = dict(self.env, PATH=f"{bin_dir}:{self.env['PATH']}", EVENTS=str(events))
        result = subprocess.run(["sh", IMAGES / "cleanup.sh"], env=env,
                                capture_output=True, text=True, timeout=20)
        self.assertNotEqual(0, result.returncode)
        calls = events.read_text().splitlines()
        self.assertIn("delete pod -n kube-system stuck --ignore-not-found --wait=false", calls)
        self.assertIn("deleting only Pods with a confirmed uninstall marker", result.stderr)

    def test_cleanup_preserves_pods_when_orphan_delete_response_is_lost(self):
        bin_dir = self.root / "cleanup-lost-orphan-response"
        bin_dir.mkdir()
        events = self.root / "cleanup-lost-orphan-response-events"
        kubectl = bin_dir / "kubectl"
        kubectl.write_text('''#!/usr/bin/env bash
printf '%s\\n' "$*" >> "$EVENTS"
case "$*" in
  *".metadata.deletionTimestamp"*) : ;;
  *"containerStatuses"*) printf 'ovs-vswitchd|2026-01-01T00:00:00Z\\novsdb-server|2026-01-01T00:00:00Z\\n' ;;
  *"get ds ovs-ovn --ignore-not-found"*) echo ds-uid ;;
  *"delete --ignore-not-found -n kube-system ds ovs-ovn --cascade=orphan"*) exit 1 ;;
  *"get pod lost -o jsonpath="*) printf 'ovs-vswitchd\\novsdb-server\\novn-controller\\n' ;;
  *"get pod -n kube-system -l app=ovs -o jsonpath="*) echo 'lost|Running|DaemonSet/ovs-ovn/ds-uid,' ;;
  *"get controllerrevision -n kube-system -o jsonpath="*) : ;;
  *"uninstalling ]; then echo present; else echo absent; fi"*) echo present ;;
  *"-c ovs-vswitchd -- rm -f /run/kube-ovn-ovs-startup/uninstalling"*) exit 1 ;;
esac
exit 0
''')
        kubectl.chmod(0o755)
        sleep = bin_dir / "sleep"
        sleep.write_text("#!/usr/bin/env bash\nexit 0\n")
        sleep.chmod(0o755)
        env = dict(self.env, PATH=f"{bin_dir}:{self.env['PATH']}", EVENTS=str(events))
        result = subprocess.run(["sh", IMAGES / "cleanup.sh"], env=env,
                                capture_output=True, text=True, timeout=20)
        self.assertNotEqual(0, result.returncode)
        calls = events.read_text().splitlines()
        self.assertFalse(any("delete pod -n kube-system lost" in call for call in calls), calls)
        self.assertIn("preserving suspended Pods so cleanup can be retried", result.stderr)

    def test_cleanup_uses_running_container_from_pending_pod(self):
        bin_dir = self.root / "cleanup-pending-partial"
        bin_dir.mkdir()
        events = self.root / "cleanup-pending-partial-events"
        kubectl = bin_dir / "kubectl"
        kubectl.write_text('''#!/usr/bin/env bash
printf '%s\\n' "$*" >> "$EVENTS"
case "$*" in
  *".metadata.deletionTimestamp"*) : ;;
  *"get ds ovs-ovn --ignore-not-found"*) echo ds-uid ;;
  *"get pod -n kube-system -l app=ovs -o jsonpath="*) echo 'partial|Pending|DaemonSet/ovs-ovn/ds-uid,' ;;
  *"get controllerrevision -n kube-system -o jsonpath="*) : ;;
  *".spec.nodeName"*) echo worker ;;
  *"containerStatuses"*) printf 'ovsdb-server|2026-01-01T00:00:00Z\\novs-vswitchd|2026-01-01T00:00:00Z\\n' ;;
  *"get pod partial -o jsonpath="*) printf 'ovs-vswitchd\\novsdb-server\\novn-controller\\n' ;;
esac
exit 0
''')
        kubectl.chmod(0o755)
        sleep = bin_dir / "sleep"
        sleep.write_text("#!/usr/bin/env bash\nexit 0\n")
        sleep.chmod(0o755)
        env = dict(self.env, PATH=f"{bin_dir}:{self.env['PATH']}", EVENTS=str(events))
        subprocess.run(["sh", IMAGES / "cleanup.sh"], env=env, check=True,
                       capture_output=True, text=True, timeout=20)
        calls = events.read_text().splitlines()
        self.assertTrue(any("exec -n kube-system partial -c ovs-vswitchd -- bash -c" in call for call in calls), calls)

    def test_cleanup_uses_running_database_container_from_running_pod(self):
        bin_dir = self.root / "cleanup-running-database-only"
        bin_dir.mkdir()
        events = self.root / "cleanup-running-database-only-events"
        kubectl = bin_dir / "kubectl"
        kubectl.write_text('''#!/usr/bin/env bash
printf '%s\\n' "$*" >> "$EVENTS"
case "$*" in
  *".metadata.deletionTimestamp"*) : ;;
  *"get ds ovs-ovn --ignore-not-found"*) echo ds-uid ;;
  *"containerStatuses"*) echo 'ovsdb-server|2026-01-01T00:00:00Z' ;;
  *"get pod -n kube-system -l app=ovs -o jsonpath="*) echo 'broken|Running|DaemonSet/ovs-ovn/ds-uid,' ;;
  *"get controllerrevision -n kube-system -o jsonpath="*) : ;;
  *".spec.nodeName"*) echo worker ;;
  *"get pod broken -o jsonpath="*) printf 'ovs-vswitchd\\novsdb-server\\novn-controller\\n' ;;
esac
exit 0
''')
        kubectl.chmod(0o755)
        sleep = bin_dir / "sleep"
        sleep.write_text("#!/usr/bin/env bash\nexit 0\n")
        sleep.chmod(0o755)
        env = dict(self.env, PATH=f"{bin_dir}:{self.env['PATH']}", EVENTS=str(events))
        subprocess.run(["sh", IMAGES / "cleanup.sh"], env=env, check=True,
                       capture_output=True, text=True, timeout=20)
        calls = events.read_text().splitlines()
        self.assertIn("exec -n kube-system broken -c ovsdb-server -- touch /run/kube-ovn-ovs-startup/uninstalling", calls)
        self.assertTrue(any("exec -n kube-system broken -c ovsdb-server -- bash -c" in call for call in calls), calls)
        self.assertFalse(any("-c ovs-vswitchd" in call for call in calls), calls)

    def test_cleanup_rollback_uses_the_same_running_fallback_container(self):
        bin_dir = self.root / "cleanup-rollback-database-fallback"
        bin_dir.mkdir()
        events = self.root / "cleanup-rollback-database-fallback-events"
        kubectl = bin_dir / "kubectl"
        kubectl.write_text('''#!/usr/bin/env bash
printf '%s\\n' "$*" >> "$EVENTS"
case "$*" in
  *".metadata.deletionTimestamp"*) : ;;
  *"uninstall.sh"*) exit 1 ;;
  *"containerStatuses"*) echo 'ovsdb-server|2026-01-01T00:00:00Z' ;;
  *"get ds ovs-ovn --ignore-not-found"*) echo ds-uid ;;
  *"get pod -n kube-system -l app=ovs -o jsonpath="*) echo 'fallback|Running|DaemonSet/ovs-ovn/ds-uid,' ;;
  *"get controllerrevision -n kube-system -o jsonpath="*) : ;;
  *".spec.nodeName"*) echo worker ;;
  *"get pod fallback -o jsonpath="*) printf 'ovs-vswitchd\\novsdb-server\\novn-controller\\n' ;;
  *"-c ovsdb-server -- rm -f /run/kube-ovn-ovs-startup/uninstalling"*) exit 1 ;;
  *"uninstalling ]; then echo present; else echo absent; fi"*) echo present ;;
esac
exit 0
''')
        kubectl.chmod(0o755)
        sleep = bin_dir / "sleep"
        sleep.write_text("#!/usr/bin/env bash\nexit 0\n")
        sleep.chmod(0o755)
        env = dict(self.env, PATH=f"{bin_dir}:{self.env['PATH']}", EVENTS=str(events))
        result = subprocess.run(["sh", IMAGES / "cleanup.sh"], env=env,
                                capture_output=True, text=True, timeout=20)
        self.assertNotEqual(0, result.returncode)
        calls = events.read_text().splitlines()
        self.assertIn("--request-timeout=5s exec -n kube-system fallback -c ovsdb-server -- rm -f /run/kube-ovn-ovs-startup/uninstalling", calls)
        self.assertFalse(any("-c ovs-vswitchd" in call for call in calls), calls)
        self.assertIn("preserving suspended Pods so cleanup can be retried", result.stderr)

    def test_cleanup_preserves_node_without_running_cleanup_container(self):
        bin_dir = self.root / "cleanup-pending-no-container"
        bin_dir.mkdir()
        events = self.root / "cleanup-pending-no-container-events"
        kubectl = bin_dir / "kubectl"
        kubectl.write_text('''#!/usr/bin/env bash
printf '%s\\n' "$*" >> "$EVENTS"
case "$*" in
  *".metadata.deletionTimestamp"*) : ;;
  *"get ds ovs-ovn --ignore-not-found"*) echo ds-uid ;;
  *"get pod -n kube-system -l app=ovs -o jsonpath="*) echo 'partial|Pending|DaemonSet/ovs-ovn/ds-uid,' ;;
  *"get controllerrevision -n kube-system -o jsonpath="*) : ;;
  *".spec.nodeName"*) echo worker ;;
  *"containerStatuses"*) printf 'ovn-controller|\\n' ;;
  *"get pod partial -o jsonpath="*) printf 'ovs-vswitchd\\novsdb-server\\novn-controller\\n' ;;
esac
exit 0
''')
        kubectl.chmod(0o755)
        sleep = bin_dir / "sleep"
        sleep.write_text("#!/usr/bin/env bash\nexit 0\n")
        sleep.chmod(0o755)
        env = dict(self.env, PATH=f"{bin_dir}:{self.env['PATH']}", EVENTS=str(events))
        result = subprocess.run(["sh", IMAGES / "cleanup.sh"], env=env,
                                capture_output=True, text=True, timeout=20)
        self.assertNotEqual(0, result.returncode)
        calls = events.read_text().splitlines()
        self.assertFalse(any("delete pod -n kube-system partial" in call for call in calls), calls)
        self.assertFalse(any("uninstall.sh" in call for call in calls), calls)
        self.assertIn("no running cleanup container found on node worker", result.stderr)

    def test_cleanup_preserves_pods_when_marker_state_is_unknown(self):
        bin_dir = self.root / "cleanup-unknown-marker"
        bin_dir.mkdir()
        events = self.root / "cleanup-unknown-marker-events"
        kubectl = bin_dir / "kubectl"
        kubectl.write_text('''#!/usr/bin/env bash
printf '%s\\n' "$*" >> "$EVENTS"
case "$*" in
  *".metadata.deletionTimestamp"*) : ;;
  *"uninstall.sh"*) exit 1 ;;
  *"containerStatuses"*) printf 'ovs-vswitchd|2026-01-01T00:00:00Z\\novsdb-server|2026-01-01T00:00:00Z\\n' ;;
  *"get ds ovs-ovn --ignore-not-found"*) echo ds-uid ;;
  *".spec.nodeName"*) echo worker ;;
  *"get pod unknown -o jsonpath="*) printf 'ovs-vswitchd\\novsdb-server\\novn-controller\\n' ;;
  *"get pod -n kube-system -l app=ovs -o jsonpath="*) echo 'unknown|Running|DaemonSet/ovs-ovn/ds-uid,' ;;
  *"get controllerrevision -n kube-system -o jsonpath="*) : ;;
  *"uninstalling ]; then echo present; else echo absent; fi"*) exit 1 ;;
  *"-c ovs-vswitchd -- rm -f /run/kube-ovn-ovs-startup/uninstalling"*) exit 1 ;;
esac
exit 0
''')
        kubectl.chmod(0o755)
        sleep = bin_dir / "sleep"
        sleep.write_text("#!/usr/bin/env bash\nexit 0\n")
        sleep.chmod(0o755)
        env = dict(self.env, PATH=f"{bin_dir}:{self.env['PATH']}", EVENTS=str(events))
        result = subprocess.run(["sh", IMAGES / "cleanup.sh"], env=env,
                                capture_output=True, text=True, timeout=20)
        self.assertNotEqual(0, result.returncode)
        calls = events.read_text().splitlines()
        self.assertIn("could not verify whether Pod unknown is suspended; preserving it", result.stderr)
        self.assertFalse(any("delete pod -n kube-system unknown" in call for call in calls), calls)

    def test_cleanup_skips_terminating_executor_during_surge(self):
        bin_dir = self.root / "cleanup-terminating-candidate"
        bin_dir.mkdir()
        events = self.root / "cleanup-terminating-candidate-events"
        kubectl = bin_dir / "kubectl"
        kubectl.write_text('''#!/usr/bin/env bash
printf '%s\\n' "$*" >> "$EVENTS"
case "$*" in
  *".metadata.deletionTimestamp"*)
    if [[ "$*" == *"get pod terminating"* ]]; then
      echo '2026-01-01T00:00:00Z'
    fi ;;
  *"containerStatuses"*) echo 'ovs-vswitchd|2026-01-01T00:00:00Z' ;;
  *"get ds ovs-ovn --ignore-not-found"*) echo ds-uid ;;
  *"get pod -n kube-system -l app=ovs -o jsonpath="*)
    printf 'terminating|Running|DaemonSet/ovs-ovn/ds-uid,\\nhealthy|Running|DaemonSet/ovs-ovn/ds-uid,\\n' ;;
  *"get controllerrevision -n kube-system -o jsonpath="*) : ;;
  *".spec.nodeName"*) echo worker ;;
  *"get pod terminating -o jsonpath="*|*"get pod healthy -o jsonpath="*)
    printf 'ovs-vswitchd\\novsdb-server\\novn-controller\\n' ;;
  *"uninstalling ]; then echo present; else echo absent; fi"*) echo absent ;;
esac
exit 0
''')
        kubectl.chmod(0o755)
        sleep = bin_dir / "sleep"
        sleep.write_text("#!/usr/bin/env bash\nexit 0\n")
        sleep.chmod(0o755)
        env = dict(self.env, PATH=f"{bin_dir}:{self.env['PATH']}", EVENTS=str(events))
        subprocess.run(["sh", IMAGES / "cleanup.sh"], env=env, check=True,
                       capture_output=True, text=True, timeout=20)
        calls = events.read_text().splitlines()
        uninstall = next(index for index, call in enumerate(calls)
                         if "exec -n kube-system healthy -c ovs-vswitchd -- bash -c" in call)
        healthy_deletes = [index for index, call in enumerate(calls)
                           if "delete pod -n kube-system healthy" in call]
        self.assertTrue(all(uninstall < index for index in healthy_deletes), calls)
        self.assertFalse(any("exec -n kube-system terminating" in call and "uninstall.sh" in call
                             for call in calls), calls)

    def test_cleanup_preserves_peers_when_executor_becomes_terminating(self):
        bin_dir = self.root / "cleanup-revalidate-executor"
        bin_dir.mkdir()
        events = self.root / "cleanup-revalidate-executor-events"
        seen = self.root / "cleanup-revalidate-seen"
        kubectl = bin_dir / "kubectl"
        kubectl.write_text('''#!/usr/bin/env bash
printf '%s\\n' "$*" >> "$EVENTS"
case "$*" in
  *".metadata.deletionTimestamp"*)
    if [[ "$*" == *"get pod primary"* ]]; then
      if [[ -e "$SEEN" ]]; then
        echo '2026-01-01T00:00:00Z'
      else
        touch "$SEEN"
      fi
    fi ;;
  *"containerStatuses"*) echo 'ovs-vswitchd|2026-01-01T00:00:00Z' ;;
  *"get ds ovs-ovn --ignore-not-found"*) echo ds-uid ;;
  *"get pod -n kube-system -l app=ovs -o jsonpath="*)
    printf 'primary|Running|DaemonSet/ovs-ovn/ds-uid,\\npeer|Running|DaemonSet/ovs-ovn/ds-uid,\\n' ;;
  *"get controllerrevision -n kube-system -o jsonpath="*) : ;;
  *".spec.nodeName"*) echo worker ;;
  *"get pod primary -o jsonpath="*|*"get pod peer -o jsonpath="*)
    printf 'ovs-vswitchd\\novsdb-server\\novn-controller\\n' ;;
  *"uninstalling ]; then echo present; else echo absent; fi"*) echo absent ;;
esac
exit 0
''')
        kubectl.chmod(0o755)
        sleep = bin_dir / "sleep"
        sleep.write_text("#!/usr/bin/env bash\nexit 0\n")
        sleep.chmod(0o755)
        env = dict(self.env, PATH=f"{bin_dir}:{self.env['PATH']}",
                   EVENTS=str(events), SEEN=str(seen))
        result = subprocess.run(["sh", IMAGES / "cleanup.sh"], env=env,
                                capture_output=True, text=True, timeout=20)
        self.assertNotEqual(0, result.returncode)
        calls = events.read_text().splitlines()
        self.assertIn("cleanup container in Pod primary stopped or became terminating; preserving its OVS Pods", result.stderr)
        self.assertFalse(any("delete pod -n kube-system peer" in call for call in calls), calls)
        self.assertFalse(any("uninstall.sh" in call for call in calls), calls)


if __name__ == "__main__":
    unittest.main()
