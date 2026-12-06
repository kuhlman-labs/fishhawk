import json
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest import TestCase, mock

import replay


class StageIsolationTest(TestCase):
    def test_notes_and_feedback_are_isolated(self):
        # Substitute a local adapter. It intentionally has no network or model
        # dependency and writes only what the experimental prompt offers it.
        with TemporaryDirectory() as scratch:
            root = Path(scratch)
            model = root / "claude"
            model.write_text("""#!/usr/bin/env python3
import json, pathlib, sys
prompt = sys.stdin.read()
state = pathlib.Path(sys.argv[sys.argv.index('--add-dir') + 1])
assert not (state/'notes.md').exists()
if 'keep working notes' in prompt:
    (state/'notes.md').write_text('evidence reference')
print(json.dumps(dict(type='result',subtype='success',is_error=False)))
""")
            model.chmod(0o700)
            meter = root / "meter"
            meter.write_text("#!/bin/sh\ncat >/dev/null\necho '{}'\n")
            meter.chmod(0o700)
            def pristine(tree):
                replay.git(tree, "init", "-q")
                replay.git(tree, "-c", "user.name=Trial", "-c", "user.email=trial@localhost",
                           "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Base")
            import os
            with mock.patch.dict(os.environ, PATH=str(root) + os.pathsep + os.environ["PATH"]), \
                    mock.patch.object(replay, "make_snapshot", pristine):
                for arm in ("notes", "meter", "baseline"):
                    replay.replay(arm, meter, "Exercise graceful fallback.", root)
            rows = [json.loads(line) for line in (root/"receipts.jsonl").read_text().splitlines()]
            self.assertEqual([row["notes_used"] for row in rows], [True, False, False])
            self.assertEqual([row["outside_scope"] for row in rows], [[], [], []])
            self.assertTrue(all(row["estimated_usd"] is None for row in rows))
            self.assertEqual(len({row["label"] for row in rows}), 3)
