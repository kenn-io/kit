"""Stage verified native runtime files beside kennembed, including notices."""
import argparse
import hashlib
import io
import os
import pathlib
import platform
import shutil
import subprocess
import tarfile
import zipfile

# Retry HTTP refusals such as 403 as well as curl's default transient errors.
curl = ['curl', '--silent', '--show-error', '--fail', '--location', '--retry', '2', '--retry-all-errors', '--retry-delay', '5', '--connect-timeout', '30', '--speed-limit', '1', '--speed-time', '60', '--remove-on-error']

# The package contains native libraries for every supported target.
# ONNX Runtime 1.32.0 dropped osx-x64 (Intel Mac).
targets = {
    ('linux', 'amd64'): ('linux-x64', 'libonnxruntime.so', 'libonnxruntime.so.1.32.0', '4213d6d8c42ac4754865849cb139d31fc39127db6a326babf90bbc81a6eb52fc', '8ef51f6bf2c621fc129f625b22241fa6f9a5870bc08eaf2fdd279169ec40d09a'),
    ('linux', 'arm64'): ('linux-arm64', 'libonnxruntime.so', 'libonnxruntime.so.1.32.0', 'fd1db07c49cb1ad11370ef4393a405eef959fa9622fb5b2880f85d025757e719', 'f91fa2b0a2b8dba9cbc319254d342fa8201fd94b5912b9ce717f82e2207ee3d5'),
    ('darwin', 'arm64'): ('osx-arm64', 'libonnxruntime.dylib', 'libonnxruntime.1.32.0.dylib', '21ff304871400e846a30c8a1165d15173add56598afb45f98227e2dfc716a497', None),
    ('windows', 'amd64'): ('win-x64', 'onnxruntime.dll', 'onnxruntime.dll', '348c3d29d6995eee37e3451825eaddb7ea7400be3afda6ca2286b12bc775f042', '6caf57ac07c9cf72fb4e73c5bb0fe156f02dd60bbbd7385530c9a5654f10f950'),
    ('windows', 'arm64'): ('win-arm64', 'onnxruntime.dll', 'onnxruntime.dll', 'd9db6113549a3bd1eae55dbcb96bd95ee1f35c2823f39a42972664abab6517d2', 'a63690de2f89942e3e3c4dbb9ed77c6b5bfa56def6dc89bff0bdf120df9e5a6d'),
}
parser = argparse.ArgumentParser()
parser.add_argument('--os', default=platform.system().lower())
parser.add_argument('--arch', default='arm64' if platform.machine().lower() in ('arm64', 'aarch64') else 'amd64')
parser.add_argument('--output', type=pathlib.Path, required=True)
parser.add_argument('--cache-dir', type=pathlib.Path)
args = parser.parse_args()
target, library, output_library, digest, provider_digest = targets[(args.os, args.arch)]
root = args.output
root.mkdir(parents=True, exist_ok=True)
cache = args.cache_dir or root.parent
archive = cache / 'microsoft.ml.onnxruntime.1.32.0.nupkg'
if not archive.exists():
    subprocess.run(curl + ['--output', str(archive), 'https://api.nuget.org/v3-flatcontainer/microsoft.ml.onnxruntime/1.32.0/' + archive.name], check=True)

files = {
    'runtimes/' + target + '/native/' + library: (output_library, digest),
    'LICENSE': ('LICENSE', 'c250d6278f0b47a6439fb7592b08b58a55eb9f535aa49a1db63211c3f982b674'),
    'ThirdPartyNotices.txt': ('ThirdPartyNotices.txt', 'bf8073fd6a112ac2a656bb60799652127e881689e51d37ad20df446cd5188b2d'),
}
if provider_digest:
    provider = 'onnxruntime_providers_shared.dll' if args.os == 'windows' else 'libonnxruntime_providers_shared.so'
    files['runtimes/' + target + '/native/' + provider] = (provider, provider_digest)
with zipfile.ZipFile(archive) as source:
    for entry, (name, expected) in files.items():
        data = source.read(entry)
        if hashlib.sha256(data).hexdigest() != expected:
            raise RuntimeError('ONNX Runtime SHA-256 mismatch: ' + entry)
        (root / name).write_bytes(data)
