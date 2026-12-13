#!/usr/bin/env python3
"""Local-only regressions for the real transport measurement tooling.

No test in this file contacts a Kubernetes cluster or uses ambient proxy state.
"""

import http.server
import json
import math
import os
from pathlib import Path
import re
import shutil
import signal
import socket
import subprocess
import tempfile
import textwrap
import threading
import time
import unittest


REPO = Path(__file__).resolve().parents[2]
RUNNER = REPO / "hack/perf/real-matrix.sh"
PLAN = REPO / "docs/superpowers/plans/2026-12-12-kubevpn-transport-performance-baseline.md"
SANITIZED_COMMAND = (
    'curl --disable --fail --silent --output /dev/null --write-out '
    '"%{time_total} %{size_download}\\n" --max-time 120 '
    '[direct: --proxy "" --noproxy "*"; explicit: --noproxy "" --proxy PROXY_URL] '
    'TARGET_URL; URL values omitted'
)
PROXY_ENVIRONMENT_NAMES = (
    "http_proxy", "https_proxy", "all_proxy", "no_proxy",
    "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
)


def extract_task_bash_step(task_number, step_number):
    text = PLAN.read_text()
    task = text.split(f"### Task {task_number}:", 1)[1]
    next_task = f"### Task {task_number + 1}:"
    if next_task in task:
        task = task.split(next_task, 1)[0]
    step = task.split(f"- [ ] **Step {step_number}:", 1)[1]
    next_step = f"- [ ] **Step {step_number + 1}:"
    if next_step in step:
        step = step.split(next_step, 1)[0]
    match = re.search(r"```bash\n(.*?)```", step, re.DOTALL)
    if not match:
        raise AssertionError(f"Task {task_number} Step {step_number} has no Bash block")
    return match.group(1)


def extract_bash_step(step_number):
    return extract_task_bash_step(5, step_number)


class PayloadHandler(http.server.BaseHTTPRequestHandler):
    payload = b"k" * 1024
    requests = []

    def do_GET(self):
        type(self).requests.append(self.path)
        self.send_response(200)
        self.send_header("Content-Length", str(len(self.payload)))
        self.end_headers()
        self.wfile.write(self.payload)

    def log_message(self, *_args):
        pass


