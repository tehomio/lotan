"""Behavioral tests for blast_radius.load_rules using a stub lotan (LOTAN_BIN).

Run: python3 .lotan/scripts/tests/test_blast_radius.py
"""

from __future__ import annotations

import importlib.util
import json
import os
import stat
import sys
import tempfile
import unittest
from pathlib import Path

_SPEC = importlib.util.spec_from_file_location(
    "blast_radius", Path(__file__).resolve().parent.parent / "blast_radius.py"
)
assert _SPEC and _SPEC.loader
blast = importlib.util.module_from_spec(_SPEC)
sys.modules[_SPEC.name] = blast
_SPEC.loader.exec_module(blast)


def _stub_lotan(tmp: Path, paths: dict[str, str]) -> Path:
    """Executable stub: `status` prints {}, `config --paths` prints `paths`; counts calls."""
    counter = tmp / "calls"
    script = tmp / "lotan"
    script.write_text(
        "#!/bin/sh\n"
        f'echo "$*" >> "{counter}"\n'
        'case "$*" in\n'
        f"  *config*) printf '%s' '{json.dumps(paths)}' ;;\n"
        "  *) printf '{}' ;;\n"
        "esac\n"
    )
    script.chmod(script.stat().st_mode | stat.S_IEXEC)
    return script


class LoadRulesTest(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory()
        self.tmp = Path(self._tmp.name)
        self.repo = self.tmp / "repo"
        (self.repo / ".agents").mkdir(parents=True)
        (self.repo / ".agents/blast-radius.toml").write_text('patterns = ["committed_only"]\n')
        self._old = os.environ.get("LOTAN_BIN")

    def tearDown(self) -> None:
        if self._old is None:
            os.environ.pop("LOTAN_BIN", None)
        else:
            os.environ["LOTAN_BIN"] = self._old
        self._tmp.cleanup()

    def _use(self, paths: dict[str, str]) -> Path:
        stub = _stub_lotan(self.tmp, paths)
        os.environ["LOTAN_BIN"] = str(stub)
        return self.tmp / "calls"

    def _dangerous(self, path: str) -> bool:
        return blast.is_dangerous(path, blast.load_rules(self.repo))

    def test_repo_layer_pattern_marks_dangerous_and_committed_does_not(self) -> None:
        layer = self.tmp / "overlay/repos/key"
        layer.mkdir(parents=True)
        (layer / "blast-radius.toml").write_text('patterns = ["^src/live/"]\n')
        self._use({"repo_layer_dir": str(layer)})
        self.assertTrue(self._dangerous("src/live/x.go"))
        self.assertFalse(self._dangerous("committed_only.txt"))

    def test_user_layer_pattern_is_read(self) -> None:
        user = self.tmp / "overlay"
        user.mkdir(parents=True)
        (user / "blast-radius.toml").write_text('patterns = ["^secret/"]\n')
        self._use({"user_layer_dir": str(user), "repo_layer_dir": str(self.tmp / "none")})
        self.assertTrue(self._dangerous("secret/a.txt"))

    def test_config_paths_called_once(self) -> None:
        calls = self._use({"repo_layer_dir": str(self.tmp), "user_layer_dir": str(self.tmp)})
        blast.load_rules(self.repo)
        lines = calls.read_text().splitlines()
        self.assertEqual(sum("config --paths" in line for line in lines), 1)

    def test_older_lotan_falls_back_to_local_config_parent(self) -> None:
        home = self.tmp / "home/.lotan"
        home.mkdir(parents=True)
        self._use({"local_config": str(home / "config.toml")})
        (home / "blast-radius.toml").write_text('patterns = ["^legacy/"]\n')
        self.assertTrue(self._dangerous("legacy/a.txt"))
        self.assertFalse(self._dangerous("committed_only.txt"))

    def test_missing_lotan_still_returns_rules(self) -> None:
        os.environ["LOTAN_BIN"] = str(self.tmp / "does-not-exist")
        rules = blast.load_rules(self.repo)
        self.assertIsInstance(rules, blast.Rules)


if __name__ == "__main__":
    unittest.main()
