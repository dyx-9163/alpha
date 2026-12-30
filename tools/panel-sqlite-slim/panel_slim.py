#!/usr/bin/env python3
"""Offline, single-use 9e7807bc Panel database compactor for Linux."""
import argparse
import contextlib
import datetime as dt
import errno
import fcntl
import functools
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import signal
import sqlite3
import stat
import struct
import sys
import time

MIB = 1024 ** 2
RESERVE = 512 * MIB
VERSIONS = {2026070901, 2026070902, 2026070903, 2026070904, 2026070905, 2026072701,
            2026072702, 2026072801, 2026073001, 2026112501, 2026112502, 2026112503}
REQUIRED = set("""
users servers tasks task_logs task_targets task_steps audit_logs app_instances
status_snapshot_history alerts alert_events settings operation_locks
aifar_orchestration_locks mysql_offline_upgrade_checkpoints silo_offline_upgrade_checkpoints
schema_migrations resources app_releases aifar_deployments aifar_replicasets aifar_pods
aifar_service_endpoints nacos_config_revisions credentials credential_versions credential_bindings
storage_items collector_runs status_snapshots credential_references app_clusters app_cluster_members
app_release_artifacts app_release_snapshots app_backups diagnostic_exports
""".split())
META = ('page_size', 'auto_vacuum', 'user_version', 'application_id')
SIDES = ('-wal', '-shm', '-journal', '.reclaim.json')


class Unsafe(Exception):
    pass


def require(ok, text):
    if not ok:
        raise Unsafe(text)


def regular(file, links=1):
    s = file.lstat()
    require(stat.S_ISREG(s.st_mode) and s.st_nlink == links, '文件类型或硬链接数量异常')
    return s


def identity(path):
    s = path.lstat()
    return [s.st_dev, s.st_ino, s.st_size, s.st_mtime_ns]


def sync(path):
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def offline(db):
    for suffix in SIDES:
        require(not os.path.lexists(str(db) + suffix),
                '存在 WAL、SHM、事务日志或回收记录，请先用原版本核查，禁止手删')


def lock_file(file):
    # OFD locks survive other SQLite descriptors closing in this process.
    # A shared RESERVED-byte lock conflicts with SQLite BEGIN IMMEDIATE.
    fcntl.fcntl(file, fcntl.F_OFD_SETLK,
                struct.pack('hhqqi', fcntl.F_RDLCK, os.SEEK_SET, 0x40000001, 1, 0))


@contextlib.contextmanager
def locked(db):
    require(sys.platform.startswith('linux') and hasattr(fcntl, 'F_OFD_SETLK'),
            '需要支持 OFD 文件锁的 Linux 和 Python 3')
    require(db.is_absolute() and db.resolve(strict=True) == db, '请使用无链接的数据库绝对路径')
    side = Path(str(db) + '.panel.lock')
    regular(side)
    with side.open('rb') as guard, db.open('rb') as source:
        fcntl.flock(guard, fcntl.LOCK_EX | fcntl.LOCK_NB)
        lock_file(guard)
        lock_file(source)
        def unchanged():
            require(os.path.samestat(os.fstat(guard.fileno()), side.lstat()), '进程锁路径已变更')
            require(os.path.samestat(os.fstat(source.fileno()), db.lstat()), '数据库路径已变更')
            offline(db)
        unchanged()
        yield unchanged


def connect(path, writable=False):
    uri = path.as_uri() + ('?mode=rw' if writable else '?mode=ro&immutable=1')
    c = sqlite3.connect(uri, uri=True, timeout=0)
    c.execute('pragma trusted_schema=off')
    c.execute('pragma temp_store=memory')
    if not writable:
        c.execute('pragma query_only=on')
    return c


def scalar(c, query):
    return c.execute(query).fetchone()[0]


def validate(c):
    require(c.execute('pragma integrity_check(1)').fetchall() == [('ok',)],
            'SQLite 完整性校验未通过')
    require(c.execute('pragma foreign_key_check').fetchone() is None, '外键校验未通过')


def identifier(name):
    require(re.fullmatch(r'[A-Za-z_][A-Za-z0-9_]*', name) is not None, '不支持的标识符')
    return '"' + name + '"'


