"""Stage verified native runtime files beside kennembed, including notices."""
import argparse
import hashlib
import os
import pathlib
import platform
import shutil
import subprocess
import zipfile

# Retry HTTP refusals such as 403 as well as curl's default transient errors.
curl = ['curl', '--silent', '--show-error', '--fail', '--location', '--retry', '2', '--retry-all-errors', '--retry-delay', '5', '--connect-timeout', '30', '--speed-limit', '1', '--speed-time', '60', '--remove-on-error']

# The package contains native libraries for every supported target.
targets = {
    ('linux', 'amd64'): ('linux-x64', 'libonnxruntime.so', 'libonnxruntime.so.1.23.2', '13ab8084954fa4a47c777880180b90810d6020f021441395712b48a75b74c68b', '086ec1d5388f64153d9c63470d126693db9a182c8ce236d3a1119068471b8a0d'),
    ('linux', 'arm64'): ('linux-arm64', 'libonnxruntime.so', 'libonnxruntime.so.1.23.2', '648ffa64fbe027ae27139109410900cf776a030dec2dbbac51053318cc44c286', '3b6be288fbfb7dff8770d08a23defdde18e8f7e0f5a2b344a0e5e238c999ea88'),
    ('darwin', 'amd64'): ('osx-x64', 'libonnxruntime.dylib', 'libonnxruntime.1.23.2.dylib', '8c9c78de65ea3786f987c0d980e9c1b13a3a5fbc6b3e2965ba05b450e6e4c054', None),
    ('darwin', 'arm64'): ('osx-arm64', 'libonnxruntime.dylib', 'libonnxruntime.1.23.2.dylib', 'd306d2bc768540766c7ed8a1e0ff05d2870c77a934ebeee4a7bafa1b732ef299', None),
    ('windows', 'amd64'): ('win-x64', 'onnxruntime.dll', 'onnxruntime.dll', 'e7eedec6a6f26dc39dc948276a75ef6d2bee3fff944d874ceed0bbd3b97bff40', '265c8daf29637cb259cac8be9f08f2cd45f3883f0f0e4949cbfddd5b4cbec3b6'),
    ('windows', 'arm64'): ('win-arm64', 'onnxruntime.dll', 'onnxruntime.dll', '939fa0be435d253eadd9e394ee94ad6b6ac1878c83b64118bb4bda669eb0e28c', '3923290b6fc5dcd754b4d533463a9b8b46da0889d3991ef4f9b9afa17929e3e2'),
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
package, version = ('microsoft.ml.onnxruntime.directml', '1.24.4') if args.os == 'windows' else ('microsoft.ml.onnxruntime', '1.23.2')
archive = cache / (package + '.' + version + '.nupkg')
if not archive.exists():
    subprocess.run(curl + ['--output', str(archive), 'https://api.nuget.org/v3-flatcontainer/' + package + '/' + version + '/' + archive.name], check=True)

files = {
    'runtimes/' + target + '/native/' + library: (output_library, digest),
    'LICENSE': ('LICENSE', 'c250d6278f0b47a6439fb7592b08b58a55eb9f535aa49a1db63211c3f982b674'),
    'ThirdPartyNotices.txt': ('ThirdPartyNotices.txt', 'e00f828e0a33de591a355ae6606d2625f5758da7d2c844db7821c9dd3e3647b6'),
}
if args.os == 'windows':
    files['ThirdPartyNotices.txt'] = ('ThirdPartyNotices.txt', 'fb0af774b4d7cffc5b9d046f2aaeade2f37df2f80abf8033c95dfffcc77a8866')
if provider_digest:
    provider = 'onnxruntime_providers_shared.dll' if args.os == 'windows' else 'libonnxruntime_providers_shared.so'
    files['runtimes/' + target + '/native/' + provider] = (provider, provider_digest)
with zipfile.ZipFile(archive) as source:
    for entry, (name, expected) in files.items():
        data = source.read(entry)
        if hashlib.sha256(data).hexdigest() != expected:
            raise RuntimeError('ONNX Runtime SHA-256 mismatch: ' + entry)
        (root / name).write_bytes(data)
if args.os == 'windows':
    # Ship one cross-vendor GPU + CPU runtime. DirectML needs only the GPU's
    # existing D3D12 driver; no CUDA, vendor SDK, or redistributable installer.
    directml = cache / 'microsoft.ai.directml.1.15.4.nupkg'
    if not directml.exists():
        subprocess.run(curl + ['--output', str(directml), 'https://api.nuget.org/v3-flatcontainer/microsoft.ai.directml/1.15.4/' + directml.name], check=True)
    architecture, digest = {
        'amd64': ('x64', '9c9e6d822561c6c41b90e6994b3e8857cf1d66dbfb1e0c4c799c7c89b4e92da1'),
        'arm64': ('arm64', '77b0db83ff903f2323f5caf538499d75af6038bbea23b7959f7d232d9a4ab9d4'),
    }[args.arch]
    files = {
        'bin/' + architecture + '-win/DirectML.dll': ('DirectML.dll', digest),
        'LICENSE.txt': ('DirectML-LICENSE.txt', 'a05138e3a085ff60a44881eedfa58dccb03ecc1d7b1f6ae888418e8c2fec4b8d'),
        'ThirdPartyNotices.txt': ('DirectML-ThirdPartyNotices.txt', '2c95795c13ff48a58b6ed916f37901c23d964b5d9d601af422f17ad2172e7950'),
    }
    with zipfile.ZipFile(directml) as source:
        for entry, (name, expected) in files.items():
            data = source.read(entry)
            if hashlib.sha256(data).hexdigest() != expected:
                raise RuntimeError('DirectML SHA-256 mismatch: ' + entry)
            (root / name).write_bytes(data)
    if args.arch == 'amd64':
        # NVIDIA's standalone EP wheel includes its matching TensorRT RTX and
        # CUDA runtimes. Extract native files only; no Python ships or installs.
        rtx = cache / 'onnxruntime_ep_nv_tensorrt_rtx_cu13-0.5.1-py3-none-win_amd64.whl'
        if not rtx.exists():
            subprocess.run(curl + ['--output', str(rtx), 'https://files.pythonhosted.org/packages/95/f0/9e95f800336a33d74161a2a03c5130928c1150d77a4438e759952bc6c5d1/' + rtx.name], check=True)
        if hashlib.sha256(rtx.read_bytes()).hexdigest() != '0c07ab437d27711f92bd7caa57f7a23659d6e71124743ccfe5463f5cdc8c708a':
            raise RuntimeError('TensorRT RTX package SHA-256 mismatch')
        files = {
            'cudart64_13.dll': '16ab35d8150b6105b7e49da264d360db4ece090157ad48d226c1dc7254136008',
            'onnxruntime_providers_nv_tensorrt_rtx.dll': '23eee8c949357dee9cae20c5c302ce42cfd6f4641bfff391bbfd0fc16d987423',
            'tensorrt_onnxparser_rtx_1_8.dll': 'd84710943eb8f505147fb8658e057c5699656bd211621556e6bf52d12bd7765a',
            'tensorrt_plugins.dll': '974bfc83f7217f7fade689e812d3a312d511992823baf653926ed494e68dd2b9',
            'tensorrt_rtx_1_8.dll': 'df48523e0cf7c134b76e6f1fdcefa69ddb87762d65b7f7fa9acb5232f98cd993',
        }
        with zipfile.ZipFile(rtx) as source:
            for name, expected in files.items():
                data = source.read('onnxruntime_ep_nv_tensorrt_rtx/' + name)
                if hashlib.sha256(data).hexdigest() != expected:
                    raise RuntimeError('TensorRT RTX SHA-256 mismatch: ' + name)
                (root / name).write_bytes(data)
        for name in ('TensorRT-RTX-LICENSE', 'TensorRT-RTX-ThirdPartyNotices.txt', 'TensorRT-RTX-SLA.html', 'TensorRT-RTX-SOURCES.txt', 'CUDA-EULA.html'):
            shutil.copy2(pathlib.Path('.github/licenses') / name, root / name)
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
