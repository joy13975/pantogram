import json
import sqlite3
import subprocess
import tempfile
import unittest
from contextlib import closing
from pathlib import Path

from hermetic import hermetic_env

COMMAND = Path(__file__).resolve().parents[1] / 'bin/opencode-resume'


class OpenCodeResume(unittest.TestCase):
    def test_local_resume_starts_at_the_saved_location_and_preserves_arguments(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = Path(tmp)
            root = home / 'project'
            worktree = home / 'session worktree'
            root.mkdir()
            worktree.mkdir()
            binary = home / '.opencode/bin/opencode'
            binary.parent.mkdir(parents=True)
            binary.write_text('#!/usr/bin/env python3\nimport json, os, sys\nprint(json.dumps([os.getcwd(), sys.argv[1:]]))\n')
            binary.chmod(0o700)
            database = home / 'data/opencode/opencode.db'
            database.parent.mkdir(parents=True)
            with closing(sqlite3.connect(database)) as db, db:
                db.execute('create table session_v2 (id text primary key, directory text)')
                db.execute('insert into session_v2 values (?, ?)', ('ses_fixture', str(worktree)))

            for args, cwd in [
                (['-s', 'ses_fixture'], worktree),
                (['--auto', '--session=ses_fixture'], worktree),
                (['--server', 'https://remote.example', '--session', 'ses_fixture'], root),
                (['--session', 'ses_unknown'], root),
                (['run', '--session', 'ses_fixture', 'prompt'], root),
                ([str(root), '--session', 'ses_fixture'], root),
            ]:
                with self.subTest(args=args):
                    result = subprocess.run([str(COMMAND), *args], cwd=root,
                                            env=hermetic_env(HOME=str(home), XDG_DATA_HOME=str(home / 'data')),
                                            capture_output=True, text=True, check=True, timeout=5)
                    self.assertEqual(json.loads(result.stdout), [str(cwd.resolve()), args])
