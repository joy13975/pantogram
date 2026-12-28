import contextlib
import hashlib
import io
import json
import os
import runpy
import shutil
import subprocess
import sys
import tempfile
import time
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

from hermetic import hermetic_env

COMMAND = Path(__file__).resolve().parents[1] / 'bin/pantogram-stats'


class StatsCommand(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.home = Path(self.directory.name)
        self.root = self.home / '.local/share/pantogram'
        self.root.mkdir(parents=True)
        self.command = self.home / 'commands/pantogram-stats'
        self.command.parent.mkdir()
        shutil.copy2(COMMAND, self.command)
        for module in ('proxy_runtime.py', 'auth_watch.py'):
            shutil.copy2(COMMAND.parent.parent / module, self.home / module)
        self.command.with_name('pantogram-quota').write_text('''class QuotaError(Exception): pass
def fetch_quotas(root, **kwargs):
    return [(['openai-sub'], 'openai-sub: 7d 80% left'), (['requesty-api'], 'requesty-api: $100 left')], False
''')
        (self.root / 'routing.json').write_text(json.dumps({'threshold-used-percent': {'claude-a': 97}}))
        sessions = self.home / '.claude/sessions'
        sessions.mkdir(parents=True)
        (sessions / 'child.json').write_text(json.dumps({'pid': os.getpid(), 'sessionId': 'child-session', 'name': 'Working child'}))
        (sessions / 'pinned.json').write_text(json.dumps({'pid': os.getppid(), 'sessionId': 'pinned-session', 'cwd': '/fixture/project'}))
        self.state = {
            'sessions': {
                'exited-parent': {'owner': 'exited-parent', 'prefix': 'requesty-api', 'preferred': 'claude-a', 'automatic': True, 'model': 'auto-fallback/claude-sonnet-5-5'},
                'child-session': {'owner': 'exited-parent', 'automatic': True, 'model': 'auto-fallback/claude-haiku-5-5'},
                'pinned-session': {'owner': 'pinned-session', 'prefix': 'openai-sub', 'automatic': False, 'model': 'openai-sub/gpt-6.1-sol'},
            },
            'quotas': {'claude-a': {'used_percent': {'five_hour': 98, 'seven_day': 34}, 'error': 'quota endpoint HTTP 503'}},
        }
        (self.root / 'balancing.state.json').write_text(json.dumps(self.state))

    def run_command(self, *args):
        return subprocess.run([str(self.command), *args], env=hermetic_env(HOME=str(self.home), TZ='Asia/Tokyo'), stdin=subprocess.DEVNULL, capture_output=True, text=True, check=False, timeout=10)

    def test_reports_actual_child_channel_and_pinned_sessions_with_failed_check_visible(self):
        result = self.run_command()
        self.assertEqual(result.returncode, 0, result.stderr)
        for text in ('child-sessio', 'Working child', 'requesty-api', 'pinned-sessi', 'pinned', 'gpt-6.1-sol', '98.0% used', 'quota endpoint HTTP 503', '$100 left'):
            self.assertIn(text, result.stdout)
        self.assertNotIn('exited-paren', result.stdout)
        table = result.stdout.split('\nSessions\n', 1)[1].strip().splitlines()
        self.assertEqual(len(table), 3, table)

    def test_all_channel_quotas_precede_session_assignments(self):
        result = self.run_command()
        self.assertEqual(result.returncode, 0, result.stderr)
        quotas, sessions = result.stdout.split('\nSessions\n', 1)
        for quota in ('98.0% used', '7d 80% left', '$100 left', 'quota endpoint HTTP 503'):
            self.assertIn(quota, quotas)
            self.assertNotIn(quota, sessions)
        self.assertIn('Working child', sessions)

    def test_watch_retries_failed_quota_fetch_on_next_refresh(self):
        helper = self.command.with_name('pantogram-quota')
        helper.write_text('from pathlib import Path\nclass QuotaError(Exception): pass\ndef fetch_quotas(root, **kwargs):\n    marker = Path.home() / "fetched"\n    if not marker.exists():\n        marker.touch()\n        raise OSError("temporary quota failure")\n    return [(["requesty-api"], "Recovered budget")], False\n')
        module = runpy.run_path(str(self.command))
        sleeps = iter([None, KeyboardInterrupt])

        def refresh(_):
            if next(sleeps) is KeyboardInterrupt:
                raise KeyboardInterrupt

        module['main'].__globals__['time'] = SimpleNamespace(monotonic=time.monotonic, sleep=refresh)
        output = io.StringIO()
        with patch.dict(os.environ, HOME=str(self.home)), patch.object(sys, 'argv', [str(self.command), '--watch']), contextlib.redirect_stdout(output), self.assertRaises(KeyboardInterrupt):
            module['main']()
        self.assertIn('Recovered budget', output.getvalue())

    def test_closed_open_code_routes_only_appear_in_history(self):
        self.state['sessions']['opencode:ses_fixture'] = {
            'owner': 'opencode:ses_fixture', 'prefix': 'requesty', 'automatic': True,
            'target_model': 'requesty/gpt-6.1-sol', 'last_seen': '2026-11-02T12:00:00Z',
        }
        (self.root / 'balancing.state.json').write_text(json.dumps(self.state))
        result = self.run_command()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertNotIn('ses_fixture', result.stdout)
        result = self.run_command('--all')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('ses_fixture', result.stdout)
        self.assertIn('CLIENT', result.stdout)
        self.assertIn('Claude Code', result.stdout)
        self.assertIn('OpenCode', result.stdout)
        self.assertNotIn('activity unverified', result.stdout)

    def test_failed_check_does_not_replace_last_successful_quota_time(self):
        quota = self.state['quotas']['claude-a']
        quota.update(quota_updated_at='2026-10-28T12:00:00Z', checked_at='2026-10-28T12:03:00Z',
                     resets_at={'seven_day': '2026-11-01T03:45:00Z'})
        (self.root / 'balancing.state.json').write_text(json.dumps(self.state))
        result = self.run_command()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('Quota updated: Oct 28 21:00:00 JST', result.stdout)
        self.assertIn('Failed check: Oct 28 21:03:00 JST', result.stdout)
        self.assertIn('ago)', result.stdout)
        self.assertIn('5h: 98.0% used (reset time not reported)', result.stdout)
        self.assertIn('7d: 34.0% used (resets Nov 01 12:45 JST)', result.stdout)
        self.assertIn('quota endpoint HTTP 503', result.stdout)

    def test_pending_quota_does_not_claim_fresh_or_zero_usage(self):
        self.state['quotas'] = {'claude-a': {'used_percent': None, 'quota_updated_at': '0001-01-01T00:00:00Z', 'error': 'invalid OpenAI quota response'}}
        (self.root / 'balancing.state.json').write_text(json.dumps(self.state))
        result = self.run_command()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('quota check pending', result.stdout)
        self.assertIn('Quota updated: never', result.stdout)
        self.assertNotIn('% used', result.stdout)

    def test_includes_exited_sessions_only_when_requested_and_recovers_legacy_routes(self):
        legacy = self.home / '.claude/sessions/legacy.json'
        legacy.write_text(json.dumps({'pid': os.getpid(), 'sessionId': 'legacy-session', 'name': 'Existing Pantogram'}))
        path = self.root / 'session-routing' / (hashlib.sha256(b'legacy-session').hexdigest() + '.json')
        path.parent.mkdir()
        path.write_text(json.dumps('claude-b/claude-opus-5-5'))
        result = self.run_command('--all')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('exited-paren', result.stdout)
        self.assertIn('legacy-sessi', result.stdout)
        self.assertIn('claude-b', result.stdout)
        self.assertIn('Existing Pantogram', result.stdout)

    def test_reused_process_id_is_not_a_running_claude_session(self):
        path = self.home / '.claude/sessions/reused.json'
        path.write_text(json.dumps({'pid': os.getpid(), 'sessionId': 'reused-session', 'procStart': 'Sat Oct 24 04:57:42 2026'}))
        self.state['sessions']['reused-session'] = {'owner': 'reused-session', 'prefix': 'requesty-api', 'model': 'requesty-api/claude-sonnet-5-5'}
        (self.root / 'balancing.state.json').write_text(json.dumps(self.state))
        result = self.run_command()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertNotIn('reused-sessi', result.stdout)

    def test_native_utc_start_time_remains_visible_from_jst_terminal(self):
        start = subprocess.check_output(['ps', '-p', str(os.getppid()), '-o', 'lstart='], env={**os.environ, 'LC_ALL': 'C', 'TZ': 'UTC'}, text=True).strip()
        path = self.home / '.claude/sessions/pinned.json'
        entry = json.loads(path.read_text())
        entry['procStart'] = start
        path.write_text(json.dumps(entry))
        result = self.run_command()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('pinned-sessi', result.stdout)
