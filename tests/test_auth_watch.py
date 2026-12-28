import http.server
import json
import os
import subprocess
import tempfile
import threading
import time
import unittest
from pathlib import Path

from hermetic import hermetic_env

MONITOR = Path(__file__).resolve().parents[1] / 'auth_watch.py'


class AutomaticAuthorization(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory(dir=Path(__file__).resolve().parents[1])
        self.addCleanup(self.directory.cleanup)
        self.home = Path(self.directory.name)
        self.root = self.home / '.local/share/pantogram'
        (self.root / 'auth').mkdir(parents=True)
        self.auth = self.root / 'auth/known.json'
        self.auth.write_text(json.dumps({'type': 'claude', 'prefix': 'anthropic', 'email': 'expected@example.com', 'organization_uuid': 'expected-org', 'access_token': 'expired', 'refresh_token': 'invalid'}))
        self.credential = {'name': self.auth.name, 'provider': 'claude', 'status': 'error', 'status_message': 'unauthorized (refresh token invalid)', 'disabled': False, 'unavailable': True}
        self.oauth_status = {'status': 'wait'}
        self.started = []
        self.refreshed = []
        self.refresh_error = None
        owner = self

        class Handler(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                if self.path != '/v8/management/credentials/refresh' or self.headers.get('Authorization') != 'Bearer fixture-management':
                    self.send_error(400)
                    return
                owner.refreshed.append(json.loads(self.rfile.read(int(self.headers['Content-Length']))))
                if owner.refresh_error:
                    body = json.dumps({'error': owner.refresh_error}).encode()
                    self.send_response(500)
                    self.end_headers()
                    self.wfile.write(body)
                    return
                owner.credential.update(status='active', status_message='', unavailable=False)
                body = b'{"ok":true}'
                self.send_response(200)
                self.send_header('Content-Length', str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def do_GET(self):
                if self.headers.get('Authorization') != 'Bearer fixture-management':
                    self.send_error(401)
                    return
                if self.path.endswith('/credentials'):
                    data = {'files': [owner.credential]}
                elif '/auth-url?' in self.path:
                    owner.started.append(self.path)
                    provider = owner.credential['provider']
                    data = {'status': 'ok', 'state': f'state-{len(owner.started)}', 'url': f'https://{provider}.example/authorize?attempt={len(owner.started)}'}
                else:
                    data = owner.oauth_status
                body = json.dumps(data).encode()
                self.send_response(200)
                self.send_header('Content-Length', str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def log_message(self, *_):
                pass

        self.server = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Handler)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.addCleanup(self.server.server_close)
        self.addCleanup(self.server.shutdown)
        (self.root / 'proxy.json').write_text(json.dumps({'server': {'host': '127.0.0.1', 'port': self.server.server_port}}))
        (self.root / 'management.key').write_text('fixture-management')
        (self.root / 'auth.json').write_text(json.dumps({'chrome-profiles': {'anthropic': 'Default', 'codex': 'Profile 1'}}))
        chrome = self.home / 'Library/Application Support/Google/Chrome'
        chrome.mkdir(parents=True)
        (chrome / 'Local State').write_text(json.dumps({'profile': {'info_cache': {'Default': {'name': 'Personal'}, 'Profile 1': {'name': 'Business'}}}}))
        binary = self.home / 'bin/open'
        binary.parent.mkdir()
        binary.write_text('#!/usr/bin/env python3\nimport json,os,sys\nfrom pathlib import Path\nwith (Path(os.environ["HOME"])/"opened.jsonl").open("a") as f:f.write(json.dumps(sys.argv[1:])+"\\n")\n')
        binary.chmod(0o700)

        self.dialog = binary.with_name('osascript')
        self.dialog.write_text('#!/bin/sh\necho "Sign In"\n')
        self.dialog.chmod(0o700)

    def test_expired_account_prompts_before_starting_oauth_and_later_snoozes(self):
        self.credential.update(status='active', status_message='', unavailable=False)
        auth = json.loads(self.auth.read_text())
        auth['expired'] = '2020-01-01T00:00:00Z'
        self.auth.write_text(json.dumps(auth))
        self.dialog.write_text('#!/bin/sh\necho "$@" >> "$HOME/prompts"\necho Later\n')
        for _ in range(2):
            result = self.run_monitor()
            self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.started, [])
        self.assertEqual(self.opened(), [])
        prompts = (self.home / 'prompts').read_text()
        self.assertEqual(prompts.count(auth['email']), 1)
        self.assertIn(auth['prefix'], prompts)
        self.assertIn('EXPIRED', prompts)

    def run_monitor(self):
        return subprocess.run(['python3', str(MONITOR)], env=hermetic_env(HOME=str(self.home), PATH=str(self.home / 'bin') + ':' + os.environ['PATH']), capture_output=True, text=True, timeout=10, check=False)

    def opened(self):
        path = self.home / 'opened.jsonl'
        return [json.loads(line) for line in path.read_text().splitlines()] if path.exists() else []

    def test_uses_configured_chrome_profile_instead_of_active_browser(self):
        result = self.run_monitor()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.opened()[0], ['-na', 'Google Chrome', '--args', '--profile-directory=Default', '--new-window', 'https://claude.example/authorize?attempt=1&orgUUID=expected-org'])

    def test_missing_profile_fails_before_starting_oauth(self):
        (self.root / 'auth.json').write_text('{"chrome-profiles": {}}')
        result = self.run_monitor()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('Chrome profile', result.stderr)
        self.assertEqual(self.opened(), [])
        self.assertEqual(self.started, [])

    def test_reauth_command_waits_for_renewal_and_clears_stale_sdk_auth(self):
        self.refresh_error = 'invalid_grant: Refresh token expired'
        command = MONITOR.parent / 'bin/pantogram'
        process = subprocess.Popen(['python3', str(command), 'reauth', 'anthropic'], env=hermetic_env(HOME=str(self.home), PATH=str(self.home / 'bin') + ':' + os.environ['PATH']), stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        def close_process():
            if process.poll() is None:
                process.kill()
            process.wait(timeout=2)
            process.stdout.close()
            process.stderr.close()
        self.addCleanup(close_process)
        deadline = time.monotonic() + 5
        while not self.opened() and process.poll() is None and time.monotonic() < deadline:
            time.sleep(.05)
        self.assertTrue(self.opened(), 'reauth did not open the configured Chrome profile')
        self.assertIn('--profile-directory=Default', self.opened()[0])
        self.assertIsNone(process.poll(), 'reauth returned before login completed')
        auth = json.loads(self.auth.read_text())
        auth.update(access_token='renewed', refresh_token='renewed')
        self.auth.write_text(json.dumps(auth))
        self.oauth_status = {'status': 'ok'}
        self.credential['status_message'] = 'invalid grant (retrying)'
        self.refresh_error = None
        stdout, stderr = process.communicate(timeout=8)
        self.assertEqual(process.returncode, 0, stderr)
        self.assertIn('anthropic: authorized', stdout)
        self.assertEqual(self.refreshed, [{'name': self.auth.name}, {'name': self.auth.name}])

    def test_opens_once_and_can_reauthorize_a_new_failure(self):
        result = self.run_monitor()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual([args[-1] for args in self.opened()], ['https://claude.example/authorize?attempt=1&orgUUID=expected-org'])
        self.assertIn('provider=claude', self.started[0])
        self.assertIn('is_webui=true', self.started[0])
        self.assertEqual(self.run_monitor().returncode, 0)
        self.assertEqual(len(self.opened()), 1)
        auth = json.loads(self.auth.read_text())
        auth.update(access_token='renewed', refresh_token='renewed')
        self.auth.write_text(json.dumps(auth))
        self.oauth_status = {'status': 'ok'}
        self.credential.update(status='active', status_message='', unavailable=False)
        result = self.run_monitor()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.credential.update(status='error', status_message='invalid grant (retrying)', unavailable=True)
        self.assertEqual(self.run_monitor().returncode, 0)
        self.assertEqual(len(self.opened()), 2)

    def test_codex_opens_its_own_provider(self):
        auth = json.loads(self.auth.read_text())
        auth.update(type='codex', prefix='codex', account_id='expected-account')
        self.auth.write_text(json.dumps(auth))
        self.credential['provider'] = 'codex'
        result = self.run_monitor()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual([args[-1] for args in self.opened()], ['https://codex.example/authorize?attempt=1'])
        self.assertIn('--profile-directory=Profile 1', self.opened()[0])

    def test_recovery_elsewhere_rearms_monitor_during_pending_login(self):
        self.assertEqual(self.run_monitor().returncode, 0)
        auth = json.loads(self.auth.read_text())
        auth.update(access_token='renewed-elsewhere', refresh_token='renewed-elsewhere')
        self.auth.write_text(json.dumps(auth))
        self.credential.update(status='active', status_message='', unavailable=False)
        self.assertEqual(self.run_monitor().returncode, 0)
        self.credential.update(status='error', status_message='unauthorized', unavailable=True)
        self.assertEqual(self.run_monitor().returncode, 0)
        self.assertEqual(len(self.opened()), 2)

    def test_does_not_prompt_for_disabled_quota_network_or_healthy_credentials(self):
        for disabled, status, message, unavailable in [(True, 'error', 'invalid grant', True), (False, 'active', '', False), (False, 'error', 'rate_limit_exceeded', True), (False, 'error', 'token expired', True)]:
            with self.subTest(message=message, disabled=disabled):
                self.credential.update(disabled=disabled, status=status, status_message=message, unavailable=unavailable)
                result = self.run_monitor()
                self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.opened(), [])
        self.assertEqual(self.started, [])

    def test_cancelled_login_is_reported_without_a_browser_storm(self):
        self.assertEqual(self.run_monitor().returncode, 0)
        self.oauth_status = {'status': 'error', 'error': 'authorization cancelled'}
        result = self.run_monitor()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('authorization cancelled', result.stderr)
        self.run_monitor()
        self.assertEqual(len(self.opened()), 1)

    def test_failed_login_retries_after_backoff_without_changed_credentials(self):
        self.assertEqual(self.run_monitor().returncode, 0)
        self.oauth_status = {'status': 'error', 'error': 'Timeout waiting for OAuth callback'}
        result = self.run_monitor()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('Timeout waiting for OAuth callback', result.stderr)
        self.assertEqual(self.run_monitor().returncode, 0)
        self.assertEqual(len(self.opened()), 1)
        path = self.root / 'auth-watch.state.json'
        state = json.loads(path.read_text())
        self.assertGreater(state[self.auth.name]['retry_at'], time.time())
        state[self.auth.name]['retry_at'] = time.time() - 1
        path.write_text(json.dumps(state))
        self.oauth_status = {'status': 'wait'}
        self.assertEqual(self.run_monitor().returncode, 0)
        self.assertEqual(len(self.opened()), 2)
        self.assertEqual(self.run_monitor().returncode, 0)
        self.assertEqual(len(self.opened()), 2)

    def test_legacy_failed_attempt_without_retry_deadline_is_rearmed(self):
        self.assertEqual(self.run_monitor().returncode, 0)
        path = self.root / 'auth-watch.state.json'
        state = json.loads(path.read_text())
        state[self.auth.name].pop('state')
        path.write_text(json.dumps(state))
        self.assertEqual(self.run_monitor().returncode, 0)
        self.assertEqual(len(self.opened()), 2)

    def test_successful_login_refreshes_sdk_still_rejecting_old_credentials(self):
        self.assertEqual(self.run_monitor().returncode, 0)
        auth = json.loads(self.auth.read_text())
        auth.update(access_token='renewed', refresh_token='renewed')
        self.auth.write_text(json.dumps(auth))
        self.oauth_status = {'status': 'ok'}
        self.credential['status_message'] = 'invalid grant (retrying)'
        result = self.run_monitor()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.refreshed, [{'name': self.auth.name}])
        self.assertNotIn(self.auth.name, json.loads((self.root / 'auth-watch.state.json').read_text()))
        self.assertEqual(self.run_monitor().returncode, 0)
        self.assertEqual(len(self.refreshed), 1)

    def test_wrong_account_cannot_be_promoted_into_known_route(self):
        self.assertEqual(self.run_monitor().returncode, 0)
        other = self.root / 'auth/other.json'
        other.write_text(json.dumps({'type': 'claude', 'email': 'other@example.com', 'access_token': 'other', 'refresh_token': 'other'}))
        self.oauth_status = {'status': 'ok'}
        result = self.run_monitor()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('known credential', result.stderr)
        self.assertNotIn('prefix', json.loads(other.read_text()))
        self.assertEqual(json.loads(self.auth.read_text())['access_token'], 'expired')
        self.run_monitor()
        self.assertEqual(len(self.opened()), 1)


if __name__ == '__main__':
    unittest.main(failfast=True)
