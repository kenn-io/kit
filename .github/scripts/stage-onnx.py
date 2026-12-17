"""Stage verified native runtime files beside kennembed, including notices and the HF shim."""
import argparse
import hashlib
import io
import os
import pathlib
import platform
import posixpath
import re
import shutil
import subprocess
import tarfile
import tempfile
import zipfile

# Retry HTTP refusals such as 403 as well as curl's default transient errors.
curl = ['curl', '--silent', '--show-error', '--fail', '--location', '--retry', '2', '--retry-all-errors', '--retry-delay', '5', '--connect-timeout', '30', '--speed-limit', '1', '--speed-time', '60', '--remove-on-error']


def download(url: str, dest: pathlib.Path) -> None:
    """Download url atomically via a temp file in dest.parent before rename."""
    if dest.exists():
        return
    dest.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp_name = tempfile.mkstemp(prefix='.' + dest.name + '.', suffix='.tmp', dir=dest.parent)
    os.close(fd)
    tmp = pathlib.Path(tmp_name)
    try:
        subprocess.run(curl + ['--output', str(tmp), url], check=True)
        os.replace(tmp, dest)
    except BaseException:
        tmp.unlink(missing_ok=True)
        raise


def extract_llama_headers(cache: pathlib.Path, llama_release: str, expected_digest: str) -> pathlib.Path:
    """Download the llama.cpp source tarball for llama_release and extract headers needed by hfshim."""
    hdr_root = cache / ('llama-headers-' + llama_release)
    marker = hdr_root / '.ready'
    if marker.exists():
        return hdr_root
    src_archive = cache / ('llama-src-' + llama_release + '.tar.gz')
    download('https://github.com/ggml-org/llama.cpp/archive/refs/tags/' + llama_release + '.tar.gz', src_archive)
    if hashlib.sha256(src_archive.read_bytes()).hexdigest() != expected_digest:
        src_archive.unlink(missing_ok=True)
        raise RuntimeError('llama.cpp source SHA-256 mismatch: ' + src_archive.name)
    prefix = 'llama.cpp-' + llama_release + '/'
    wanted_dirs = (prefix + 'include/', prefix + 'ggml/include/', prefix + 'common/')
    tmp_root = pathlib.Path(tempfile.mkdtemp(prefix='.llama-headers-', dir=cache))
    try:
        with tarfile.open(src_archive) as tar:
            for member in tar.getmembers():
                if not member.isfile():
                    continue
                name = posixpath.normpath(member.name)
                if not name.startswith(wanted_dirs):
                    continue
                if not (name.endswith('.h') or name.endswith('.hpp')):
                    continue
                rel = name[len(prefix):]
                dest = tmp_root / rel
                dest.parent.mkdir(parents=True, exist_ok=True)
                dest.write_bytes(tar.extractfile(member).read())
        (tmp_root / '.ready').write_text(llama_release + '\n')
        if hdr_root.exists():
            shutil.rmtree(hdr_root)
        os.replace(tmp_root, hdr_root)
    except BaseException:
        shutil.rmtree(tmp_root, ignore_errors=True)
        raise
    return hdr_root