def schema(c):
    require(scalar(c, 'pragma encoding') == 'UTF-8', '不支持该字符集')
    require(scalar(c, 'pragma journal_mode') == 'delete', '要求原版默认回滚日志模式')
    objects = c.execute("select type,name,sql from sqlite_master where sql is not null "
                        "and name not like 'sqlite!_%' escape '!' order by type desc,name").fetchall()
    for kind, name, sql in objects:
        identifier(name)
        require(kind in ('table', 'index') and re.match(
            r'CREATE (?:TABLE |(?:UNIQUE )?INDEX )', sql, re.I), '不支持触发器、视图或虚拟表')
    tables = [n for k, n, _ in objects if k == 'table']
    require(REQUIRED.issubset(tables) and 'node_replacements' not in tables,
            '缺少必要表或已升级，请核对旧版数据库路径')
    require({v for v, in c.execute('select version from schema_migrations')} == VERSIONS,
            '数据库迁移版本与 9e7807bc 不符')
    require(scalar(c, 'select exists(select 1 from users)'), '空用户表，停止操作')
    require(not scalar(c, "select exists(select 1 from tasks where status in ('pending','running'))"),
            '请先结束活动任务')
    for meta, in c.execute("select metadata from app_instances where lower(trim(app))='aifar'"):
        require(json.loads(meta).get('orchestrationModel') == 'agent-runtime-v2',
                '发现不支持的 Runtime，请先确认升级路径')
    return objects, {key: scalar(c, 'pragma ' + key) for key in META}


@functools.lru_cache(maxsize=4096)
def stamp(value):
    # Only unambiguous ISO/Go timestamps with explicit UTC offset may expire.
    if not isinstance(value, str):
        return None
    m = re.fullmatch(r'(\d{4}-\d\d-\d\d[T ]\d\d:\d\d:\d\d)(?:\.(\d{1,9}))?'
                     r' ?(Z|[+-]\d\d:?\d\d)(?: [A-Za-z]{2,6})?', value)
    if not m:
        return None
    clock, frac, zone = m.groups()
    if zone == 'Z':
        zone = '+00:00'
    if len(zone) == 5:
        zone = zone[:3] + ':' + zone[3:]
    if int(zone[1:3]) > 23 or int(zone[4:]) > 59:
        return None
    try:
        parsed = dt.datetime.fromisoformat(clock + '.' + (frac or '')[:6].ljust(6, '0') + zone)
        return parsed.timestamp() if parsed.year >= 1970 else None
    except (ValueError, OverflowError):
        return None


def filters(c, audit_days, task_days, now):
    c.create_function('panel_epoch', 1, stamp)
    cutoff = now - task_days * 86400
    aged = 'panel_epoch(r.created_at) < ' + str(cutoff)
    # Keep orphan logs, interrupted tasks, and any task referenced by a lock
    # or an upgrade checkpoint. Task metadata itself is never filtered.
    expired_task = """exists (
        select 1 from tasks t where t.id=r.task_id
        and t.status in ('success','failed','cancelled','timeout')
        and t.interrupted_by_restart=0 and panel_epoch(t.finished_at) < %d
        and t.id not in (
          select task_id from mysql_offline_upgrade_checkpoints
          union select task_id from silo_offline_upgrade_checkpoints
          union select owner_task_id from operation_locks where status='active' and owner_task_id is not null
          union select task_id from aifar_orchestration_locks where status='active' and task_id is not null
        ))""" % cutoff
    expired = {
        'audit_logs': 'panel_epoch(r.created_at) < ' + str(now - audit_days * 86400),
        'task_logs': aged + ' and ' + expired_task,
        'status_snapshot_history': aged,
        'alert_events': aged + """ and exists (select 1 from alerts a where a.id=r.alert_id
            and a.status='resolved' and panel_epoch(a.resolved_at) < %d)""" % cutoff,
    }
    return {name: ' where not coalesce((' + sql + '),0)' for name, sql in expired.items()
            if (audit_days if name == 'audit_logs' else task_days)}


def rows(c, name, where=''):
    return c.execute('select r.rowid,r.* from ' + identifier(name) +
                     ' r not indexed' + where + ' order by r.rowid')


def measure(stream):
    # Type and length prefixes distinguish NULL, empty text, blobs and numbers.
    h = hashlib.sha256()
    count = size = 0
    for row in stream:
        count += 1
        for v in row:
            if isinstance(v, str):
                tag, raw = b't', v.encode()
            elif isinstance(v, bytes):
                tag, raw = b'b', v
            elif v is None:
                tag, raw = b'n', b''
            elif isinstance(v, int):
                tag, raw = b'i', struct.pack('>q', v)
            else:
                tag, raw = b'f', struct.pack('>d', v)
            size += len(raw) + 2
            h.update(tag + struct.pack('>Q', len(raw)))
            h.update(raw)
    return count, size, h.hexdigest()


