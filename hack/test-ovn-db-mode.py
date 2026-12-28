#!/usr/bin/env python3
"""Exercise Central and IC database startup and probes with sandboxed stubs."""

import fcntl
import os
import socket
from pathlib import Path
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[1]
STARTUP_STUB = '''#!/usr/bin/env bash
set -euo pipefail
name=${0##*/}
printf '%s %s\\n' "$name" "$*" >> "$COMMAND_LOG"
case "$name" in
    ovn-ctl)
        if [[ "$*" == *restart_northd* ]]; then
            for db in ovnnb_db.db ovnsb_db.db; do
                [[ -e "$TEST_DB_DIR/$db" ]] || echo standalone > "$TEST_DB_DIR/$db"
            done
        fi
        for db in nb sb; do
            if [[ " $* " == *" start_${TEST_DB_COMMAND_PREFIX}${db}_ovsdb "* ]]; then
                if [[ -e "$TEST_RUN_DIR/${TEST_DB_FILE_PREFIX}${db}_db.pid" ]]; then
                    echo "startup saw a stale $db pidfile" >&2
                    exit 76
                fi
                file="$TEST_DB_DIR/${TEST_DB_FILE_PREFIX}${db}_db.db"
                [[ -e "$file" ]] || echo clustered > "$file"
            fi
        done
        if [[ "$*" == stop_northd && "${STOP_BEFORE_RECOVERY:-}" == true ]]; then
            exit 75
        fi ;;
    ovsdb-tool)
        case "$1" in
            db-is-clustered) [[ $(cat "$2") == clustered ]] ;;
            db-is-standalone) [[ $(cat "$2") == standalone ]] ;;
            db-name) [[ "$2" == *ovnnb* ]] && echo OVN_Northbound || echo OVN_Southbound ;;
        esac ;;
    getent) printf '%s %s.cluster.local\\n' 192.0.2.1 "$2" ;;
    ovsdb-client)
        if [[ -n "$TEST_DB_PEER" && "$*" == *":[$TEST_DB_PEER]:"* ]]; then
            printf '[{"rows":[{"cid":["uuid","13323d94-ff07-40b3-a95e-84ace9f5204a"],"leader":%s}]}\n' "$TEST_DB_LEADER"
        fi ;;
    ovn-appctl)
        if [[ "${*: -1}" == version ]]; then
            if [[ "$PREVIOUS_SOCKET_READY" != true ]]; then
                echo "could not query previous database control socket" >&2
                exit 1
            fi
        elif [[ "${*: -1}" == exit && "$PREVIOUS_EXIT_FAILS" == true ]]; then
            echo "previous database already closed its control socket" >&2
            exit 1
        fi ;;
    ovn-nbctl|ovn-sbctl)
        if [[ "${*: -1}" == show ]]; then
            db=${name#ovn-}
            [[ " $* " == *" --db=unix:$TEST_RUN_DIR/ovn${db%ctl}_db.sock "* ]]
        fi ;;
    sleep|tail) exit 75 ;;
esac
'''


