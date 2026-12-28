#!/usr/bin/env python3
import argparse
import hashlib
import json
import os
import plistlib
import secrets
import shutil
import stat
import subprocess
import sys
import tempfile
from contextlib import contextmanager
from pathlib import Path

REPO = Path(__file__).resolve().parent


def resolve(value, secrets):
    if isinstance(value, dict):
        if set(value) == {'keychain-service'}:
            result = subprocess.run(['security', 'find-generic-password', '-s', value['keychain-service'], '-w'], capture_output=True, text=True, check=True, timeout=60)
            key = result.stdout.strip()
            if not key:
                raise ValueError('Keychain entry is empty: ' + value['keychain-service'])
            return key
        return {key: resolve(item, secrets) for key, item in value.items()}
    if isinstance(value, list):
        return [resolve(item, secrets) for item in value]
    if isinstance(value, str) and value.startswith('${') and value.endswith('}'):
        return secrets[value[2:-1]]
    return value


def private_write(path, text):
    staging = path.with_name(path.name + '.new')
    with open(staging, 'w', opener=lambda name, flags: os.open(name, flags, 0o600)) as file:
        file.write(text)
    staging.chmod(0o600)
    staging.replace(path)


def install_opencode_plugin(repo, home):
    files = ('opencode/index.mjs',)
    revision = hashlib.sha256(json.dumps({name: (repo / name).read_text() for name in files}).encode()).hexdigest()[:16]
    release = home / '.local/share/pantogram/opencode/releases' / revision
    plugin = release / 'opencode'
    for name in files:
        destination = release / name
        destination.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(repo / name, destination)
    runtime = release / 'proxy_runtime.py'
    if not runtime.exists():
        runtime.symlink_to(repo / 'proxy_runtime.py')
    plugins = home / '.config/opencode/plugins'
    plugins.mkdir(parents=True, exist_ok=True)
    target = plugins / f'pantogram-server-{revision}.js'
    if not target.exists():
        target.symlink_to(plugin / 'index.mjs')
    for old in [plugins / 'pantogram.js', *plugins.glob('pantogram-server-*.js')]:
        if old != target and old.is_symlink():
            old.unlink()


def initialize():
    directory = REPO / 'config'
    proxy = json.loads((directory / 'proxy.example.json').read_text())
    proxy['api-keys'] = {}
    management_key = secrets.token_urlsafe(32)
    hashed = subprocess.run(
        ['htpasswd', '-niB', '-C', '10', 'pantogram'], input=management_key + '\n',
        capture_output=True, text=True, check=True,
    ).stdout.strip().split(':', 1)[1]
    files = {
        directory / 'proxy.json': proxy,
        directory / 'routing.json': {'threshold-used-percent': {}, 'models': {}},
        directory / 'auth.json': {'chrome-profiles': {}},
        directory / 'clients.json': json.loads((directory / 'clients.example.json').read_text()),
        REPO / 'local/secrets.json': {
            'LOCAL_API_KEY': secrets.token_urlsafe(32),
            'MANAGEMENT_API_KEY': management_key,
            'MANAGEMENT_SECRET_HASH': hashed,
        },
    }
    for path in files:
        if path.exists() or path.is_symlink():
            raise FileExistsError(f'Will not replace {path}')
    (REPO / 'local').mkdir(mode=0o700, exist_ok=True)
    for path, value in files.items():
        with open(path, 'x', opener=lambda name, flags: os.open(name, flags, 0o600)) as output:
            print(json.dumps(value, indent=2), file=output)
    print('Created private settings without accounts. Follow docs/INSTALL.md to add accounts.')


