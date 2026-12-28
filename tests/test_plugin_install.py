import tempfile
import unittest
from pathlib import Path

from install import install_opencode_plugin


class PluginInstall(unittest.TestCase):
    def test_changed_plugin_gets_a_new_import_path_and_replaces_its_old_registration(self):
        with tempfile.TemporaryDirectory() as temporary:
            home = Path(temporary) / 'home'
            repo = Path(temporary) / 'repo'
            source = repo / 'opencode'
            source.mkdir(parents=True)
            (repo / 'proxy_runtime.py').write_text('runtime')
            (source / 'index.mjs').write_text('first')
            plugins = home / '.config/opencode/plugins'
            plugins.mkdir(parents=True)
            (plugins / 'pantogram.js').symlink_to(source / 'index.mjs')
            install_opencode_plugin(repo, home)
            first, = plugins.iterdir()
            first_target = first.resolve()
            (source / 'index.mjs').write_text('second')
            install_opencode_plugin(repo, home)
            second, = plugins.iterdir()
            self.assertNotEqual(second.resolve(), first_target)
            self.assertEqual(second.read_text(), 'second')
            self.assertEqual(first_target.read_text(), 'first')
            self.assertEqual((second.resolve().parent.parent / 'proxy_runtime.py').resolve(), (repo / 'proxy_runtime.py').resolve())