# Linux runs the text model on a GPU through llama.cpp's Vulkan build. ggml
# loads libggml-vulkan.so and the best libggml-cpu-*.so for the host at runtime.
# Apple silicon uses the macOS build, which links its Metal backend directly.
# The installer skips archive symlinks, so stage each library under the name
# its dependents load it by.
llama_release = 'b13146'
llama = {
    ('linux', 'amd64'): ('ubuntu-vulkan-x64', 'fddf8052d740f6c072e2deff3a9e8d8194a7f6a51ef57330d97eb7f51c3db331'),
    ('linux', 'arm64'): ('ubuntu-vulkan-arm64', '7b801007e62dfe3bf4849838155e053adde77183c9f53cf0df4b6ece77999c17'),
    ('darwin', 'arm64'): ('macos-arm64', 'e00958feecabd205a904fe6a3bab7083ec39bd47ee2915cb926d810cda1f8c32'),
}
if (args.os, args.arch) in llama:
    flavor, expected = llama[(args.os, args.arch)]
    archive = cache / ('llama-' + llama_release + '-bin-' + flavor + '.tar.gz')
    if not archive.exists():
        subprocess.run(curl + ['--output', str(archive), 'https://github.com/ggml-org/llama.cpp/releases/download/' + llama_release + '/' + archive.name], check=True)
    if hashlib.sha256(archive.read_bytes()).hexdigest() != expected:
        raise RuntimeError('llama.cpp SHA-256 mismatch: ' + archive.name)
    if args.os == 'darwin':
        renames = {name + '.' + version + '.dylib': name + '.1.dylib' for name, version in [('libllama', '1.1.1'), ('libggml', '1.2.0'), ('libggml-base', '1.2.0'), ('libggml-cpu', '1.2.0'), ('libggml-blas', '1.2.0'), ('libggml-metal', '1.2.0'), ('libggml-rpc', '1.2.0')]}
        renames['LICENSE'] = 'llama.cpp-LICENSE'
    else:
        renames = {'libllama.so.1.1.1': 'libllama.so.1', 'libggml.so.1.2.0': 'libggml.so.1', 'libggml-base.so.1.2.0': 'libggml-base.so.1', 'libggml-vulkan.so': 'libggml-vulkan.so', 'LICENSE': 'llama.cpp-LICENSE'}
    staged = set()
    with tarfile.open(archive) as source:
        for member in source.getmembers():
            name = pathlib.PurePosixPath(member.name).name
            target = renames.get(name) or (name if name.startswith('libggml-cpu-') and name.endswith('.so') else None)
            if target and member.isfile():
                (root / target).write_bytes(source.extractfile(member).read())
                staged.add(target)
    if not set(renames.values()) <= staged or args.os == 'linux' and not any(name.startswith('libggml-cpu-') for name in staged):
        raise RuntimeError('llama.cpp archive is missing libraries: ' + archive.name)
    if args.os == 'linux':
        # ggml needs GCC's OpenMP runtime, which minimal systems lack. conda-forge
        # builds it against glibc 2.17; zstd decompresses the .conda payload.
        gomp_subdir, gomp_package, gomp_digest = {
            'amd64': ('linux-64', 'libgomp-16.2.0-he0feb66_7', '92a0bb350c7be6a4eedcb4e111c60aefd176018e6b1c009a6e025dbe9bbcd758'),
            'arm64': ('linux-aarch64', 'libgomp-16.2.0-h8acb6b2_7', '4406fd67c5beeb99b9372f9bf07aa3e40ca141e337eceebac3ff64aa72799494'),
        }[args.arch]
        gomp = cache / (gomp_subdir + '-' + gomp_package + '.conda')
        if not gomp.exists():
            subprocess.run(curl + ['--output', str(gomp), 'https://conda.anaconda.org/conda-forge/' + gomp_subdir + '/' + gomp_package + '.conda'], check=True)
        if hashlib.sha256(gomp.read_bytes()).hexdigest() != gomp_digest:
            raise RuntimeError('libgomp SHA-256 mismatch: ' + gomp.name)
        with zipfile.ZipFile(gomp) as source:
            payload = subprocess.run(['zstd', '--decompress', '--stdout'], input=source.read('pkg-' + gomp_package + '.tar.zst'), stdout=subprocess.PIPE, check=True).stdout
        with tarfile.open(fileobj=io.BytesIO(payload)) as source:
            (root / 'libgomp.so.1').write_bytes(source.extractfile('lib/libgomp.so.1.0.0').read())
        shutil.copy2(pathlib.Path('.github/licenses') / 'libgomp-LICENSE', root / 'libgomp-LICENSE')
if args.os == 'windows':
    # Use the licensed Visual Studio redistribution files, never System32 copies.
    vswhere = pathlib.Path(os.environ['ProgramFiles(x86)']) / 'Microsoft Visual Studio/Installer/vswhere.exe'
    installation = subprocess.check_output([str(vswhere), '-latest', '-products', '*', '-property', 'installationPath'], text=True).strip()
    architecture = 'x64' if args.arch == 'amd64' else 'arm64'
    candidates = sorted((pathlib.Path(installation) / 'VC/Redist/MSVC').glob('*/' + architecture + '/Microsoft.VC*.CRT'))
    if not candidates:
        raise RuntimeError('Visual C++ redistribution files are missing for ' + architecture)
    for dll in ('msvcp140.dll', 'msvcp140_1.dll', 'vcruntime140.dll', 'vcruntime140_1.dll'):
        shutil.copy2(candidates[-1] / dll, root / dll)
    subprocess.run(curl + ['--output', str(root / 'Visual-C++-Runtime-License.html'), 'https://aka.ms/VCRedistLicense'], check=True)
# The server's optional face models retain their distribution notices.
for notice in ('AuraFace-LICENSE', 'YuNet-LICENSE'):
    shutil.copy2(pathlib.Path('.github/licenses') / notice, root / notice)
print(next(path for path in root.iterdir() if path.name.startswith(('onnxruntime.', 'libonnxruntime.'))))
