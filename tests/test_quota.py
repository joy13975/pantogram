import hashlib
import http.server
import json
import os
import subprocess
import tempfile
import threading
import unittest
from datetime import datetime
from pathlib import Path
from zoneinfo import ZoneInfo

from hermetic import hermetic_env

COMMAND = Path(__file__).resolve().parents[1] / 'bin/pantogram-quota'


class QuotaCommand(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory(dir=Path(__file__).resolve().parents[1])
        self.addCleanup(self.directory.cleanup)
        self.home = Path(self.directory.name)
        self.calls = []
        self.upstream_failure = None
        self.missing_windows = False
        self.missing_budget = False
        self.monthly_limit = '0'
        self.missing_reset = False
        self.disabled = False
        self.next_routes = {}
        owner = self

        class Handler(http.server.BaseHTTPRequestHandler):
            def respond(self, data):
                body = json.dumps(data).encode()
                self.send_response(200)
                self.send_header('Content-Length', str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def do_GET(self):
                if self.path.endswith('/credentials'):
                    if self.headers.get('Authorization') != 'Bearer fixture-management':
                        self.send_error(401)
                        return
                    self.respond({'files': [{'name': name + '.json', 'provider': kind, 'auth_index': name, 'disabled': owner.disabled and name == 'personal'} for name, kind in [('personal', 'claude'), ('work', 'claude'), ('openai', 'codex')]]})
                elif self.headers.get('Authorization') != 'Bearer fixture-requesty':
                    self.send_error(401)
                elif '/usage?' in self.path:
                    label = 'Unknown' if owner.missing_budget else '1000'
                    self.respond({'usage': {'2026-10-25': {'grouped_data': [{'group_by_values': {'group_label.budget_usd': label}}]}}})
                else:
                    self.respond({'monthly_limit': owner.monthly_limit, 'monthly_spend': '420', 'group': {'id': 'fixture-group'}})

            def do_POST(self):
                if self.path == '/pantogram/session-routes':
                    if self.headers.get('Authorization') != 'Bearer fixture-proxy':
                        self.send_error(401)
                        return
                    ids = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
                    self.respond({sid: owner.next_routes[sid] for sid in ids if sid in owner.next_routes})
                    return
                if self.headers.get('Authorization') != 'Bearer fixture-management':
                    self.send_error(401)
                    return
                data = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
                owner.calls.append(data)
                if data['auth_index'] == owner.upstream_failure:
                    self.respond({'status_code': 503, 'body': 'unavailable'})
                    return
                if data['auth_index'] == 'openai':
                    body = {'rate_limit': {'primary_window': {'used_percent': 22, 'limit_window_seconds': 604800, 'reset_at': 1793513519}, 'secondary_window': None}}
                elif owner.missing_windows and data['auth_index'] == 'personal':
                    body = {'five_hour': None, 'seven_day': None}
                else:
                    body = {'five_hour': {'utilization': 100 if data['auth_index'] == 'personal' else 33, 'resets_at': '2026-10-25T17:39:59Z'}, 'seven_day': {'utilization': 6, 'resets_at': '2026-10-29T12:59:59Z'}, 'seven_day_sonnet': {'utilization': 15, 'resets_at': '2026-10-29T12:59:59Z'}, 'extra_usage': {'utilization': None}}
                if owner.missing_reset:
                    if data['auth_index'] == 'personal':
                        body['five_hour']['resets_at'] = None
                    elif data['auth_index'] == 'openai':
                        body['rate_limit']['primary_window']['reset_at'] = None
                self.respond({'status_code': 200, 'body': json.dumps(body)})

            def log_message(self, *_):
                pass

        self.server = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Handler)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.addCleanup(self.server.server_close)
        self.addCleanup(self.server.shutdown)
        root = self.home / '.local/share/pantogram'
        (root / 'auth').mkdir(parents=True)
        for name, kind, prefix in [('personal', 'claude', 'claude-personal'), ('work', 'claude', 'claude-work'), ('openai', 'codex', 'openai-sub')]:
            (root / 'auth' / (name + '.json')).write_text(json.dumps({'type': kind, 'prefix': prefix, 'account_id': 'fixture-account'}))
        (root / 'proxy.json').write_text(json.dumps({'server': {'host': '127.0.0.1', 'port': self.server.server_port}, 'access': {'api-keys': ['fixture-proxy']}, 'oauth': {'auth-dir': str(root / 'auth')}, 'api-keys': {'openai-compatibility': [{'name': 'requesty-api', 'prefix': 'requesty-api', 'keys': [{'api-key': 'fixture-requesty'}]}]}}))
        (root / 'management.key').write_text('fixture-management')
        launcher = self.home / '.local/bin/pantogram-claude'
        launcher.parent.mkdir()
        launcher.write_text('#!/usr/bin/env python3\nfrom pathlib import Path\nPath.home().joinpath("started").touch()\nprint("2.1.310 (Claude Code)")\n')
        launcher.chmod(0o700)
        (self.home / 'sitecustomize.py').write_text(f'import sys\nsys.path.insert(0, {str(COMMAND.parents[1])!r})\nimport requesty_budget\nrequesty_budget.URL = "http://127.0.0.1:{self.server.server_port}/requesty"\n')

    def run_command(self, command=COMMAND, *args):
        return subprocess.run([str(command), *args], stdin=subprocess.DEVNULL, env=hermetic_env(HOME=str(self.home), TZ='Asia/Tokyo', PYTHONPATH=str(self.home)), capture_output=True, text=True, timeout=15, check=False)

    def test_subscription_only_without_requesty(self):
        path = self.home / '.local/share/pantogram/proxy.json'
        config = json.loads(path.read_text())
        config['api-keys'] = {}
        path.write_text(json.dumps(config))
        result = self.run_command()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('claude-personal', result.stdout)
        self.assertNotIn('requesty', result.stdout)

    def test_expired_auth_overrides_stale_quota(self):
        root = self.home / '.local/share/pantogram'
        path = root / 'auth/personal.json'
        path.write_text(json.dumps(dict(json.loads(path.read_text()), expired='2020-01-01T00:00:00Z')))
        (root / 'routing.json').write_text(json.dumps({'threshold-used-percent': {'claude-personal': 97}}))
        (root / 'balancing.state.json').write_text(json.dumps({'sessions': {}, 'quotas': {'claude-personal': {'used_percent': {'seven_day': 12}}}}))
        for command in (COMMAND, COMMAND.with_name('pantogram-stats')):
            result = self.run_command(command)
            self.assertIn('EXPIRED', result.stdout, result.stderr)
            self.assertIn('pantogram reauth claude-personal', result.stdout)
            self.assertNotIn('12.0% used', result.stdout)
            self.assertNotEqual(result.returncode, 0)

    def test_automatic_reserves_remain_visible_without_duplicating_requesty(self):
        root = self.home / '.local/share/pantogram'
        config = json.loads((root / 'proxy.json').read_text())
        config['api-keys'].update(claude=[{'prefix': 'requesty-api'}, {'prefix': 'claude-reserve'}],
                                  codex=[{'prefix': 'openai-reserve'}])
        (root / 'proxy.json').write_text(json.dumps(config))
        (root / 'routing.json').write_text('{}')
        result = self.run_command()
        self.assertEqual(result.returncode, 0, result.stderr)
        for name in ('claude-reserve', 'openai-reserve', 'requesty-api'):
            self.assertEqual(result.stdout.count(name), 1, result.stdout)
        self.assertNotIn('Manual reserve', result.stdout)

    def test_budgeted_channel_reports_todays_spend_and_resets_daily(self):
        root = self.home / '.local/share/pantogram'
        config = json.loads((root / 'proxy.json').read_text())
        config['api-keys']['claude'] = [{'prefix': 'claude-aws'}]
        (root / 'proxy.json').write_text(json.dumps(config))
        (root / 'routing.json').write_text(json.dumps({'daily-budgets': {'claude-aws': {'limit-usd': 100, 'timezone': 'Asia/Tokyo'}}}))
        today = datetime.now(ZoneInfo('Asia/Tokyo')).date().isoformat()
        for day, shown in ((today, '$12.35'), ('2000-01-01', '$0.00')):
            (root / 'spend.state.json').write_text(json.dumps({'claude-aws': {'day': day, 'usd': 12.345678}}))
            result = self.run_command()
            self.assertEqual(result.returncode, 0, result.stderr)
            line = next(line for line in result.stdout.splitlines() if line.startswith('claude-aws'))
            self.assertIn(shown, line)
            self.assertIn('$100.00', line)

    def test_reports_each_account_and_reuses_requesty_group_budget(self):
        result = self.run_command()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue((self.home / 'started').exists())
        self.assertIn('claude-personal\n  5h: 100.0% used', result.stdout)
        self.assertIn('claude-work\n  5h: 33.0% used', result.stdout)
        self.assertIn('7d sonnet: 15.0% used', result.stdout)
        self.assertIn('resets Oct 26 02:39 JST', result.stdout)
        self.assertIn('openai-sub\n  7d: 22.0% used', result.stdout)
        self.assertIn('requesty-api\n  Month: $580.00 left of $1000.00 (42.0% used)', result.stdout)
        self.assertIn('Weekday pace (UTC)', result.stdout)
        self.assertNotIn('fixture-management', result.stdout + result.stderr)
        self.assertNotIn('fixture-requesty', result.stdout + result.stderr)
        self.assertEqual({call['auth_index'] for call in self.calls}, {'personal', 'work', 'openai'})
        for call in self.calls:
            self.assertEqual(call['header']['Authorization'], 'Bearer $TOKEN$')
            if call['auth_index'] == 'openai':
                self.assertEqual(call['header']['Chatgpt-Account-Id'], 'fixture-account')
                self.assertEqual(call['url'], 'https://chatgpt.com/backend-api/wham/usage')
            else:
                self.assertEqual(call['url'], 'https://api.anthropic.com/api/oauth/usage')
                self.assertEqual(call['header']['anthropic-beta'], 'oauth-2025-04-20')

    def test_stats_groups_live_quotas_and_timestamps_success_and_failure(self):
        root = self.home / '.local/share/pantogram'
        (root / 'routing.json').write_text(json.dumps({'threshold-used-percent': {'claude-personal': 97}}))
        for failed in (False, True):
            with self.subTest(failed=failed):
                self.upstream_failure = 'openai' if failed else None
                self.missing_budget = failed
                result = self.run_command(COMMAND.with_name('pantogram-stats'))
                self.assertEqual(result.returncode, int(failed), result.stderr)
                quotas, sessions = result.stdout.split('\nSessions\n', 1)
                openai, requesty = quotas.split('openai-sub\n', 1)[1].split('requesty-api\n', 1)
                for block in (openai, requesty):
                    if failed:
                        self.assertIn('ERROR:', block)
                        self.assertIn('Failed check:', block)
                        self.assertNotIn('Quota updated:', block)
                    else:
                        self.assertIn('Quota updated:', block)
                        self.assertIn('JST', block)
                        self.assertNotIn('ERROR:', block)
                self.assertNotIn('Quota updated:', sessions)
                self.assertIn('quota endpoint returned HTTP 503' if failed else '22.0% used', openai)
                self.assertIn('budget-unset' if failed else '$580.00 left', requesty)

    def test_stats_uses_cached_openai_and_fetches_shared_requesty_budget_once(self):
        root = self.home / '.local/share/pantogram'
        (root / 'routing.json').write_text(json.dumps({'threshold-used-percent': {'openai-sub': 97}}))
        (root / 'balancing.state.json').write_text(json.dumps({'sessions': {}, 'quotas': {'openai-sub': {'used_percent': {'seven_day': 97}, 'error': 'quota endpoint HTTP 503'}}}))
        path = root / 'proxy.json'
        config = json.loads(path.read_text())
        config['api-keys']['openai-compatibility'].append({**config['api-keys']['openai-compatibility'][0], 'name': 'requesty', 'prefix': 'requesty'})
        path.write_text(json.dumps(config))
        result = self.run_command(COMMAND.with_name('pantogram-stats'))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout.count('openai-sub'), 1)
        self.assertIn('97.0% used', result.stdout)
        self.assertIn('quota endpoint HTTP 503', result.stdout)
        self.assertIn('requesty-api / requesty', result.stdout)
        self.assertEqual(result.stdout.count('$580.00 left'), 1)
        self.assertNotIn('openai', {call['auth_index'] for call in self.calls})

    def test_upstream_failure_is_visible_and_other_accounts_still_report(self):
        self.upstream_failure = 'personal'
        result = self.run_command()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('claude-personal\n  ERROR: quota endpoint returned HTTP 503', result.stdout)
        self.assertIn('claude-work\n  5h: 33.0% used', result.stdout)
        self.assertIn('$580.00 left', result.stdout)

    def test_names_clients_per_channel_and_excludes_closed_opencode(self):
        root = self.home / '.local/share/pantogram'
        live = self.home / '.claude/sessions'
        live.mkdir(parents=True)
        (live / 'one.json').write_text(json.dumps({'pid': os.getpid(), 'sessionId': 'cc-one'}))
        (live / 'legacy.json').write_text(json.dumps({'pid': os.getppid(), 'sessionId': 'cc-legacy'}))
        routes = root / 'session-routing'
        routes.mkdir()
        (routes / (hashlib.sha256(b'cc-legacy').hexdigest() + '.json')).write_text(json.dumps('claude-personal/claude-sonnet-5-5'))
        (root / 'balancing.state.json').write_text(json.dumps({'sessions': {
            'cc-one': {'owner': 'cc-one', 'prefix': 'claude-personal'},
            'opencode:oc-one': {'owner': 'opencode:oc-one', 'prefix': 'claude-personal', 'last_seen': '2026-11-05T00:00:00Z'},
            'exited': {'owner': 'exited', 'prefix': 'claude-personal'},
        }}))
        result = self.run_command()
        self.assertEqual(result.returncode, 0, result.stderr)
        block = result.stdout.split('claude-personal\n', 1)[1].split('\nclaude-work\n', 1)[0]
        self.assertIn('Claude Code: 2', block)
        self.assertNotIn('OpenCode:', block)
        self.assertNotIn('activity unverified', block)

    def test_other_live_sessions_require_opt_in_in_both_commands(self):
        root = self.home / '.local/share/pantogram'
        (root / 'routing.json').write_text(json.dumps({'threshold-used-percent': {'claude-personal': 97}}))
        live = self.home / '.claude/sessions'
        live.mkdir(parents=True)
        for sid, name in [('proxy', 'Via Pantogram'), ('direct', 'Direct Claude'), ('closed', 'Closed Claude')]:
            pid = 2147483647 if sid == 'closed' else os.getpid()
            (live / (sid + '.json')).write_text(json.dumps({'pid': pid, 'sessionId': sid, 'name': name}))
        (root / 'balancing.state.json').write_text(json.dumps({'sessions': {
            'proxy': {'owner': 'proxy', 'prefix': 'claude-personal'},
        }}))
        for command in (COMMAND, COMMAND.with_name('pantogram-stats')):
            for args in [(), ('--include-external',)]:
                with self.subTest(command=command.name, args=args):
                    result = self.run_command(command, *args)
                    self.assertEqual(result.returncode, 0, result.stderr)
                    quotas, table = result.stdout.split('\nSessions\n', 1)
                    self.assertIn('Claude Code: 1', quotas)
                    self.assertIn('Via Pantogram', table)
                    self.assertEqual('Direct Claude' in table, bool(args))
                    self.assertNotIn('Closed Claude', table)

    def test_open_sessions_show_next_route_after_recovery_but_busy_and_pinned_keep_their_channel(self):
        root = self.home / '.local/share/pantogram'
        (root / 'routing.json').write_text(json.dumps({'threshold-used-percent': {'claude-work': 97}}))
        live = self.home / '.claude/sessions'
        live.mkdir(parents=True)
        bindings = {}
        for sid, status, automatic in [('recovered', 'shell', True), ('streaming', 'busy', True), ('pinned', 'idle', False)]:
            (live / (sid + '.json')).write_text(json.dumps({'pid': os.getpid(), 'sessionId': sid, 'name': sid + ' session', 'status': status}))
            bindings[sid] = {'owner': sid, 'prefix': 'requesty-api', 'automatic': automatic, 'target_model': 'requesty-api/claude-sonnet-5-5'}
        (root / 'balancing.state.json').write_text(json.dumps({'sessions': bindings}))
        self.next_routes = dict.fromkeys(['recovered', 'streaming'], 'claude-work/claude-sonnet-5-5')
        for command in (COMMAND, COMMAND.with_name('pantogram-stats')):
            with self.subTest(command=command.name):
                result = self.run_command(command)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertRegex(result.stdout, r'recovered +Claude Code +idle +auto +claude-work .*recovered session')
                self.assertRegex(result.stdout, r'streaming +Claude Code +busy +auto +requesty-api .*streaming session')
                self.assertRegex(result.stdout, r'pinned +Claude Code +idle +pinned +requesty-api .*pinned session')
                quotas = result.stdout.split('\nSessions\n', 1)[0]
                self.assertIn('Claude Code: 1', quotas.split('claude-work\n', 1)[1].split('\nopenai-sub\n', 1)[0])
                self.assertIn('Claude Code: 2 (1 busy)', quotas.split('requesty-api\n', 1)[1])

    def test_null_reset_preserves_quota_for_claude_and_openai(self):
        self.missing_reset = True
        result = self.run_command()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn('claude-personal\n  5h: 100.0% used (reset time not reported)', result.stdout)
        self.assertIn('openai-sub\n  7d: 22.0% used (reset time not reported)', result.stdout)
        self.assertIn('7d sonnet: 15.0% used', result.stdout)
        self.assertIn('$580.00 left', result.stdout)
        self.assertNotIn('ERROR:', result.stdout)

    def test_missing_quota_is_not_reported_as_zero_usage(self):
        self.missing_windows = True
        result = self.run_command()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('claude-personal\n  ERROR: provider did not report any quota windows', result.stdout)
        self.assertIn('openai-sub\n  7d: 22.0% used', result.stdout)

    def test_missing_requesty_budget_is_not_reported_as_unlimited(self):
        self.missing_budget = True
        result = self.run_command()
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn('Month:', result.stdout)

    def test_a_keys_own_limit_overrides_its_group_budget(self):
        self.monthly_limit = '500'
        self.assertIn('$80.00 left of $500.00', self.run_command().stdout)

    def test_disabled_account_is_named_without_using_its_credential(self):
        self.disabled = True
        result = self.run_command()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('claude-personal\n  disabled', result.stdout)
        self.assertNotIn('personal', {call['auth_index'] for call in self.calls})


if __name__ == '__main__':
    unittest.main(failfast=True)