def client_files(root, server, clients):
    logs = Path.home() / 'Library/Logs/pantogram'
    runtime = str(REPO / 'proxy_runtime.py')
    url = f"http://{server['host']}:{server['port']}/v1"
    profile = f'''model_provider = "pantogram"
model = {json.dumps(clients['model'])}

[model_providers.pantogram]
name = "Pantogram"
base_url = {json.dumps(url)}
model_catalog_url = {json.dumps(url + '/models?client_version=')}
wire_api = "responses"
supports_websockets = false

[model_providers.pantogram.auth]
command = {json.dumps(sys.executable)}
args = [{json.dumps(runtime)}, "--codex-auth"]
timeout_ms = 45000
'''
    jobs = {
        'proxy': {
            'KeepAlive': True, 'ThrottleInterval': 3,
            'ProgramArguments': [str(root / 'bin/pantogram'), '--config', str(root / 'proxy.json')],
        },
        'auth': {
            'RunAtLoad': True, 'StartInterval': 5, 'ThrottleInterval': 1,
            'ProgramArguments': ['/bin/sh', '-c', '"$1" "$2" --publish-models; exec "$1" "$3"',
                                 'pantogram', sys.executable, runtime, str(root / 'auth_watch.py')],
        },
    }
    files = {'pantogram.config.toml': profile}
    for name, job in jobs.items():
        job.update(Label=clients['launchd-prefix'] + '.' + name, WorkingDirectory=str(root),
                   StandardErrorPath=str(logs / f'{name}-error.log'), StandardOutPath=str(logs / f'{name}.log'))
        files[name + '.plist'] = plistlib.dumps(job).decode()
    logs.mkdir(parents=True, exist_ok=True, mode=0o700)
    return files


def install():
    binary = REPO / 'local/pantogram'
    if not binary.is_file():
        raise FileNotFoundError('Build the proxy with make proxy before installation')
    secrets = json.loads((REPO / 'local/secrets.json').read_text())
    if not all(isinstance(value, str) and value and value != 'REPLACE_ME' for value in secrets.values()):
        raise ValueError('local/secrets.json contains empty or example secrets')
    root = Path.home() / '.local/share/pantogram'
    config = resolve(json.loads((REPO / 'config/proxy.json').read_text()), {**secrets, 'AUTH_DIR': str(root / 'auth')})
    if config['oauth']['auth-dir'] != str(root / 'auth'):
        raise ValueError('Pantogram requires oauth.auth-dir to point to ${AUTH_DIR}')
    management_key = secrets['MANAGEMENT_API_KEY']
    clients = json.loads((REPO / 'config/clients.json').read_text())
    for name in ('auth', 'routing'):
        json.loads((REPO / 'config' / (name + '.json')).read_text())
    files = client_files(root, config['server'], clients)
    root.mkdir(parents=True, exist_ok=True, mode=0o700)
    (root / 'auth').mkdir(exist_ok=True, mode=0o700)
    for name, content in files.items():
        private_write(root / name, content)
    private_write(root / 'proxy.json', json.dumps(config, indent=2) + '\n')
    private_write(root / 'management.key', management_key + '\n')
    targets = {
        Path.home() / '.local/bin/pantogram-claude': REPO / 'bin/pantogram-claude',
        Path.home() / '.local/bin/pantogram': REPO / 'bin/pantogram',
        Path.home() / '.local/bin/pantogram-quota': REPO / 'bin/pantogram-quota',
        Path.home() / '.local/bin/pantogram-stats': REPO / 'bin/pantogram-stats',
        root / 'bin/claude': REPO / 'bin/pantogram-claude',
        root / 'bin/pantogram': binary,
        root / 'auth_watch.py': REPO / 'auth_watch.py',
        Path.home() / '.config/opencode/plugins/pantogram-composer': REPO / 'opencode/composer',
        **{root / name: REPO / 'config' / name for name in ('routing.json', 'auth.json')},
    }
    for target, source in targets.items():
        target.parent.mkdir(parents=True, exist_ok=True)
        staging = target.with_name(target.name + '.new')
        staging.symlink_to(source)
        staging.replace(target)
    install_opencode_plugin(REPO, Path.home())
    print(f'Installed Pantogram from {REPO}; OAuth credentials remain in {root / "auth"}')


def snapshot(path):
    try:
        before = path.lstat()
    except FileNotFoundError:
        return None
    if stat.S_ISLNK(before.st_mode):
        data = path.readlink()
    elif stat.S_ISREG(before.st_mode):
        data = path.read_bytes()
    else:
        raise FileExistsError(f'Expected a file or symlink: {path}')
    def signature(info):
        return info.st_dev, info.st_ino, info.st_mode, info.st_mtime_ns, info.st_size
    if signature(before) != signature(path.lstat()):
        raise RuntimeError(f'File changed while reading: {path}')
    return (*signature(before), data)