def build_hf_shim(target_os: str, target_arch: str, root: pathlib.Path, cache: pathlib.Path, llama_release: str, llama_src_digest: str) -> None:
    """Compile the small C++ HF shim against llama.cpp headers and prebuilt libllama-common."""
    shim_dir = pathlib.Path('kennembed/embedserver/hfshim').resolve()
    shim_cpp = shim_dir / 'hfshim.cpp'
    if not shim_cpp.exists():
        raise RuntimeError('missing HF shim source: ' + str(shim_cpp))
    hdr_root = extract_llama_headers(cache, llama_release, llama_src_digest)
    includes = [
        str(hdr_root / 'include'),
        str(hdr_root / 'ggml/include'),
        str(hdr_root / 'common'),
        str(shim_dir),
    ]
    if target_os == 'darwin':
        out = root / 'libkennembed-hf.dylib'
        cmd = [
            'clang++', '-std=c++17', '-O2', '-fPIC', '-shared', '-fvisibility=hidden',
            *[f'-I{inc}' for inc in includes],
            str(shim_cpp),
            str(root / 'libllama-common.1.dylib'),
            str(root / 'libllama.1.dylib'),
            '-Wl,-install_name,@rpath/libkennembed-hf.dylib',
            '-Wl,-rpath,@loader_path',
            '-o', str(out),
        ]
        subprocess.run(cmd, check=True)
        return
    if target_os == 'linux':
        native_arch = 'arm64' if platform.machine().lower() in ('arm64', 'aarch64') else 'amd64'
        if target_arch == native_arch:
            cxx = 'g++'
        elif target_arch == 'arm64':
            cxx = 'aarch64-linux-gnu-g++'
        else:
            cxx = 'x86_64-linux-gnu-g++'
        out = root / 'libkennembed-hf.so'
        cmd = [
            cxx, '-std=c++17', '-O2', '-fPIC', '-shared', '-fvisibility=hidden',
            *[f'-I{inc}' for inc in includes],
            str(shim_cpp),
            str(root / 'libllama-common.so.1'),
            str(root / 'libllama.so.1'),
            '-Wl,-rpath,$ORIGIN',
            '-o', str(out),
        ]
        subprocess.run(cmd, check=True)
        return
    if target_os == 'windows':
        vswhere = pathlib.Path(os.environ['ProgramFiles(x86)']) / 'Microsoft Visual Studio/Installer/vswhere.exe'
        installation = subprocess.check_output([str(vswhere), '-latest', '-products', '*', '-property', 'installationPath'], text=True).strip()
        vcvars = pathlib.Path(installation) / 'VC/Auxiliary/Build/vcvarsall.bat'
        vcvars_arch = 'amd64' if target_arch == 'amd64' else 'amd64_arm64'
        machine = 'X64' if target_arch == 'amd64' else 'ARM64'
        work = pathlib.Path(tempfile.mkdtemp(prefix='hfshim-win-', dir=cache))
        try:
            def run_msvc(command: str) -> str:
                full = f'call "{vcvars}" {vcvars_arch} >nul && {command}'
                # A list argument makes Python escape the inner quotes as \",
                # which cmd.exe does not understand. Pass one command line:
                # with /s, cmd strips only the outer quotes.
                return subprocess.check_output(f'cmd /d /s /c "{full}"', cwd=str(work), text=True)

            libs = []
            for dll_name in ('llama-common.dll', 'llama.dll'):
                dll_path = root / dll_name
                exports_txt = run_msvc(f'dumpbin /nologo /exports "{dll_path}"')
                symbols = []
                in_table = False
                for line in exports_txt.splitlines():
                    if 'ordinal' in line and 'hint' in line and 'name' in line:
                        in_table = True
                        continue
                    if not in_table:
                        continue
                    if line.strip().startswith('Summary'):
                        break
                    m = re.match(r'^\s*\d+\s+[0-9A-Fa-f]+\s+(?:[0-9A-Fa-f]+\s+)?(\S+)', line)
                    if m and m.group(1) != '[NONAME]':
                        symbols.append(m.group(1))
                if not symbols:
                    raise RuntimeError('no exports found in ' + dll_name)
                stem = dll_name[:-4]
                def_file = work / (stem + '.def')
                lib_file = work / (stem + '.lib')
                def_file.write_text('LIBRARY ' + dll_name + '\nEXPORTS\n' + '\n'.join('  ' + s for s in symbols) + '\n')
                run_msvc(f'lib /nologo /def:"{def_file}" /machine:{machine} /out:"{lib_file}"')
                libs.append(f'"{lib_file}"')

            out_dll = root / 'kennembed-hf.dll'
            inc_flags = ' '.join(f'/I"{inc}"' for inc in includes)
            run_msvc(
                f'cl /nologo /std:c++17 /O2 /MD /EHsc /LD /DKENN_HF_BUILD {inc_flags} '
                f'"{shim_cpp}" /Fo:"{work / "hfshim.obj"}" /Fe:"{out_dll}" '
                f'/link /IMPLIB:"{work / "kennembed-hf.lib"}" {" ".join(libs)}'
            )
            # Clean any sidecar files MSVC writes beside the DLL.
            for ext in ('.exp', '.lib'):
                sidecar = root / ('kennembed-hf' + ext)
                if sidecar.exists():
                    sidecar.unlink()
        finally:
            shutil.rmtree(work, ignore_errors=True)
        return
    raise RuntimeError('unsupported HF shim OS: ' + target_os)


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
download('https://api.nuget.org/v3-flatcontainer/microsoft.ml.onnxruntime/1.32.0/' + archive.name, archive)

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

