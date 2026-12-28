import base64
import fcntl
import json
import os
import pty
import re
import select
import socket
import struct
import subprocess
import sys
import termios
import time
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path

from hermetic import hermetic_env

binary, automatic, pinned = sys.argv[1:]
home = Path.home()
with socket.socket() as sock:
    sock.bind(('127.0.0.1', 0))
    port = sock.getsockname()[1]
base = f'http://127.0.0.1:{port}'
session = 'ses_abcdefabcdefABCDEFGHIJKLMN'
path = f'/api/session/{session}'
output = bytearray()
terminal = None
master = None
os.environ['OPENCODE_PASSWORD'] = 'fixture-password'


def api(endpoint, body=None):
    authorization = base64.b64encode(b'opencode:fixture-password').decode()
    request = urllib.request.Request(base + endpoint, data=json.dumps(body).encode() if body is not None else None, headers={'Content-Type': 'application/json', 'Authorization': 'Basic ' + authorization})
    with urllib.request.urlopen(request, timeout=3) as response:
        data = response.read()
        return json.loads(data) if data else None


def pump(seconds=0.1):
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        if master is None or not select.select([master], [], [], min(0.05, max(0, deadline - time.monotonic())))[0]:
            continue
        chunk = os.read(master, 65536)
        output.extend(chunk)
        if b'\x1b[6n' in chunk:
            os.write(master, b'\x1b[1;1R')
        if b'\x1b[c' in chunk:
            os.write(master, b'\x1b[?1;2c')
        if b'\x1b]11;?' in chunk:
            os.write(master, b'\x1b]11;rgb:0000/0000/0000\x07')


def wait_for(check, label, seconds=25):
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        pump()
        try:
            if value := check():
                return value
        except urllib.error.HTTPError as error:
            body = error.read()
            if error.code == 503 and b'service_starting' in body:
                continue
            raise AssertionError(f'{label}: HTTP {error.code} from {error.url}: {body[:500]!r}') from error
        except (urllib.error.URLError, ConnectionError, TimeoutError):
            pass
    raise AssertionError(f'Timed out: {label}\n{screen_text()[-2000:]}')


def stop_terminal():
    global terminal, master
    if terminal is not None:
        terminal.terminate()
        try:
            terminal.wait(timeout=2)
        except subprocess.TimeoutExpired:
            terminal.kill()
            terminal.wait(timeout=2)
        terminal = None
    if master is not None:
        os.close(master)
        master = None


def open_terminal(home_screen=False):
    global terminal, master
    before = len(output)
    master, slave = pty.openpty()
    fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack('HHHH', 42, 150, 0, 0))
    terminal = subprocess.Popen([binary, '--server', base, *([] if home_screen else ['--session', session]), '--auto'], stdin=slave, stdout=slave, stderr=slave, cwd=home, env=hermetic_env(TERM='xterm-256color'))
    os.close(slave)
    if home_screen:
        wait_for(lambda: 'commands' in screen_text(before), 'home screen')
        pump(2)
        os.write(master, b'\x1b')  # A first launch opens on the release notes dialog.
        pump(1)
        return
    # Repaints are diffs: once the catalog loads, only the provider is redrawn, after the "(unavailable)" frame.
    wait_for(lambda: provider in screen_text(before).replace(' ', '').rpartition('(unavailable)')[2].removeprefix(provider), 'session provider ready')


def enter(text):
    os.write(master, b'\x1b[200~' + text.encode() + b'\x1b[201~')
    pump(0.25)
    os.write(master, b'\r')


def selected(route):
    provider, model = route.split('/', 1)
    value = api(path)['data'].get('model', {})
    return value.get('providerID') == provider and value.get('id') == model


def turn(text):
    previous = api(path)['data']['time'].get('idle')
    enter(text)
    return wait_for(lambda: (value := api(path)['data'])['time'].get('idle') != previous and value.get('outcome') == 'succeeded', text, seconds=75)


def screen_text(start=0):
    return re.sub(r'\s+', ' ', re.sub(rb'\x1b\[[0-?]*[ -/]*[@-~]', b'', bytes(output[start:])).decode(errors='replace'))


variant_order = []


