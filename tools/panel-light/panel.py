#!/usr/bin/env python3
"""AIFAR Panel light-9e7807bc. Offline file swap only. Never starts or stops services."""
import contextlib
import errno
import fcntl
import hashlib
import json
import os
from pathlib import Path
import platform
import shutil
import sqlite3
import stat
import subprocess
import struct
import sys
import tempfile

PKG = Path(__file__).resolve().parent
SERVER = Path("bin/aifar-server-linux-amd64")
WEB = Path("web/dist")
ITEMS = (SERVER, WEB)
PREV = ".panel-before-light-9e7807bc"

def require(ok, msg):
    if not ok:
        raise RuntimeError(msg)

def digest(path):
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(1024 * 1024), b""):
            h.update(chunk)
    return h.hexdigest()

def safe(path):
    require(path.is_absolute() and path.resolve(strict=True) == path, "路径必须为真实绝对路径，不能有链接或 ..")
    return path

def regular(path):
    safe(path)
    require(path.is_file() and path.stat().st_nlink == 1, "需要无硬链接的普通文件 " + str(path))

def tree(path):
    regular(path / SERVER)
    regular(path / WEB / "index.html")
    for p in (path / WEB).rglob("*"):
        require(not p.is_symlink() and (p.is_dir() or p.is_file()), "Web 目录存在链接或特殊文件")
        if p.is_file():
            require(p.stat().st_nlink == 1, "Web 目录存在硬链接")

def manifest():
    expected = {}
    for line in (PKG/"SHA256SUMS").read_text().splitlines():
        sha, name = line.split("  ", 1)
        expected[name] = sha
    actual = {}
    for path in PKG.rglob("*"):
        require(not path.is_symlink(), "升级包有链接")
        if not path.is_dir() and path != PKG/"SHA256SUMS":
            regular(path)
            name = path.relative_to(PKG).as_posix()
            require(name in ("README.zh-CN.md", "panel.py", "panel-light", "payload/"+str(SERVER)) or
                    name.startswith("payload/web/dist/"), "包内文件超出范围")
            actual[name] = digest(path)
    require(actual == expected, "升级包文件校验失败")
    tree(PKG/"payload")

def stopped(root):
    pidfile = root/"run/aifar.pid"
    if pidfile.exists():
        regular(pidfile)
        pid = pidfile.read_text().strip()
        require(pid.isdecimal() and not Path("/proc", pid).exists(), "Panel PID 仍在使用或 PID 文件无效")
    for exe in Path("/proc").glob("[0-9]*/exe"):
        try:
            if exe.samefile(root/SERVER):
                raise RuntimeError("Panel 仍在运行，请按原方式停服")
        except (FileNotFoundError, PermissionError, ProcessLookupError):
            continue

def fingerprint(db):
    st = db.stat()
    return st.st_dev, st.st_ino, st.st_size, st.st_mtime_ns, st.st_ctime_ns

def inactive(db):
    require(not os.path.lexists(str(db)+".reclaim.json"), "存在空间回收记录，请先用原版本核对回收流程，勿手动删文件")
    for suffix in ("-wal", "-journal"):
        side = Path(str(db)+suffix)
        if os.path.lexists(side):
            regular(side)
            require(side.stat().st_size == 0, "发现未清空的 WAL 或回滚日志。请先核查一致性，不要删除日志")
    # SQLite BEGIN IMMEDIATE holds the RESERVED byte on the process-lock sidecar.
    lock = Path(str(db)+".panel.lock")
    if os.path.lexists(lock):
        regular(lock)
        with lock.open("rb") as f:
            fcntl.lockf(f, fcntl.LOCK_SH | fcntl.LOCK_NB, 1, 0x40000001)
    with db.open("rb") as f:
        fcntl.lockf(f, fcntl.LOCK_SH | fcntl.LOCK_NB, 1, 0x40000001)

def readonly(db):
    con = sqlite3.connect(db.as_uri()+"?mode=ro&immutable=1", uri=True)
    con.execute("pragma query_only=ON")
    con.execute("pragma trusted_schema=OFF")
    return con

