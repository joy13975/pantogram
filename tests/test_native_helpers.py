import http.server
import json
import queue
import socket
import subprocess
import tempfile
import threading
import time
import unittest
import urllib.error
import urllib.request
from pathlib import Path

from hermetic import hermetic_env

REPO = Path(__file__).resolve().parents[1]


class NativeHelpers(unittest.TestCase):
    def test_stock_web_search_stays_on_requesty(self):
        records = []
        pending = set()

        class Upstream(http.server.BaseHTTPRequestHandler):
            def log_message(self, *_):
                pass

            def do_POST(self):
                data = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
                if self.path.startswith('/requesty-api/'):
                    auth = self.headers.get('Authorization')
                    key = self.headers.get('X-Api-Key')
                    valid = (auth, key) in {('Bearer fixture-upstream', None), (None, 'fixture-upstream')}
                    if not valid:
                        self.send_response(401)
                        self.end_headers()
                        self.wfile.write(b'{"error":{"type":"authentication_error","message":"incorrect upstream credential boundary"}}')
                        return
                if self.path.startswith('/claude-sub-a/'):
                    invalid = [block for message in data['messages'] if isinstance(message.get('content'), list) for block in message['content'] if block.get('type') == 'text' and (set(block) - {'type', 'text', 'citations', 'cache_control'} or block.get('citations', []) is None)]
                    if invalid:
                        self.send_response(400)
                        self.end_headers()
                        self.wfile.write(b'{"error":{"type":"invalid_request_error","message":"dirty Requesty text block reached subscription"}}')
                        return
                search = any((tool.get('type', '').startswith('web_search_') or tool.get('type') == 'requesty:web_search') for tool in data.get('tools', []))
                records.append((self.path, data['model'], search, data.get('tools', [])))
                if not data.get('stream'):
                    message = {'id': 'msg_validation', 'type': 'message', 'role': 'assistant', 'model': data['model'], 'content': [{'type': 'text', 'text': 'MODEL_OK'}], 'stop_reason': 'end_turn', 'stop_sequence': None, 'usage': {'input_tokens': 1, 'output_tokens': 1}}
                    self.send_response(200)
                    self.send_header('Content-Type', 'application/json')
                    self.end_headers()
                    self.wfile.write(json.dumps(message).encode())
                    return
                session = self.headers.get('X-Claude-Code-Session-Id')
                completed = session in pending
                if not search:
                    if completed:
                        pending.remove(session)
                    else:
                        pending.add(session)
                if search or completed:
                    content = {'type': 'text', 'text': 'HELPER_ROUTE_OK'}
                    delta = {'type': 'text_delta', 'text': content['text']}
                    stop = 'end_turn'
                else:
                    content = {'type': 'tool_use', 'id': 'toolu_probe', 'name': 'WebSearch', 'input': {}}
                    delta = {'type': 'input_json_delta', 'partial_json': json.dumps({'query': 'ColBERT late interaction'})}
                    stop = 'tool_use'
                message = {'id': 'msg_probe', 'type': 'message', 'role': 'assistant', 'model': data['model'], 'content': [], 'stop_reason': None, 'stop_sequence': None, 'usage': {'input_tokens': 30, 'output_tokens': 1}}
                events = [('message_start', {'message': message}), ('content_block_start', {'index': 0, 'content_block': {**content, **({'text': ''} if search or completed else {})}}), ('content_block_delta', {'index': 0, 'delta': delta}), ('content_block_stop', {'index': 0}), ('message_delta', {'delta': {'stop_reason': stop, 'stop_sequence': None}, 'usage': {'output_tokens': 10}}), ('message_stop', {})]
                self.send_response(200)
                self.send_header('Content-Type', 'text/event-stream')
                self.end_headers()
                if search:
                    events[1][1]['content_block'].update(index=0, citations=None, thinking='')
                for name, payload in events:
                    self.wfile.write(f'event: {name}\ndata: {json.dumps({"type": name, **payload})}\n\n'.encode())
                self.wfile.flush()

        server = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Upstream)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        with tempfile.TemporaryDirectory() as temporary:
            home = Path(temporary)
            with socket.socket() as port:
                port.bind(('127.0.0.1', 0))
                proxy_port = port.getsockname()[1]
            production = json.loads((REPO / 'config/proxy.example.json').read_text())
            requesty = next(group for group in production['api-keys']['claude'] if group['prefix'] == 'requesty-api')
            requesty['base-url'] = f'http://127.0.0.1:{server.server_port}/requesty-api'
            requesty['keys'] = [{'api-key': 'fixture-upstream'}]
            subscription = {'prefix': 'claude-sub-a', 'base-url': f'http://127.0.0.1:{server.server_port}/claude-sub-a', 'models': [{'name': name} for name in ['claude-opus-5-5', 'claude-haiku-5-5']], 'keys': [{'api-key': 'fixture-subscription'}]}
            config = {'config-version': 8, 'server': {'host': '127.0.0.1', 'port': proxy_port}, 'access': {'api-keys': ['fixture']}, 'oauth': {'auth-dir': str(home / 'auth')}, 'routing': production['routing'], 'upstream': production['upstream'], 'api-keys': {'claude': [requesty, subscription]}}
            config_path = home / 'proxy.json'
            config_path.write_text(json.dumps(config))
            (home / 'routing.json').write_text(json.dumps({'threshold-used-percent': {}, 'models': {}}))
            with (home / 'proxy.log').open('w+') as log:
                proxy = subprocess.Popen([str(REPO / 'local/pantogram'), '--config', str(config_path)], stdout=log, stderr=log)
                try:
                    request = urllib.request.Request(f'http://127.0.0.1:{proxy_port}/v1/models', headers={'Authorization': 'Bearer fixture'})
                    deadline = time.monotonic() + 15
                    while True:
                        try:
                            with urllib.request.urlopen(request, timeout=1) as response:
                                if len(json.load(response)['data']) >= 4:
                                    break
                        except urllib.error.URLError:
                            if proxy.poll() is not None:
                                log.seek(0)
                                self.fail(log.read())
                        if time.monotonic() > deadline:
                            self.fail('Fixture proxy models never became ready')
                        time.sleep(0.1)
                    directory = home / '.claude'
                    directory.mkdir()
                    (directory / '.claude.json').write_text(json.dumps({'hasCompletedOnboarding': True, 'cachedGrowthBookFeatures': {'tengu_plum_vx3': True}, 'cachedGrowthBookFeaturesAt': int(time.time() * 1000), 'projects': {str(home): {'hasTrustDialogAccepted': True}}}))
                    settings = {'env': {**{f'ANTHROPIC_DEFAULT_{family.upper()}_MODEL': f'pantogram-helper/{family}' for family in ('opus', 'sonnet', 'haiku', 'fable')}, 'CLAUDE_CODE_MAX_CONTEXT_TOKENS': '500000', 'ENABLE_TOOL_SEARCH': 'true'}}
                    helper_model = settings['env']['ANTHROPIC_DEFAULT_HAIKU_MODEL']
                    def model_call(model, key):
                        request = urllib.request.Request(f'http://127.0.0.1:{proxy_port}/v1/messages', data=json.dumps({'model': model, 'max_tokens': 1, 'messages': [{'role': 'user', 'content': 'auth boundary'}]}).encode(), headers={'Authorization': 'Bearer ' + key, 'Content-Type': 'application/json', 'X-Claude-Code-Session-Id': 'auth-boundary'})
                        return urllib.request.urlopen(request, timeout=5)
                    with model_call('requesty-api/claude-opus-5-5', 'fixture'):
                        pass
                    for key in ('', 'invalid'):
                        with self.assertRaises(urllib.error.HTTPError) as rejected:
                            model_call('claude-sub-a/claude-opus-5-5', key)
                        self.assertEqual(rejected.exception.code, 401)
                        rejected.exception.close()
                    with model_call(helper_model, 'fixture') as response:
                        self.assertEqual(response.headers['X-Pantogram-Routed-Model'], 'requesty-api/policy/claude-haiku-5-5')
                    settings['env']['ANTHROPIC_DEFAULT_HAIKU_MODEL'] = 'claude-sub-a/claude-haiku-5-5'
                    settings['env'].update(ANTHROPIC_BASE_URL=f'http://127.0.0.1:{proxy_port}', ANTHROPIC_API_KEY='fixture')
                    path = home / 'settings.json'
                    path.write_text(json.dumps(settings))
                    env = hermetic_env(HOME=str(home), CLAUDE_CONFIG_DIR=str(directory), CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC='1', CLAUDE_CODE_GB_DISK_CACHE_WHEN_TELEMETRY_OFF='1', CLAUDE_CODE_MAX_RETRIES='0')
                    binary = Path.home() / '.local/bin/claude-original'
                    messages = queue.Queue()
                    with (home / 'native.log').open('w') as native_log:
                        client = subprocess.Popen([str(binary.resolve()), '-p', '--input-format', 'stream-json', '--output-format', 'stream-json', '--verbose', '--model', 'requesty-api/claude-opus-5-5[1m]', '--settings', str(path), '--tools', 'WebSearch', '--allowedTools', 'WebSearch', '--max-turns', '12', '--permission-mode', 'bypassPermissions'], env=env, cwd=home, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=native_log, text=True)
                        def read_messages():
                            for line in client.stdout:
                                messages.put(json.loads(line))
                        threading.Thread(target=read_messages, daemon=True).start()
                        def send(message):
                            client.stdin.write(json.dumps(message) + '\n')
                            client.stdin.flush()
                        def until(kind):
                            while True:
                                message = messages.get(timeout=30)
                                if message['type'] == kind:
                                    return message
                        try:
                            for number, model in enumerate(['requesty-api/claude-opus-5-5', 'claude-sub-a/claude-opus-5-5', 'requesty-api/claude-opus-5-5']):
                                if number:
                                    send({'type': 'control_request', 'request_id': str(number), 'request': {'subtype': 'set_model', 'model': model}})
                                    switched = until('control_response')
                                    self.assertEqual(switched['response']['subtype'], 'success', switched)
                                before = len(records)
                                send({'type': 'user', 'message': {'role': 'user', 'content': 'Use WebSearch once, then reply HELPER_ROUTE_OK.'}, 'parent_tool_use_id': None, 'session_id': ''})
                                result = until('result')
                                self.assertFalse(result.get('is_error'), result)
                                searches = [record for record in records[before:] if record[2]]
                                self.assertTrue(searches, records[before:])
                                channel = model.split('/')[0]
                                expected = 'policy/claude-haiku-5-5' if channel == 'requesty-api' else 'claude-haiku-5-5'
                                self.assertTrue(all(record[0].startswith('/' + channel + '/') and record[1] == expected for record in searches), searches)
                                if channel == 'requesty-api':
                                    self.assertTrue(all(record[3] == [{'type': 'requesty:web_search'}] for record in searches), searches)
                        finally:
                            client.stdin.close()
                            client.terminate()
                            client.wait(timeout=10)
                            client.stdout.close()
                finally:
                    proxy.terminate()
                    proxy.wait(timeout=10)
