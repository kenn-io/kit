"""Assemble SHA-256 pinned Windows CUDA packs and a manifest for the base bundle.

Requires Python 3.14's standard-library Zstandard reader. No toolkit or vendor
installer runs. CUDA dependencies remain private to the model worker process.
"""
import argparse
import hashlib
import json
import pathlib
import re
import shutil
import subprocess
import tarfile
import zipfile
from compression import zstd

parser = argparse.ArgumentParser()
parser.add_argument('--bundle', type=pathlib.Path, required=True)
parser.add_argument('--output', type=pathlib.Path, required=True)
parser.add_argument('--cache-dir', type=pathlib.Path, required=True)
parser.add_argument('--version', required=True)
args = parser.parse_args()
pins = json.loads(pathlib.Path(__file__).with_name('nvidia-windows.json').read_text())
args.cache_dir.mkdir(parents=True, exist_ok=True)
args.output.mkdir(parents=True, exist_ok=True)


def digest(path):
    with path.open('rb') as source:
        return hashlib.file_digest(source, 'sha256').hexdigest()


def download(pin):
    path = args.cache_dir / pin['filename']
    if not path.exists():
        subprocess.run(['curl', '--fail', '--location', '--retry', '3', '--retry-all-errors',
                        '--connect-timeout', '30', '--output', str(path), pin['url']], check=True)
    if path.stat().st_size != pin['size'] or digest(path) != pin['sha256']:
        raise RuntimeError('Input SHA-256 mismatch: ' + path.name)
    return path


def extract(pin, destination, prefix):
    path = download(pin)
    with zipfile.ZipFile(path) as archive:
        if path.suffix == '.conda':
            for entry in archive.namelist():
                if not entry.endswith('.tar.zst'):
                    continue
                with archive.open(entry) as compressed, zstd.ZstdFile(compressed) as stream:
                    with tarfile.open(fileobj=stream, mode='r|') as source:
                        for item in source:
                            if not item.isfile():
                                continue
                            name = pathlib.PurePosixPath(item.name)
                            if name.suffix == '.dll' or 'licenses' in name.parts:
                                target = name.name if name.suffix == '.dll' else prefix + '-' + '-'.join(name.parts)
                                (destination / target).write_bytes(source.extractfile(item).read())
        else:
            for entry in archive.namelist():
                name = pathlib.PurePosixPath(entry)
                if name.suffix == '.dll' or (name.name and any(x in name.name.lower() for x in ('license', 'notice'))):
                    target = name.name if name.suffix == '.dll' else prefix + '-' + name.name
                    (destination / target).write_bytes(archive.read(entry))


manifest = {'schema': 1, 'packs': []}
for name in ('nvidia-cuda12',):
    root = args.cache_dir / ('stage-' + name)
    root.mkdir(exist_ok=True)
    # Clear only files in this script's exact staging directory.
    for item in root.iterdir():
        if item.is_file():
            item.unlink()
    for key in ('ort', 'cudart', 'cublas', 'cufft', 'curand', 'nvrtc', 'cudnn'):
        extract(pins[key], root, key)
    # Audit the exact provider we publish. Generic targets are deliberate:
    # sm_100/120 support newer minor versions, unlike sm_100a/120a images.
    audit_root = args.cache_dir / 'cuobjdump-audit'
    with zipfile.ZipFile(download(pins['cuobjdump'])) as archive:
        entry = next(name for name in archive.namelist() if name.endswith('/cuobjdump.exe'))
        audit_root.mkdir(exist_ok=True)
        executable = audit_root / 'cuobjdump.exe'
        executable.write_bytes(archive.read(entry))
    provider = root / 'onnxruntime_providers_cuda.dll'
    sass = subprocess.check_output([str(executable), '--list-elf', str(provider)], text=True)
    ptx = subprocess.check_output([str(executable), '--list-ptx', str(provider)], text=True)
    expected = {'sm_50', 'sm_60', 'sm_70', 'sm_75', 'sm_80', 'sm_86', 'sm_89', 'sm_90', 'sm_100', 'sm_120'}
    if set(re.findall(r'sm_\d+[af]?', sass)) != expected or re.search(r'(?:sm|compute)_\d+', ptx):
        raise RuntimeError('CUDA provider architecture coverage changed; re-audit before publishing')
    # ORT text attention/matmul and face Conv map these cuDNN 9 graph-engine
    # libraries. adv/cnn/ext are the legacy API families; ORT's Conv path uses
    # cudnn_frontend graph execution instead. NVRTC's ordinary compiler and
    # builtins remain: cuDNN engines_runtime_compiled can compile shape/device
    # specific engines (the alternate NVRTC compiler is not its default).
    unused = {'cudnn_adv64_9.dll', 'cudnn_cnn64_9.dll', 'cudnn_ext64_9.dll',
              'nvblas64_12.dll', 'cufftw64_11.dll'}
    for file in root.glob('*.dll'):
        if file.name in unused or file.name.startswith('nvrtc64_') and file.name.endswith('_alt.dll'):
            file.unlink()
    for file in args.bundle.glob('*.dll'):
        if file.name.lower().startswith(('msvcp', 'vcruntime')):
            shutil.copy2(file, root / file.name)
    for notice in ('CUDA-EULA.html', 'Visual-C++-Runtime-License.html'):
        shutil.copy2(args.bundle / notice, root / notice)
    files = [{'Name':p.name, 'Digest':digest(p), 'Size':p.stat().st_size} for p in sorted(root.iterdir()) if p.is_file()]
    stem = 'kennembed-pack_' + args.version + '_' + name + '_windows_amd64'
    archive = pathlib.Path(shutil.make_archive(str(args.output / stem), 'zip', root))
    asset = {'Name':archive.name, 'Digest':digest(archive), 'Size':archive.stat().st_size,
             'URL':'https://github.com/kenn-io/kit/releases/download/v' + args.version + '/' + archive.name}
    manifest['packs'].append({'name':name, 'goos':'windows', 'goarch':'amd64', 'asset':asset,
                             'library':'onnxruntime_conda.dll', 'api_version':22, 'files':files})
    print(name, asset['Size'], 'bytes compressed;', sum(p['Size'] for p in files), 'bytes extracted', flush=True)
(args.bundle / 'gpu-packs.json').write_text(json.dumps(manifest, indent=2) + '\n')