def database(db, root):
    regular(db)
    require(all(root/i not in db.parents and db != root/i for i in ITEMS), "数据库位置在替换范围内，拒绝升级")
    inactive(db)
    con = readonly(db)
    try:
        versions = {row[0] for row in con.execute("select version from schema_migrations")}
        baseline = {2026070901,2026070902,2026070903,2026070904,2026070905,2026072701,
                    2026072702,2026072801,2026073001,2026112501,2026112502,2026112503}
        require(versions == baseline, "数据库版本与客户基线不符，请核对分支")
        con.execute("select cluster_id,task_id,bundle_sha256,nodes from mysql_offline_upgrade_checkpoints limit 0")
        con.execute("select group_id,task_id,nodes from silo_offline_upgrade_checkpoints limit 0")
        has_table = bool(con.execute("select 1 from sqlite_master where name='node_replacements'").fetchone())
        require(has_table == (2026122901 in versions), "节点替换表与升级记录不一致")
        require(con.execute("select 1 from users limit 1").fetchone(), "数据库无用户，请确认数据库路径")
        require(not con.execute("select 1 from tasks where status in ('pending','running') limit 1").fetchone(),
                "仍有未完成任务，请在原版本处理")
        count = 0
        for row in con.execute("select metadata from app_instances where lower(trim(app))='aifar'"):
            meta = json.loads(row[0] or "{}")
            require(isinstance(meta, dict) and meta.get("orchestrationModel") == "agent-runtime-v2",
                    "发现旧版或未知 AIFAR Runtime，停止升级，原文件保持不变")
            policy = meta.get("autoscalePolicy")
            if not isinstance(policy, dict) or policy.get("enabled") is not False:
                print("提示：已有自动伸缩策略开启或使用默认值。启动前请核对策略，本工具不会更改策略。")
            count += 1
        print("已识别 agent-runtime-v2 实例数", count, "待补迁移编号", sorted({2026122901}-versions))
    finally:
        con.close()

def attributes(p, ref):
    st = ref.stat()
    if (p.stat().st_uid,p.stat().st_gid) != (st.st_uid, st.st_gid):
        os.chown(p, st.st_uid, st.st_gid)
    os.chmod(p, stat.S_IMODE(st.st_mode) & 0o777)
    try:
        label = os.getxattr(ref, "security.selinux")
    except OSError as e:
        if e.errno not in (errno.ENODATA, errno.ENOTSUP):
            raise
    else:
        try:
            current = os.getxattr(p, "security.selinux")
        except OSError as e:
            if e.errno != errno.ENODATA:
                raise
            current = None
        if current != label:
            os.setxattr(p, "security.selinux", label)

def stage(root, temp):
    source = PKG/"payload"
    (temp/"bin").mkdir()
    shutil.copyfile(source/SERVER, temp/SERVER)
    shutil.copytree(source/WEB, temp/WEB, copy_function=shutil.copyfile)
    attributes(temp/SERVER, root/SERVER)
    attributes(temp/WEB, root/WEB)
    for p in (temp/WEB).rglob("*"):
        attributes(p, root/WEB if p.is_dir() else root/WEB/"index.html")
    for p in (temp/SERVER, *(temp/WEB).rglob("*")):
        if p.is_file():
            require(digest(p)==digest(source/p.relative_to(temp)), "暂存校验失败")

def swap(root, source, save):
    save.mkdir(mode=0o700)
    done = []
    try:
        for item in ITEMS:
            (save/item.parent).mkdir()
            for a,b in [(root/item,save/item),(source/item,root/item)]:
                require(not os.path.lexists(b), "目标已存在")
                a.rename(b)
                done.append((b,a))
    except BaseException:
        for b,a in reversed(done):
            b.rename(a)
        raise

def main():
    with contextlib.ExitStack() as stack:
        run(stack)


