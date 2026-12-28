import http.server
import json
import os
import plistlib
import subprocess
import tempfile
import threading
import time
import unittest
import uuid
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

from hermetic import hermetic_env

LAUNCHER = Path(__file__).resolve().parents[1] / 'bin/pantogram-claude'
# The launcher accepts any `claude` it finds, so a test PATH must not carry the invoking session's own.
BASE_PATH = os.pathsep.join(d for d in os.environ['PATH'].split(os.pathsep) if not (Path(d) / 'claude').exists())


class LauncherHandshake(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory(dir=Path(__file__).resolve().parents[1])
        self.addCleanup(self.directory.cleanup)
        self.home = Path(self.directory.name)
        self.routes = {'claude-sub/claude-opus-5-5': 1000000, 'requesty-api/claude-opus-5-5': 1000000, 'openai-sub/gpt-6.1-sol': 500000}
        self.codex_routes = None
        self.efforts = []
        self.partial_requests = 0
        self.requests = []
        owner = self

        class Handler(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                owner.requests.append((self.path, self.headers.get('Anthropic-Version')))
                if '?client_version=' in self.path:
                    routes = owner.codex_routes if owner.codex_routes is not None else owner.routes
                    body = {'models': [{'slug': name, 'context_window': size, 'supported_reasoning_levels': owner.efforts} for name, size in routes.items()]}
                elif self.headers.get('Anthropic-Version'):
                    routes = owner.routes
                    if owner.partial_requests:
                        owner.partial_requests -= 1
                        routes = dict(list(routes.items())[:1])
                    body = {'data': [{'id': name, **({'max_input_tokens': size} if size is not None else {})} for name, size in routes.items()]}
                else:
                    body = {'data': [{'id': name} for name in owner.routes]}
                data = json.dumps(body).encode()
                self.send_response(200)
                self.send_header('Content-Length', str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            def log_message(self, *_):
                pass

        self.server = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Handler)
        thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        thread.start()
        self.addCleanup(self.server.server_close)
        self.addCleanup(self.server.shutdown)
        root = self.home / '.local/share/pantogram'
        root.mkdir(parents=True)
        (root / 'bin').mkdir()
        (root / 'auth.plist').write_bytes(plistlib.dumps({'Label': 'test.pantogram.auth'}))
        (root / 'bin/claude').symlink_to(LAUNCHER)
        (root / 'proxy.json').write_text(json.dumps({'server': {'host': '127.0.0.1', 'port': self.server.server_port}, 'access': {'api-keys': ['fixture']}, 'api-keys': {'openai-compatibility': [{'prefix': 'requesty-api', 'models': [{'name': 'claude-opus-5-5'}]}]}}))
        self.base_url = f'http://127.0.0.1:{self.server.server_port}'
        self.settings = self.home / '.claude/settings.json'
        self.settings.parent.mkdir()
        self.settings.write_text(json.dumps({'model': next(reversed(self.routes)), 'env': {'ANTHROPIC_BASE_URL': self.base_url, 'ANTHROPIC_DEFAULT_MODEL': next(reversed(self.routes)), 'ANTHROPIC_DEFAULT_OPUS_MODEL': 'claude-sub/claude-opus-5-5', 'CLAUDE_CODE_MAX_CONTEXT_TOKENS': '500000', 'ENABLE_TOOL_SEARCH': 'true'}}))
        binary = self.home / 'bin/claude-original'
        binary.parent.mkdir()
        (binary.parent / 'claude').symlink_to(LAUNCHER)
        binary.write_text('''#!/usr/bin/env python3
import json,os,subprocess,sys
args=sys.argv[1:]
result={"args":args,"env":dict(os.environ)}
if "--probe-child" in args or "--probe-grandchild" in args:
    marker="--probe-grandchild" if "--probe-child" in args else "--leaf"
    child=subprocess.run(["claude","--model","sonnet",marker],env={**os.environ,"CLAUDE_CODE_SESSION_ID":"native-parent"},stdin=subprocess.DEVNULL,capture_output=True,text=True,check=True)
    result["child"]=json.loads(child.stdout)
print(json.dumps(result))
''')
        binary.chmod(0o700)
        launchctl = binary.with_name('launchctl')
        launchctl.write_text('#!/usr/bin/env python3\nimport json,os,sys,time\nfrom pathlib import Path\nhome=Path(os.environ["HOME"]); registered=home/"auth-registered"\nif sys.argv[1]=="print":\n    exists=registered.exists()\n    if not exists:time.sleep(.2)\n    sys.exit(0 if exists else 1)\ntry:registered.mkdir()\nexcept FileExistsError:sys.exit(1)\nwith (home/"launchctl.jsonl").open("a") as f:f.write(json.dumps(sys.argv[1:])+"\\n")\n')
        launchctl.chmod(0o700)

    def launch(self, *args, extra_env=None, timeout=40):
        env = hermetic_env(**{'HOME': str(self.home), 'PATH': str(self.home / 'bin') + ':' + BASE_PATH, **(extra_env or {})})
        return subprocess.run([str(LAUNCHER), *(args or ['--version'])], env=env, stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=timeout, check=False)

    def headers(self, process):
        return dict(line.split(': ', 1) for line in process['env']['ANTHROPIC_CUSTOM_HEADERS'].splitlines())

    def test_matching_catalogs_execute_client(self):
        result = self.launch()
        self.assertEqual(result.returncode, 0, result.stderr)
        process = json.loads(result.stdout)
        self.assertEqual(process['args'], ['--autocompact=auto', '--version'])
        self.assertEqual(self.headers(process)['X-Pantogram-Initial-Model'], next(reversed(self.routes)))
        self.assertTrue(any(header for _, header in self.requests))
        self.assertTrue(any('?client_version=' in path for path, _ in self.requests))
        calls = [json.loads(line) for line in (self.home / 'launchctl.jsonl').read_text().splitlines()]
        self.assertIn(['bootstrap', f'gui/{os.getuid()}', str(self.home / '.local/share/pantogram/auth.plist')], calls)

    def test_restored_model_variable_does_not_override_the_saved_model(self):
        result = self.launch(extra_env={'ANTHROPIC_MODEL': 'claude-restored'})
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertNotIn('ANTHROPIC_MODEL', json.loads(result.stdout)['env'])

    def test_no_auth_token_variable_competes_with_the_key_helper(self):
        result = self.launch(extra_env={'ANTHROPIC_AUTH_TOKEN': 'inherited'})
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertNotIn('ANTHROPIC_AUTH_TOKEN', json.loads(result.stdout)['env'])

    def publish(self):
        subprocess.run(['python3', str(LAUNCHER.parents[1] / 'proxy_runtime.py'), '--publish-models'], env=hermetic_env(HOME=str(self.home), PATH=str(self.home / 'bin') + ':' + BASE_PATH), capture_output=True, text=True, timeout=10, check=True)

    def test_live_catalog_is_published_through_the_settings_symlink(self):
        tracked = self.home / 'tracked-settings.json'
        self.settings.rename(tracked)
        self.settings.symlink_to(tracked)
        before = json.loads(tracked.read_text())
        self.routes['requesty-api/claude-opus-5-5'] = 272000
        self.publish()
        published = json.loads(tracked.read_text())
        picker = published.pop('modelPicker')
        self.assertTrue(self.settings.is_symlink())
        self.assertEqual(published, before)
        self.assertEqual({item['model'] for item in picker['options']}, set(self.routes) - {'requesty-api/claude-opus-5-5'})
        written = tracked.stat()
        self.publish()
        self.assertEqual(tracked.stat().st_ino, written.st_ino)
        self.routes['openai-sub/gpt-6.2-sol'] = 500000
        self.publish()
        self.assertIn('openai-sub/gpt-6.2-sol', [item['model'] for item in json.loads(tracked.read_text())['modelPicker']['options']])

    def test_shared_catalog_preserves_upstream_effort_choices(self):
        self.efforts = [{'effort': 'low'}, {'effort': 'high'}]
        result = subprocess.run(
            ['python3', str(LAUNCHER.parent.parent / 'proxy_runtime.py')],
            env=hermetic_env(HOME=str(self.home), PATH=str(self.home / 'bin') + ':' + BASE_PATH),
            capture_output=True, text=True, timeout=10, check=True,
        )
        for model in json.loads(result.stdout)['models']:
            self.assertEqual(model['supported_reasoning_levels'], self.efforts)

    def test_fresh_family_alias_uses_default_channel_as_initial_context(self):
        result = self.launch('--model', 'sonnet')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.headers(json.loads(result.stdout))['X-Pantogram-Initial-Model'], next(reversed(self.routes)))

    def test_undersized_optional_route_warns_and_is_not_selectable(self):
        self.routes['requesty-api/claude-opus-5-5'] = 272000
        self.codex_routes = {**self.routes, 'requesty-api/claude-opus-5-5': 260000}
        result = self.launch()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('requesty-api/claude-opus-5-5', result.stderr)
        self.assert_rejected(self.launch('--model', 'requesty-api/claude-opus-5-5'), 'requesty-api/claude-opus-5-5')

    def test_window_declared_below_the_requirement_is_dropped_without_warning(self):
        path = self.home / '.local/share/pantogram/proxy.json'
        config = json.loads(path.read_text())
        config['api-keys']['claude'] = [{'prefix': 'requesty-api', 'models': [{'name': 'upstream', 'alias': 'claude-opus-5-5', 'max-context-length': 200000}]}]
        path.write_text(json.dumps(config))
        self.routes['requesty-api/claude-opus-5-5'] = 200000
        result = self.launch()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertNotIn('requesty-api/claude-opus-5-5', result.stderr)
        self.assert_rejected(self.launch('--model', 'requesty-api/claude-opus-5-5'), 'requesty-api/claude-opus-5-5')

    def test_nested_claude_calls_name_their_parent_session_without_recursion(self):
        result = self.launch('--probe-child')
        self.assertEqual(result.returncode, 0, result.stderr)
        parent = json.loads(result.stdout)
        self.assertNotIn('X-Pantogram-Parent-Session-Id', self.headers(parent))
        for child in (parent['child'], parent['child']['child']):
            self.assertEqual(child['args'][:3], ['--autocompact=auto', '--model', 'sonnet'])
            self.assertEqual(self.headers(child)['X-Pantogram-Parent-Session-Id'], 'native-parent')
            self.assertEqual(child['env']['ANTHROPIC_BASE_URL'], self.base_url)

    def test_private_path_resolves_native_binary(self):
        path = os.pathsep.join([str(self.home / '.local/share/pantogram/bin'), str(self.home / 'bin'), BASE_PATH])
        result = self.launch('--probe-child', extra_env={'PATH': path}, timeout=5)
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_claude_original_resolving_to_a_pantogram_entrypoint_fails_without_looping(self):
        original = self.home / 'bin/claude-original'
        for entrypoint in (self.home / '.local/share/pantogram/bin/claude', LAUNCHER):
            with self.subTest(entrypoint=str(entrypoint)):
                original.unlink()
                original.symlink_to(entrypoint)
                result = self.launch(timeout=3)
                self.assertEqual(result.returncode, 1)
                self.assertEqual(result.stdout, '')

    def test_launcher_starts_from_inside_a_pantogram_session(self):
        first = self.launch()
        self.assertEqual(first.returncode, 0, first.stderr)
        result = self.launch(extra_env={'PATH': json.loads(first.stdout)['env']['PATH']}, timeout=10)
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_missing_claude_original_fails_instead_of_resolving_claude(self):
        (self.home / 'bin/claude-original').unlink()
        result = self.launch(timeout=3)
        self.assertEqual(result.returncode, 1)
        self.assertEqual(result.stdout, '')
        self.assertIn('claude-original', result.stderr)

    def test_cmux_wrapper_is_pointed_at_the_launcher(self):
        result = self.launch()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads(result.stdout)['env']['CMUX_CUSTOM_CLAUDE_PATH'], str(LAUNCHER))

    def test_cmux_restore_environment_runs_the_launcher_before_the_native_client(self):
        first = self.launch()
        self.assertEqual(first.returncode, 0, first.stderr)
        captured = json.loads(first.stdout)['env']['CMUX_CUSTOM_CLAUDE_PATH']
        cmux = Path('/Applications/cmux.app/Contents/Resources/bin/cmux-claude-wrapper')
        directory = self.home / 'cmux-bin'
        directory.mkdir()
        (directory / 'claude').symlink_to(cmux)
        env = hermetic_env(HOME=str(self.home), PATH=os.pathsep.join([str(directory), str(self.home / 'bin'), BASE_PATH]), CMUX_SURFACE_ID='', CMUX_CUSTOM_CLAUDE_PATH=captured)
        result = subprocess.run([str(directory / 'claude'), '--resume', 'checkpoint'], env=env, stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=10, check=False)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads(result.stdout)['args'], ['--autocompact=auto', '--resume', 'checkpoint'])

    def test_settings_passed_by_the_cmux_wrapper_reach_the_native_client(self):
        result = self.launch('--session-id', 'x', '--settings', '{"hooks":{}}', '--resume', 'checkpoint')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads(result.stdout)['args'], ['--autocompact=auto', '--session-id', 'x', '--settings', '{"hooks":{}}', '--resume', 'checkpoint'])

    def test_launcher_and_children_never_execute_the_cmux_shim(self):
        directory = self.home / 'cmux-cli-shims' / 'surface'
        directory.mkdir(parents=True)
        marker = self.home / 'cmux-shim-ran'
        shim = directory / 'claude'
        shim.write_text(f'#!/bin/sh\ntouch {marker}\nexit 1\n')
        shim.chmod(0o700)
        path = os.pathsep.join([str(directory), str(self.home / 'bin'), BASE_PATH])
        result = self.launch('--probe-child', extra_env={'PATH': path}, timeout=5)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse(marker.exists())

    def test_nested_claude_starts_inside_a_live_cmux_surface(self):
        cmux = '/Applications/cmux.app/Contents/Resources/bin/cmux'

        def call(*args):
            return subprocess.run([cmux, *args], capture_output=True, text=True, timeout=10, check=True).stdout

        workspace = call('workspace', 'create', '--name', 'pantogram-nested-regression', '--cwd', str(self.home), '--command', '/bin/zsh -f', '--focus', 'false').strip().split()[-1]
        self.addCleanup(call, 'workspace', 'close', '--workspace', workspace, '--force')
        surface = json.loads(call('--json', '--id-format', 'uuids', 'list-panels', '--workspace', workspace))['surfaces'][0]['id']
        directory = self.home / 'cmux-cli-shims' / surface
        directory.mkdir(parents=True)
        (directory / 'claude').symlink_to(Path(cmux).with_name('cmux-claude-wrapper'))
        live = {name: os.environ[name] for name in ('CMUX_SOCKET_PATH', 'CMUX_SOCKET_CAPABILITY')}
        path = os.pathsep.join([str(directory), str(self.home / 'bin'), BASE_PATH])
        env = hermetic_env(HOME=str(self.home), PATH=path, CMUX_SURFACE_ID=surface, CMUX_CUSTOM_CLAUDE_PATH=str(LAUNCHER), **live)
        result = subprocess.run([str(directory / 'claude'), '--probe-child'], env=env, stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=20, check=False)
        self.assertEqual(result.returncode, 0, result.stderr)
        process = json.loads(result.stdout)
        self.assertNotIn('cmux_claude_wrapper_reexec_guard', process['env'])
        self.assertEqual(process['child']['args'][-1], '--probe-grandchild')

    def test_native_client_window_ignores_saved_window_and_larger_other_model(self):
        binary = self.home / 'bin/claude-original'
        binary.unlink()
        binary.symlink_to((Path.home() / '.local/bin/claude-original').resolve())

        def window(extra_env):
            # The native default otherwise depends on whether the client reached its remote configuration.
            result = self.launch('--bare', '-p', '/autocompact', '--model', 'claude-sub/claude-opus-5-5', extra_env={'CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC': '1', **extra_env})
            self.assertEqual(result.returncode, 0, result.stderr)
            return result.stdout

        default = window({})
        self.assertRegex(default, r'\d+[km] tokens')
        self.routes['requesty-api/gpt-6.1-sol'] = 1050000
        self.settings.write_text(json.dumps({**json.loads(self.settings.read_text()), 'autoCompactWindow': 500000}))
        for extra_env in ({}, {'CLAUDE_CODE_SESSION_ID': 'native-parent'}):
            self.assertEqual(window(extra_env), default)

    def test_cmux_restore_keeps_auto_compaction_value(self):
        result = self.launch()
        self.assertEqual(result.returncode, 0, result.stderr)
        interactive_args = json.loads(result.stdout)['args'][:-1]
        cmux = '/Applications/cmux.app/Contents/Resources/bin/cmux'

        def call(*args):
            return subprocess.run([cmux, *args], capture_output=True, text=True, timeout=10, check=True).stdout

        workspace = call('workspace', 'create', '--name', 'pantogram-restore-regression', '--cwd', str(self.home), '--command', '/bin/zsh -f', '--focus', 'false').strip().split()[-1]
        self.addCleanup(call, 'workspace', 'close', '--workspace', workspace, '--force')
        surface = json.loads(call('--json', 'list-panels', '--workspace', workspace))['surfaces'][0]['ref']
        native = str((Path.home() / '.local/bin/claude-original').resolve())
        call('surface', 'resume', 'set', '--workspace', workspace, '--surface', surface,
             '--kind', 'claude', '--checkpoint', str(uuid.uuid4()), '--source', 'agent-hook',
             '--cwd', str(self.home), '--', native, *interactive_args)
        record = json.loads(call('--json', 'surface', 'resume', 'get', '--workspace', workspace, '--surface', surface))['restore_record']
        self.assertEqual(record['mode'], 'resumeAgent')
        restored = subprocess.run([native, *record['prepared_arguments'][1:], '--permission-mode', 'bypassPermissions', '--version'],
            capture_output=True, text=True, timeout=10, check=False)
        self.assertEqual(restored.returncode, 0, restored.stderr)

    def test_helper_intent_uses_context_floor_without_claiming_a_claude_model(self):
        binary = self.home / 'bin/claude-original'
        binary.unlink()
        binary.symlink_to((Path.home() / '.local/bin/claude-original').resolve())
        settings = json.loads(self.settings.read_text())
        settings['env'].update({f'ANTHROPIC_DEFAULT_{family.upper()}_MODEL': f'pantogram-helper/{family}' for family in ('opus', 'sonnet', 'haiku', 'fable')})
        self.settings.write_text(json.dumps(settings))
        for family in ('opus', 'sonnet', 'haiku', 'fable'):
            with self.subTest(family=family):
                result = self.launch('--bare', '-p', '/autocompact', '--model', family)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIn('500k tokens', result.stdout)
                self.assertNotIn('1m tokens', result.stdout)

    def test_concurrent_launches_share_one_auth_monitor(self):
        with ThreadPoolExecutor(max_workers=2) as pool:
            results = list(pool.map(lambda _: self.launch(), range(2)))
        for result in results:
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(json.loads(result.stdout)['args'][-1], '--version')
        self.assertEqual(len((self.home / 'launchctl.jsonl').read_text().splitlines()), 1)

    def test_waits_for_initial_provider_registration(self):
        self.partial_requests = 2
        result = self.launch()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads(result.stdout)['args'][-1], '--version')

    def test_unrelated_unavailable_route_does_not_block_startup(self):
        del self.routes['requesty-api/claude-opus-5-5']
        result = self.launch(timeout=3)
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_launch_waiting_for_an_unlisted_model_does_not_block_others(self):
        with ThreadPoolExecutor(1) as pool:
            waiting = pool.submit(self.launch, '--model', 'claude-opus-5-5[1m]')
            while not self.requests:
                time.sleep(0.02)
            result = self.launch(timeout=10)
            self.assertFalse(waiting.done())
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assert_rejected(waiting.result(), 'claude-opus-5-5[1m]')

    def test_rejects_missing_selected_route(self):
        del self.routes['requesty-api/claude-opus-5-5']
        self.assert_rejected(self.launch('--model', 'requesty-api/claude-opus-5-5'), 'requesty-api/claude-opus-5-5')

    def test_rejects_settings_that_point_away_from_the_proxy(self):
        settings = json.loads(self.settings.read_text())
        settings['env']['ANTHROPIC_BASE_URL'] = 'https://router.invalid'
        self.settings.write_text(json.dumps(settings))
        self.assert_rejected(self.launch(), 'ANTHROPIC_BASE_URL')

    def test_rejects_disagreeing_catalogs(self):
        self.codex_routes = {**self.routes, 'openai-sub/gpt-6.1-sol': 272000}
        self.assert_rejected(self.launch(), 'openai-sub/gpt-6.1-sol')

    def test_rejects_missing_capacity(self):
        self.routes['openai-sub/gpt-6.1-sol'] = None
        self.assert_rejected(self.launch(), 'openai-sub/gpt-6.1-sol')

    def assert_rejected(self, result, route):
        self.assertEqual(result.returncode, 1)
        self.assertEqual(result.stdout, '')
        self.assertNotIn('Traceback', result.stderr)
        self.assertIn(route, result.stderr)


if __name__ == '__main__':
    unittest.main(failfast=True)
