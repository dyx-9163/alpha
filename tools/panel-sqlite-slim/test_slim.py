import contextlib
import hashlib
import io
import os
from pathlib import Path
import sqlite3
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).parent))
import panel_slim as slim

OLD = '2020-01-02T03:04:05Z'
NEW = '2099-01-01T00:00:00+08:00'


def digest(path):
    return hashlib.sha256(path.read_bytes()).digest()


class OfflineTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.db = Path(tmp.name).resolve() / 'test #1.db'
        self.folder = Path(str(self.db) + '.slim')
        self.guard = Path(str(self.db) + '.panel.lock')
        self.guard.touch()
        quiet = contextlib.redirect_stdout(io.StringIO())
        quiet.__enter__()
        self.addCleanup(quiet.__exit__, None, None, None)
        with self.edit() as c:
            c.executescript("""
                pragma user_version=11;
                pragma application_id=560;
                create table schema_migrations(version integer primary key);
                create table users(id text primary key, secret blob);
                insert into users(rowid,id,secret) values(53,'test',x'00ff');
                create table servers(id text);
                create table app_instances(app text, metadata text);
                insert into app_instances values('aifar','{"orchestrationModel":"agent-runtime-v2"}');
                create table settings(value text);
                insert into settings values(NULL),(''),('1');
                create table tasks(id text primary key,status text,finished_at text,interrupted_by_restart integer);
                create table task_steps(task_id text);
                create table task_targets(task_id text);
                create table operation_locks(owner_task_id text,status text);
                create table aifar_orchestration_locks(task_id text,status text);
                create table mysql_offline_upgrade_checkpoints(task_id text);
                create table silo_offline_upgrade_checkpoints(task_id text);
                insert into mysql_offline_upgrade_checkpoints values('mysql');
                insert into silo_offline_upgrade_checkpoints values('silo');
                insert into operation_locks values('lock','active');
                insert into aifar_orchestration_locks values('runtime','active');
                create table task_logs(id integer primary key autoincrement,task_id text,created_at text);
                create index logs_task on task_logs(task_id);
                create table audit_logs(id integer primary key autoincrement,created_at text,message blob);
                create table status_snapshot_history(created_at text);
                create table alerts(id text,status text,resolved_at text);
                create table alert_events(alert_id text,created_at text);
            """)
            present = {t for t, in c.execute("select name from sqlite_master where type='table'")}
            for table in slim.REQUIRED - present:
                c.execute('create table ' + table + '(id text)')
            c.executemany('insert into schema_migrations values(?)', [(v,) for v in slim.VERSIONS])
            for name in ('expired', 'recent', 'lock', 'interrupted', 'mysql', 'silo', 'runtime'):
                c.execute('insert into tasks values(?,?,?,?)',
                          (name, 'success', NEW if name == 'recent' else OLD, int(name == 'interrupted')))
                c.execute('insert into task_logs(task_id,created_at) values(?,?)', (name, OLD))
            c.execute("insert into task_logs(task_id,created_at) values('expired',?),('orphan',?)", (NEW, OLD))
            c.execute('insert into audit_logs values(1,?,NULL),(2,?,zeroblob(524288))', (NEW, OLD))
            c.execute("insert into status_snapshot_history values(?),('bad'),(NULL)", (OLD,))
            c.execute("insert into alerts values('a','resolved',?),('b','active',?)", (OLD, OLD))
            c.execute("insert into alert_events values('a',?),('b',?)", (OLD, OLD))
        self.db.chmod(0o640)
        self.before = digest(self.db)

    @contextlib.contextmanager
    def edit(self):
        with contextlib.closing(sqlite3.connect(self.db)) as c, c:
            yield c

    def test_apply_and_high_water_marks(self):
        slim.run('check', self.db)
        self.assertEqual(self.before, digest(self.db))
        self.assertFalse(self.folder.exists())
        slim.run('apply', self.db)
        self.assertEqual(self.before, digest(self.folder / 'previous.db'))
        self.assertEqual(self.db.stat().st_mode & 0o777, 0o640)
        with self.edit() as c:
            self.assertEqual(c.execute('select rowid,secret from users').fetchall(), [(53, b'\0\xff')])
            self.assertEqual(c.execute('select id from task_logs order by id').fetchall(),
                             [(i,) for i in range(2, 10)])
            self.assertEqual(c.execute('select alert_id from alert_events').fetchall(), [('b',)])
            self.assertEqual(slim.scalar(c, 'select count(*) from status_snapshot_history'), 2)
            self.assertEqual(slim.scalar(c, 'select count(*) from tasks'), 7)
            self.assertEqual(slim.scalar(c, 'pragma user_version'), 11)
            self.assertEqual(c.execute('insert into audit_logs(created_at) values(?)', (NEW,)).lastrowid, 3)
        for action in ('apply', 'recover'):
            with self.assertRaises(slim.Unsafe):
                slim.run(action, self.db)

    def test_disabled_audit_and_unknown_tables(self):
        with self.edit() as c:
            c.execute('create table extra(id text, payload blob)')
            c.execute("insert into extra values('custom',x'4200')")
            c.execute("insert into audit_logs(created_at,message) values(?,zeroblob(524288))", (OLD,))
            c.execute("alter table task_logs add column message text")
            c.execute("update task_logs set message=zeroblob(524288) where id=1")
        slim.run('apply', self.db, audit_days=0)
        with self.edit() as c:
            self.assertEqual(slim.scalar(c, 'select count(*) from audit_logs'), 3)
            self.assertEqual(slim.scalar(c, 'select payload from extra'), b'B\0')

    def test_reject_runtime(self):
        with self.edit() as c:
            c.execute("update app_instances set metadata='{}'")
        with self.assertRaisesRegex(slim.Unsafe, 'Runtime'):
            slim.run('check', self.db)

    def test_quota_check(self):
        with patch.object(slim.shutil, 'disk_usage') as usage:
            usage.return_value.free = 8192
            with self.assertRaisesRegex(slim.Unsafe, '空间不足'):
                slim.run('apply', self.db)
        self.assertFalse(self.folder.exists())
        self.assertEqual(self.before, digest(self.db))

    def test_locks_and_sidecars(self):
        for path in (self.guard, self.db):
            with contextlib.closing(sqlite3.connect(path)) as c:
                c.execute('begin immediate')
                with self.assertRaises(BlockingIOError):
                    slim.run('apply', self.db)
                c.rollback()
        for suffix in slim.SIDES:
            file = Path(str(self.db) + suffix)
            file.touch()
            with self.assertRaises(slim.Unsafe):
                slim.run('apply', self.db)
            file.unlink()
        self.assertEqual(digest(self.db), self.before)

    def test_reject_links_tasks_and_wrong_version(self):
        alias = self.db.with_name('alias')
        alias.symlink_to(self.db)
        with self.assertRaises(slim.Unsafe):
            slim.run('apply', alias)
        alias.unlink()
        os.link(self.db, alias)
        with self.assertRaises(slim.Unsafe):
            slim.run('apply', self.db)
        alias.unlink()
        with self.edit() as c:
            c.execute("update tasks set status='pending'")
        with self.assertRaisesRegex(slim.Unsafe, '任务'):
            slim.run('check', self.db)
        with self.edit() as c:
            c.execute('insert into schema_migrations values(2026122901)')
        with self.assertRaisesRegex(slim.Unsafe, '迁移版本'):
            slim.run('apply', self.db)

    def test_tampered_copy_fails_before_switch(self):
        build = slim.build

        def corrupt(src, target, *args):
            build(src, target, *args)
            with contextlib.closing(sqlite3.connect(target)) as c, c:
                c.execute("update settings set value='changed'")

        with patch.object(slim, 'build', corrupt):
            with self.assertRaisesRegex(slim.Unsafe, '内容不一致'):
                slim.run('apply', self.db)
        self.assertEqual(self.before, digest(self.db))

        self.assertFalse(self.folder.exists())

    def test_automatic_rollback_after_switch(self):
        def fail(db, *_):
            self.assertNotEqual(digest(db), self.before)
            raise OSError('injected')

        with patch.object(slim, 'post_check', fail):
            with self.assertRaisesRegex(OSError, 'injected'):
                slim.run('apply', self.db)
        self.assertEqual(self.before, digest(self.db))
        self.assertEqual(self.db.stat().st_nlink, 1)

    def crash(self):
        code = """import os,sys
from pathlib import Path
sys.path.insert(0,sys.argv[1])
import panel_slim as s
s.post_check=lambda *_:os._exit(73)
s.run('apply',Path(sys.argv[2]))"""
        p = subprocess.run([sys.executable, '-IB', '-c', code, str(Path(__file__).parent), self.db])
        self.assertEqual(p.returncode, 73)
        self.assertNotEqual(self.before, digest(self.db))

    def test_crash_recovery(self):
        self.crash()
        slim.run('recover', self.db)
        self.assertEqual(self.before, digest(self.db))

    def test_crash_recovery_never_overwrites_changed_db(self):
        self.crash()
        with self.edit() as c:
            c.execute("insert into settings values('do not overwrite')")
        current = digest(self.db)
        with self.assertRaises(slim.Unsafe):
            slim.run('recover', self.db)
        self.assertEqual(current, digest(self.db))

    def test_incomplete_verification_marker_cannot_block_recovery(self):
        def fail(value, file):
            file.write('{')
            raise OSError('injected')

        with patch.object(slim.json, 'dump', fail), self.assertRaises(OSError):
            slim.publish(self.db.parent, 'verified.json', {})
        self.assertFalse((self.db.parent / 'verified.json').exists())

    def test_time_and_types(self):
        self.assertEqual(slim.stamp('2020-01-02 11:04:05.000000000 +0800 CST'), slim.stamp(OLD))
        self.assertIsNone(slim.stamp('2020-01-01'))
        self.assertIsNone(slim.stamp('2020-01-01T11:11:11+08:60'))
        self.assertEqual(len({slim.measure([(v,)])[2] for v in (None, '', b'', 1, '1', 1.0)}), 6)


if __name__ == '__main__':
    unittest.main()
