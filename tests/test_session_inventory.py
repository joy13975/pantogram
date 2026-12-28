import fcntl
import http.server
import json
import os
import select
import sqlite3
import subprocess
import tempfile
import threading
import unittest
from contextlib import closing
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import MagicMock, patch

import proxy_runtime as runtime


class SessionInventory(unittest.TestCase):
    def test_dashboard_fits_terminal_and_reports_inventory_failure_once(self):
        sessions = {}
        bindings = {}
        for i in range(30):
            sid = f'session-{i:02}'
            sessions[sid] = {'client': 'Claude Code', 'current': True, 'status': 'idle' if i else 'busy',
                             'name': ('日本語' * 50) if i else 'Busy work'}
            bindings[sid] = {'owner': sid, 'prefix': 'openai-sub', 'model': 'openai-sub/gpt-6.1-sol',
                             'last_seen': f'{i:02}'}
        state = {'sessions': bindings, 'session_errors': {'Codex': 'database is locked'}}
        quotas = [(['openai-sub'], 'openai-sub\n  7d: 20.0% used'), (['requesty-api'], 'requesty-api\n  $100 left')]
        result = runtime.quota_dashboard(quotas, state, sessions, size=os.terminal_size((96, 18)))
        self.assertLessEqual(len(result.splitlines()), 17)
        self.assertIn('openai-sub', result)
        self.assertIn('requesty-api', result)
        self.assertIn('Claude Code: 30 (1 busy)', result)
        self.assertNotIn('30 open', result)
        self.assertEqual(result.count('database is locked'), 1)
        self.assertNotIn('Codex: unavailable', result)
        self.assertIn('Busy work', result)
        self.assertRegex(result, r'\d+ more sessions.*--full')
        for line in result.splitlines():
            self.assertLessEqual(len(line) + sum(ord(ch) >= 0x3000 for ch in line), 95, line)

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.home = Path(self.directory.name)
        self.state = {'sessions': {}}

    def write(self, path, value):
        path = self.home / path
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(json.dumps(value))
        return path

    def database_rows(self, rows):
        db = MagicMock()
        db.execute.side_effect = lambda query, identities: SimpleNamespace(fetchall=lambda: [row for row in rows if row[0] in identities])
        query = patch.object(runtime.sqlite3, 'connect', return_value=db)
        query.start()
        self.addCleanup(query.stop)

    def opencode(self):
        self.projected = {}
        self.active = {'ses_busy': {'type': 'running'}, 'ses_child': {'type': 'running'}}
        owner = self

        class Handler(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                if owner.active is None:
                    self.send_error(503)
                    return
                body = json.dumps({'data': owner.active}).encode()
                self.send_response(200)
                self.end_headers()
                self.wfile.write(body)

            def do_POST(self):
                requests = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
                body = json.dumps({sid: model for sid, model in owner.projected.items() if sid in requests}).encode()
                self.send_response(200)
                self.end_headers()
                self.wfile.write(body)

            def log_message(self, *_):
                pass

        server = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Handler)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        self.write('.local/state/opencode/service.json', {'url': f'http://127.0.0.1:{server.server_port}', 'password': 'fixture'})
        self.write('.local/state/opencode/latest/tui/tabs.json', {
            'global': {'tabs': []}, 'cwd': {
                '/live': {'tabs': [{'sessionID': 'ses_idle'}, {'sessionID': 'ses_busy'}]},
                '/closed': {'tabs': [{'sessionID': 'ses_old'}]},
            },
        })
        path = self.home / '.local/share/opencode/opencode.db'
        path.parent.mkdir(parents=True)
        with closing(sqlite3.connect(path)) as db, db:
            db.execute('create table session_v2 (id, title, directory, parent_id, model)')
            db.executemany('insert into session_v2 values (?, ?, ?, ?, ?)', [
                ('ses_busy', 'Sync transcripts', '/live', None, None),
                ('ses_idle', 'Design viewer', '/live', None, None),
                ('ses_child', 'Inspect parser', '/live', 'ses_busy', None),
                ('ses_old', 'Yesterday task', '/closed', None, None),
            ])
        self.opencodedb = path
        self.service_port = server.server_port
        self.state['sessions'] = {
            'opencode:' + sid: {'owner': 'opencode:ses_busy' if sid == 'ses_child' else 'opencode:' + sid, 'prefix': 'openai-sub'}
            for sid in ['ses_busy', 'ses_idle', 'ses_child', 'ses_old', 'ses_deleted']
        }
        self.processes = patch.object(runtime, 'opencode_terminals', return_value={'123': '/live'})
        self.processes.start()
        self.addCleanup(self.processes.stop)

    def test_claude_shell_prompt_is_idle_and_native_busy_is_busy(self):
        for native, expected in [('shell', 'idle'), ('busy', 'busy'), ('waiting', 'waiting')]:
            with self.subTest(native=native):
                path = self.write('.claude/sessions/live.json', {
                    'pid': os.getpid(), 'sessionId': 'live', 'status': native,
                })
                self.assertEqual(runtime.live_sessions(self.home)['live']['status'], expected)
                path.unlink()

    def test_open_tabs_and_busy_sessions_are_deduplicated_and_children_separate(self):
        self.opencode()
        sessions = runtime.routed_sessions(self.home, self.state)
        output = runtime.channel_clients(self.state, sessions, ['openai-sub'])
        self.assertIn('OpenCode: 2 (1 busy), 1 agent', output)
        output += '\n'.join(runtime.session_lines(self.state, sessions))
        for title in ['Sync transcripts', 'Design viewer', 'Inspect parser']:
            self.assertIn(title, output)
        for stale in ['Yesterday task', 'ses_deleted', 'activity unverified']:
            self.assertNotIn(stale, output)
        self.assertFalse(sessions['opencode:ses_old']['current'])

    def test_opencode_model_change_is_visible_before_a_proxy_request(self):
        self.opencode()
        root = self.home / '.local/share/pantogram'
        old = {'owner': 'opencode:ses_idle', 'prefix': 'requesty-api', 'model': 'requesty-api/claude-sonnet-5-5'}
        state_path = self.write('.local/share/pantogram/balancing.state.json', {'sessions': {'opencode:ses_idle': old}})
        self.write('.local/share/pantogram/proxy.json', {'server': {'host': '127.0.0.1', 'port': self.service_port}, 'access': {'api-keys': ['fixture']}})
        self.write('.local/share/pantogram/routing.json', {
            'models': {'claude-opus-5-5': {'fallback': 'requesty-api/claude-opus-5-5'}, 'claude-fable-5-2': {'subscriptions': ['claude-sub-a/claude-fable-5-2']}},
        })
        for provider, model in [('auto-fallback', 'claude-opus-5-5'), ('requesty-api', 'policy/claude-haiku-5-5')]:
            with self.subTest(provider=provider):
                with closing(sqlite3.connect(self.opencodedb)) as db, db:
                    db.execute('update session_v2 set model=? where id=?', (json.dumps({'providerID': provider, 'id': model}), 'ses_idle'))
                self.projected = {'opencode:ses_idle': 'claude-sub-a/claude-opus-5-5'}
                state, live = runtime.session_snapshot(self.home, root)
                output = '\n'.join(runtime.session_lines(state, live))
                self.assertIn(model, output)
                if provider == 'auto-fallback':
                    self.assertRegex(output, r'OpenCode +idle +auto +claude-sub-a')
                    self.assertNotIn('Last routed', output)
                    self.assertNotIn('Next routed model', output)
                else:
                    self.assertRegex(output, r'OpenCode +idle +pinned +requesty-api')
        self.assertEqual(json.loads(state_path.read_text())['sessions']['opencode:ses_idle'], old)

    def test_open_tui_selection_takes_precedence_over_the_saved_session(self):
        self.opencode()
        with closing(sqlite3.connect(self.opencodedb)) as db, db:
            db.execute('update session_v2 set model=? where id=?',
                       (json.dumps({'providerID': 'requesty-api', 'id': 'claude-sonnet-5-5'}), 'ses_idle'))
        self.write('.local/state/opencode/latest/tui/tabs.json', {
            'cwd': {'/live': {'tabs': [{'sessionID': 'ses_idle'}, {'sessionID': 'ses_old'}]}},
        })
        self.write('.local/share/pantogram/opencode-tui/123.json', {
            'sessions': {'ses_idle': {'providerID': 'auto-fallback', 'id': 'claude-sonnet-5-5', 'observedAt': 1}},
        })
        self.write('.local/share/pantogram/opencode-tui/999.json', {
            'sessions': {'ses_old': {'providerID': 'requesty-api', 'id': 'claude-sonnet-5-5', 'observedAt': 2}},
        })
        sessions = runtime.routed_sessions(self.home, self.state)
        self.assertEqual(sessions['opencode:ses_idle']['selected_model'], 'auto-fallback/claude-sonnet-5-5')
        self.assertFalse(sessions['opencode:ses_old']['current'])

    def test_current_external_opencode_selection_overrides_an_old_proxy_binding(self):
        self.opencode()
        self.write('.local/share/pantogram/opencode-tui/123.json', {
            'sessions': {'ses_idle': {'providerID': 'anthropic', 'id': 'claude-sonnet-5-5', 'observedAt': 1}},
        })
        sessions = runtime.routed_sessions(self.home, self.state)
        for history in (False, True):
            self.assertNotIn('Design viewer', '\n'.join(runtime.session_lines(self.state, sessions, include_history=history)))
        output = '\n'.join(runtime.session_lines(self.state, sessions, include_external=True))
        self.assertRegex(output, r'OpenCode +idle +direct +.*anthropic/claude-sonnet-5-5 +Design viewer')
        self.assertIn('OpenCode: 1 (1 busy), 1 agent', runtime.channel_clients(self.state, sessions, ['openai-sub']))

    def test_opencode_api_failure_is_visible_and_does_not_claim_idle_from_stale_state(self):
        self.opencode()
        self.active = None
        with self.assertRaisesRegex(RuntimeError, 'OpenCode.*503'):
            runtime.routed_sessions(self.home, self.state)

    def test_slow_opencode_status_is_an_explicit_error(self):
        self.opencode()
        with patch.object(runtime.urllib.request.OpenerDirector, 'open', side_effect=TimeoutError), self.assertRaisesRegex(RuntimeError, 'OpenCode.*timed out'):
            runtime.routed_sessions(self.home, self.state)

    def test_database_open_failure_is_named_without_discarding_other_clients_and_recovers(self):
        self.opencode()
        self.write('.claude/sessions/cc.json', {'pid': os.getpid(), 'sessionId': 'cc', 'name': 'Keep working'})
        self.state['sessions']['cc'] = {'owner': 'cc', 'prefix': 'openai-sub'}
        with patch.object(runtime.sqlite3, 'connect', side_effect=sqlite3.OperationalError('unable to open database file')):
            sessions = runtime.routed_sessions(self.home, self.state)
        output = runtime.channel_clients(self.state, sessions, ['openai-sub']) + '\n'.join(runtime.session_lines(self.state, sessions))
        self.assertIn('Claude Code: 1', output)
        self.assertIn(str(self.home / '.local/share/opencode/opencode.db'), output)
        self.assertIn('unable to open database file', output)
        self.assertNotIn('OpenCode: 0', output)
        self.assertTrue(self.state['session_errors'])
        history = runtime.session_lines(self.state, sessions, include_history=True)
        self.assertFalse(any(line.split()[1:3] == ['OpenCode', 'inactive'] for line in history))
        path = self.home / '.local/share/opencode/opencode.db'
        moved = path.with_suffix('.away')
        path.rename(moved)
        sessions = runtime.routed_sessions(self.home, self.state)
        self.assertIn(str(path), self.state['session_errors']['OpenCode'])
        moved.rename(path)
        sessions = runtime.routed_sessions(self.home, self.state)
        self.assertFalse(self.state['session_errors'])
        self.assertIn('OpenCode: 2', runtime.channel_clients(self.state, sessions, ['openai-sub']))

    def test_saved_tabs_require_a_local_tui_not_a_management_or_remote_client(self):
        arguments = {
            '10': ['/bin/opencode'], '11': ['/bin/opencode', 'mini'],
            '12': ['/bin/opencode', 'models'], '13': ['/bin/opencode', '--server=http://remote:1000'],
            '14': ['/bin/sh', '-c', 'opencode'], '15': ['/bin/opencode', '--log-level', 'warn', 'models'],
            '16': ['/bin/opencode', '--prompt', "Don't stop --server is quoted text"],
        }
        processes = '\n'.join(pid + ' ' + ' '.join(args) for pid, args in arguments.items())

        def command(args, **_):
            if args[0] == 'ps':
                return SimpleNamespace(stdout=processes)
            pids = args[args.index('-p') + 1].split(',')
            return SimpleNamespace(returncode=0, stderr='', stdout='\n'.join(f'p{pid}\nn/client/{pid}' for pid in pids))

        with patch.object(runtime.subprocess, 'run', side_effect=command), patch.object(runtime, 'process_arguments', side_effect=arguments.__getitem__):
            self.assertEqual(runtime.opencode_terminals(), {'10': '/client/10', '11': '/client/11', '16': '/client/16'})

    def test_process_arguments_reports_zombie_and_reaped_pids_as_gone(self):
        with subprocess.Popen(['/bin/sleep', '60']) as process:
            try:
                self.assertEqual(runtime.process_arguments(str(process.pid)), ['/bin/sleep', '60'])
            finally:
                process.terminate()
                queue = select.kqueue()  # waits for exit without reaping; os.waitid does not exist on macOS
                try:
                    exited = select.kevent(process.pid, select.KQ_FILTER_PROC, select.KQ_EV_ADD | select.KQ_EV_ONESHOT, select.KQ_NOTE_EXIT)
                    self.assertTrue(queue.control([exited], 1, 5))
                finally:
                    queue.close()
                try:
                    with self.assertRaises(ProcessLookupError):
                        runtime.process_arguments(str(process.pid))
                finally:
                    process.wait(timeout=3)
        with self.assertRaises(ProcessLookupError):
            runtime.process_arguments(str(process.pid))

    def test_native_codex_uses_held_locks_titles_account_match_and_separates_agents(self):
        auth_path = self.write('.codex/auth.json', {'auth_mode': 'chatgpt', 'tokens': {'account_id': 'same-account'}})
        auth = self.write('.local/share/pantogram/auth/openai.json', {'type': 'codex', 'prefix': 'openai-sub', 'account_id': 'same-account'})
        self.database_rows([
                ('root', 'First prompt', 'Pantogram', 'gpt-6.1-sol', 'openai', 'vscode', '/project'),
                ('agent', 'Guardian review', None, 'codex-auto-review', 'openai', '{"subagent":{}}', '/project'),
                ('closed', 'Old chat', None, 'gpt-6.1-sol', 'openai', 'cli', '/project'),
        ])
        for sid in ['root', 'agent', 'closed']:
            lock = self.home / f'.codex/thread-writer-locks/{sid}.lock'
            lock.parent.mkdir(exist_ok=True)
            lock.touch()
            if sid != 'closed':
                stream = lock.open()
                self.addCleanup(stream.close)
                fcntl.flock(stream, fcntl.LOCK_EX | fcntl.LOCK_NB)
        sessions = runtime.routed_sessions(self.home, self.state)
        output = runtime.channel_clients(self.state, sessions, ['openai-sub'])
        self.assertIn('Codex: 1, 1 agent', output)
        default = '\n'.join(runtime.session_lines(self.state, sessions))
        self.assertNotIn('Guardian review', default)
        self.assertNotIn('Codex', default)
        output += '\n'.join(runtime.session_lines(self.state, sessions, include_external=True))
        self.assertIn('Pantogram', output)
        self.assertIn('Guardian review', output)
        self.assertNotIn('Old chat', output)
        self.assertNotIn('Claude Code:', output)
        auth_path.write_text(json.dumps({'auth_mode': 'apikey', 'OPENAI_API_KEY': 'fixture', 'tokens': {'account_id': 'same-account'}}))
        other_state = {'sessions': {}}
        sessions = runtime.routed_sessions(self.home, other_state)
        self.assertNotIn('Codex:', runtime.channel_clients(other_state, sessions, ['openai-sub']))
        sessions = runtime.routed_sessions(self.home, other_state, include_external=True)
        output = '\n'.join(runtime.session_lines(other_state, sessions, include_external=True))
        self.assertRegex(output, r'Codex +open +direct +.*gpt-6.1-sol +Pantogram')
        self.assertNotIn('Old chat', output)
        auth_path.write_text(json.dumps({'auth_mode': 'chatgpt', 'tokens': {'account_id': 'same-account'}}))
        auth.write_text(json.dumps({'type': 'codex', 'prefix': 'openai-sub', 'account_id': 'different-account'}))
        other_state = {'sessions': {}}
        sessions = runtime.routed_sessions(self.home, other_state)
        self.assertNotIn('Codex:', runtime.channel_clients(other_state, sessions, ['openai-sub']))


if __name__ == '__main__':
    unittest.main()
