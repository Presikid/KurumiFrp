"""Build portable multi-arch Linux tar.gz archives bundling official frpc + frps."""
import gzip
import io
import os
from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile

sys.path.insert(0, str(Path(__file__).resolve().parent))
import bundled_frp  # noqa: E402

ROOT = Path(__file__).resolve().parents[1]
# VERSION 与 internal/version/version.go 的 Current 不一致时直接退出，避免打出版本错位的安装包。
VERSION = bundled_frp.app_version(ROOT)
# 归档内文件时间戳固定为 0（SOURCE_DATE_EPOCH 语义），配合 gzip mtime=0 保证字节级可复现（#55）。
SOURCE_DATE_EPOCH = int(os.environ.get('SOURCE_DATE_EPOCH') or '0')
OUT = ROOT / 'dist-native'

TARGETS = {
    'amd64': ('amd64', '7', 'softfloat', 'linux_amd64'),
    'arm64': ('arm64', '7', 'softfloat', 'linux_arm64'),
    'arm': ('arm', '5', 'softfloat', 'linux_arm'),
    'arm_hf': ('arm', '7', 'softfloat', 'linux_arm_hf'),
    'riscv64': ('riscv64', '7', 'softfloat', 'linux_riscv64'),
    'loong64': ('loong64', '7', 'softfloat', 'linux_loong64'),
    'mips': ('mips', '7', 'softfloat', 'linux_mips'),
    'mipsle': ('mipsle', '7', 'softfloat', 'linux_mipsle'),
    'mips64': ('mips64', '7', 'softfloat', 'linux_mips64'),
    'mips64le': ('mips64le', '7', 'softfloat', 'linux_mips64le'),
}


def add_bytes(tar, name, data, mode):
    info = tarfile.TarInfo(name)
    info.size = len(data)
    info.mode = mode
    # 固定属主/时间戳，归档内容只由输入二进制与 README 决定（#55）。
    info.mtime = SOURCE_DATE_EPOCH
    info.uid = info.gid = 0
    info.uname = info.gname = 'root'
    tar.addfile(info, io.BytesIO(data))


def write_archive(out_archive, entries):
    entries = sorted(entries, key=lambda item: item[0])
    # gzip 头默认写入当前时间，这里固定 mtime=0，否则同一份输入每次打包 SHA-256 都不同。
    with open(out_archive, 'wb') as raw:
        with gzip.GzipFile(filename='', mode='wb', fileobj=raw, mtime=0) as gz:
            with tarfile.open(fileobj=gz, mode='w') as tar:
                for name, data, mode in entries:
                    add_bytes(tar, name, data, mode)


def main():
    OUT.mkdir(exist_ok=True)
    readme_bytes = (ROOT / 'README.md').read_bytes()
    with tempfile.TemporaryDirectory(prefix='kurumi-portable-') as tmp:
        tmp_path = Path(tmp)
        binary = tmp_path / 'kurumifrp'
        for name, (goarch, goarm, gomips, frp_plat) in TARGETS.items():
            env = dict(
                os.environ,
                GOOS='linux',
                GOARCH=goarch,
                CGO_ENABLED='0',
                GOARM=goarm,
                GOMIPS=gomips,
                GOMIPS64=gomips,
                GOFLAGS='',
            )
            subprocess.run(
                ['go', 'build', '-trimpath', f'-ldflags=-s -w -X github.com/Presikid/KurumiFrp/internal/version.BuildVariant={name}', '-o', str(binary), './cmd/kurumi'],
                cwd=ROOT,
                env=env,
                check=True,
            )
            bdir = tmp_path / f'bundled-{name}'
            bundled_frp.prepare(frp_plat, bdir)

            out_archive = OUT / f'KurumiFRP-{VERSION}-linux-{name}.tar.gz'
            entries = [
                ('kurumifrp', binary.read_bytes(), 0o755),
                ('README.md', readme_bytes, 0o644),
            ]
            for item in sorted(bdir.iterdir()):
                mode = 0o644 if item.name in ('LICENSE', 'manifest.json') else 0o755
                entries.append((f'bundled/{item.name}', item.read_bytes(), mode))
            write_archive(out_archive, entries)
            print(f'Built {out_archive.name}', flush=True)


if __name__ == '__main__':
    main()
