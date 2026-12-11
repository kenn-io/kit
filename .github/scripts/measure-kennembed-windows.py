"""Measure an extracted Windows release archive or an OpenAI embedding endpoint.

Stage the verified fixtures with stage-embed-test.go first. Example:
  python .github/scripts/measure-kennembed-windows.py --archive bundle.zip \
      --data-dir path/to/model --output measurements.json
Use --endpoint http://127.0.0.1:11434/v1 for a separately started comparator.
GPU telemetry runs after timing so nvidia-smi startup cannot inflate latency.
"""
import argparse
import ctypes
import hashlib
import http.client
import json
import os
import pathlib
import shutil
import statistics
import subprocess
import tempfile
import threading
import time
import urllib.parse
import zipfile


def process_cpu(process):
    get_times = ctypes.WinDLL('kernel32', use_last_error=True).GetProcessTimes
    get_times.argtypes = [ctypes.c_void_p] + [ctypes.POINTER(ctypes.c_uint64)] * 4
    values = [ctypes.c_uint64() for _ in range(4)]
    if not get_times(int(process._handle), *[ctypes.byref(v) for v in values]):
        raise ctypes.WinError(ctypes.get_last_error())
    return (values[2].value + values[3].value) / 10_000_000


def measure(endpoint, model, process):
    parsed = urllib.parse.urlparse(endpoint)
    connection = http.client.HTTPConnection(parsed.netloc, timeout=120)

    def embed(text):
        body = json.dumps({'model': model, 'input': text})
        connection.request('POST', parsed.path.rstrip('/') + '/embeddings', body,
                           headers={'Content-Type': 'application/json'})
        response = connection.getresponse()
        data = response.read()
        if response.status != 200:
            raise RuntimeError(data.decode(errors='replace'))
        return json.loads(data)

    results = {}
    for name, text, count in [('short', 'search_query: What is the capital of France?', 300),
                              ('full', 'the ' * 2046, 100)]:
        for _ in range(3):
            warm = embed(text)
        tokens = warm['usage']['prompt_tokens']
        durations = []
        before = process_cpu(process) if process else None
        started = time.perf_counter()
        for _ in range(count):
            tick = time.perf_counter()
            embed(text)
            durations.append(time.perf_counter() - tick)
        elapsed = time.perf_counter() - started
        cpu = process_cpu(process) - before if process else None
        row = dict(tokens=tokens, inputs=count, seconds=elapsed,
                   inputs_per_second=count / elapsed, tokens_per_second=tokens * count / elapsed,
                   median_ms=statistics.median(durations) * 1000)
        if cpu is not None:
            row.update(cpu_percent_one_core=cpu / elapsed * 100,
                       cpu_percent_machine=cpu / elapsed * 100 / os.cpu_count())
        print(name, json.dumps(row), flush=True)
        if process and shutil.which('nvidia-smi'):
            stopped = threading.Event()

            def workload():
                while not stopped.is_set():
                    embed(text)

            worker = threading.Thread(target=workload)
            worker.start()
            try:
                row['gpu_samples'] = [subprocess.check_output([
                    'nvidia-smi', '--query-gpu=name,driver_version,utilization.gpu,memory.used',
                    '--format=csv,noheader,nounits'], text=True).strip() for _ in range(5)]
                listing = subprocess.check_output(['nvidia-smi'], text=True)
                row['gpu_process'] = [line for line in listing.splitlines() if str(process.pid) in line.split()]
            finally:
                stopped.set()
                worker.join()
        results[name] = row
    connection.close()
    return results


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    source = parser.add_mutually_exclusive_group(required=True)
    source.add_argument('--archive', type=pathlib.Path)
    source.add_argument('--endpoint')
    parser.add_argument('--data-dir', type=pathlib.Path)
    parser.add_argument('--model', default='nomic-embed-text')
    parser.add_argument('--output', type=pathlib.Path, required=True)
    args = parser.parse_args()
    if args.archive and not args.data_dir:
        parser.error('--archive requires --data-dir with verified, installed models')
    result = {'model': args.model, 'logical_cpus': os.cpu_count()}
    with tempfile.TemporaryDirectory(prefix='kennembed-measure-') as scratch:
        process = None
        with (pathlib.Path(scratch) / 'server.log').open('w+b') as log:
            try:
                endpoint = args.endpoint
                if args.archive:
                    with args.archive.open('rb') as binary:
                        result['archive_sha256'] = hashlib.file_digest(binary, 'sha256').hexdigest()
                    with zipfile.ZipFile(args.archive) as archive:
                        archive.extractall(scratch)
                    executable = pathlib.Path(scratch) / 'kennembed.exe'
                    process = subprocess.Popen([str(executable), '--data-dir', str(args.data_dir.resolve())],
                                               stdout=log, stderr=log)
                    for _ in range(600):
                        log.seek(0)
                        lines = log.read().replace(b'\x00', b'').decode(errors='replace').splitlines()
                        endpoint = next((line for line in lines if line.startswith('http://')), None)
                        if endpoint:
                            break
                        if process.poll() is not None:
                            raise RuntimeError('\n'.join(lines))
                        time.sleep(.1)
                    if not endpoint:
                        raise RuntimeError('server startup timed out')
                result.update(measure(endpoint, args.model, process))
            finally:
                if process:
                    process.terminate()
                    process.wait(timeout=20)
                    log.seek(0)
                    result['server_log'] = log.read().replace(b'\x00', b'').decode(errors='replace')
    args.output.write_text(json.dumps(result, indent=2), encoding='utf-8')


if __name__ == '__main__':
    main()