@contextmanager
def pi_settings_lock(path, rollback):
    lock = path.with_name(path.name + '.lock')
    lock.mkdir()
    owned = lock.lstat()

    def check():
        if not os.path.samestat(owned, lock.lstat()):
            raise RuntimeError(f'Pi settings lock changed: {lock}')

    try:
        yield check
    finally:
        try:
            check()
            lock.rmdir()
        except BaseException:
            rollback()
            raise


def install_pi():
    root = Path.home() / '.pi/agent'
    target = root / 'extensions/pantogram.ts'
    source = REPO / 'pi/index.ts'
    if not source.is_file():
        raise FileNotFoundError(source)
    settings_path = root / 'settings.json'
    target.parent.mkdir(parents=True, exist_ok=True)
    committed = False
    activated = None

    def rollback():
        nonlocal committed, activated
        if activated is not None:
            if snapshot(target) != activated:
                raise RuntimeError('Cannot roll back a changed Pi extension')
            target.unlink()
            activated = None
        if committed:
            if snapshot(settings_path) != after:
                raise RuntimeError('Cannot roll back changed Pi settings')
            if before is None:
                settings_path.unlink()
            else:
                backup.replace(settings_path)
            committed = False

    with tempfile.TemporaryDirectory(prefix='.pantogram-', dir=root) as transaction, pi_settings_lock(settings_path, rollback) as check_lock:
        before = snapshot(settings_path)
        if before is not None and not stat.S_ISREG(before[2]):
            raise FileExistsError(f'Pi settings must be a regular file: {settings_path}')
        link_before = snapshot(target)
        if link_before is not None and (not stat.S_ISLNK(link_before[2]) or target.resolve() != source.resolve()):
            raise FileExistsError(f'Pi extension entry is not owned by this installation: {target}')
        settings = json.loads(before[-1]) if before is not None else {}
        if not isinstance(settings, dict):
            raise TypeError('Pi settings must be an object')
        if 'defaultProvider' not in settings and 'defaultModel' not in settings:
            clients = json.loads((REPO / 'config/clients.json').read_text())
            settings.update(defaultProvider='pantogram', defaultModel=clients['model'])
            settings.setdefault('defaultThinkingLevel', clients['thinking'])
        settings['cacheWarming'] = 'off'
        output = (json.dumps(settings, indent=2) + '\n').encode()
        backup = Path(transaction) / settings_path.name
        if before is not None:
            backup.write_bytes(before[-1])
            backup.chmod(stat.S_IMODE(before[2]))
        prepared_link = Path(transaction) / target.name
        if link_before is None:
            prepared_link.symlink_to(source)
            link_after = snapshot(prepared_link)
        staging = settings_path.with_name(settings_path.name + '.new')
        staged = None
        try:
            with staging.open('xb') as file:
                staged = os.fstat(file.fileno())
                os.fchmod(file.fileno(), 0o600)
                file.write(output)
                file.flush()
                os.fsync(file.fileno())
            after = snapshot(staging)
            check_lock()
            if snapshot(settings_path) != before or snapshot(target) != link_before:
                raise RuntimeError('Pi installation state changed before commit')
            staging.replace(settings_path)
            committed = True
            check_lock()
            if snapshot(settings_path) != after or snapshot(target) != link_before:
                raise RuntimeError('Pi settings changed during activation')
            if link_before is None:
                os.link(prepared_link, target, follow_symlinks=False)
                activated = link_after
        except BaseException:
            rollback()
            raise
        finally:
            if staged is not None and staging.exists() and os.path.samestat(staged, staging.lstat()):
                staging.unlink()
    print(f'Installed Pi Pantogram extension from {source}; restart Pi or /reload')


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description='Install Pantogram service/OpenCode links, or only its Pi adapter')
    modes = parser.add_mutually_exclusive_group()
    modes.add_argument('--init', action='store_true', help='Create private settings and keys without enabling any provider')
    modes.add_argument('--pi', action='store_true', help='Install only the additive Pi adapter and migration defaults; do not restart services')
    args = parser.parse_args()
    if args.init:
        initialize()
    elif args.pi:
        install_pi()
    else:
        install()