class RealMatrixRegressionTest(unittest.TestCase):
    def setUp(self):
        self.tempdir = tempfile.TemporaryDirectory(prefix="real-matrix-test-")
        self.root = Path(self.tempdir.name)
        self.fakebin = self.root / "bin"
        self.fakebin.mkdir()

    def tearDown(self):
        # Safety net for red characterizations; passing signal tests leave none.
        pids = [record['pid'] for record in self.curl_records()]
        worker_record = self.root / 'python-worker.pid'
        if worker_record.exists():
            pids.append(int(worker_record.read_text()))
        for pid in pids:
            try:
                os.kill(pid, 9)
            except ProcessLookupError:
                pass
        self.tempdir.cleanup()

    def install_fake_curl(self):
        path = self.fakebin / "curl"
        path.write_text(textwrap.dedent('''\
            #!/usr/bin/env python3
            import json
            import os
            from pathlib import Path
            import signal
            import sys
            import time

            record_dir = os.environ.get('FAKE_CURL_RECORD_DIR')
            if record_dir:
                names = (
                    'http_proxy', 'https_proxy', 'all_proxy', 'no_proxy',
                    'HTTP_PROXY', 'HTTPS_PROXY', 'ALL_PROXY', 'NO_PROXY',
                )
                Path(record_dir, str(os.getpid()) + '.json').write_text(json.dumps({
                    'pid': os.getpid(),
                    'argv': sys.argv[1:],
                    'proxy_environment': {name: os.environ.get(name) for name in names},
                }))
            if os.environ.get('FAKE_CURL_IGNORE_SIGTERM'):
                signal.signal(signal.SIGTERM, signal.SIG_IGN)
            if os.environ.get('FAKE_CURL_SLEEP'):
                time.sleep(float(os.environ['FAKE_CURL_SLEEP']))
            print(os.environ.get('FAKE_CURL_SECONDS', '0.010000'),
                  os.environ.get('FAKE_CURL_BYTES', '1024'))
        '''))
        path.chmod(0o755)

    def install_python_worker_recorder(self):
        path = self.fakebin / 'python3'
        path.write_text(textwrap.dedent('''\
            #!/usr/bin/env bash
            if [[ "${1:-}" == '-' && "$#" == 4 && -n "${MATRIX_WORKER_RECORD:-}" ]]; then
              printf '%s\\n' "$$" >"$MATRIX_WORKER_RECORD"
            fi
            exec "$REAL_PYTHON3" "$@"
        '''))
        path.chmod(0o755)

    def install_barrier_git(self):
        path = self.fakebin / "git"
        path.write_text(textwrap.dedent('''\
            #!/usr/bin/env python3
            import os
            from pathlib import Path
            import sys
            import time
            state = os.environ.get('MATRIX_TEST_GIT_BARRIER')
            if state:
                barrier = Path(state)
                barrier.mkdir(exist_ok=True)
                (barrier / str(os.getpid())).touch()
                deadline = time.monotonic() + 0.75
                while len(list(barrier.iterdir())) < 2 and time.monotonic() < deadline:
                    time.sleep(0.005)
            real_git = os.environ['REAL_GIT']
            os.execv(real_git, [real_git, *sys.argv[1:]])
        '''))
        path.chmod(0o755)

    def environment(self, output, **overrides):
        env = os.environ.copy()
        for name in PROXY_ENVIRONMENT_NAMES + (
            'SCENARIO', 'TRANSPORT', 'TARGET_URL', 'PROXY_URL', 'OUTPUT', 'RUNS', 'FLOWS',
            'EXPECTED_PAYLOAD_BYTES', 'CLUSTER_CONTEXT', 'RTT_MS', 'TLS', 'OBFUSCATION',
            'MACHINE', 'HARDWARE', 'KUBEVPN_VERSION', 'KUBEVPN_REVISION', 'PATH_LABEL',
            'FAKE_CURL_RECORD_DIR', 'FAKE_CURL_SLEEP', 'FAKE_CURL_SECONDS',
            'FAKE_CURL_BYTES', 'FAKE_CURL_IGNORE_SIGTERM', 'PYTHONPATH',
            'MATRIX_WORKER_RECORD', 'REAL_PYTHON3',
        ):
            env.pop(name, None)
        env.update({
            'SCENARIO': 'cluster', 'TRANSPORT': 'port-forward',
            'TARGET_URL': 'http://127.0.0.1:9/unused', 'OUTPUT': str(output),
            'RUNS': '1', 'FLOWS': '1', 'EXPECTED_PAYLOAD_BYTES': '0',
            'CLUSTER_CONTEXT': 'not-applicable', 'RTT_MS': '0',
            'TLS': 'not-applicable', 'OBFUSCATION': 'not-applicable',
            'MACHINE': 'not-applicable', 'HARDWARE': 'not-applicable',
            'KUBEVPN_VERSION': 'not-applicable', 'KUBEVPN_REVISION': 'not-applicable',
            'PATH_LABEL': 'not-applicable',
            'HOME': str(self.root),
        })
        env.update({key: str(value) for key, value in overrides.items()})
        if list(self.fakebin.iterdir()):
            env['PATH'] = str(self.fakebin) + os.pathsep + env['PATH']
        return env

    def run_runner(self, output, **overrides):
        return subprocess.run(
            [str(RUNNER)], cwd=REPO, env=self.environment(output, **overrides),
            text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=15,
        )

    def curl_records(self):
        record_dir = self.root / "curl-records"
        return [json.loads(path.read_text()) for path in record_dir.glob("*.json")]

    def assert_pid_gone(self, pid):
        deadline = time.monotonic() + 3
        while time.monotonic() < deadline:
            try:
                os.kill(pid, 0)
            except ProcessLookupError:
                return
            time.sleep(0.01)
        self.fail(f'pid {pid} was not terminated and reaped')

    def serve_payload(self):
        handler = type("Handler", (PayloadHandler,), {"requests": []})
        server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), handler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        return server, handler

    def test_concurrent_wall_time_is_elapsed_and_drives_throughput(self):
        self.install_fake_curl()
        output = self.root / 'wall.jsonl'
        started = time.monotonic()
        result = self.run_runner(
            output, RUNS=1, FLOWS=2, EXPECTED_PAYLOAD_BYTES=1024,
            FAKE_CURL_SLEEP='0.25', FAKE_CURL_SECONDS='0.010000',
        )
        elapsed = time.monotonic() - started
        self.assertEqual(result.returncode, 0, result.stderr)
        row = json.loads(output.read_text())
        self.assertEqual(row['request_seconds'], [0.01, 0.01])
        self.assertGreaterEqual(row['wall_seconds'], 0.15)
        self.assertLessEqual(row['wall_seconds'], elapsed + 0.05)
        self.assertGreater(row['wall_seconds'], 5 * max(row['request_seconds']))
        self.assertEqual(row['total_bytes'], 2048)
        self.assertTrue(math.isclose(
            row['aggregate_MBps'], row['total_bytes'] / row['wall_seconds'] / 1_000_000,
            rel_tol=1e-12,
        ))

    def test_failure_never_exposes_target_url_credentials(self):
        output = self.root / 'target.jsonl'
        target = 'http://target-user:target-secret@[::1'
        result = self.run_runner(output, TARGET_URL=target)
        captured = result.stdout + result.stderr
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('request failed', result.stderr)
        self.assertNotIn('target-user:target-secret', captured)
        self.assertNotIn(target, captured)

    def test_failure_never_exposes_proxy_url_credentials(self):
        output = self.root / 'proxy.jsonl'
        proxy = 'http://proxy-user:proxy-secret@[::1'
        result = self.run_runner(
            output, SCENARIO='proxy-out', TRANSPORT='host-egress', PROXY_URL=proxy,
        )
        captured = result.stdout + result.stderr
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('request failed', result.stderr)
        self.assertNotIn('proxy-user:proxy-secret', captured)
        self.assertNotIn(proxy, captured)

    def test_atomic_output_creation_allows_exactly_one_race_winner(self):
        self.install_fake_curl()
        self.install_barrier_git()
        output = self.root / 'race.jsonl'
        env = self.environment(
            output, RUNS=3, FLOWS=2, EXPECTED_PAYLOAD_BYTES=1024,
            FAKE_CURL_SLEEP='0.05', MATRIX_TEST_GIT_BARRIER=str(self.root / 'git-barrier'),
            REAL_GIT=shutil.which('git'),
        )
        processes = [
            subprocess.Popen(
                [str(RUNNER)], cwd=REPO, env=env,
                text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
            )
            for _ in range(2)
        ]
        results = []
        for process in processes:
            stdout, stderr = process.communicate(timeout=15)
            results.append((process.returncode, stdout, stderr))
        self.assertEqual(sorted(result[0] for result in results), [0, 2], results)
        rows = [json.loads(line) for line in output.read_text().splitlines()]
        self.assertEqual(len(rows), 3, rows)
        self.assertEqual([row['run'] for row in rows], [1, 2, 3])

    def test_metadata_and_expected_payload_validation(self):
        self.install_fake_curl()
        output = self.root / 'metadata.jsonl'
        result = self.run_runner(
            output, EXPECTED_PAYLOAD_BYTES=1024, CLUSTER_CONTEXT='context.test',
            RTT_MS='12.5', TLS='enabled', OBFUSCATION='disabled',
            MACHINE='MacBookPro18,1', HARDWARE='Apple M1 Pro',
            KUBEVPN_VERSION='v2.test', KUBEVPN_REVISION='abc123',
            PATH_LABEL='service-port-forward',
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        row = json.loads(output.read_text())
        self.assertEqual(row['cluster_context'], 'context.test')
        self.assertEqual(row['rtt_ms'], 12.5)
        self.assertEqual(row['tls'], 'enabled')
        self.assertEqual(row['obfuscation'], 'disabled')
        self.assertEqual(row.get('machine'), 'MacBookPro18,1')
        self.assertEqual(row.get('hardware'), 'Apple M1 Pro')
        self.assertEqual(row.get('kubevpn_version'), 'v2.test')
        self.assertEqual(row.get('kubevpn_revision'), 'abc123')
        self.assertEqual(row.get('path_label'), 'service-port-forward')
        self.assertEqual(row['expected_payload_bytes'], 1024)
        self.assertTrue(row['go_version'])
        self.assertEqual(row['command'], SANITIZED_COMMAND)
        self.assertNotIn('http://127.0.0.1', row['command'])
        mismatch = self.root / 'mismatch.jsonl'
        result = self.run_runner(mismatch, EXPECTED_PAYLOAD_BYTES=2048)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(mismatch.read_text(), '')

    def test_direct_curl_disables_config_and_all_ambient_proxy_channels(self):
        self.install_fake_curl()
        record_dir = self.root / 'curl-records'
        record_dir.mkdir()
        output = self.root / 'direct.jsonl'
        result = self.run_runner(
            output, FAKE_CURL_RECORD_DIR=record_dir,
            HTTP_PROXY='http://127.0.0.1:1', http_proxy='http://127.0.0.1:1',
            HTTPS_PROXY='http://127.0.0.1:1', https_proxy='http://127.0.0.1:1',
            ALL_PROXY='http://127.0.0.1:1', all_proxy='http://127.0.0.1:1',
            NO_PROXY='', no_proxy='',
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        record = self.curl_records()[0]
        self.assertEqual(record['argv'][0], '--disable')
        proxy_index = record['argv'].index('--proxy')
        self.assertEqual(record['argv'][proxy_index + 1], '')
        noproxy_index = record['argv'].index('--noproxy')
        self.assertEqual(record['argv'][noproxy_index + 1], '*')
        self.assertTrue(all(value is None for value in record['proxy_environment'].values()))

    def test_explicit_proxy_overrides_no_proxy_and_sanitizes_environment(self):
        self.install_fake_curl()
        record_dir = self.root / 'curl-records'
        record_dir.mkdir()
        output = self.root / 'explicit.jsonl'
        result = self.run_runner(
            output, SCENARIO='proxy-out', TRANSPORT='host-egress',
            PROXY_URL='http://proxy.invalid:8080', FAKE_CURL_RECORD_DIR=record_dir,
            NO_PROXY='*', no_proxy='*', HTTP_PROXY='http://127.0.0.1:1',
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        record = self.curl_records()[0]
        self.assertEqual(record['argv'][0], '--disable')
        proxy_index = record['argv'].index('--proxy')
        self.assertEqual(record['argv'][proxy_index + 1], 'http://proxy.invalid:8080')
        noproxy_index = record['argv'].index('--noproxy')
        self.assertEqual(record['argv'][noproxy_index + 1], '')
        self.assertTrue(all(value is None for value in record['proxy_environment'].values()))

    def test_hostile_curlrc_cannot_redirect_direct_real_http_request(self):
        server, handler = self.serve_payload()
        unused = socket.socket()
        unused.bind(("127.0.0.1", 0))
        bad_proxy_port = unused.getsockname()[1]
        unused.close()
        (self.root / '.curlrc').write_text(
            f'proxy = "http://127.0.0.1:{bad_proxy_port}"\nnoproxy = ""\n'
        )
        output = self.root / 'curlrc.jsonl'
        result = self.run_runner(
            output,
            TARGET_URL=f'http://127.0.0.1:{server.server_port}/payload',
            EXPECTED_PAYLOAD_BYTES=1024,
            HTTP_PROXY=f'http://127.0.0.1:{bad_proxy_port}',
            http_proxy=f'http://127.0.0.1:{bad_proxy_port}',
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(handler.requests, ['/payload'])

    def test_no_proxy_cannot_bypass_explicit_real_http_proxy(self):
        proxy, handler = self.serve_payload()
        (self.root / '.curlrc').write_text('noproxy = "*"\n')
        output = self.root / 'no-proxy.jsonl'
        result = self.run_runner(
            output, SCENARIO='proxy-out', TRANSPORT='host-egress',
            TARGET_URL='http://127.0.0.1:9/not-direct',
            PROXY_URL=f'http://127.0.0.1:{proxy.server_port}',
            EXPECTED_PAYLOAD_BYTES=1024, NO_PROXY='*', no_proxy='*',
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(handler.requests, ['http://127.0.0.1:9/not-direct'])

    def test_partial_launch_failure_terminates_and_reaps_all_children(self):
        self.install_fake_curl()
        record_dir = self.root / 'curl-records'
        record_dir.mkdir()
        injection = self.root / 'injection'
        injection.mkdir()
        (injection / 'sitecustomize.py').write_text(textwrap.dedent('''\
            import os
            from pathlib import Path
            import subprocess
            import time
            original_popen = subprocess.Popen
            launches = 0
            def fail_second_curl(*args, **kwargs):
                global launches
                if args and isinstance(args[0], list) and args[0] and args[0][0].endswith('curl'):
                    launches += 1
                    if launches == 2:
                        raise OSError('injected second curl launch failure')
                    process = original_popen(*args, **kwargs)
                    record = Path(os.environ['FAKE_CURL_RECORD_DIR'], str(process.pid) + '.json')
                    deadline = time.monotonic() + 2
                    while not record.exists() and time.monotonic() < deadline:
                        time.sleep(0.005)
                    if not record.exists():
                        process.kill()
                        process.wait()
                        raise OSError('first curl did not record its launch')
                    return process
                return original_popen(*args, **kwargs)
            subprocess.Popen = fail_second_curl
        '''))
        output = self.root / 'launch.jsonl'
        started = time.monotonic()
        result = self.run_runner(
            output, FLOWS=2, FAKE_CURL_RECORD_DIR=record_dir,
            FAKE_CURL_SLEEP=30, FAKE_CURL_IGNORE_SIGTERM=1,
            PYTHONPATH=injection,
        )
        elapsed = time.monotonic() - started
        self.assertNotEqual(result.returncode, 0)
        self.assertLess(elapsed, 5, result.stderr)
        records = self.curl_records()
        self.assertEqual(len(records), 1, records)
        pid = records[0]['pid']
        deadline = time.monotonic() + 1
        while time.monotonic() < deadline:
            try:
                os.kill(pid, 0)
            except ProcessLookupError:
                break
            time.sleep(0.01)
        else:
            self.fail(f'launched curl pid {pid} was not terminated and reaped')
        self.assertEqual(output.read_text(), '')

    def test_proxy_out_without_proxy_url_cannot_record_direct_traffic(self):
        self.install_fake_curl()
        record_dir = self.root / 'curl-records'
        record_dir.mkdir()
        output = self.root / 'mislabeled.jsonl'
        result = self.run_runner(
            output, SCENARIO='proxy-out', TRANSPORT='host-egress',
            PROXY_URL='', FAKE_CURL_RECORD_DIR=record_dir,
        )
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('PROXY_URL', result.stderr)
        self.assertFalse(output.exists() and output.read_text())
        self.assertEqual(self.curl_records(), [])

    def test_scenario_transport_enums_and_combinations_are_enforced(self):
        self.install_fake_curl()
        cases = (
            ('unknown', 'port-forward', ''),
            ('cluster', 'host-egress', ''),
            ('cluster', 'cluster-connector', ''),
            ('crossclient', 'ssh', ''),
            ('crossclient', 'host-egress', ''),
            ('proxy-out', 'port-forward', 'http://proxy.invalid:8080'),
            ('cluster', 'port-forward', 'http://proxy.invalid:8080'),
            ('crossclient', 'port-forward', 'http://proxy.invalid:8080'),
        )
        for index, (scenario, transport, proxy_url) in enumerate(cases):
            with self.subTest(scenario=scenario, transport=transport, proxy=bool(proxy_url)):
                output = self.root / f'combination-{index}.jsonl'
                result = self.run_runner(
                    output, SCENARIO=scenario, TRANSPORT=transport, PROXY_URL=proxy_url,
                )
                self.assertNotEqual(result.returncode, 0)
                self.assertFalse(output.exists() and output.read_text())

    def test_zero_and_negative_request_durations_are_rejected(self):
        self.install_fake_curl()
        for seconds in ('0.000000', '-0.010000'):
            with self.subTest(seconds=seconds):
                output = self.root / f'duration-{seconds}.jsonl'
                result = self.run_runner(output, FAKE_CURL_SECONDS=seconds)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(output.read_text(), '')

    def assert_pid_only_signal_cleans_worker_and_curls(self, target, signal_number):
        self.install_fake_curl()
        self.install_python_worker_recorder()
        record_dir = self.root / 'curl-records'
        record_dir.mkdir()
        worker_record = self.root / 'python-worker.pid'
        output = self.root / f'signal-{target}-{signal_number}.jsonl'
        env = self.environment(
            output, FLOWS=3, FAKE_CURL_RECORD_DIR=record_dir,
            FAKE_CURL_SLEEP=30, FAKE_CURL_IGNORE_SIGTERM=1,
            MATRIX_WORKER_RECORD=worker_record, REAL_PYTHON3=shutil.which('python3'),
        )
        process = subprocess.Popen(
            [str(RUNNER)], cwd=REPO, env=env,
            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        )
        deadline = time.monotonic() + 5
        while (not worker_record.exists() or len(self.curl_records()) != 3) and time.monotonic() < deadline:
            if process.poll() is not None:
                self.fail(f'runner exited before launching all workers: {process.returncode}')
            time.sleep(0.01)
        self.assertTrue(worker_record.exists(), 'Python worker PID was not recorded')
        records = self.curl_records()
        self.assertEqual(len(records), 3, records)
        worker_pid = int(worker_record.read_text())
        signal_pid = worker_pid if target == 'python' else process.pid
        started = time.monotonic()
        os.kill(signal_pid, signal_number)
        returncode = process.wait(timeout=6)
        self.assertLess(time.monotonic() - started, 5)
        self.assertNotEqual(returncode, 0)
        self.assert_pid_gone(worker_pid)
        for record in records:
            self.assert_pid_gone(record['pid'])
        self.assertEqual(output.read_text(), '')

    def test_sigterm_to_python_pid_terminates_and_reaps_all_curls(self):
        self.assert_pid_only_signal_cleans_worker_and_curls('python', signal.SIGTERM)

    def test_sigint_to_python_pid_terminates_and_reaps_all_curls(self):
        self.assert_pid_only_signal_cleans_worker_and_curls('python', signal.SIGINT)

    def test_sigterm_to_bash_pid_is_forwarded_and_reaps_all_curls(self):
        self.assert_pid_only_signal_cleans_worker_and_curls('bash', signal.SIGTERM)

    def test_sigint_to_bash_pid_is_forwarded_and_reaps_all_curls(self):
        self.assert_pid_only_signal_cleans_worker_and_curls('bash', signal.SIGINT)

    def test_non_finite_rtt_is_rejected_before_curl_or_json_output(self):
        self.install_fake_curl()
        record_dir = self.root / 'curl-records'
        record_dir.mkdir()
        output = self.root / 'rtt.jsonl'
        result = self.run_runner(
            output, RTT_MS='9' * 400, FAKE_CURL_RECORD_DIR=record_dir,
        )
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('finite', result.stderr)
        self.assertFalse(output.exists() and output.read_text())
        self.assertEqual(self.curl_records(), [])
        self.assertNotIn('Infinity', result.stdout + result.stderr)


class RealEvidenceCommitRegressionTest(unittest.TestCase):
    def setUp(self):
        self.tempdir = tempfile.TemporaryDirectory(prefix='real-evidence-test-')
        self.root = Path(self.tempdir.name)
        self.repo = self.root / 'repo'
        self.specs = self.repo / 'docs/superpowers/specs'
        self.specs.mkdir(parents=True)
        self.fakebin = self.root / 'bin'
        self.fakebin.mkdir()
        for tool in ('go', 'make'):
            path = self.fakebin / tool
            path.write_text('#!/usr/bin/env bash\nexit 0\n')
            path.chmod(0o755)
        self.git('init', '-q')
        self.git('config', 'user.email', 'perf-test@example.invalid')
        self.git('config', 'user.name', 'Performance Test')
        (self.repo / 'README').write_text('measurement test\n')
        self.git('add', 'README')
        self.git('commit', '-qm', 'initial')
        self.script = extract_bash_step(6)

    def tearDown(self):
        self.tempdir.cleanup()

    def git(self, *args):
        return subprocess.run(
            ['git', *args], cwd=self.repo, check=True, text=True,
            stdout=subprocess.PIPE, stderr=subprocess.PIPE,
        ).stdout.strip()

    def head(self):
        return self.git('rev-parse', 'HEAD')

    def row(self, name, revision, **overrides):
        scenario, transport, flows = {
            '2026-12-12-real-cluster-port-forward-1.jsonl': ('cluster', 'port-forward', 1),
            '2026-12-12-real-cluster-ssh-1.jsonl': ('cluster', 'ssh', 1),
            '2026-12-12-real-proxy-out-host-egress-1.jsonl': ('proxy-out', 'host-egress', 1),
        }[name]
        row = {
            'scenario': scenario, 'transport': transport, 'revision': revision,
            'platform': 'Darwin arm64', 'machine': 'MacBookPro18,1',
            'hardware': 'Apple M1 Pro', 'go_version': 'go1.26.test',
            'kubevpn_version': 'v2.test', 'kubevpn_revision': revision,
            'path_label': {
                ('cluster', 'port-forward'): 'service-port-forward',
                ('cluster', 'ssh'): 'service-ssh',
                ('proxy-out', 'host-egress'): 'proxy-host-egress',
            }[(scenario, transport)],
            'cluster_context': 'context.test', 'rtt_ms': 12.5,
            'tls': 'enabled', 'obfuscation': 'disabled',
            'command': SANITIZED_COMMAND, 'run': 1, 'flows': flows,
            'expected_payload_bytes': 67108864, 'wall_seconds': 2.0,
            'total_bytes': 67108864 * flows, 'aggregate_MBps': 33.554432,
            'request_seconds': [1.5] * flows,
        }
        row.update(overrides)
        return row

    def write_evidence(self, name, rows):
        path = self.specs / name
        path.write_text(''.join(json.dumps(row, allow_nan=False) + '\n' for row in rows))
        return path

    def complete_rows(self, name, revision, **overrides):
        rows = []
        for run in range(1, 6):
            row = self.row(name, revision, **overrides)
            row['run'] = run
            rows.append(row)
        return rows

    def run_step(self, batch=(), extra_env=None):
        env = os.environ.copy()
        env['PATH'] = str(self.fakebin) + os.pathsep + env['PATH']
        env['PERF_EVIDENCE_BATCH'] = '\n'.join(
            f'docs/superpowers/specs/{name}' for name in batch
        )
        if extra_env:
            env.update(extra_env)
        return subprocess.run(
            ['bash', '-euo', 'pipefail', '-c', self.script], cwd=self.repo, env=env,
            text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=20,
        )

    def commit_file(self, name):
        self.git('add', '--', f'docs/superpowers/specs/{name}')
        self.git('commit', '-qm', f'record {name}')

    def test_empty_batch_skips_unrelated_staged_commit(self):
        (self.repo / 'unrelated.go').write_text('package unrelated\n')
        self.git('add', 'unrelated.go')
        before = self.head()
        result = self.run_step()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.head(), before)
        self.assertIn('unrelated.go', self.git('diff', '--cached', '--name-only'))

    def test_unrelated_staged_path_is_rejected_without_committing_batch(self):
        name = '2026-12-12-real-cluster-port-forward-1.jsonl'
        self.write_evidence(name, self.complete_rows(name, self.head()))
        (self.repo / 'unrelated.go').write_text('package unrelated\n')
        self.git('add', 'unrelated.go')
        before = self.head()
        result = self.run_step(batch=[name])
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('unrelated', result.stdout + result.stderr)
        self.assertEqual(self.head(), before)

    def test_historical_evidence_is_schema_validated_without_current_head_check(self):
        historical = '2026-12-12-real-cluster-port-forward-1.jsonl'
        self.write_evidence(historical, self.complete_rows(historical, self.head()))
        self.commit_file(historical)
        historical_revision = self.head()
        new_name = '2026-12-12-real-cluster-ssh-1.jsonl'
        self.write_evidence(new_name, self.complete_rows(new_name, self.head()))
        self.commit_file(new_name)
        current = self.head()
        self.assertNotEqual(current, historical_revision)
        incremental = '2026-12-12-real-proxy-out-host-egress-1.jsonl'
        self.write_evidence(incremental, self.complete_rows(incremental, current))
        result = self.run_step(batch=[historical, incremental])
        self.assertEqual(result.returncode, 0, result.stderr)
        committed = self.git('show', '--stat', '--oneline', 'HEAD')
        self.assertIn(incremental, committed)
        self.assertNotIn(historical, committed)

    def prepare_modified_tracked_evidence(self, recreate):
        name = '2026-12-12-real-cluster-port-forward-1.jsonl'
        original_revision = self.head()
        path = self.write_evidence(name, self.complete_rows(name, original_revision))
        self.commit_file(name)
        other = self.specs / 'other.txt'
        other.write_text('advance HEAD\n')
        self.git('add', '--', 'docs/superpowers/specs/other.txt')
        self.git('commit', '-qm', 'advance checkout')
        self.assertNotEqual(self.head(), original_revision)
        if recreate:
            path.unlink()
        self.write_evidence(
            name, self.complete_rows(name, original_revision, rtt_ms=99.0),
        )
        return name

    def test_modified_tracked_evidence_requires_current_revisions(self):
        name = self.prepare_modified_tracked_evidence(recreate=False)
        before = self.head()
        result = self.run_step(batch=[name])
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(self.head(), before)

    def test_deleted_recreated_tracked_evidence_requires_current_revisions(self):
        name = self.prepare_modified_tracked_evidence(recreate=True)
        before = self.head()
        result = self.run_step(batch=[name])
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(self.head(), before)

    def test_new_evidence_revision_must_match_current_head(self):
        name = '2026-12-12-real-cluster-port-forward-1.jsonl'
        self.write_evidence(name, self.complete_rows(name, '0' * 40))
        before = self.head()
        result = self.run_step(batch=[name])
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(self.head(), before)

    def test_validation_survives_python_optimize_and_requires_exact_command(self):
        name = '2026-12-12-real-cluster-port-forward-1.jsonl'
        rows = self.complete_rows(name, self.head(), command='true')
        self.write_evidence(name, rows)
        before = self.head()
        result = self.run_step(batch=[name], extra_env={'PYTHONOPTIMIZE': '1'})
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(self.head(), before)

    def test_non_standard_json_constants_are_rejected(self):
        name = '2026-12-12-real-cluster-port-forward-1.jsonl'
        path = self.write_evidence(name, self.complete_rows(name, self.head()))
        path.write_text(path.read_text().replace('"rtt_ms": 12.5', '"rtt_ms": Infinity'))
        result = self.run_step(batch=[name])
        self.assertNotEqual(result.returncode, 0)

    def test_non_finite_numbers_and_missing_binary_machine_metadata_are_rejected(self):
        for label, overrides in (
            ('infinite-rtt', {'rtt_ms': 1e999}),
            ('missing-machine', {'machine': 'not-applicable'}),
            ('missing-binary', {'kubevpn_revision': 'not-applicable'}),
            ('missing-path', {'path_label': 'not-applicable'}),
        ):
            with self.subTest(label=label):
                name = '2026-12-12-real-cluster-port-forward-1.jsonl'
                path = self.write_evidence(name, self.complete_rows(name, self.head()))
                if label == 'infinite-rtt':
                    path.write_text(path.read_text().replace('"rtt_ms": 12.5', '"rtt_ms": 1e999'))
                else:
                    self.write_evidence(name, self.complete_rows(name, self.head(), **overrides))
                result = self.run_step(batch=[name])
                self.assertNotEqual(result.returncode, 0)


class PlanProvenanceRegressionTest(unittest.TestCase):
    def setUp(self):
        self.tempdir = tempfile.TemporaryDirectory(prefix='kp-', dir='/tmp')
        self.root = Path(self.tempdir.name)
        self.repo = self.root / 'repo'
        self.repo.mkdir()
        (self.repo / 'bin').mkdir()
        self.fakebin = self.root / 'fakebin'
        self.fakebin.mkdir()
        self.log = self.root / 'actions.log'
        self.git('init', '-q')
        self.git('config', 'user.email', 'perf-test@example.invalid')
        self.git('config', 'user.name', 'Performance Test')
        (self.repo / 'README').write_text('measurement test\n')
        self.git('add', 'README')
        self.git('commit', '-qm', 'initial')
        self.install_fake_measured_tools()
        self.git('add', '--', 'bin/kubevpn')
        self.git('commit', '-qm', 'install measured CLI double')
        self.script = extract_task_bash_step(5, 2).split('PERF_MACHINE=', 1)[0]

    def tearDown(self):
        self.tempdir.cleanup()

    def git(self, *args):
        return subprocess.run(
            ['git', *args], cwd=self.repo, check=True, text=True,
            stdout=subprocess.PIPE, stderr=subprocess.PIPE,
        ).stdout.strip()

    def install_fake_measured_tools(self):
        kubevpn = self.repo / 'bin/kubevpn'
        kubevpn.write_text(textwrap.dedent('''\
            #!/usr/bin/env python3
            import os
            from pathlib import Path
            import subprocess
            import sys
            with Path(os.environ['ACTION_LOG']).open('a') as log:
                log.write('kubevpn ' + ' '.join(sys.argv[1:]) + '\\n')
            if sys.argv[1:] == ['quit']:
                print(os.environ.get('QUIT_OUTPUT', 'Exited'))
                sys.exit(int(os.environ.get('QUIT_RC', '0')))
            if sys.argv[1:] == ['version']:
                revision = subprocess.check_output(
                    ['git', 'rev-parse', 'HEAD'], text=True,
                ).strip()
                print('KubeVPN: CLI')
                cli_version = os.environ.get('CLI_VERSION', 'v2.test')
                daemon_version = os.environ.get('DAEMON_VERSION', 'unknown')
                if daemon_version == 'unknown' and Path(os.environ['DAEMON_STARTED_FILE']).exists():
                    daemon_version = cli_version
                print('    Version: ' + cli_version)
                print('    Daemon: ' + daemon_version)
                print('    Git commit: ' + revision)
                sys.exit(0)
            sys.exit(2)
        '''))
        kubevpn.chmod(0o755)
        make = self.fakebin / 'make'
        make.write_text(textwrap.dedent('''\
            #!/usr/bin/env bash
            printf 'make %s\\n' "$*" >>"$ACTION_LOG"
            : >"$DAEMON_STARTED_FILE"
        '''))
        make.chmod(0o755)

    def run_build(self, **overrides):
        env = os.environ.copy()
        env['PATH'] = str(self.fakebin) + os.pathsep + env['PATH']
        env['ACTION_LOG'] = str(self.log)
        env['DAEMON_STARTED_FILE'] = str(self.root / 'daemon-started')
        env['HOME'] = str(self.root)
        for name in (
            'QUIT_RC', 'QUIT_OUTPUT', 'CLI_VERSION', 'DAEMON_VERSION',
            'PERF_DAEMON_STOP_SECONDS',
        ):
            env.pop(name, None)
        env.update({key: str(value) for key, value in overrides.items()})
        return subprocess.run(
            ['bash', '-euo', 'pipefail', '-c', self.script], cwd=self.repo, env=env,
            text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=10,
        )

    def actions(self):
        return self.log.read_text() if self.log.exists() else ''

    def test_untracked_go_source_rejects_measured_build(self):
        package = self.repo / 'pkg/localproxy'
        package.mkdir(parents=True)
        (package / 'untracked.go').write_text('package localproxy\n')
        result = self.run_build()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('clean checkout', result.stderr)
        self.assertNotIn('make ', self.actions())

    def test_same_version_stale_daemon_blocks_build_before_revision_check(self):
        daemon_dir = self.root / '.kubevpn/daemon'
        daemon_dir.mkdir(parents=True)
        listener = socket.socket(socket.AF_UNIX)
        listener.bind(str(daemon_dir / 'user_daemon.sock'))
        listener.listen()
        self.addCleanup(listener.close)
        result = self.run_build(
            CLI_VERSION='v2.same', DAEMON_VERSION='v2.same',
            PERF_DAEMON_STOP_SECONDS='0.1',
        )
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('daemon', result.stderr.lower())
        self.assertNotIn('make ', self.actions())

    def test_unconfirmed_quit_failure_stops_build(self):
        result = self.run_build(
            QUIT_RC=17, QUIT_OUTPUT='cleanup refused', DAEMON_VERSION='unknown',
        )
        self.assertEqual(result.returncode, 17, result.stderr)
        self.assertNotIn('make ', self.actions())

    def test_mixed_not_running_and_cleanup_quit_failure_stops_build(self):
        result = self.run_build(
            QUIT_RC=18, QUIT_OUTPUT='daemon not running\ncleanup refused',
            DAEMON_VERSION='unknown',
        )
        self.assertEqual(result.returncode, 18, result.stderr)
        self.assertNotIn('make ', self.actions())

    def test_explicit_daemon_not_running_quit_result_is_allowed(self):
        result = self.run_build(
            QUIT_RC=1, QUIT_OUTPUT='daemon not running', DAEMON_VERSION='unknown',
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.actions().count('make kubevpn'), 1)


class BaselineFixtureGuardRegressionTest(unittest.TestCase):
    def test_staged_only_fixture_change_rejects_capture_before_benchmark(self):
        with tempfile.TemporaryDirectory(prefix='fixture-guard-test-') as directory:
            repo = Path(directory)
            fixture = repo / 'pkg/localproxy/relay_bench_test.go'
            fixture.parent.mkdir(parents=True)
            fixture.write_text('package localproxy\n')
            subprocess.run(['git', 'init', '-q'], cwd=repo, check=True)
            subprocess.run(['git', 'config', 'user.email', 'perf-test@example.invalid'], cwd=repo, check=True)
            subprocess.run(['git', 'config', 'user.name', 'Performance Test'], cwd=repo, check=True)
            subprocess.run(['git', 'add', '--', fixture.relative_to(repo).as_posix()], cwd=repo, check=True)
            subprocess.run(['git', 'commit', '-qm', 'fixture'], cwd=repo, check=True)
            fixture.write_text('package localproxy\n// staged-only mutation\n')
            subprocess.run(['git', 'add', '--', fixture.relative_to(repo).as_posix()], cwd=repo, check=True)
            guard = extract_task_bash_step(3, 1).split('go test ./pkg/localproxy', 1)[0]
            result = subprocess.run(
                ['bash', '-euo', 'pipefail', '-c', guard], cwd=repo,
                text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=10,
            )
            self.assertNotEqual(result.returncode, 0)


class Task6ScopeRegressionTest(unittest.TestCase):
    def setUp(self):
        self.tempdir = tempfile.TemporaryDirectory(prefix='task6-scope-test-')
        self.root = Path(self.tempdir.name)
        self.fakebin = self.root / 'bin'
        self.fakebin.mkdir()
        git = self.fakebin / 'git'
        git.write_text(textwrap.dedent('''\
            #!/usr/bin/env python3
            import os
            import sys
            if '--name-only' in sys.argv:
                print(os.environ.get('CHANGED_PATHS', ''))
            sys.exit(0)
        '''))
        git.chmod(0o755)
        self.script = extract_task_bash_step(6, 3)

    def tearDown(self):
        self.tempdir.cleanup()

    def run_scope(self, changed_paths):
        env = os.environ.copy()
        env['PATH'] = str(self.fakebin) + os.pathsep + env['PATH']
        env['CHANGED_PATHS'] = '\n'.join(changed_paths)
        return subprocess.run(
            ['bash', '-euo', 'pipefail', '-c', self.script], cwd=self.root, env=env,
            text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=10,
        )

    def test_only_separately_authorized_cancellation_paths_are_allowed(self):
        result = self.run_scope([
            'docs/superpowers/plans/2026-12-12-kubevpn-transport-performance-baseline.md',
            'hack/perf/real-matrix.sh',
            'pkg/localproxy/socks5.go',
            'pkg/localproxy/httpconnect.go',
            'docs/21-local-proxy.md',
        ])
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_every_other_production_cmd_tunnel_and_generated_path_is_rejected(self):
        for path in (
            'pkg/localproxy/relay.go',
            'pkg/localproxy/host.go',
            'cmd/kubevpn/cmds/version.go',
            'pkg/tunnel/client.go',
            'pkg/daemon/rpc/daemon.pb.go',
            'pkg/syncthing/auto/gui.files.go',
        ):
            with self.subTest(path=path):
                result = self.run_scope([path])
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(path, result.stdout + result.stderr)


class Task5LifecycleRegressionTest(unittest.TestCase):
    def setUp(self):
        self.tempdir = tempfile.TemporaryDirectory(prefix='task5-lifecycle-test-')
        self.root = Path(self.tempdir.name)
        self.fakebin = self.root / 'fakebin'
        self.fakebin.mkdir()
        (self.root / 'bin').mkdir()
        self.log = self.root / 'actions.log'
        self.install_fake_kubectl()
        self.install_fake_go()
        self.install_fake_kubevpn()
        self.script = extract_bash_step(1)

    def tearDown(self):
        for line in self.log.read_text().splitlines() if self.log.exists() else []:
            if line.startswith('kubevpn-pid '):
                try:
                    os.kill(int(line.split()[1]), 9)
                except ProcessLookupError:
                    pass
        self.tempdir.cleanup()

    def install_fake_kubectl(self):
        path = self.fakebin / 'kubectl'
        path.write_text(textwrap.dedent('''\
            #!/usr/bin/env python3
            import json
            import os
            from pathlib import Path
            import sys
            args = ' '.join(sys.argv[1:])
            padded_args = ' ' + args + ' '
            with Path(os.environ['ACTION_LOG']).open('a') as log:
                log.write('kubectl ' + args + '\\n')
            state_dir = Path(os.environ['ACTION_LOG']).parent / 'kube-state'
            state_dir.mkdir(exist_ok=True)

            def resource_document(kind):
                state = state_dir / (kind + '.json')
                if state.exists():
                    print(state.read_text())
                    sys.exit(0)
                if ' --ignore-not-found ' in padded_args:
                    sys.exit(0)
                sys.exit(1)

            if ' get deployment ' in padded_args:
                if ' -o json ' in padded_args:
                    resource_document('deployment')
                if os.environ.get('EXISTING_DEPLOYMENT'):
                    print('deployment.apps/kubevpn-perf-target')
                sys.exit(0)
            if ' get service ' in padded_args:
                if ' -o json ' in padded_args:
                    resource_document('service')
                if os.environ.get('EXISTING_SERVICE'):
                    print('service/kubevpn-perf-target')
                sys.exit(0)
            if ' create deployment ' in padded_args or ' create -f - ' in padded_args:
                if ' create -f - ' in padded_args:
                    (state_dir / 'deployment-spec.yaml').write_text(sys.stdin.read())
                timeout = os.environ.get('CREATE_DEPLOYMENT_TIMEOUT')
                if timeout:
                    run_id = os.environ.get('PERF_RUN_ID', 'missing-run-id')
                    if timeout == 'unrelated':
                        run_id = 'another-run'
                    (state_dir / 'deployment.json').write_text(json.dumps({
                        'metadata': {
                            'uid': 'recovered-deployment-uid',
                            'labels': {'kubevpn.dev/perf-run-id': run_id},
                        },
                    }))
                    sys.exit(124)
                print('deployment-uid')
                sys.exit(0)
            if ' rollout status ' in padded_args:
                sys.exit(int(os.environ.get('ROLLOUT_RC', '0')))
            if ' expose deployment ' in padded_args:
                timeout = os.environ.get('EXPOSE_SERVICE_TIMEOUT')
                if timeout:
                    run_id = os.environ.get('PERF_RUN_ID', 'missing-run-id')
                    if timeout == 'unrelated':
                        run_id = 'another-run'
                    (state_dir / 'service.json').write_text(json.dumps({
                        'metadata': {
                            'uid': 'recovered-service-uid',
                            'labels': {'kubevpn.dev/perf-run-id': run_id},
                        },
                    }))
                    sys.exit(124)
                print('service-uid')
                sys.exit(0)
            if ' delete service ' in padded_args:
                sys.exit(int(os.environ.get('DELETE_SERVICE_RC', '0')))
            sys.exit(0)
        '''))
        path.chmod(0o755)

    def install_fake_go(self):
        path = self.fakebin / 'go'
        path.write_text(textwrap.dedent('''\
            #!/usr/bin/env python3
            import os
            from pathlib import Path
            import sys
            args = ' '.join(sys.argv[1:])
            with Path(os.environ['ACTION_LOG']).open('a') as log:
                log.write('go ' + args + '\\n')
            failure_kind = os.environ.get('FAIL_DELETE_KIND', '')
            if args.startswith('run ') and failure_kind and failure_kind in args:
                sys.exit(1)
        '''))
        path.chmod(0o755)

    def install_fake_kubevpn(self):
        path = self.root / 'bin/kubevpn'
        path.write_text(textwrap.dedent('''\
            #!/usr/bin/env python3
            import os
            from pathlib import Path
            import socket
            import sys
            import time
            with Path(os.environ['ACTION_LOG']).open('a') as log:
                log.write(f'kubevpn-pid {os.getpid()}\\n')
                log.write('kubevpn-args ' + ' '.join(sys.argv[1:]) + '\\n')
            listener = socket.socket()
            listener.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            listener.bind(('127.0.0.1', 1081))
            listener.listen()
            while True:
                time.sleep(1)
        '''))
        path.chmod(0o755)

    def run_step(self, suffix='', **overrides):
        env = os.environ.copy()
        env['PATH'] = str(self.fakebin) + os.pathsep + env['PATH']
        env['ACTION_LOG'] = str(self.log)
        for name in (
            'EXISTING_DEPLOYMENT', 'EXISTING_SERVICE', 'ROLLOUT_RC',
            'DELETE_SERVICE_RC', 'FAIL_DELETE_KIND', 'PERF_PROXY_READY_SECONDS',
            'CREATE_DEPLOYMENT_TIMEOUT', 'EXPOSE_SERVICE_TIMEOUT', 'PERF_RUN_ID',
        ):
            env.pop(name, None)
        env.update({key: str(value) for key, value in overrides.items()})
        return subprocess.run(
            ['bash', '-c', self.script + '\n' + suffix], cwd=self.root, env=env,
            text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=20,
        )

    def actions(self):
        return self.log.read_text() if self.log.exists() else ''

    def test_cleanup_uses_server_side_uid_preconditions_and_bounded_waits(self):
        for expected in (
            'metav1.DeleteOptions', 'Preconditions', 'types.UID',
            'context.WithTimeout', 'PollUntilContextTimeout', 'config.Timeout',
        ):
            self.assertIn(expected, self.script)
        self.assertNotRegex(self.script, r'kubectl[^\n]+delete (service|deployment)')

    def test_embedded_uid_delete_helper_compiles_without_running_it(self):
        match = re.search(r"cat >[^\n]+ <<'GO'\n(.*?)\nGO\n", self.script, re.DOTALL)
        self.assertIsNotNone(match)
        source = self.root / 'delete.go'
        source.write_text(match.group(1) + '\n')
        binary = self.root / 'delete-helper'
        subprocess.run(
            ['go', 'build', '-o', binary, source], cwd=REPO,
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, timeout=120,
            check=True,
        )
        self.assertTrue(binary.is_file())

    def test_every_real_path_refreshes_and_records_metadata(self):
        task5 = PLAN.read_text().split('### Task 5:', 1)[1].split('### Task 6:', 1)[0]
        steps = task5.split('- [ ] **Step 2:', 1)[1].split('- [ ] **Step 6:', 1)[0]
        self.assertEqual(steps.count('hack/perf/real-matrix.sh'), 7)
        for assignment in (
            'PATH_LABEL="$PERF_PATH_LABEL"', 'RTT_MS="$PERF_RTT_MS"',
            'TLS="$PERF_TLS_STATE"', 'OBFUSCATION="$PERF_OBFUSCATION_STATE"',
        ):
            self.assertEqual(steps.count(assignment), 7, assignment)
        transitions = (
            'service-port-forward', 'pod-port-forward', 'client-b-port-forward',
            'proxy-cluster-connector', 'proxy-host-egress', 'service-ssh',
        )
        positions = []
        for label in transitions:
            call = f'refresh_path_metadata {label}'
            self.assertIn(call, steps)
            positions.append(steps.index(call))
        self.assertEqual(positions, sorted(positions))
        for required in (
            'GIT_COMMIT="$PERF_CHECKOUT_REVISION" make kubevpn',
            'PERF_VERSION_OUTPUT="$(./bin/kubevpn version)"',
            '[[ "$PERF_KUBEVPN_REVISION" == "$PERF_CHECKOUT_REVISION" ]]',
            'PERF_MACHINE="$(sysctl -n hw.model)"',
            'PERF_HARDWARE="$(sysctl -n machdep.cpu.brand_string)"',
            'unset OBSERVED_TLS_STATE OBSERVED_OBFUSCATION_STATE',
            'curl --disable --fail --silent --head',
        ):
            self.assertIn(required, steps)

    def test_preexisting_resources_abort_without_create_or_delete(self):
        for variable in ('EXISTING_DEPLOYMENT', 'EXISTING_SERVICE'):
            with self.subTest(variable=variable):
                self.log.write_text('')
                result = self.run_step(**{variable: 1})
                self.assertEqual(result.returncode, 2, result.stderr)
                self.assertNotIn(' create ', self.actions())
                self.assertNotIn('delete', self.actions())

    def test_rollout_failure_deletes_only_created_deployment_by_uid(self):
        result = self.run_step(ROLLOUT_RC=1)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('deployment default kubevpn-perf-target deployment-uid', self.actions())
        delete_lines = [line for line in self.actions().splitlines() if line.startswith('go run ')]
        self.assertEqual(len(delete_lines), 1, self.actions())
        service_deletes = [
            line for line in self.actions().splitlines()
            if line.startswith('go run ') and ' service ' in line
        ]
        self.assertEqual(service_deletes, [])

    def test_resource_specs_share_one_per_run_identity(self):
        result = self.run_step()
        self.assertEqual(result.returncode, 0, result.stderr)
        spec = (self.root / 'kube-state/deployment-spec.yaml').read_text()
        run_ids = set(re.findall(r'kubevpn\.dev/perf-run-id: "([0-9a-f]{32})"', spec))
        self.assertEqual(len(run_ids), 1, spec)
        run_id = run_ids.pop()
        self.assertGreaterEqual(spec.count(f'kubevpn.dev/perf-run-id: "{run_id}"'), 3)
        expose = next(
            line for line in self.actions().splitlines()
            if line.startswith('kubectl ') and ' expose deployment ' in line
        )
        self.assertIn(f'--labels=kubevpn.dev/perf-run-id={run_id}', expose)
        self.assertIn(f'--selector=kubevpn.dev/perf-run-id={run_id}', expose)

    def test_deployment_create_timeout_recovers_and_deletes_only_run_uid(self):
        result = self.run_step(CREATE_DEPLOYMENT_TIMEOUT='owned')
        self.assertEqual(result.returncode, 0, result.stderr)
        deployment_deletes = [
            line for line in self.actions().splitlines()
            if line.startswith('go run ') and ' deployment ' in line
        ]
        self.assertEqual(len(deployment_deletes), 1, self.actions())
        self.assertIn('recovered-deployment-uid', deployment_deletes[0])

    def test_service_expose_timeout_recovers_and_deletes_only_run_uid(self):
        result = self.run_step(EXPOSE_SERVICE_TIMEOUT='owned')
        self.assertEqual(result.returncode, 0, result.stderr)
        service_deletes = [
            line for line in self.actions().splitlines()
            if line.startswith('go run ') and ' service ' in line
        ]
        self.assertEqual(len(service_deletes), 1, self.actions())
        self.assertIn('recovered-service-uid', service_deletes[0])

    def test_deployment_timeout_never_adopts_or_deletes_unrelated_resource(self):
        result = self.run_step(CREATE_DEPLOYMENT_TIMEOUT='unrelated')
        self.assertNotEqual(result.returncode, 0)
        deployment_deletes = [
            line for line in self.actions().splitlines()
            if line.startswith('go run ') and ' deployment ' in line
        ]
        self.assertEqual(deployment_deletes, [], self.actions())

    def test_service_timeout_never_adopts_or_deletes_unrelated_resource(self):
        result = self.run_step(EXPOSE_SERVICE_TIMEOUT='unrelated')
        self.assertNotEqual(result.returncode, 0)
        service_deletes = [
            line for line in self.actions().splitlines()
            if line.startswith('go run ') and ' service ' in line
        ]
        self.assertEqual(service_deletes, [], self.actions())

    def test_mid_scenario_failure_attempts_both_uid_deletes_and_preserves_status(self):
        result = self.run_step('(exit 23)', FAIL_DELETE_KIND='service')
        self.assertEqual(result.returncode, 23, result.stderr)
        delete_lines = [line for line in self.actions().splitlines() if line.startswith('go run ')]
        self.assertEqual(len(delete_lines), 2, self.actions())
        self.assertIn(' service ', delete_lines[0])
        self.assertIn(' service-uid', delete_lines[0])
        self.assertIn(' deployment ', delete_lines[1])
        self.assertIn(' deployment-uid', delete_lines[1])

    def test_listener_rejects_preoccupied_1081(self):
        listener = socket.socket()
        listener.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        listener.bind(('127.0.0.1', 1081))
        listener.listen()
        self.addCleanup(listener.close)
        result = self.run_step('start_proxy_listener cluster')
        self.assertEqual(result.returncode, 2, result.stderr)
        self.assertNotIn('kubevpn-pid', self.actions())

    def test_listener_failure_kills_and_reaps_only_owned_pid(self):
        result = self.run_step(
            'start_proxy_listener host-egress\n(exit 19)',
            PERF_PROXY_READY_SECONDS=2,
        )
        self.assertEqual(result.returncode, 19, result.stderr)
        pid_lines = [line for line in self.actions().splitlines() if line.startswith('kubevpn-pid ')]
        self.assertEqual(len(pid_lines), 1, self.actions())
        pid = int(pid_lines[0].split()[1])
        with self.assertRaises(ProcessLookupError):
            os.kill(pid, 0)
        self.assertNotIn('pkill', self.script)

    def test_listener_success_uses_same_bounded_stop_path(self):
        result = self.run_step(
            'start_proxy_listener cluster\nstop_proxy_listener',
            PERF_PROXY_READY_SECONDS=2,
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        pid_lines = [line for line in self.actions().splitlines() if line.startswith('kubevpn-pid ')]
        self.assertEqual(len(pid_lines), 1, self.actions())
        pid = int(pid_lines[0].split()[1])
        with self.assertRaises(ProcessLookupError):
            os.kill(pid, 0)
        self.assertIn('kill -KILL', self.script)
        self.assertIn('wait', self.script)


if __name__ == '__main__':
    unittest.main(verbosity=2)