def effort(value):
    before = len(output)
    enter('/effort')
    if variant_order:
        wait_for(lambda: 'Select variant' in screen_text(before), 'native effort picker')
    else:
        # The picker has no search box and opens on "Default"; read its order once from that clean first frame.
        wait_for(lambda: re.search(r'Select variant.*?Default((?: [a-z]+)+)', screen_text(before)), 'native effort picker')
        variant_order.extend(['default', *re.findall(r'Select variant.*?Default((?: [a-z]+)+)', screen_text(before))[-1].split()])
    # The picker opens on the variant the TUI itself holds (its persisted state), not the session API's.
    state = home / '.local/state/opencode/model.json'
    chosen = api(path)['data']['model']
    key = chosen['providerID'] + '/' + chosen['id']
    current = json.loads(state.read_text()).get('variant', {}).get(key, 'default') if state.exists() else 'default'
    steps = variant_order.index(value) - variant_order.index(current)
    for _ in range(abs(steps)):
        os.write(master, b'\x1b[B' if steps > 0 else b'\x1b[A')
        pump(0.3)
    os.write(master, b'\r')
    wait_for(lambda: state.exists() and json.loads(state.read_text()).get('variant', {}).get(key) == value, 'effort selection: ' + value)


composer = home / '.config/opencode/plugins/pantogram-composer'
composer.parent.mkdir(parents=True, exist_ok=True)
composer.symlink_to(Path(__file__).resolve().parent.parent / 'opencode/composer')

with (home / 'opencode-server.log').open('w') as log:
    server = subprocess.Popen([binary, 'serve', '--hostname', '127.0.0.1', '--port', str(port)], stdout=log, stderr=log, cwd=home)
    try:
        print('E2E: starting private server', flush=True)
        wait_for(lambda: api('/api/session'), 'private server startup')
        print('E2E: creating session', flush=True)
        provider, model = pinned.split('/', 1)
        api('/api/session', {'id': session, 'location': {'directory': str(home)}, 'model': {'providerID': provider, 'id': model}})
        wait_for(lambda: any(item['providerID'] + '/' + item['id'] == pinned for item in api('/api/model?directory=' + urllib.parse.quote(str(home)))['data']), 'Pantogram catalog')
        open_terminal()
        print('E2E: entering model command', flush=True)
        enter('/model ' + automatic)
        wait_for(lambda: selected(automatic), 'direct /model selection')
        effort('low')
        routes = home / '.local/share/pantogram/balancing.state.json'
        assert 'opencode:' + session not in json.loads(routes.read_text())['sessions'], 'model command performed inference'
        turn('Exercise the supplied tools and finish.')
        before = len(output)
        enter('/model')
        wait_for(lambda: b'View all integrations' in bytes(output[before:]) or b'Search models' in bytes(output[before:]), 'bare /model opens the native picker')
        os.write(master, b'\x1b')
        pump(0.4)
        before_command = json.loads(routes.read_text())['sessions']['opencode:' + session]
        enter('/model ' + pinned)
        wait_for(lambda: selected(pinned), '/model selection after native picker')
        effort('high')
        assert json.loads(routes.read_text())['sessions']['opencode:' + session] == before_command, 'switch command performed inference'
        turn('VERIFY_SWITCH')
        previous = api(path)['data']['time'].get('idle')
        api(path + '/compact', {})
        wait_for(lambda: api(path)['data']['time'].get('idle') != previous, 'compaction')
        stop_terminal()
        open_terminal()
        assert selected(pinned), 'model selection lost on terminal resume'
        assert api(path)['data']['model'].get('variant') == 'high', 'effort selection lost on resume'
        turn('VERIFY_RESUME')
        stop_terminal()
        open_terminal(home_screen=True)
        enter('/model ' + pinned)
        wait_for(lambda: any(item['id'] != session and item.get('model', {}).get('providerID') + '/' + item['model']['id'] == pinned for item in api('/api/session')['data']), '/model from the home screen')
        print(json.dumps({'result': 'ROUTED_OK', 'session': session, 'selected': pinned, 'native_models': True, 'compaction_and_resume': True}))
    except BaseException:
        print((home / 'opencode-server.log').read_text()[-2500:], file=sys.stderr, flush=True)
        raise
    finally:
        stop_terminal()
        server.terminate()
        server.wait(timeout=5)
