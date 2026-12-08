#!/usr/bin/env python3
"""Exercise standalone Central startup with a shared OVN runtime directory."""

from contextlib import ExitStack
import os
from pathlib import Path
import shutil
import socket
import subprocess
import tempfile
import unittest

IMAGES = Path(__file__).resolve().parents[1] / "dist/images"


class CentralRuntimeTest(unittest.TestCase):
    def test_standalone_startup_preserves_node_runtime(self):
        for ssl in ("false", "true"):
            # Keep the paths short for Unix sockets and safe for the shell fixtures.
            with (
                self.subTest(ssl=ssl),
                tempfile.TemporaryDirectory(prefix="ovn-central-", dir="/tmp") as tmp,
                ExitStack() as sockets,
            ):
                db, runtime, binaries = (Path(tmp) / name for name in ("db", "run", "bin"))
                for directory in (db, runtime, binaries):
                    directory.mkdir()

                central_pids = ("ovn-northd.pid", "ovnnb_db.pid", "ovnsb_db.pid")
                central_sockets = ("ovn-northd.101.ctl", "ovnnb_db.ctl", "ovnsb_db.ctl")
                node_pid = runtime / "ovn-controller.pid"
                node_socket = runtime / "ovn-controller.202.ctl"
                node_pid.write_text("202\n")
                for name in central_pids:
                    (runtime / name).write_text("101\n")
                for path in (node_socket, *(runtime / name for name in central_sockets)):
                    listener = sockets.enter_context(socket.socket(socket.AF_UNIX))
                    listener.bind(str(path))

                for name in ("ovn-db-mode.sh", "ovn-db-ssl-options.sh"):
                    if (IMAGES / name).exists():
                        shutil.copyfile(IMAGES / name, binaries / name)
                for name in ("ovn-nbctl", "ovn-sbctl", "ovn-appctl", "kube-ovn-leader-checker"):
                    (binaries / name).symlink_to(shutil.which("true"))
                (binaries / "kube-ovn-tls-reload.sh").write_text("exit 0\n")
                (binaries / "ovs-lib").touch()
                runtime_at_restart = Path(tmp) / "runtime-at-restart"
                ovn_ctl = binaries / "ovn-ctl"
                ovn_ctl.write_text('''#!/usr/bin/env bash
if [[ "${*: -1}" == restart_northd ]]; then
    printf '%s\\n' "$TEST_RUN_DIR"/* > "$TEST_RUNTIME_AT_RESTART"
    touch "$TEST_DB_DIR/ovnnb_db.db" "$TEST_DB_DIR/ovnsb_db.db"
    echo restart_northd
fi
''')
                ovn_ctl.chmod(0o755)

                script = (IMAGES / "start-db.sh").read_text()
                for original, replacement in {
                    "/kube-ovn/": f"{binaries}/",
                    "/usr/share/ovn/scripts/ovn-ctl": str(ovn_ctl),
                    "/usr/share/openvswitch/scripts/ovs-lib": str(binaries / "ovs-lib"),
                    "/etc/ovn": str(db),
                    "/var/run/ovn": str(runtime),
                }.items():
                    script = script.replace(original, replacement)
                env = dict(os.environ, PATH=f"{binaries}:{os.environ['PATH']}", TEST_DB_DIR=str(db),
                           TEST_RUN_DIR=str(runtime), TEST_RUNTIME_AT_RESTART=str(runtime_at_restart),
                           NODE_IPS="", POD_IP="192.0.2.1", ENABLE_SSL=ssl, OVN_CENTRAL_COMPONENT="all")
                result = subprocess.run(["bash", "-s"], input=script, env=env,
                                        capture_output=True, text=True, timeout=10)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertEqual(result.stderr, "")
                self.assertIn("restart_northd", result.stdout)
                self.assertTrue(node_pid.exists(), "Central removed the node controller PID file")
                self.assertEqual(node_pid.read_text(), "202\n")
                self.assertTrue(node_socket.is_socket(), "Central removed the node controller socket")
                self.assertEqual({path.name for path in runtime.iterdir()}, {node_pid.name, node_socket.name})
                self.assertCountEqual(runtime_at_restart.read_text().splitlines(), [str(node_pid), str(node_socket)],
                                      "Only node runtime files should remain when northd restarts")


if __name__ == "__main__":
    unittest.main()
