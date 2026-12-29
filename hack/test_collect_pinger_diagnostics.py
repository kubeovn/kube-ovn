#!/usr/bin/env python3

from pathlib import Path
import os
import subprocess
import tempfile
import unittest


ROOT = Path(__file__).resolve().parents[1]
SCRIPT = ROOT / ".github/scripts/collect-pinger-diagnostics.sh"


class CollectPingerDiagnosticsTest(unittest.TestCase):
    def testCollectsPodAndHostEvidenceWhenCommandsSucceed(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            bin_dir = root / "bin"
            output_dir = root / "diagnostics"
            bin_dir.mkdir()
            self.writeExecutable(bin_dir / "kubectl", """#!/usr/bin/env bash
args="$*"
case "$args" in
  *"wait "*) exit 1 ;;
  *"app=kube-ovn-cni"*|*"app=ovs"*) ;;
  *"config current-context"*) echo kind-fixture ;;
  *"jsonpath="*"metadata.name"*) echo kube-ovn-pinger-fixture ;;
  *"jsonpath="*"spec.nodeName"*) echo kind-worker-fixture ;;
  *) echo "fixture $args" ;;
esac
""")
            self.writeExecutable(bin_dir / "docker", """#!/usr/bin/env bash
if [[ "$1" == inspect ]]; then
  exit 0
fi
echo "host fixture $*"
""")

            env = dict(os.environ, PATH=f"{bin_dir}:{os.environ['PATH']}")
            result = subprocess.run(["bash", str(SCRIPT), str(output_dir)], env=env,
                                    capture_output=True, text=True)

            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn("kind-fixture", (output_dir / "context").read_text())
            self.assertIn("fixture", (output_dir / "pinger-daemonset.yaml").read_text())
            self.assertIn("fixture", (output_dir / "kube-ovn-pinger-fixture.logs").read_text())
            self.assertIn("host fixture", (output_dir / "kube-ovn-pinger-fixture.host-state").read_text())

    def testCommonLogCollectorIncludesPingerEvidence(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            bin_dir = root / "bin"
            bin_dir.mkdir()
            self.writeExecutable(bin_dir / "kubectl", """#!/usr/bin/env bash
args="$*"
case "$args" in
  *"wait "*) exit 1 ;;
  *"app=kube-ovn-cni"*|*"app=ovs"*) ;;
  *"jsonpath="*"metadata.name"*) echo kube-ovn-pinger-fixture ;;
  *"jsonpath="*"spec.nodeName"*) echo kind-worker-fixture ;;
  *) echo fixture ;;
esac
""")
            self.writeExecutable(bin_dir / "docker", """#!/usr/bin/env bash
if [[ "$1" == inspect ]]; then
  exit 0
fi
echo "host fixture $*"
""")

            env = dict(os.environ, PATH=f"{bin_dir}:{os.environ['PATH']}")
            result = subprocess.run(
                ["bash", str(ROOT / ".github/scripts/collect-kubectl-ko-log.sh")],
                cwd=root, env=env, capture_output=True, text=True)

            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertTrue((root / "kubectl-ko-log/pinger-diagnostics/context").exists())
            self.assertTrue((root / "kubectl-ko-log/pinger-diagnostics/kube-ovn-pinger-fixture.host-state").exists())

    @staticmethod
    def writeExecutable(path, content):
        path.write_text(content)
        path.chmod(0o755)


if __name__ == "__main__":
    unittest.main()
