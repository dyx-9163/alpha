import contextlib
import io
from pathlib import Path
import sqlite3
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).parent))
import panel


class InstallerTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        base = Path(temp.name)
        self.root = base / 'panel'
        self.db = self.root / 'db'
        self.dest = base / 'backup'
        self.pkg = base / 'kit'
        for root, data in [(self.root, b'old'), (self.pkg / 'payload', b'new')]:
            for rel in (panel.SERVER, panel.WEB / 'index.html'):
                p = root / rel
                p.parent.mkdir(parents=True, exist_ok=True)
                p.write_bytes(data)
                p.chmod(0o700)
        (self.pkg / 'panel-light').write_bytes(b'helper')
        entries = [p for p in self.pkg.rglob('*') if p.is_file()]
        (self.pkg / 'SHA256SUMS').write_text(''.join(
            panel.digest(p) + '  ' + str(p.relative_to(self.pkg)) + '\n' for p in entries))
        with contextlib.closing(sqlite3.connect(self.db)) as c:
            c.execute('create table users(id)')
        Path(str(self.db) + '.panel.lock').touch()
        self.before = panel.digest(self.db)

    def invoke(self, *args):
        with patch.object(panel, 'PKG', self.pkg), patch.object(panel, 'database'), \
             patch.object(sys, 'argv', ['panel.py', *map(str, args)]), contextlib.redirect_stdout(io.StringIO()):
            panel.main()

    def upgrade(self, *extra):
        self.invoke('apply', self.root, self.db, self.dest, 180, 90, *extra)

    def verify_original(self):
        self.assertEqual((self.root / panel.SERVER).read_bytes(), b'old')
        self.assertEqual((self.root / panel.WEB / 'index.html').read_bytes(), b'old')
        self.assertEqual(panel.digest(self.db), self.before)

    def test_missing_approval_and_tampered_helper(self):
        with self.assertRaises(RuntimeError):
            self.upgrade()
        (self.pkg / 'panel-light').write_bytes(b'changed')
        with self.assertRaisesRegex(RuntimeError, '校验失败'):
            self.upgrade('--confirm-light')
        self.verify_original()

    def test_bad_copy_and_low_space(self):
        plan = '{"auditDays":180,"taskDays":90,"estimatedBytes":1,"requiredBytes":300000000,"freeBytes":0}'
        with patch.object(panel.subprocess, 'check_output', return_value=plan), self.assertRaisesRegex(RuntimeError, '空间不足'):
            self.upgrade('--confirm-light')
        self.assertFalse(self.dest.exists())
        self.verify_original()
        with patch.object(panel.subprocess, 'check_output', side_effect=self.helper), self.assertRaisesRegex(RuntimeError, '校验失败'):
            self.upgrade('--confirm-light')
        self.verify_original()

    def helper(self, cmd, **kwargs):
        if cmd[1] == 'check':
            return '{"auditDays":180,"taskDays":90,"estimatedBytes":1,"requiredBytes":1,"freeBytes":999999999}'
        file = self.dest / 'aifar-control-plane-light-test.db'
        file.write_bytes(b'light')
        return panel.json.dumps(dict(path=str(file), sha256=self.expected, size=5))

    expected = 'wrong'

    def test_replacement_and_program_only_rollback(self):
        self.expected = panel.hashlib.sha256(b'light').hexdigest()
        with patch.object(panel.subprocess, 'check_output', side_effect=self.helper):
            self.upgrade('--confirm-light')
        self.assertEqual((self.root / panel.SERVER).read_bytes(), b'new')
        self.assertEqual((self.root / panel.WEB / 'index.html').read_bytes(), b'new')
        self.assertEqual((self.dest / 'panel-light.db').read_bytes(), b'light')
        self.assertEqual(panel.digest(self.db), self.before)
        self.invoke('rollback', self.root)
        self.verify_original()


if __name__ == '__main__':
    unittest.main()