def inspect(c, layout, where):
    data = {}
    estimate = 0
    for kind, name, _ in layout[0]:
        if kind != 'table':
            continue
        table = identifier(name)
        fields = c.execute('pragma table_xinfo(' + table + ')').fetchall()
        require(fields and all(x[6] == 0 and x[1].lower() not in ('rowid', '_rowid_', 'oid')
                               for x in fields), '不支持隐藏列、生成列或覆盖 rowid 的表')
        count, size, digest = measure(rows(c, name, where.get(name, '')))
        total = scalar(c, 'select count(*) from ' + table) if name in where else count
        data[name] = (count, size, digest)
        if name in where:
            print(f'{name}  保留 {count}  排除 {total-count}', flush=True)
        estimate += size + count * 32
    # Preserve high-water marks even when every row of a log table expired.
    data['sqlite_sequence'] = measure(rows(c, 'sqlite_sequence'))
    return data, (estimate * 5 // 4 + 8 * MIB)


def space(path, need):
    free = shutil.disk_usage(path).free
    require(free >= need, f'空间不足，当前 {free} 字节，需要 {need} 字节')
    return free


def verify(c, layout, data):
    require(schema(c) == layout, '新旧库结构不一致')
    validate(c)
    for name, expected in data.items():
        require(measure(rows(c, name)) == expected, '保留行或内容不一致：' + name)


def build(src, target, layout, where, cap):
    objects, meta = layout
    with contextlib.closing(connect(target, True)) as dst:
        for key, value in meta.items():
            dst.execute(f'pragma {key}={value}')
        dst.execute('pragma synchronous=FULL')
        dst.execute('pragma journal_mode=delete')
        pages = cap // meta['page_size']
        require(scalar(dst, 'pragma max_page_count=' + str(pages)) <= pages,
                '无法设置候选库大小上限')
        next_check = 0

        def low_space():
            nonlocal next_check
            if time.monotonic() < next_check:
                return False
            next_check = time.monotonic() + 0.5
            return shutil.disk_usage(target.parent).free < RESERVE

        dst.set_progress_handler(low_space, 50000)

        # Construct only in the private candidate, with indices maintained
        # incrementally. Never materialize the full original or a large sort.
        with dst:
            dst.execute('begin')
            for _, _, sql in objects:
                dst.execute(sql)
            for kind, name, _ in objects:
                if kind != 'table':
                    continue
                stream = rows(src, name, where.get(name, ''))
                fields = ','.join(identifier(x[0]) for x in stream.description[1:])
                args = ','.join('?' for _ in stream.description)
                dst.executemany('insert into ' + identifier(name) + '(rowid,' + fields +
                                ') values (' + args + ')', stream)
                space(target.parent, RESERVE)
            dst.execute('delete from sqlite_sequence')
            dst.executemany('insert into sqlite_sequence(rowid,name,seq) values (?,?,?)',
                            rows(src, 'sqlite_sequence'))
    sync(target)


def preserve(source, target):
    old = source.stat()
    if (old.st_uid, old.st_gid) != (target.stat().st_uid, target.stat().st_gid):
        os.chown(target, old.st_uid, old.st_gid)
    os.chmod(target, stat.S_IMODE(old.st_mode) & 0o777)
    for name in ('security.selinux', 'system.posix_acl_access'):
        try:
            expected = os.getxattr(source, name)
        except OSError as e:
            if e.errno not in (errno.ENODATA, errno.ENOTSUP):
                raise
            require(name not in os.listxattr(target), '候选库继承了额外的权限或安全标签')
            continue
        if name not in os.listxattr(target) or os.getxattr(target, name) != expected:
            os.setxattr(target, name, expected)
        require(os.getxattr(target, name) == expected, '无法保留原安全属性')
    sync(target)


def publish(directory, name, value):
    path = directory / name
    staging = directory / (name + '.tmp')
    with staging.open('x') as out:
        json.dump(value, out)
        out.flush()
        os.fsync(out.fileno())
    os.replace(staging, path)
    sync(directory)


def undo(db, folder, record):
    original = folder / 'previous.db'
    offline(db)
    if identity(db) == record['source']:
        if os.path.lexists(original):
            require(os.path.samefile(original, db), '原库标识不符')
            original.unlink()
    else:
        regular(original)
        require(identity(original) == record['source'] and identity(db) == record['candidate'],
                '切换后的文件或原库发生了变更，拒绝覆盖')
        os.replace(original, db)
    sync(db.parent)
    sync(folder)
    require(identity(db) == record['source'], '恢复原库失败')
    print('已确认原库在原路径，请保留现场并核查', flush=True)


def recover(db, folder):
    require(folder.is_dir() and folder.resolve() == folder and
            not os.path.lexists(folder / 'verified.json'), '不存在待恢复操作或已完成验收')
    pending = folder / 'pending.json'
    require(regular(pending).st_size <= 4096, '恢复记录异常')
    record = json.loads(pending.read_text())
    require(record['path'] == str(db), '数据库路径不匹配')
    undo(db, folder, record)


def post_check(db, layout, data):
    with contextlib.closing(connect(db)) as live:
        verify(live, layout, data)


def switch(db, folder, source, layout, data):
    target = folder / 'candidate.db'
    saved = folder / 'previous.db'
    with target.open('rb') as guard:
        lock_file(guard)
        regular(target)
        record = dict(path=str(db), source=source, candidate=identity(target))
        publish(folder, 'pending.json', record)
        offline(db)
        regular(db)
        require(identity(db) == source, '原库在维护期间发生变化')
        require(os.path.samestat(os.fstat(guard.fileno()), target.lstat()), '候选库路径已变更')
        try:
            # One atomic rename: DB never disappears, and the old inode has
            # a durable second name before the first name is replaced.
            os.link(db, saved)
            sync(folder)
            os.replace(target, db)
            sync(db.parent)
            sync(folder)
            post_check(db, layout, data)
            require(identity(db) == record['candidate'], '切换后数据库变动')
            publish(folder, 'verified.json', record)
        except BaseException:
            undo(db, folder, record)
            if (folder / 'verified.json').exists():
                (folder / 'verified.json').unlink()
            raise


def discard_unpublished(target, created):
    # Only the file we created, and never an interrupted switch or backup.
    folder = target.parent
    if not os.path.lexists(target) or os.path.lexists(folder / 'pending.json'):
        return
    if os.path.samestat(target.lstat(), created):
        target.unlink()
        if not any(folder.iterdir()):
            folder.rmdir()


def run(action, db, audit_days=180, task_days=90):
    folder = Path(str(db) + '.slim')
    with locked(db) as unchanged, contextlib.ExitStack() as cleanup:
        if action == 'recover':
            return recover(db, folder)
        require(not os.path.lexists(folder), '已有精简目录，请先核对上次结果，禁止覆盖')
        regular(db)
        source = identity(db)
        with db.open('rb') as f:
            require(f.read(20)[18:20] == b'\x01\x01', '不支持 WAL 模式或无效 SQLite 文件')
        require(0 <= audit_days <= 3650 and 0 <= task_days <= 3650 and audit_days + task_days > 0,
                '保留天数应为 0 至 3650，不能同时为零')
        now = int(time.time())
        with contextlib.closing(connect(db)) as src:
            layout = schema(src)
            where = filters(src, audit_days, task_days, now)
            data, estimate = inspect(src, layout, where)
            # Allow for the original upgrade package's own full cold backup.
            need = 2 * estimate + RESERVE
            print(f'原库 {source[2]} 字节，候选库估计 {estimate} 字节，'
                  f'含升级备份预计需额外 {need} 字节，当前可用 {shutil.disk_usage(db.parent).free} 字节',
                  flush=True)
            unchanged()
            require(identity(db) == source, '原库已变动，请重新预检')
            space(db.parent, need)
            if action == 'check':
                return
            require(action == 'apply', '未知操作')
            validate(src)
            free = space(db.parent, need)
            folder.mkdir(mode=0o700)
            sync(db.parent)
            target = folder / 'candidate.db'
            target.touch(mode=0o600, exist_ok=False)
            cleanup.callback(discard_unpublished, target, target.lstat())
            cap = min(source[2] - 1, (free - RESERVE) // 2)
            require(cap >= layout[1]['page_size'], '可用空间不足')
            build(src, target, layout, where, cap)
        require(target.stat().st_size <= cap, '候选库未缩小或超出预算')
        with contextlib.closing(connect(target)) as dst:
            verify(dst, layout, data)
        preserve(db, target)
        space(folder, target.stat().st_size + RESERVE)
        unchanged()
        switch(db, folder, source, layout, data)
        print(f'切换及复核通过，新库 {db.stat().st_size} 字节，'
              f'原库保留在 {folder / "previous.db"}，尚未释放原库空间')


def interrupt(*_):
    raise InterruptedError()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('action', choices=('check', 'apply', 'recover'))
    parser.add_argument('database', type=Path)
    parser.add_argument('--audit-days', type=int, default=180)
    parser.add_argument('--task-days', type=int, default=90)
    parser.add_argument('--confirm-offline', action='store_true')
    args = parser.parse_args()
    if args.action != 'check' and not args.confirm_offline:
        parser.error('请确认已停服并禁止自动拉起后使用 --confirm-offline')
    os.umask(0o077)
    signal.signal(signal.SIGTERM, interrupt)
    try:
        run(args.action, args.database, args.audit_days, args.task_days)
    except Unsafe as e:
        sys.exit('操作中止：' + str(e))
    except BlockingIOError:
        sys.exit('Panel 或其他进程仍在使用数据库')
    except (OSError, sqlite3.Error, ValueError, KeyError, TypeError, AttributeError, KeyboardInterrupt) as e:
        sys.exit('操作中止，请检查文件锁、空间、数据库和恢复记录。错误类型 ' + type(e).__name__)


if __name__ == '__main__':
    main()