def run(stack):
    args = sys.argv[1:]
    require(args and (args[0],len(args)) in {("check",6),("apply",7),("rollback",2)},
            "用法见 README.zh-CN.md")
    require(platform.system()=="Linux" and platform.machine()=="x86_64", "仅支持 Linux x86_64")
    manifest()
    root = safe(Path(args[1]))
    require(root != Path("/") and root not in PKG.parents and root != PKG and PKG not in root.parents,
            "请在安装目录以外独立解压")
    lock = os.open(root,os.O_RDONLY | os.O_DIRECTORY)
    stack.callback(os.close,lock)
    fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
    tree(root)
    require(os.access(root/SERVER, os.X_OK), "原服务端没有执行权限")
    require(all((root/i).stat().st_dev==root.stat().st_dev for i in ITEMS), "Panel 目录跨文件系统")
    stopped(root)
    saved = root/PREV
    if args[0]=="rollback":
        safe(saved)
        tree(saved)
        require(digest(root/SERVER)==digest(PKG/"payload"/SERVER), "当前程序并非本次升级版本")
        swap(root,saved,root/".panel-withdrawn-light-9e7807bc")
        print("原程序与页面已恢复。未还原数据库，未启动服务。")
        return
    require(not os.path.lexists(saved) and not os.path.lexists(root/".panel-withdrawn-light-9e7807bc"),
            "已有本版本的备份记录，停止覆盖")
    db = Path(args[2])
    require(root/"web"/"dist" not in db.parents and root/"bin" not in db.parents, "数据库路径无效")
    require(args[0]=="check" or args[6]=="--confirm-light", "必须确认备份将排除过期历史")
    require(not os.path.lexists(root/".panel-before-f2f15f0"), "已有其他升级记录")
    regular(db)
    guard=Path(str(db)+".panel.lock")
    regular(guard)
    # Keep SQLite's reserved byte locked through BOTH backup and replacement.
    # OFD locks survive sqlite closing other descriptors in this process.
    locks=[stack.enter_context(p.open("rb")) for p in (guard,db)]
    for handle in locks:
        fcntl.fcntl(handle,fcntl.F_OFD_SETLK,struct.pack("hhqqi",fcntl.F_RDLCK,os.SEEK_SET,0x40000001,1,0))
    require(locks[1].read(20)[18:20]==b"\x01\x01","仅支持原版回滚日志模式")
    for suffix in ("-wal","-shm","-journal"):
        require(not os.path.lexists(str(db)+suffix),"存在日志或共享内存文件，请用原版本核对，勿手删")
    folder=Path(str(db)+".slim")
    require(not os.path.lexists(folder/"pending.json") or (folder/"verified.json").is_file(), "有未完成的精简操作")
    stamp=fingerprint(db)
    database(db,root)
    dest = Path(args[3])
    safe(dest.parent)
    require(dest.is_absolute() and root not in dest.parents and PKG not in dest.parents and not os.path.lexists(dest),
            "请指定安装目录与解压目录以外、尚不存在的新备份目录")
    need = sum(p.stat().st_size for p in (PKG/"payload").rglob("*") if p.is_file()) + 64*1024**2
    require(shutil.disk_usage(root).free >= need, "安装目录的暂存空间不足")
    overhead = need if dest.parent.stat().st_dev == root.stat().st_dev else 0
    def helper(mode):
        cmd=[PKG/"panel-light",mode,db,dest,args[4],args[5]]
        return json.loads(subprocess.check_output(cmd,text=True))
    plan=helper("check")
    print("审计保留天数",plan["auditDays"],"其他历史保留天数",plan["taskDays"],"0 表示全部保留")
    print("预计精简备份字节",plan["estimatedBytes"],"备份盘需预留字节",plan["requiredBytes"]+overhead,"可用字节",plan["freeBytes"])
    require(plan["freeBytes"]>=plan["requiredBytes"]+overhead,"备份盘空间不足，请另选有足够空间的挂载盘")
    if args[0]=="check":
        print("只读检查通过，请确认保留策略，精简备份不含已排除历史")
        return
    with contextlib.closing(readonly(db)) as con:
        require(con.execute("pragma integrity_check(1)").fetchall()==[("ok",)],"源库完整性检查失败")
        require(con.execute("pragma foreign_key_check").fetchone() is None,"源库外键检查失败")
    dest.mkdir(mode=0o700)
    print("正在生成精简备份，原库不变，请保持停服",flush=True)
    backup=helper("backup")
    copy=Path(backup["path"])
    require(copy.parent==dest and copy.name.startswith("aifar-control-plane-light-"),"备份位置异常")
    regular(copy)
    require(fingerprint(db)==stamp and digest(copy)==backup["sha256"],"原库变动或副本校验失败")
    database(copy,root)
    copy=copy.rename(dest/"panel-light.db")
    with (dest/"SHA256SUMS").open("x") as f:
        f.write(backup["sha256"]+"  "+copy.name+"\n")
        f.flush()
        os.fsync(f.fileno())
    for directory in (dest,dest.parent):
        fd=os.open(directory,os.O_RDONLY | os.O_DIRECTORY)
        try:
            os.fsync(fd)
        finally:
            os.close(fd)
    print("已校验精简备份",copy,backup["size"],"字节")
    require(shutil.disk_usage(root).free>=need,"安装盘空间不足，保留精简备份，未替换程序")
    with tempfile.TemporaryDirectory(prefix=".panel-stage-",dir=root) as tmp:
        stage(root,Path(tmp))
        stopped(root)
        inactive(db)
        require(fingerprint(db)==stamp, "停服期间数据库发生变动，停止替换")
        swap(root,Path(tmp),saved)
    print("仅已替换服务端及页面，原文件保存在",saved,"。未启动服务。")

if __name__=="__main__":
    os.umask(0o077)
    try:
        main()
    except Exception as exc:
        sys.exit("停止操作，请核查现场。"+str(exc))