class DatabaseModeTest(unittest.TestCase):
    def test_installer_validates_tls_before_contacting_cluster(self):
        installer = ROOT / "dist/images/install.sh"
        cases = (
            ({"TLS_CIPHER_SUITES": "TLS_AES_128_GCM_SHA256"}, "cannot configure TLS 1.3 cipher suite"),
            ({"ENABLE_METRICS": "false", "TLS_CIPHER_SUITES": "TLS_AES_128_GCM_SHA256"}, "kubectl reached"),
            ({"TLS_MIN_VERSION": "TLS12", "TLS_CIPHER_SUITES": "TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256"}, "kubectl reached"),
            ({"TLS_MIN_VERSION": "TLS11"}, "OVN database TLS requires"),
            ({"TLS_CURVE_PREFERENCES": "X25519,"}, "contains an empty value"),
            ({"ENABLE_METRICS": "false", "TLS_MIN_VERSION": "TLS12", "TLS_MAX_VERSION": "TLS12",
              "TLS_CIPHER_SUITES": " TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256 "}, "kubectl reached"),
            ({"ENABLE_SSL": "false", "TLS_MIN_VERSION": "auto", "TLS_MAX_VERSION": "default"}, "kubectl reached"),
            ({"ENABLE_SSL": "false", "SECURE_SERVING": "false",
              "TLS_CIPHER_SUITES": "TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256"}, "kubectl reached"),
        )
        for settings, expected in cases:
            with self.subTest(settings=settings):
                result = subprocess.run(
                    ["bash", "-c",
                     'kubectl() { echo "kubectl reached: [$TLS_CIPHER_SUITES]" >&2; return 70; }; '
                     'export -f kubectl; bash "$1"',
                     "_", str(installer)],
                    env={**os.environ, "ENABLE_IC": "", "ENABLE_SSL": "true",
                         "ENABLE_METRICS": "true", "SECURE_SERVING": "true",
                         "TLS_MIN_VERSION": "TLS13", "TLS_MAX_VERSION": "TLS13",
                         "TLS_CURVE_PREFERENCES": " X25519 ", "TLS_CIPHER_SUITES": "", **settings},
                    text=True, capture_output=True, check=False,
                )
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(expected, result.stderr)
                if expected != "kubectl reached":
                    self.assertNotIn("kubectl reached", result.stderr)
                elif "TLS_CIPHER_SUITES" in settings:
                    self.assertIn(f'[{settings["TLS_CIPHER_SUITES"].strip()}]', result.stderr)

    def test_tls_versions_default_to_the_ovs_supported_range(self):
        script = ROOT / "dist/images/ovn-db-ssl-options.sh"
        for minimum, maximum, expected in (("", "TLS12", "TLSv1.2"),
                                           ("TLS12", "", "TLSv1.2,TLSv1.3"),
                                           ("TLS11", "TLS13", None)):
            with self.subTest(minimum=minimum, maximum=maximum):
                result = subprocess.run(
                    ["bash", "-c", 'source "$1"; ovn_db_ssl_protocols', "_", str(script)],
                    env={**os.environ, "TLS_MIN_VERSION": minimum, "TLS_MAX_VERSION": maximum},
                    text=True, capture_output=True, check=False,
                )
                if expected is None:
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn("unsupported TLS version", result.stderr)
                else:
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual(result.stdout.strip(), expected)

    def test_split_standalone_probes_require_healthy_storage(self):
        for ic, prefix in ((False, "ovn"), (True, "ovn_ic_")):
            for component, suffix in (("nb", "Northbound"), ("sb", "Southbound")):
                databases = {f"{prefix}{component}_db.db": "standalone"}
                db_name = f"OVN_IC_{suffix}" if ic else f"OVN_{suffix}"
                for storage in ("status: ok", "status: inconsistent data", "status: I/O error", "", None):
                    with self.subTest(ic=ic, component=component, storage=storage):
                        result, commands = self.run_healthcheck("", databases, component, ic=ic,
                                                               socket_ready=storage is not None, storage=storage or "")
                        self.assertEqual(result.returncode == 0, storage == "status: ok",
                                         result.stdout + result.stderr)
                        self.assertRegex(commands, rf"ovn-appctl -t \S+/{prefix}{component}_db\.ctl "
                                                    rf"ovsdb-server/get-db-storage-status {db_name}\n")

    def test_ic_database_restarts_with_the_configured_listener(self):
        for component, port in (("nb", 6645), ("sb", 6646)):
            for pod_ip in ("192.0.2.1", "2001:db8::1"):
                for ssl in (False, True):
                    with self.subTest(component=component, pod_ip=pod_ip, ssl=ssl):
                        result, commands, _ = self.run_start("", ssl, component=component, ic=True,
                                                             pod_ip=pod_ip, previous_socket_ready=True)
                        self.assertEqual(result.returncode, 75, result.stdout + result.stderr)
                        self.assertEqual(f"--remote=pssl:{port}:[{pod_ip}]" in commands, ssl)
                        self.assertEqual(f"--db-ic-{component}-create-insecure-remote=yes" in commands, not ssl)
                        shutdown = f"/ovn_ic_{component}_db.ctl exit"
                        self.assertLess(commands.index(shutdown), commands.index(f"start_ic_{component}_ovsdb"))

    def test_clustered_startup_queries_use_all_tls_options(self):
        result, commands, _ = self.run_start(
            "192.0.2.2,192.0.2.3", ssl=True, component="nb", pod_ip="192.0.2.1",
            previous_socket_ready=True,
            extra_env={"TLS_CURVE_PREFERENCES": "X25519, X25519MLKEM768"},
        )
        self.assertEqual(result.returncode, 75, result.stdout + result.stderr)
        self.assertIn(
            "ovsdb-client -p /var/run/tls/key -c /var/run/tls/cert -C /var/run/tls/cacert "
            "--ssl-groups=X25519:X25519MLKEM768 query ssl:[192.0.2.2]:6641",
            commands,
        )

    def test_ic_database_startup_uses_all_tls_options(self):
        result, commands, _ = self.run_start(
            "192.0.2.2,192.0.2.3", ssl=True, component="nb", pod_ip="192.0.2.1",
            previous_socket_ready=True, ic=True,
            extra_env={
                "TLS_MIN_VERSION": "TLS12",
                "TLS_MAX_VERSION": "TLS13",
                "TLS_CIPHER_SUITES": "TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,TLS_AES_128_GCM_SHA256",
                "TLS_CURVE_PREFERENCES": "X25519, X25519MLKEM768",
            },
        )
        self.assertEqual(result.returncode, 75, result.stdout + result.stderr)
        self.assertIn("--ovn-ic-nb-db-ssl-protocols=TLSv1.2,TLSv1.3", commands)
        self.assertIn("--ovn-ic-sb-db-ssl-protocols=TLSv1.2,TLSv1.3", commands)
        self.assertIn("--ovn-ic-nb-db-ssl-ciphers=ECDHE-RSA-AES128-GCM-SHA256", commands)
        self.assertIn("--ovn-ic-sb-db-ssl-ciphersuites=TLS_AES_128_GCM_SHA256", commands)
        self.assertIn("--ovn-ic-nb-db-ssl-groups=X25519:X25519MLKEM768", commands)

    def test_ic_manager_waits_for_the_nb_socket(self):
        for socket_ready in (False, True):
            with self.subTest(socket_ready=socket_ready):
                result, commands, _ = self.run_start("", ssl=True, component="manager", ic=True,
                                                     previous_socket_ready=socket_ready)
                self.assertEqual(result.returncode, 75, result.stdout + result.stderr)
                self.assertRegex(commands, r"ovn-appctl -T 1 -t \S+/ovn_ic_nb_db\.ctl version")
                self.assertEqual("ts-add ts" in commands, socket_ready)
                if socket_ready:
                    self.assertIn("--private-key=/var/run/tls/key", commands)

    def run_healthcheck(self, addresses, databases, component="all", socket_ready=True, ic=False,
                        storage="status: ok"):
        with tempfile.TemporaryDirectory(prefix="ovn-healthcheck-") as tmp:
            root = Path(tmp)
            db_dir = root / "db"
            run_dir = root / "run"
            bin_dir = root / "bin"
            for directory in (db_dir, run_dir, bin_dir):
                directory.mkdir()
            for name, content in databases.items():
                (db_dir / name).write_text(content)
            log = root / "commands"
            log.touch()
            stub = '''#!/usr/bin/env bash
set -euo pipefail
name=${0##*/}
printf '%s %s\\n' "$name" "$*" >> "$COMMAND_LOG"
case "$name" in
    ovn-ctl)
        case "$1" in
            status_northd) ;;
            status_ovnnb|status_ovnsb) echo running ;;
        esac ;;
    ovsdb-tool)
        case "$1" in
            db-is-standalone) [[ $(cat "$2") == standalone ]] ;;
            db-is-clustered) [[ $(cat "$2") == clustered ]] ;;
        esac ;;
    ovn-appctl)
        [[ "$SOCKET_READY" == true ]] || exit 1
        if [[ "$*" == *cluster/status* ]]; then
            echo 'Status: cluster'
            echo 'Role: leader'
        else
            echo "$STORAGE_STATUS"
        fi ;;
esac
'''
            for name in ("ovn-ctl", "ovsdb-tool", "ovn-appctl"):
                executable = bin_dir / name
                executable.write_text(stub)
                executable.chmod(0o755)
            script_name = "ovn-ic-healthcheck.sh" if ic else "ovn-healthcheck.sh"
            script = (ROOT / "dist/images" / script_name).read_text()
            replacements = {
                "/kube-ovn/ovn-db-check.py": str(ROOT / "dist/images/ovn-db-check.py"),
                "/kube-ovn/ovn-db-runtime.sh": str(ROOT / "dist/images/ovn-db-runtime.sh"),
                "/usr/share/ovn/scripts/ovn-ctl": f"{bin_dir}/ovn-ctl",
                "/etc/ovn": str(db_dir),
                "/var/run/ovn": str(run_dir),
            }
            for old, new in replacements.items():
                script = script.replace(old, new)
            healthcheck = root / script_name
            healthcheck.write_text(script)
            env = dict(os.environ, PATH=f"{bin_dir}:{os.environ['PATH']}",
                       COMMAND_LOG=str(log), NODE_IPS=addresses, OVN_CENTRAL_COMPONENT=component,
                       OVN_IC_COMPONENT=component, SOCKET_READY=str(socket_ready).lower(),
                       STORAGE_STATUS=storage)
            result = subprocess.run(["bash", str(healthcheck)], env=env,
                                    capture_output=True, text=True, timeout=10)
            return result, log.read_text()

    def run_start(self, addresses, ssl=False, databases=None, component="all", peer="", leader=False,
                  previous_socket_ready=None, ic=False, pod_ip=None, previous_exit_fails=False,
                  extra_env=None):
        with tempfile.TemporaryDirectory(prefix="ovn-db-mode-") as tmp:
            root = Path(tmp)
            db_dir = root / "db"
            run_dir = root / "run"
            bin_dir = root / "bin"
            for directory in (db_dir, run_dir, bin_dir):
                directory.mkdir()
            for name, content in (databases or {}).items():
                (db_dir / name).write_text(content)
            log = root / "commands"
            log.touch()
            for name in ("ovn-ctl", "ovsdb-tool", "ovsdb-client", "ovn-nbctl", "ovn-sbctl", "ovn-ic-nbctl", "ovn-appctl", "kube-ovn-leader-checker", "getent", "kube-ovn-tls-reload.sh", "sleep", "tail"):
                executable = bin_dir / name
                executable.write_text(STARTUP_STUB)
                executable.chmod(0o755)
            (bin_dir / "ovs-lib").touch()
            for name in ("ovn-db-mode.sh", "ovn-db-ssl-options.sh"):
                (bin_dir / name).write_text((ROOT / "dist/images" / name).read_text())
            replacements = {
                "/kube-ovn/": f"{bin_dir}/",
                "/usr/share/ovn/scripts/ovn-ctl": f"{bin_dir}/ovn-ctl",
                "/usr/share/openvswitch/scripts/ovs-lib": f"{bin_dir}/ovs-lib",
                "/etc/ovn": str(db_dir),
                "/var/run/ovn": str(run_dir),
            }
            startup_scripts = ("start-ic-db.sh", "start-ic-component.sh") if ic else ("start-db.sh", "start-ovn-component.sh")
            for name in (*startup_scripts, "ovn-db-runtime.sh"):
                script = (ROOT / "dist/images" / name).read_text()
                for old, new in replacements.items():
                    script = script.replace(old, new)
                (bin_dir / name).write_text(script)
            startup = bin_dir / startup_scripts[0 if component == "all" else 1]
            db_file_prefix = "ovn_ic_" if ic else "ovn"
            env = dict(os.environ, PATH=f"{bin_dir}:{os.environ['PATH']}",
                       COMMAND_LOG=str(log), TEST_DB_DIR=str(db_dir), NODE_IPS=addresses,
                       TEST_RUN_DIR=str(run_dir), TEST_DB_PEER=peer, TEST_DB_FILE_PREFIX=db_file_prefix,
                       TEST_DB_COMMAND_PREFIX="ic_" if ic else "", TEST_DB_LEADER=str(leader).lower(),
                       OVN_CENTRAL_COMPONENT=component, OVN_IC_COMPONENT=component,
                       POD_IP=pod_ip or addresses.split(",")[0] or "192.0.2.1", POD_IPS="192.0.2.1",
                       OVN_LEADER_PROBE_INTERVAL="5", ENABLE_SSL=str(ssl).lower(),
                       ENABLE_OVN_LEADER_CHECK="false" if ic and component == "manager" else "true",
                       DEBUG_WRAPPER="valgrind", PREVIOUS_SOCKET_READY=str(previous_socket_ready).lower(),
                       PREVIOUS_EXIT_FAILS=str(previous_exit_fails).lower(), ENABLE_BIND_LOCAL_IP=str(ic).lower(),
                       TS_NAME="ts", PROTOCOL="ipv4", TS_CIDR="",
                       STOP_BEFORE_RECOVERY=str(any(v in ("clustered", "raft-header") for v in (databases or {}).values())).lower())
            env.update(extra_env or {})
            with socket.socket(socket.AF_UNIX) as control:
                if previous_socket_ready is not None and component in ("nb", "sb"):
                    (run_dir / f"{db_file_prefix}{component}_db.pid").write_text("303\n")
                    control.bind(str(run_dir / f"{db_file_prefix}{component}_db.ctl"))
                result = subprocess.run(["bash", str(startup)], env=env,
                                        capture_output=True, text=True, timeout=10)
            after = {p.name: p.read_text() for p in db_dir.iterdir()}
            return result, log.read_text(), after

    def test_tls_groups_are_forwarded_to_servers_and_clients(self):
        result, commands, _ = self.run_start("", ssl=True,
                                             extra_env={"TLS_CURVE_PREFERENCES": "X25519, X25519MLKEM768"})
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("--ovn-nb-db-ssl-groups=X25519:X25519MLKEM768", commands)
        self.assertIn("--ovn-sb-db-ssl-groups=X25519:X25519MLKEM768", commands)
        self.assertIn("--ovn-northd-ssl-groups=X25519:X25519MLKEM768", commands)
        self.assertIn("--ssl-groups=X25519:X25519MLKEM768", commands)

    def test_tls_groups_reject_trailing_empty_item(self):
        result, _, _ = self.run_start("", ssl=True, extra_env={"TLS_CURVE_PREFERENCES": "X25519,"})
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("TLS_CURVE_PREFERENCES contains an empty value", result.stderr)

    def test_nist_curve_names_are_normalized_for_openssl(self):
        for input_value in ("CurveP256", "P-256", "secp256r1"):
            with self.subTest(input_value=input_value):
                result, commands, _ = self.run_start("", ssl=True,
                                                     extra_env={"TLS_CURVE_PREFERENCES": input_value})
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertIn("--ovn-nb-db-ssl-groups=P-256", commands)
                self.assertIn("--ovn-sb-db-ssl-groups=P-256", commands)
                self.assertIn("--ovn-northd-ssl-groups=P-256", commands)
                self.assertIn("--ssl-groups=P-256", commands)

    def test_new_single_instance_uses_standalone(self):
        for address in ("", "192.0.2.1", "fd00::1", "ovn-central-0.ovn-central.hcp.svc"):
            for ssl in (False, True):
                with self.subTest(address=address, ssl=ssl):
                    result, commands, _ = self.run_start(address, ssl)
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertIn("restart_northd", commands)
                    self.assertIn("--ovn-northd-wrapper=valgrind", commands)
                    self.assertNotIn("--db-nb-cluster-local-addr", commands)
                    self.assertIn("kube-ovn-leader-checker --probeInterval=5 --enableCompact=false --remoteAddresses=\n", commands)

    def test_split_northd_starts_with_local_databases(self):
        address = "ovn-central-0.ovn-central.hcp.svc"
        for ssl in (False, True):
            for clustered in (False, True):
                with self.subTest(ssl=ssl, clustered=clustered):
                    addresses = f"{address},ovn-central-1.ovn-central.hcp.svc" if clustered else address
                    result, commands, _ = self.run_start(addresses, ssl, component="northd")
                    self.assertEqual(result.returncode, 75, result.stdout + result.stderr)
                    self.assertIn("status_northd", commands)
                    self.assertNotIn("waiting for local NB and SB", result.stdout)
                    for db, port in (("nb", 6641), ("sb", 6642)):
                        self.assertRegex(commands, rf"ovn-{db}ctl .*--db=unix:\S+/ovn{db}_db\.sock show")
                        if clustered:
                            scheme = "ssl" if ssl else "tcp"
                            self.assertIn(f"--ovn-northd-{db}-db={scheme}:{address}.cluster.local:{port}", commands)
                        else:
                            self.assertRegex(commands, rf"--ovn-northd-{db}-db=unix:\S+/ovn{db}_db\.sock")

    def test_multiple_instances_keep_raft(self):
        for ssl in (False, True):
            with self.subTest(ssl=ssl):
                result, commands, after = self.run_start("192.0.2.1,192.0.2.2,192.0.2.3", ssl)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(after, {"ovnnb_db.db": "clustered\n", "ovnsb_db.db": "clustered\n"})
                self.assertIn("--db-nb-cluster-local-addr", commands)
                self.assertIn("--db-sb-cluster-local-addr", commands)
                self.assertNotIn("restart_northd", commands)
                self.assertIn("kube-ovn-leader-checker --probeInterval=5 --enableCompact=false "
                              "--remoteAddresses=192.0.2.1,192.0.2.2,192.0.2.3\n", commands)

    def test_first_raft_member_joins_running_cluster_after_database_loss(self):
        for component in ("nb", "sb"):
            for peer, leader in (("", False), ("192.0.2.2", True), ("192.0.2.2", False)):
                with self.subTest(component=component, peer=peer, leader=leader):
                    result, commands, _ = self.run_start("192.0.2.1,192.0.2.2,192.0.2.3",
                                                         component=component, peer=peer, leader=leader)
                    self.assertEqual(result.returncode, 75, result.stdout + result.stderr)
                    self.assertIn(f"start_{component}_ovsdb", commands)
                    if peer:
                        self.assertIn(f"--db-{component}-cluster-remote-addr=[{peer}]", commands)
                        self.assertNotIn("options:inactivity_probe=", commands)
                    else:
                        self.assertNotIn(f"--db-{component}-cluster-remote-addr=", commands)
                        self.assertIn("options:inactivity_probe=", commands)

    def test_first_raft_member_preserves_existing_standalone_data(self):
        for component in ("nb", "sb"):
            with self.subTest(component=component):
                databases = {f"ovn{component}_db.db": "standalone\n"}
                result, commands, after = self.run_start("192.0.2.1,192.0.2.2", databases=databases,
                                                         component=component, peer="192.0.2.2", leader=True)
                self.assertEqual(result.returncode, 75, result.stdout + result.stderr)
                self.assertIn(f"start_{component}_ovsdb", commands)
                self.assertNotIn(f"--db-{component}-cluster-remote-addr=", commands)
                self.assertEqual(after, databases)

    def test_multiple_replicas_accept_standalone_files(self):
        databases = {"ovnnb_db.db": "standalone\n", "ovnsb_db.db": "standalone\n"}
        result, commands, after = self.run_start("192.0.2.1,192.0.2.2", databases=databases)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("--db-nb-cluster-local-addr", commands)
        self.assertIn("--db-sb-cluster-local-addr", commands)
        self.assertEqual(after, databases)

    def test_existing_standalone_restarts_without_rewriting_data(self):
        databases = {"ovnnb_db.db": "standalone\n", "ovnsb_db.db": "standalone\n"}
        result, commands, after = self.run_start("192.0.2.1", databases=databases)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("restart_northd", commands)
        self.assertEqual(after, databases)

    def test_existing_raft_retains_cluster_mode(self):
        for databases in ({"ovnnb_db.db": "clustered", "ovnsb_db.db": "clustered"},
                          {"ovnnb_db.hdr": "raft-header"}):
            result, commands, after = self.run_start("192.0.2.1", databases=databases)
            self.assertIn("Preserving existing Raft data", result.stderr)
            self.assertNotIn("restart_northd", commands)
            self.assertEqual(after, databases)

    def test_split_database_shuts_down_only_through_its_control_socket(self):
        for ic, file_prefix, command_prefix in ((False, "ovn", ""), (True, "ovn_ic_", "ic_")):
            for component in ("nb", "sb"):
                for socket_ready in (False, True):
                    with self.subTest(ic=ic, component=component, socket_ready=socket_ready):
                        result, commands, _ = self.run_start("192.0.2.1,192.0.2.2", component=component,
                                                             previous_socket_ready=socket_ready, ic=ic)
                        self.assertEqual(result.returncode, 75, result.stdout + result.stderr)
                        self.assertNotRegex(commands, r"stop_(ic_)?(nb|sb)_ovsdb")
                        exits = [line for line in commands.splitlines() if line.endswith(" exit")]
                        if socket_ready:
                            self.assertEqual(len(exits), 1)
                            self.assertRegex(exits[0], rf"^ovn-appctl -T 5 -t \S+/{file_prefix}{component}_db\.ctl exit$")
                        else:
                            self.assertEqual(exits, [])
                            self.assertIn("could not query previous database control socket", result.stderr)
                        self.assertIn(f"start_{command_prefix}{component}_ovsdb", commands)
                        if not ic:
                            self.assertIn(f"--db-{component}-addr=[::]", commands)
                        self.assertIn("sleep 1\n", commands)
                        self.assertNotIn("sleep 5\n", commands)

    def test_split_database_starts_if_previous_instance_exits_early(self):
        for ic, command_prefix in ((False, ""), (True, "ic_")):
            with self.subTest(ic=ic):
                result, commands, _ = self.run_start("192.0.2.1,192.0.2.2", component="sb", ic=ic,
                                                     previous_socket_ready=True, previous_exit_fails=True)
                self.assertEqual(result.returncode, 75, result.stdout + result.stderr)
                self.assertIn(f"start_{command_prefix}sb_ovsdb", commands)

    def test_database_supervision_detects_pidfile_lock_release(self):
        script = ROOT / "dist/images/ovn-db-runtime.sh"
        check = 'source "$1"; database_pidfile "$2" running'
        with tempfile.TemporaryDirectory() as tmp:
            pid_path = Path(tmp) / "ovnsb_db.pid"
            with pid_path.open("w") as pidfile:
                pidfile.write("303\n")
                pidfile.flush()
                fcntl.lockf(pidfile, fcntl.LOCK_EX)
                result = subprocess.run(["bash", "-c", check, "bash", script, pid_path], timeout=5)
                self.assertEqual(result.returncode, 0)
                clear = 'source "$1"; database_pidfile "$2" clear'
                result = subprocess.run(["bash", "-c", clear, "bash", script, pid_path],
                                        capture_output=True, text=True, timeout=10)
                self.assertEqual(result.returncode, 1)
                self.assertIn("Timed out waiting to clear", result.stderr)
                self.assertTrue(pid_path.exists())
            result = subprocess.run(["bash", "-c", check, "bash", script, pid_path], timeout=5)
            self.assertEqual(result.returncode, 1)

    def test_split_database_probes_require_a_responding_control_socket(self):
        for component in ("nb", "sb"):
            for mode in ("standalone", "clustered"):
                with self.subTest(component=component, mode=mode):
                    databases = {f"ovn{component}_db.db": mode}
                    for socket_ready in (False, True):
                        result, _ = self.run_healthcheck("192.0.2.1", databases, component,
                                                         socket_ready=socket_ready)
                        self.assertEqual(result.returncode == 0, socket_ready, result.stdout + result.stderr)

    def test_healthcheck_uses_database_model(self):
        standalone = {"ovnnb_db.db": "standalone\n", "ovnsb_db.db": "standalone\n"}
        result, commands = self.run_healthcheck("192.0.2.1", standalone)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("get-db-storage-status", commands)
        self.assertNotIn("cluster/status", commands)

        clustered = {"ovnnb_db.db": "clustered\n", "ovnsb_db.db": "clustered\n"}
        result, commands = self.run_healthcheck("192.0.2.1", clustered)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("cluster/status", commands)
        self.assertNotIn("get-db-storage-status", commands)

    def test_unsafe_or_unknown_modes_stop_before_starting_servers(self):
        cases = [
            ("", {"ovnsb_db.db": "clustered"}),
            ("192.0.2.1", {"ovnnb_db.db": "corrupted"}),
            ("192.0.2.1", {"ovnnb_db.db": "standalone", "ovnsb_db.db": "clustered"}),
            ("192.0.2.1,", {}),
        ]
        for addresses, databases in cases:
            with self.subTest(addresses=addresses, databases=databases):
                result, commands, after = self.run_start(addresses, databases=databases)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("ERROR!", result.stderr)
                self.assertNotIn("ovn-ctl", commands)
                self.assertEqual(after, databases)


if __name__ == "__main__":
    unittest.main()
