#!/usr/bin/env python3
"""Exercise the installed monitor's connection parser and keyless intent."""

import ast
import ipaddress
import json
import os
from pathlib import Path
import re
import sys
import tempfile
from string import Template
from types import MethodType, SimpleNamespace
import unittest


def methods(source, class_name, names, namespace):
    tree = ast.parse(source)
    cls = next(node for node in tree.body if isinstance(node, ast.ClassDef) and node.name == class_name)
    selected = [node for node in cls.body if isinstance(node, ast.FunctionDef) and node.name in names]
    if len(selected) != len(names):
        raise AssertionError("installed monitor lacks the required methods")
    exec(compile(ast.Module(body=selected, type_ignores=[]), "installed-monitor", "exec"), namespace)
    return {name: namespace[name] for name in names}


def bind(target, functions):
    """Expose extracted methods on a stand-in monitor, as the daemon does."""
    for name, function in functions.items():
        setattr(target, name, MethodType(function, target))


def module_assignment(source, name, namespace):
    tree = ast.parse(source)
    selected = [node for node in tree.body if isinstance(node, ast.Assign)
                and any(isinstance(target, ast.Name) and target.id == name for target in node.targets)]
    if len(selected) != 1:
        raise AssertionError("installed monitor lacks the module-level %s" % name)
    exec(compile(ast.Module(body=selected, type_ignores=[]), "installed-monitor", "exec"), namespace)
    return namespace[name]


class RecordingFile(object):
    def __init__(self):
        self.text = []

    def write(self, data):
        self.text.append(data)