# Every supported target runs all text embedding models through llama.cpp
# (Metal on Apple silicon, CUDA/Vulkan on Linux/Windows, and ggml-cpu fallback
# everywhere). Each bundle ships libllama, libllama-common, ggml backends, and
# the small C++ HF shim linked against libllama-common.
# Bumping llama_release requires updating llamaRelease in
# internal/embedassets/packs.go in lockstep (the on-demand llama-cuda pack is
# not staged here) and rechecking kennembed/embedserver/llama.go's ABI layout (struct
# sizes and field offsets against llama.h).
llama_release = 'b13171'
llama_src_digest = '87436fb8d5c089eb4949cb6cc5374108dfb30617b9f57cf4f886295cc4133499'
llama = {
    ('linux', 'amd64'): ('ubuntu-vulkan-x64.tar.gz', '40233e459624654c2d05cc4e43df51c3072be4ac255e3d83e69380fe1a2708b0'),
    ('linux', 'arm64'): ('ubuntu-vulkan-arm64.tar.gz', 'ca976ee4314b0555021d4592864b46f0529731bb13defbcd88d3b035d03c139f'),
    ('darwin', 'arm64'): ('macos-arm64.tar.gz', '2aabc6be47f7287c30c734c6af2118a765b8e1db17bde84af3a34c134561d84b'),
    ('windows', 'amd64'): ('win-vulkan-x64.zip', '71436f810fce3195ce5f90603184cc14da31f5401c60d1624ef8c723ff74a0cd'),
    ('windows', 'arm64'): ('win-vulkan-arm64.zip', '4c2ad3b5f810514ab27c8ff7de22aa9d43df7abda6717867481056d79605c225'),
}
if (args.os, args.arch) in llama:
    flavor, expected = llama[(args.os, args.arch)]
    archive = cache / ('llama-' + llama_release + '-bin-' + flavor)
    download('https://github.com/ggml-org/llama.cpp/releases/download/' + llama_release + '/' + archive.name, archive)
    if hashlib.sha256(archive.read_bytes()).hexdigest() != expected:
        raise RuntimeError('llama.cpp SHA-256 mismatch: ' + archive.name)
    staged = set()
    if args.os == 'windows':
        renames = {
            'llama.dll': 'llama.dll',
            'llama-common.dll': 'llama-common.dll',
            'ggml.dll': 'ggml.dll',
            'ggml-base.dll': 'ggml-base.dll',
            'ggml-vulkan.dll': 'ggml-vulkan.dll',
            'libomp.dll': 'libomp.dll',
            'LICENSE-LLVM-OpenMP': 'LICENSE-LLVM-OpenMP',
        }
        with zipfile.ZipFile(archive) as source:
            for info in source.infolist():
                if info.is_dir():
                    continue
                member_path = posixpath.normpath(info.filename)
                # b13171 frees aligned AMX buffers with free() on Windows
                # (ggml-org/llama.cpp#33655). Let ggml select the next CPU
                # variant on Sapphire Rapids until the pinned build is fixed.
                if member_path == 'ggml-cpu-sapphirerapids.dll':
                    continue
                out_name = renames.get(member_path)
                if out_name is None and '/' not in member_path and (member_path == 'ggml-cpu.dll' or (member_path.startswith('ggml-cpu-') and member_path.endswith('.dll'))):
                    out_name = member_path
                if out_name:
                    (root / out_name).write_bytes(source.read(info))
                    staged.add(out_name)
        if not set(renames.values()) <= staged or not any(name == 'ggml-cpu.dll' or name.startswith('ggml-cpu-') for name in staged):
            raise RuntimeError('llama.cpp archive is missing libraries: ' + archive.name)
    else:
        prefix = 'llama-' + llama_release + '/'
        if args.os == 'darwin':
            renames = {prefix + name + '.' + version + '.dylib': name + '.1.dylib' for name, version in [('libllama', '1.1.1'), ('libllama-common', '1.1.1'), ('libggml', '1.2.0'), ('libggml-base', '1.2.0'), ('libggml-cpu', '1.2.0'), ('libggml-blas', '1.2.0'), ('libggml-metal', '1.2.0'), ('libggml-rpc', '1.2.0')]}
            renames[prefix + 'LICENSE'] = 'llama.cpp-LICENSE'
        else:
            renames = {
                prefix + 'libllama.so.1.1.1': 'libllama.so.1',
                prefix + 'libllama-common.so.1.1.1': 'libllama-common.so.1',
                prefix + 'libggml.so.1.2.0': 'libggml.so.1',
                prefix + 'libggml-base.so.1.2.0': 'libggml-base.so.1',
                prefix + 'libggml-vulkan.so': 'libggml-vulkan.so',
                prefix + 'LICENSE': 'llama.cpp-LICENSE',
            }
        with tarfile.open(archive) as source:
            for member in source.getmembers():
                if not member.isfile():
                    continue
                member_path = posixpath.normpath(member.name)
                out_name = renames.get(member_path)
                if out_name is None and member_path.startswith(prefix + 'libggml-cpu-') and member_path.endswith('.so'):
                    rel = member_path[len(prefix):]
                    if '/' not in rel:
                        out_name = rel
                if out_name:
                    (root / out_name).write_bytes(source.extractfile(member).read())
                    staged.add(out_name)
        if not set(renames.values()) <= staged or (args.os == 'linux' and not any(name.startswith('libggml-cpu-') for name in staged)):
            raise RuntimeError('llama.cpp archive is missing libraries: ' + archive.name)
    if args.os == 'linux':
        # ggml needs GCC's OpenMP runtime, which minimal systems lack. conda-forge
        # builds it against glibc 2.17; zstd decompresses the .conda payload.
        gomp_subdir, gomp_package, gomp_digest = {
            'amd64': ('linux-64', 'libgomp-16.2.0-he0feb66_7', '92a0bb350c7be6a4eedcb4e111c60aefd176018e6b1c009a6e025dbe9bbcd758'),
            'arm64': ('linux-aarch64', 'libgomp-16.2.0-h8acb6b2_7', '4406fd67c5beeb99b9372f9bf07aa3e40ca141e337eceebac3ff64aa72799494'),
        }[args.arch]
        gomp = cache / (gomp_subdir + '-' + gomp_package + '.conda')
        download('https://conda.anaconda.org/conda-forge/' + gomp_subdir + '/' + gomp_package + '.conda', gomp)
        if hashlib.sha256(gomp.read_bytes()).hexdigest() != gomp_digest:
            raise RuntimeError('libgomp SHA-256 mismatch: ' + gomp.name)
        with zipfile.ZipFile(gomp) as source:
            payload = subprocess.run(['zstd', '--decompress', '--stdout'], input=source.read('pkg-' + gomp_package + '.tar.zst'), stdout=subprocess.PIPE, check=True).stdout
        with tarfile.open(fileobj=io.BytesIO(payload)) as source:
            (root / 'libgomp.so.1').write_bytes(source.extractfile('lib/libgomp.so.1.0.0').read())
        shutil.copy2(pathlib.Path('.github/licenses') / 'libgomp-LICENSE', root / 'libgomp-LICENSE')
    build_hf_shim(args.os, args.arch, root, cache, llama_release, llama_src_digest)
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
    download('https://aka.ms/VCRedistLicense', root / 'Visual-C++-Runtime-License.html')
# The server's optional face models retain their distribution notices.
for notice in ('AuraFace-LICENSE', 'YuNet-LICENSE'):
    shutil.copy2(pathlib.Path('.github/licenses') / notice, root / notice)
print(root / output_library)
