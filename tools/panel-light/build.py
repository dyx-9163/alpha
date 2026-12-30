"""Package prebuilt linux/amd64 server, helper and web assets. No runtime or DB."""
import hashlib
from pathlib import Path
import re
import sys
import tarfile

tools = Path(__file__).resolve().parent
server = 'aifar-server-linux-amd64'


def build(source, version):
    if not re.fullmatch('[0-9a-f]{7,40}|local', version):
        raise ValueError('invalid revision')
    name = 'aifar-panel-light-9e7807bc-to-' + version + '-linux-amd64'
    out = source / 'delivery'
    out.mkdir(exist_ok=True)
    package = source / name
    package.mkdir()
    files = {'panel.py': tools / 'panel.py', 'README.zh-CN.md': tools / 'README.zh-CN.md',
             'panel-light': source / 'panel-light', 'payload/bin/' + server: source / server}
    web = source / 'web'
    for p in web.rglob('*'):
        if p.is_symlink() or (p.is_file() and p.suffix not in ('.js', '.css', '.html')):
            raise ValueError('unexpected build asset')
        if p.is_file():
            files['payload/web/dist/' + p.relative_to(web).as_posix()] = p
    if 'payload/web/dist/index.html' not in files:
        raise ValueError('missing index')
    manifest = ''
    for key, path in sorted(files.items()):
        data = path.read_bytes()
        if path.parent == tools:
            data = data.replace(b'\r\n', b'\n')
        if key in ('panel-light', 'payload/bin/' + server):
            if data[:6] != b'\x7fELF\x02\x01' or data[18:20] != b'\x3e\x00':
                raise ValueError('expected linux amd64')
        dest = package / key
        dest.parent.mkdir(parents=True, exist_ok=True)
        dest.write_bytes(data)
        manifest += hashlib.sha256(data).hexdigest() + '  ' + key + '\n'
    (package / 'SHA256SUMS').write_bytes(manifest.encode())

    def normalize(entry):
        entry.uid = entry.gid = entry.mtime = 0
        entry.uname = entry.gname = ''
        entry.mode = 0o755 if entry.isdir() or entry.name.endswith(('/panel-light', '/' + server)) else 0o644
        return entry

    archive = out / (name + '.tar.gz')
    with tarfile.open(archive, 'x:gz', format=tarfile.GNU_FORMAT) as tar:
        tar.add(package, name, filter=normalize)
    checksum = hashlib.sha256(archive.read_bytes()).hexdigest()
    (out / (archive.name + '.sha256')).write_bytes((checksum + '  ' + archive.name + '\n').encode())
    print(name, checksum)


if __name__ == '__main__':
    build(Path(sys.argv[1]).resolve(), sys.argv[2])