class MonitorContract(unittest.TestCase):
    prefix = "ko" + "A" * 26 + "-"
    interface = "ovn-peer2-0"

    def test_current_children_are_not_mistaken_for_obsolete_interfaces(self):
        current = self.prefix + self.interface + "-in-3"
        obsolete = self.prefix + self.interface + "-out-2"
        foreign = "ko" + "B" * 26 + "-" + self.interface + "-in-3"
        status = "\n".join((current + "[1]: ESTABLISHED", current + "{11}: INSTALLED",
                            obsolete + "{9}: INSTALLED", foreign + "{7}: INSTALLED",
                            "foreign-in-1{7}: INSTALLED", current + "{8}garbage: malformed"))
        calls = []

        def run_command(args, _description):
            calls.append(args)
            return (0, status if args[-1] == "status" else "", "")

        monitor = SimpleNamespace(connection_prefix=self.prefix, applied_pki=None,
                                  conf_in_use={"pki": {"certificate": None, "ca_cert": None}},
                                  tunnels={self.interface: SimpleNamespace(version=3)},
                                  persist_connection_intent=lambda: calls.append(["persist"]))
        namespace = {"re": re, "monitor": monitor, "run_command": run_command,
                     "vlog": SimpleNamespace(info=lambda *_: None, err=lambda *_: None)}
        functions = methods(SOURCE, "StrongSwanHelper", ("get_active_conns", "refresh"), namespace)
        helper = SimpleNamespace(IPSEC="/usr/sbin/ipsec")
        helper.get_active_conns = MethodType(functions["get_active_conns"], helper)
        actual = helper.get_active_conns()
        self.assertEqual(set(actual), {self.interface})
        self.assertEqual(set(actual[self.interface]), {current + "[1]", current + "{11}", obsolete + "{9}"})
        calls.clear()
        functions["refresh"](helper, monitor)
        self.assertEqual(calls[0], ["persist"], "intent must be durable before IKE loads configuration")
        terminated = [args[-1] for args in calls if "down-nb" in args]
        self.assertEqual(terminated, [obsolete + "{9}"], "current or foreign connections must not be terminated")

    def test_intent_records_versions_and_refuses_a_different_lease(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "intent.json"
            monitor = SimpleNamespace(ovn_owned_only=True, connection_prefix=self.prefix,
                                      connection_owner={"version": 1, "nodeUID": "node-uid", "lease": "lease",
                                                        "prefix": self.prefix, "mark": 759811, "reqid": 759811,
                                                        "reqidSpan": 65536},
                                      connection_intent={}, connection_intent_file=str(path))
            namespace = {"os": os, "json": json, "tempfile": tempfile, "ipaddress": ipaddress, "re": re}
            functions = methods(SOURCE, "IPsecMonitor", ("record_connection_intent", "connection_reqids", "persist_connection_intent"), namespace)
            bind(monitor, functions)
            tunnel = SimpleNamespace(name=self.interface, version=3, reqid_slot=0,
                                     conf={"custom_options": {"reqid": "759811", "mark_out": "759811/0xffffffff"},
                                           "interface_uuid": "75980000-0000-0000-0000-000000000001",
                                           "local_ip": "192.0.2.1", "remote_ip": "192.0.2.2", "tunnel_type": "geneve",
                                           "private_key": "never-export-this-path", "psk": "never-export-this-value"})
            functions["record_connection_intent"](monitor, tunnel)
            tunnel.version = 4
            functions["record_connection_intent"](monitor, tunnel)
            functions["persist_connection_intent"](monitor)
            data = json.loads(path.read_text())
            self.assertEqual(len(data["connections"]), 4, "asynchronous deletion must not lose older intent")
            self.assertEqual(data["connections"][self.prefix + self.interface + "-in-3"]["reqid"], 759811)
            self.assertEqual(data["connections"][self.prefix + self.interface + "-out-3"]["reqid"], 759812)
            self.assertEqual(data["nodeUID"], "node-uid")
            self.assertEqual(path.stat().st_mode & 0o777, 0o600)
            self.assertNotIn("never-export", path.read_text())
            tunnel.conf["custom_options"]["reqid"] = "99"
            with self.assertRaisesRegex(RuntimeError, "protection selectors"):
                functions["record_connection_intent"](monitor, tunnel)
            self.assertEqual(path.read_text(), json.dumps(data, sort_keys=True), "a conflicting lease must not replace recorded intent")

    def owned_monitor(self, directory, span):
        path = Path(directory) / "intent.json"
        monitor = SimpleNamespace(ovn_owned_only=True, connection_prefix=self.prefix, next_reqid_slot=0,
                                  connection_owner={"version": 1, "nodeUID": "node-uid", "lease": "lease",
                                                    "prefix": self.prefix, "mark": 759811, "reqid": 759811,
                                                    "reqidSpan": span},
                                  connection_intent={}, connection_intent_file=str(path), tunnels={})
        return monitor, path

    def fake_row(self, name):
        return SimpleNamespace(name=name, conf={"custom_options": {"reqid": "759811", "mark_out": "759811/0xffffffff"},
                                                "interface_uuid": "75980000-0000-0000-0000-000000000001",
                                                "local_ip": "192.0.2.1", "remote_ip": "192.0.2.2",
                                                "tunnel_type": "geneve", "psk": "never-export-this-value"},
                               version=0)

    def test_tunnels_get_distinct_stable_reqids_in_the_lease_range(self):
        with tempfile.TemporaryDirectory() as directory:
            monitor, path = self.owned_monitor(directory, 65536)
            namespace = {"os": os, "json": json, "tempfile": tempfile, "ipaddress": ipaddress, "re": re,
                         "vlog": SimpleNamespace(info=lambda *_: None),
                         "IPsecTunnel": lambda name, row: SimpleNamespace(name=name, version=0, conf=row.conf)}
            functions = methods(SOURCE, "IPsecMonitor", ("add_tunnel", "connection_reqids", "record_connection_intent",
                                                         "persist_connection_intent"), namespace)
            bind(monitor, functions)
            names = ("ovn-peer2-0", "ovn-peer3-0")
            for name in names:
                functions["add_tunnel"](monitor, name, self.fake_row(name))
            reqids = {}
            for name in names:
                tunnel = monitor.tunnels[name]
                functions["record_connection_intent"](monitor, tunnel)
                reqids[name] = functions["connection_reqids"](monitor, tunnel)
            first, second = reqids[names[0]], reqids[names[1]]
            values = [first["in"], first["out"], second["in"], second["out"]]
            self.assertEqual(len(set(values)), 4, "each owned connection needs its own reqid")
            for value in values:
                self.assertTrue(759811 <= value < 759811 + 65536, "reqid outside the lease range")
            self.assertEqual(first["in"] - 759811, 0)
            self.assertEqual(first["out"] - 759811, 1)
            self.assertEqual(second["in"] - 759811, 2)
            self.assertEqual(second["out"] - 759811, 3)
            # A new version of the same tunnel keeps its slot, so its reqids never change.
            tunnel = monitor.tunnels[names[0]]
            tunnel.version = 4
            functions["record_connection_intent"](monitor, tunnel)
            self.assertEqual(functions["connection_reqids"](monitor, tunnel), first)
            functions["persist_connection_intent"](monitor)
            data = json.loads(path.read_text())
            self.assertEqual(len(data["connections"]), 6)
            self.assertEqual(data["connections"][self.prefix + names[0] + "-in-4"]["reqid"], first["in"])

    def test_config_has_exactly_one_reqid_per_connection(self):
        with tempfile.TemporaryDirectory() as directory:
            monitor, _ = self.owned_monitor(directory, 65536)
            namespace = {"os": os, "json": json, "tempfile": tempfile, "ipaddress": ipaddress, "re": re,
                         "vlog": SimpleNamespace(info=lambda *_: None, err=lambda *_: None),
                         "Template": Template, "monitor": monitor}
            namespace["transp_tmpl"] = module_assignment(SOURCE, "transp_tmpl", namespace)
            functions = methods(SOURCE, "StrongSwanHelper", ("config_tunnel",), namespace)
            monitor_namespace = dict(namespace, IPsecTunnel=lambda name, row: SimpleNamespace(name=name, version=0, conf=row.conf))
            functions_monitor = methods(SOURCE, "IPsecMonitor", ("add_tunnel", "connection_reqids", "record_connection_intent"),
                                        monitor_namespace)
            # config_tunnel reaches the monitor through its global, as in the daemon.
            monitor.add_tunnel = MethodType(functions_monitor["add_tunnel"], monitor)
            monitor.connection_reqids = MethodType(functions_monitor["connection_reqids"], monitor)
            monitor.record_connection_intent = MethodType(functions_monitor["record_connection_intent"], monitor)
            monitor.add_tunnel("ovn-peer2-0", self.fake_row("ovn-peer2-0"))
            tunnel = monitor.tunnels["ovn-peer2-0"]
            tunnel.version = 3
            helper = SimpleNamespace(secrets_file=RecordingFile(), conf_file=RecordingFile(),
                                     auth_tmpl={"psk": Template("\n    authby=secret")})
            helper.config_tunnel = MethodType(functions["config_tunnel"], helper)
            helper.config_tunnel(tunnel)
            text = "".join(helper.conf_file.text)
            blocks = {match.group(1): match.group(0) for match in re.finditer(r"conn (\S+)\n(?:.*\n)*?(?=conn |\Z)", text)}
            self.assertEqual(set(blocks), {self.prefix + "ovn-peer2-0-in-3", self.prefix + "ovn-peer2-0-out-3"})
            reqids = {name: re.findall(r"reqid=(\d+)", block) for name, block in blocks.items()}
            for name, found in reqids.items():
                self.assertEqual(len(found), 1, "each conn carries exactly one reqid: " + name)
            expected = monitor.connection_reqids(tunnel)
            self.assertEqual(int(reqids[self.prefix + "ovn-peer2-0-in-3"][0]), expected["in"])
            self.assertEqual(int(reqids[self.prefix + "ovn-peer2-0-out-3"][0]), expected["out"])

    def test_exhausted_lease_range_fails_closed(self):
        with tempfile.TemporaryDirectory() as directory:
            monitor, _ = self.owned_monitor(directory, 4)
            namespace = {"os": os, "json": json, "tempfile": tempfile, "ipaddress": ipaddress, "re": re,
                         "vlog": SimpleNamespace(info=lambda *_: None),
                         "IPsecTunnel": lambda name, row: SimpleNamespace(name=name, version=0, conf=row.conf)}
            functions = methods(SOURCE, "IPsecMonitor", ("add_tunnel", "connection_reqids", "record_connection_intent"), namespace)
            bind(monitor, functions)
            for name in ("ovn-peer2-0", "ovn-peer3-0", "ovn-peer4-0"):
                functions["add_tunnel"](monitor, name, self.fake_row(name))
            functions["record_connection_intent"](monitor, monitor.tunnels["ovn-peer2-0"])
            functions["record_connection_intent"](monitor, monitor.tunnels["ovn-peer3-0"])
            with self.assertRaisesRegex(RuntimeError, "exhausted"):
                functions["record_connection_intent"](monitor, monitor.tunnels["ovn-peer4-0"])


if __name__ == "__main__":
    SOURCE = Path(sys.argv.pop(1)).read_text()
    unittest.main()
