import json
import os
import plistlib
import re
import runpy
import shutil
import subprocess
import sys
import tempfile
import tomllib
import unittest
from pathlib import Path
from unittest.mock import patch

from hermetic import hermetic_env

REPO = Path(__file__).resolve().parents[1]


class Installation(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory(dir=Path(__file__).resolve().parents[1])
        self.addCleanup(self.directory.cleanup)
        self.root = Path(self.directory.name)
        self.repo = self.root / 'repo'
        for name in ('bin', 'opencode', 'pi'):
            shutil.copytree(REPO / name, self.repo / name)
        for name in ('install.py', 'auth_watch.py', 'proxy_runtime.py'):
            shutil.copy2(REPO / name, self.repo / name)
        (self.repo / 'local').mkdir()
        config = self.repo / 'config'
        config.mkdir()
        for path in (REPO / 'config').glob('*.example.json'):
            shutil.copy2(path, config / path.name)
            if path.name != 'secrets.example.json':
                shutil.copy2(path, config / path.name.replace('.example', ''))
        (self.repo / 'local/pantogram').write_text('fixture-binary')
        self.secrets = {key: 'fixture-' + key for key in json.loads((self.repo / 'config/secrets.example.json').read_text())}
        self.secret_file = self.repo / 'local/secrets.json'
        self.secret_file.write_text(json.dumps(self.secrets))
        config = self.repo / 'config/proxy.json'
        config.write_text(re.sub(r'{\s*"keychain-service": "[^"]+"\s*}', '"${REQUESTY_API_KEY}"', config.read_text()))
        self.home = self.root / 'home'
        self.live = self.home / '.local/share/pantogram'

    def install(self, *args):
        return subprocess.run([sys.executable, str(self.repo / 'install.py'), *args], env=hermetic_env(HOME=str(self.home)), capture_output=True, text=True, check=False)

    def test_first_install_needs_no_provider_keys_and_never_resets_local_files(self):
        self.secret_file.unlink()
        for path in (self.repo / 'config').iterdir():
            if '.example.' not in path.name:
                path.unlink()
        result = self.install('--init')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.secret_file.stat().st_mode & 0o777, 0o600)
        original = self.secret_file.read_bytes()
        self.assertNotEqual(self.install('--init').returncode, 0)
        self.assertEqual(self.secret_file.read_bytes(), original)
        result = self.install()
        self.assertEqual(result.returncode, 0, result.stderr)
        config = json.loads((self.live / 'proxy.json').read_text())
        self.assertFalse(any(config['api-keys'].values()))
        self.assertEqual(config['oauth']['auth-dir'], str(self.live / 'auth'))
        self.assertTrue((self.live / 'auth').is_dir())
        self.assertNotIn(config['access']['api-keys'][0], result.stdout + result.stderr)

    def test_generated_clients_follow_local_settings(self):
        (self.repo / 'config/clients.json').write_text(json.dumps({
            'launchd-prefix': 'test.alternate', 'model': 'alternate/my-model', 'thinking': 'low',
        }))
        path = self.repo / 'config/proxy.json'
        config = json.loads(path.read_text())
        config['server']['port'] = 18400
        path.write_text(json.dumps(config))
        for mode in ([], ['--pi']):
            result = self.install(*mode)
            self.assertEqual(result.returncode, 0, result.stderr)
        for name in ('auth', 'proxy'):
            job = plistlib.loads((self.live / f'{name}.plist').read_bytes())
            self.assertEqual(job['Label'], f'test.alternate.{name}')
            self.assertEqual(job['WorkingDirectory'], str(self.live))
        profile = tomllib.loads((self.live / 'pantogram.config.toml').read_text())
        self.assertEqual(profile['model'], 'alternate/my-model')
        provider = profile['model_providers']['pantogram']
        self.assertEqual(provider['base_url'], 'http://127.0.0.1:18400/v1')
        self.assertEqual(provider['auth']['args'], [str(self.repo / 'proxy_runtime.py'), '--codex-auth'])
        settings = json.loads((self.home / '.pi/agent/settings.json').read_text())
        self.assertEqual((settings['defaultModel'], settings['defaultThinkingLevel']), ('alternate/my-model', 'low'))

    def test_pi_install_preserves_explicit_model_and_unrelated_entries(self):
        agent = self.home / '.pi/agent'
        agent.mkdir(parents=True)
        path = agent / 'settings.json'
        settings = {'defaultProvider': 'fixture-provider', 'defaultModel': 'fixture-model', 'extensions': ['./other.ts'], 'theme': 'dark'}
        path.write_text(json.dumps(settings))
        other = agent / 'extensions/other.ts'
        other.parent.mkdir()
        other.write_text('fixture-extension')
        for _ in range(2):
            result = self.install('--pi')
            self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads(path.read_text()), {**settings, 'cacheWarming': 'off'})
        self.assertEqual(other.read_text(), 'fixture-extension')
        self.assertEqual((other.parent / 'pantogram.ts').resolve(), self.repo / 'pi/index.ts')
        self.assertFalse(self.live.exists())
        self.assertFalse((self.home / '.config/opencode').exists())

    def test_pi_install_refuses_unowned_extension_without_mutating_settings(self):
        target = self.home / '.pi/agent/extensions/pantogram.ts'
        target.parent.mkdir(parents=True)
        target.write_text('unowned')
        result = self.install('--pi')
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(target.read_text(), 'unowned')
        self.assertFalse((target.parent.parent / 'settings.json').exists())

    def test_pi_failed_staging_preserves_settings_unowned_artifact_and_no_activation(self):
        agent = self.home / '.pi/agent'
        agent.mkdir(parents=True)
        settings = agent / 'settings.json'
        original = b'{"theme": "fixture-preserved"}\n'
        settings.write_bytes(original)
        staging = agent / (settings.name + '.new')
        staging.mkdir()
        marker = staging / 'unowned'
        marker.write_bytes(original)
        self.assertNotEqual(self.install('--pi').returncode, 0)
        self.assertEqual(settings.read_bytes(), original)
        self.assertEqual(marker.read_bytes(), original)
        self.assertFalse((agent / 'extensions/pantogram.ts').is_symlink())

    def test_pi_activation_failure_rolls_back_committed_settings(self):
        agent = self.home / '.pi/agent'
        agent.mkdir(parents=True)
        settings = agent / 'settings.json'
        original = b'{"theme": "fixture-before-activation"}\n'
        settings.write_bytes(original)
        install_pi = runpy.run_path(str(self.repo / 'install.py'))['install_pi']

        def reject_activation(*_args, **_kwargs):
            self.assertNotEqual(settings.read_bytes(), original)
            raise PermissionError('fixture activation failure')

        with patch.dict(os.environ, HOME=str(self.home)), patch.object(os, 'link', reject_activation), self.assertRaises(PermissionError):
            install_pi()
        self.assertEqual(settings.read_bytes(), original)
        self.assertFalse((agent / 'extensions/pantogram.ts').is_symlink())

    def test_pi_noncooperating_settings_drift_aborts_without_clobbering(self):
        agent = self.home / '.pi/agent'
        agent.mkdir(parents=True)
        settings = agent / 'settings.json'
        settings.write_text('{"theme": "fixture-before-drift"}')
        drift = b'{"theme": "fixture-concurrent-update"}\n'
        install_pi = runpy.run_path(str(self.repo / 'install.py'))['install_pi']
        encode = json.dumps

        def drift_after_read(value, **kwargs):
            settings.write_bytes(drift)
            return encode(value, **kwargs)

        with patch.dict(os.environ, HOME=str(self.home)), patch.object(json, 'dumps', drift_after_read), self.assertRaises(RuntimeError):
            install_pi()
        self.assertEqual(settings.read_bytes(), drift)
        self.assertFalse((agent / 'extensions/pantogram.ts').is_symlink())

    def test_pi_lock_release_failure_rolls_back_activation_and_preserves_unowned_entry(self):
        agent = self.home / '.pi/agent'
        agent.mkdir(parents=True)
        settings = agent / 'settings.json'
        original = b'{"theme": "fixture-before-release"}\n'
        settings.write_bytes(original)
        install_pi = runpy.run_path(str(self.repo / 'install.py'))['install_pi']
        rmdir = Path.rmdir
        lock = settings.with_name(settings.name + '.lock')

        def obstruct_release(path):
            if path == lock:
                (path / 'unowned').write_bytes(original)
            return rmdir(path)

        with patch.dict(os.environ, HOME=str(self.home)), patch.object(Path, 'rmdir', obstruct_release), self.assertRaises(OSError):
            install_pi()
        self.assertEqual(settings.read_bytes(), original)
        self.assertFalse((agent / 'extensions/pantogram.ts').is_symlink())
        self.assertEqual((lock / 'unowned').read_bytes(), original)

    def test_installs_exact_config_and_links_sources_idempotently(self):
        self.live.mkdir(parents=True)
        credential = self.live / 'auth/known.json'
        credential.parent.mkdir()
        credential.write_text('preserved-oauth-fixture')
        expected = (self.repo / 'config/proxy.json').read_text().replace('${AUTH_DIR}', str(self.live / 'auth'))
        for key, value in self.secrets.items():
            expected = expected.replace('${' + key + '}', value)
        for _ in range(2):
            result = self.install()
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(json.loads((self.live / 'proxy.json').read_text()), json.loads(expected))
            self.assertEqual((self.live / 'management.key').read_text().strip(), self.secrets['MANAGEMENT_API_KEY'])
            self.assertEqual((self.home / '.local/bin/pantogram-claude').resolve(), self.repo / 'bin/pantogram-claude')
            self.assertEqual((self.home / '.local/bin/pantogram').resolve(), self.repo / 'bin/pantogram')
            self.assertEqual((self.home / '.local/bin/pantogram-quota').resolve(), self.repo / 'bin/pantogram-quota')
            self.assertEqual((self.home / '.local/bin/pantogram-stats').resolve(), self.repo / 'bin/pantogram-stats')
            self.assertEqual((self.live / 'bin/claude').resolve(), self.repo / 'bin/pantogram-claude')
            for name in ('routing.json', 'auth.json'):
                self.assertEqual((self.live / name).resolve(), self.repo / 'config' / name)
            self.assertEqual((self.live / 'auth_watch.py').resolve(), self.repo / 'auth_watch.py')
            for name in ('proxy.json', 'management.key'):
                self.assertEqual((self.live / name).stat().st_mode & 0o777, 0o600)
            self.assertEqual(credential.read_text(), 'preserved-oauth-fixture')

    def test_missing_secret_fails_before_changing_live_config(self):
        del self.secrets['REQUESTY_API_KEY']
        self.secret_file.write_text(json.dumps(self.secrets))
        self.live.mkdir(parents=True)
        config = self.live / 'proxy.json'
        config.write_text('preserved-live-config')
        self.assertNotEqual(self.install().returncode, 0)
        self.assertEqual(config.read_text(), 'preserved-live-config')

    def test_keychain_references_render_privately_and_failure_preserves_live_config(self):
        config = self.repo / 'config/proxy.json'
        proxy = json.loads(config.read_text())
        proxy['api-key'] = {'keychain-service': 'fixture-service'}
        config.write_text(json.dumps(proxy))
        commands = self.home / 'commands'
        commands.mkdir(parents=True)
        security = commands / 'security'
        security.write_text('#!/bin/sh\nprintf fixture-keychain-secret\n')
        security.chmod(0o700)
        env = hermetic_env(HOME=str(self.home), PATH=str(commands) + ':' + os.environ['PATH'])
        def run():
            return subprocess.run([sys.executable, str(self.repo / 'install.py')], env=env, capture_output=True, text=True, check=False)
        result = run()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads((self.live / 'proxy.json').read_text())['api-key'], 'fixture-keychain-secret')
        self.assertNotIn('fixture-keychain-secret', result.stdout + result.stderr)
        security.write_text('#!/bin/sh\nexit 44\n')
        self.assertNotEqual(run().returncode, 0)
        self.assertEqual(json.loads((self.live / 'proxy.json').read_text())['api-key'], 'fixture-keychain-secret')


if __name__ == '__main__':
    unittest.main(failfast=True)
