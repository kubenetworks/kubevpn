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
    '"%{time_total} %{size_download}\\n" --max-time 600 '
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
            'MATRIX_WORKER_RECORD', 'REAL_PYTHON3', 'MATRIX_BASH_LAUNCH_WINDOW',
            'UNREGISTERED_CURL_PID', 'BASH_ENV', 'MATRIX_DELAY_BEFORE_PYTHON_HANDLERS',
            'MATRIX_EARLY_SIGNAL_READY',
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

    def test_sigterm_before_bash_worker_pid_assignment_reaps_active_job(self):
        worker_record = self.root / 'python-worker.pid'
        launch_window = self.root / 'before-worker-pid'
        worker = self.fakebin / 'python3'
        worker.write_text(textwrap.dedent('''\
            #!/usr/bin/env bash
            if [[ "${1:-}" == '-' && "$#" == 4 ]]; then
              exec "$REAL_PYTHON3" -c \
                'import os, signal; from pathlib import Path; Path(os.environ["MATRIX_WORKER_RECORD"]).write_text(str(os.getpid())); signal.pause()'
            fi
            exec "$REAL_PYTHON3" "$@"
        '''))
        worker.chmod(0o755)
        bash_env = self.root / 'bash-env'
        bash_env.write_text(textwrap.dedent('''\
            trap '
            if [[ "$BASH_COMMAND" == "python_pid=\\$!" && -n "${MATRIX_BASH_LAUNCH_WINDOW:-}" ]]; then
              : >"$MATRIX_BASH_LAUNCH_WINDOW"
              while [[ ! -e "$MATRIX_BASH_LAUNCH_WINDOW.continue" ]]; do sleep 0.01; done
            fi
            ' DEBUG
        '''))
        output = self.root / 'signal-before-worker-pid.jsonl'
        env = self.environment(
            output, MATRIX_WORKER_RECORD=worker_record,
            MATRIX_BASH_LAUNCH_WINDOW=launch_window,
            REAL_PYTHON3=shutil.which('python3'), BASH_ENV=bash_env,
        )
        process = subprocess.Popen(
            [str(RUNNER)], cwd=REPO, env=env,
            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        )
        try:
            deadline = time.monotonic() + 5
            while (not launch_window.exists() or not worker_record.exists()) and time.monotonic() < deadline:
                if process.poll() is not None:
                    self.fail(f'runner exited before the launch window: {process.returncode}')
                time.sleep(0.01)
            self.assertTrue(launch_window.exists(), 'Bash did not stop before worker_pid assignment')
            worker_pid = int(worker_record.read_text())
            os.kill(process.pid, signal.SIGTERM)
            returncode = process.wait(timeout=6)
            self.assertNotEqual(returncode, 0)
            self.assert_pid_gone(worker_pid)
            self.assertEqual(output.read_text(), '')
        finally:
            Path(str(launch_window) + '.continue').touch()
            if process.poll() is None:
                process.kill()
                process.wait()

    def test_early_sigint_before_python_handlers_is_retried_and_reaped(self):
        self.install_fake_curl()
        ready = self.root / 'early-sigint-ready'
        worker_record = self.root / 'python-worker.pid'
        injection = self.root / 'early-signal-injection'
        injection.mkdir()
        (injection / 'sitecustomize.py').write_text(textwrap.dedent('''\
            import os
            from pathlib import Path
            import sys
            import time
            if len(sys.argv) == 4 and sys.argv[0] == '-' and os.environ.get('MATRIX_DELAY_BEFORE_PYTHON_HANDLERS'):
                Path(os.environ['MATRIX_EARLY_SIGNAL_READY']).write_text(str(os.getpid()))
                Path(os.environ['MATRIX_WORKER_RECORD']).write_text(str(os.getpid()))
                time.sleep(float(os.environ['MATRIX_DELAY_BEFORE_PYTHON_HANDLERS']))
        '''))
        output = self.root / 'early-sigint.jsonl'
        env = self.environment(
            output, FAKE_CURL_SLEEP=30, PYTHONPATH=injection,
            MATRIX_DELAY_BEFORE_PYTHON_HANDLERS='0.4',
            MATRIX_EARLY_SIGNAL_READY=ready, MATRIX_WORKER_RECORD=worker_record,
        )
        process = subprocess.Popen(
            [str(RUNNER)], cwd=REPO, env=env,
            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        )
        try:
            deadline = time.monotonic() + 5
            while not ready.exists() and time.monotonic() < deadline:
                if process.poll() is not None:
                    self.fail(f'runner exited before early SIGINT: {process.returncode}')
                time.sleep(0.01)
            self.assertTrue(ready.exists(), 'Python handler delay was not reached')
            os.kill(process.pid, signal.SIGINT)
            started = time.monotonic()
            deadline = started + 4
            while process.poll() is None and time.monotonic() < deadline:
                time.sleep(0.01)
            if process.poll() is None:
                self.fail('early SIGINT was lost; runner remained stuck in wait')
            returncode = process.returncode
            self.assertLess(time.monotonic() - started, 3)
            self.assertNotEqual(returncode, 0)
            self.assert_pid_gone(int(worker_record.read_text()))
            self.assertEqual(output.read_text(), '')
        finally:
            if process.poll() is None:
                process.kill()
                process.wait()

    def test_bash_sigint_escalates_to_kill_for_ignoring_worker_and_child(self):
        worker_record = self.root / 'python-worker.pid'
        child_record = self.root / 'ignoring-curl.pid'
        worker = self.fakebin / 'python3'
        worker.write_text(textwrap.dedent('''\
            #!/usr/bin/env bash
            if [[ "${1:-}" == '-' && "$#" == 4 ]]; then
              exec "$REAL_PYTHON3" -c \
                'import os, signal, subprocess; from pathlib import Path; signal.signal(signal.SIGINT, signal.SIG_IGN); signal.signal(signal.SIGTERM, signal.SIG_IGN); child = subprocess.Popen(["sleep", "30"]); Path(os.environ["MATRIX_WORKER_RECORD"]).write_text(str(os.getpid())); Path(os.environ["UNREGISTERED_CURL_PID"]).write_text(str(child.pid)); signal.pause()'
            fi
            exec "$REAL_PYTHON3" "$@"
        '''))
        worker.chmod(0o755)
        output = self.root / 'ignoring-worker.jsonl'
        env = self.environment(
            output, MATRIX_WORKER_RECORD=worker_record, UNREGISTERED_CURL_PID=child_record,
            REAL_PYTHON3=shutil.which('python3'),
        )
        process = subprocess.Popen(
            [str(RUNNER)], cwd=REPO, env=env,
            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        )
        try:
            deadline = time.monotonic() + 5
            while (not worker_record.exists() or not child_record.exists()) and time.monotonic() < deadline:
                if process.poll() is not None:
                    self.fail(f'runner exited before ignoring worker was ready: {process.returncode}')
                time.sleep(0.01)
            self.assertTrue(child_record.exists(), 'ignoring direct child was not launched')
            os.kill(process.pid, signal.SIGINT)
            started = time.monotonic()
            deadline = started + 6
            while process.poll() is None and time.monotonic() < deadline:
                time.sleep(0.01)
            if process.poll() is None:
                self.fail('Bash did not escalate an ignored SIGINT to SIGKILL')
            returncode = process.returncode
            self.assertLess(time.monotonic() - started, 5)
            self.assertNotEqual(returncode, 0)
            self.assert_pid_gone(int(worker_record.read_text()))
            self.assert_pid_gone(int(child_record.read_text()))
            self.assertEqual(output.read_text(), '')
        finally:
            if process.poll() is None:
                process.kill()
                process.wait()

    def test_sigterm_between_popen_and_registration_uses_bounded_cleanup(self):
        self.install_fake_curl()
        record_dir = self.root / 'curl-records'
        record_dir.mkdir()
        unregistered_pid = self.root / 'unregistered-curl.pid'
        injection = self.root / 'signal-injection'
        injection.mkdir()
        (injection / 'sitecustomize.py').write_text(textwrap.dedent('''\
            import os
            from pathlib import Path
            import signal
            import subprocess
            original_popen = subprocess.Popen
            def signal_before_registration(*args, **kwargs):
                if args and isinstance(args[0], list) and args[0] and args[0][0].endswith('curl'):
                    process = original_popen(*args, **kwargs)
                    Path(os.environ['UNREGISTERED_CURL_PID']).write_text(str(process.pid))
                    os.kill(os.getpid(), signal.SIGTERM)
                    return process
                return original_popen(*args, **kwargs)
            subprocess.Popen = signal_before_registration
        '''))
        output = self.root / 'signal-before-registration.jsonl'
        result = self.run_runner(
            output, FAKE_CURL_RECORD_DIR=record_dir, FAKE_CURL_SLEEP=30,
            FAKE_CURL_IGNORE_SIGTERM=1, PYTHONPATH=injection,
            UNREGISTERED_CURL_PID=unregistered_pid,
        )
        self.assertNotEqual(result.returncode, 0)
        self.assertTrue(unregistered_pid.exists(), 'curl launch window was not reached')
        self.assert_pid_gone(int(unregistered_pid.read_text()))
        self.assertEqual(output.read_text(), '')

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
        self.script = extract_task_bash_step(5, 6)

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

    def proxy_provenance(self, label, mode, revision, pid='4101', command=None):
        if command is None:
            command = f'/tmp/kubevpn proxy-out --listen-socks 127.0.0.1:1080' + (
                ' --egress' if mode == 'host-egress' else ''
            )
        return textwrap.dedent(f'''\
            scenario={label}
            recorded_at_utc=2026-12-13T00:00:00Z
            identity_basis=operator-attestation-not-cryptographic-runtime-verification
            build_provenance_log=/tmp/build-provenance.log
            binary=./bin/kubevpn
            binary_sha256={'a' * 64}
            checkout_revision={revision}
            binary_revision={revision}
            cli_version=v2.test
            user_daemon_version=v2.test
            root_daemon_version=v2.test
            operator_confirmation={mode}
            listener_pid={pid}
            listener_mode={mode}
            listener_observed_live=true
            listener_command={command}
            end_scenario={label}
        ''')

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
        provenance = self.root / 'provenance.log'
        provenance.write_text(self.proxy_provenance(
            'proxy-host-egress', 'host-egress', current,
        ))
        result = self.run_step(
            batch=[historical, incremental],
            extra_env={'PERF_PROVENANCE_LOG': str(provenance)},
        )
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
    def test_proxy_commit_requires_external_listener_provenance(self):
        name = '2026-12-12-real-proxy-out-host-egress-1.jsonl'
        self.write_evidence(name, self.complete_rows(name, self.head()))
        before = self.head()
        result = self.run_step(batch=[name])
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('PERF_PROVENANCE_LOG', result.stdout + result.stderr)
        self.assertEqual(self.head(), before)

    def test_proxy_commit_rejects_missing_or_relabelled_listener_provenance(self):
        name = '2026-12-12-real-proxy-out-host-egress-1.jsonl'
        for label, mutate in (
            ('missing-pid', lambda text: text.replace('listener_pid=4101\n', '')),
            ('relabelled-mode', lambda text: text.replace('listener_mode=host-egress', 'listener_mode=cluster-connector')),
            ('missing-egress-argument', lambda text: text.replace(' --egress\n', '\n')),
            ('same-pid-relabelled', lambda text: text.replace(
                'listener_command=/tmp/kubevpn proxy-out --listen-socks 127.0.0.1:1080 --egress',
                'listener_command=/tmp/kubevpn proxy-out --listen-socks 127.0.0.1:1080',
            )),
        ):
            with self.subTest(label=label):
                self.write_evidence(name, self.complete_rows(name, self.head()))
                provenance = self.root / f'{label}.log'
                provenance.write_text(mutate(self.proxy_provenance(
                    'proxy-host-egress', 'host-egress', self.head(),
                )))
                before = self.head()
                result = self.run_step(
                    batch=[name], extra_env={'PERF_PROVENANCE_LOG': str(provenance)},
                )
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(self.head(), before)

    def test_proxy_commit_accepts_exact_live_listener_attestation_record(self):
        name = '2026-12-12-real-proxy-out-host-egress-1.jsonl'
        self.write_evidence(name, self.complete_rows(name, self.head()))
        provenance = self.root / 'valid-proxy.log'
        provenance.write_text(self.proxy_provenance(
            'proxy-host-egress', 'host-egress', self.head(),
        ))
        before = self.head()
        result = self.run_step(
            batch=[name], extra_env={'PERF_PROVENANCE_LOG': str(provenance)},
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertNotEqual(self.head(), before)


class Task5PrerequisiteExecutionRegressionTest(unittest.TestCase):
    def setUp(self):
        self.tempdir = tempfile.TemporaryDirectory(prefix='task5-prerequisite-test-')
        self.root = Path(self.tempdir.name)
        self.repo = self.root / 'repo'
        self.repo.mkdir()
        self.git('init', '-q')
        self.git('config', 'user.email', 'perf-test@example.invalid')
        self.git('config', 'user.name', 'Performance Test')
        (self.repo / '.gitignore').write_text('bin/\n')
        self.binary = self.repo / 'bin/kubevpn'
        self.binary.parent.mkdir()
        self.binary.write_text(textwrap.dedent('''\
            #!/usr/bin/env bash
            touch "$PWD/version-was-executed"
            printf '    Version: v2.test\\n    Daemon: v2.test\\n    Git commit: %s\\n' "$(git rev-parse HEAD)"
        '''))
        self.binary.chmod(0o755)
        (self.repo / 'README').write_text('measurement test\n')
        self.git('add', '.gitignore', 'README')
        self.git('commit', '-qm', 'initial')
        self.build_log = self.root / 'build-provenance.log'
        self.provenance_log = self.root / 'scenario-provenance.log'
        self.script = extract_task_bash_step(5, 1)

    def tearDown(self):
        self.tempdir.cleanup()

    def git(self, *args):
        return subprocess.run(
            ['git', *args], cwd=self.repo, check=True, text=True,
            stdout=subprocess.PIPE, stderr=subprocess.PIPE,
        ).stdout.strip()

    def write_build_log(self, **overrides):
        revision = self.git('rev-parse', 'HEAD')
        digest = subprocess.check_output(['shasum', '-a', '256', str(self.binary)], text=True).split()[0]
        values = {
            'format': 'kubevpn-build-operator-attestation-v1',
            'attestation': 'operator-supplied-not-cryptographically-verified',
            'built_at_utc': '2026-12-13T00:00:00Z',
            'build_checkout_revision': revision,
            'build_source_status_porcelain': 'empty',
            'build_source_diff': 'empty',
            'build_source_diff_cached': 'empty',
            'build_source_untracked_files': 'empty',
            'build_source_ignored_go_files': 'empty',
            'build_binary_path': str(self.binary),
            'build_binary_sha256': digest,
            'build_binary_revision': revision,
            'build_cli_version': 'v2.test',
        }
        values.update(overrides)
        self.build_log.write_text(''.join(f'{key}={value}\n' for key, value in values.items()))

    def run_prerequisites(self, extra_script='', process_pids='101,102', **build_overrides):
        self.write_build_log(**build_overrides)
        env = os.environ.copy()
        for name in ('SERVICE_URL', 'POD_URL', 'CLIENT_B_PAYLOAD_URL', 'PROXY_URL'):
            env.pop(name, None)
        env.update({
            'SERVICE_URL': 'http://service.invalid/payload',
            'POD_URL': 'http://pod.invalid/payload',
            'KUBE_CONTEXT': 'context.test',
            'PERF_KUBEVPN_PROCESS_PIDS': process_pids,
            'PERF_PROVENANCE_LOG': str(self.provenance_log),
            'PERF_BUILD_PROVENANCE_LOG': str(self.build_log),
            'PERF_KUBEVPN_VERSION': 'v2.test',
            'PERF_USER_DAEMON_VERSION': 'v2.test',
            'PERF_ROOT_DAEMON_VERSION': 'v2.test',
            'PERF_KUBEVPN_REVISION': self.git('rev-parse', 'HEAD'),
        })
        return subprocess.run(
            ['bash', '-euo', 'pipefail', '-c', self.script + '\n' + extra_script], cwd=self.repo, env=env,
            text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=10,
        )

    def test_operator_build_attestation_replaces_binary_version_execution(self):
        result = self.run_prerequisites()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse((self.repo / 'version-was-executed').exists())

    def test_build_time_ignored_go_attestation_is_mandatory_even_when_source_is_restored(self):
        result = self.run_prerequisites(build_source_ignored_go_files='pkg/ignored.go')
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('ignored', result.stdout + result.stderr)

    def test_build_time_binary_sha_and_revision_must_match_measured_binary(self):
        for label, overrides in (
            ('sha', {'build_binary_sha256': '0' * 64}),
            ('revision', {'build_binary_revision': '0' * 40}),
        ):
            with self.subTest(label=label):
                result = self.run_prerequisites(**overrides)
                self.assertNotEqual(result.returncode, 0)
    def test_scenario_provenance_rejects_binary_or_head_mutation_inside_conditional_caller(self):
        listeners = [subprocess.Popen(['sleep', '30']) for _ in range(2)]
        for listener in listeners:
            self.addCleanup(listener.wait)
            self.addCleanup(listener.kill)
        for label, mutation in (
            ('binary-sha', "printf '\\n# mutated after build attestation\\n' >>\"$PERF_MEASURED_BINARY\""),
            ('head-revision', "git commit --allow-empty -qm 'move HEAD after attestation'"),
        ):
            with self.subTest(label=label):
                self.provenance_log.unlink(missing_ok=True)
                result = self.run_prerequisites(
                    process_pids=','.join(str(listener.pid) for listener in listeners),
                    extra_script=(
                        mutation + "\nif ! record_scenario_provenance stability-test; then exit 1; fi\n"
                    ),
                )
                self.assertNotEqual(result.returncode, 0)
                self.assertNotIn(
                    'end_scenario=stability-test',
                    self.provenance_log.read_text() if self.provenance_log.exists() else '',
                )


class Task5RealScenarioRegressionTest(unittest.TestCase):
    def setUp(self):
        self.task5 = PLAN.read_text().split('### Task 5:', 1)[1].split('### Task 6:', 1)[0]
        self.scenarios = self.task5.split('- [ ] **Step 2:', 1)[1].split('- [ ] **Step 6:', 1)[0]

    def test_clean_checkout_and_operator_attested_build_identity_are_prerequisites(self):
        for required in (
            'git status --porcelain --untracked-files=all',
            "git ls-files --others --ignored --exclude-standard -- '*.go'",
            'PERF_BINARY_SHA256',
            'PERF_CHECKOUT_REVISION',
            'PERF_KUBEVPN_PROCESS_PIDS',
            'PERF_PROVENANCE_LOG',
            'PERF_BUILD_PROVENANCE_LOG',
            'PERF_USER_DAEMON_VERSION',
            'PERF_ROOT_DAEMON_VERSION',
            'build_source_ignored_go_files',
            'build_binary_sha256',
            'build_binary_revision',
            'operator-attestation',
            'ps -p',
            'shasum -a 256',
        ):
            self.assertIn(required, self.task5)
        for forbidden in (
            'make kubevpn', 'kubevpn quit', 'kubevpn version', 'PERF_VERSION_OUTPUT',
            '"$PERF_MEASURED_BINARY" version',
        ):
            self.assertNotIn(forbidden, self.task5)
        self.assertIn('not cryptographically verified', self.task5)
        self.assertIn('restored-source', self.task5)

    def test_all_seven_real_scenarios_record_process_evidence_before_running(self):
        expected_outputs = {
            '2026-12-12-real-cluster-port-forward-1.jsonl',
            '2026-12-12-real-cluster-port-forward-8.jsonl',
            '2026-12-12-real-cluster-pod-port-forward-1.jsonl',
            '2026-12-12-real-crossclient-port-forward-1.jsonl',
            '2026-12-12-real-proxy-out-cluster-connector-1.jsonl',
            '2026-12-12-real-proxy-out-host-egress-1.jsonl',
            '2026-12-12-real-cluster-ssh-1.jsonl',
        }
        outputs = set(re.findall(r'OUTPUT=docs/superpowers/specs/([^\s]+)', self.scenarios))
        self.assertEqual(outputs, expected_outputs)
        self.assertEqual(len(re.findall(r'^\s+hack/perf/real-matrix\.sh(?: \|\| return 1)?$', self.scenarios, re.MULTILINE)), 7)
        provenance_calls = re.findall(r'^\s*record_scenario_provenance\s+\S+', self.scenarios, re.MULTILINE)
        self.assertEqual(len(provenance_calls), 7)
        for assignment in (
            'RUNS=5', 'EXPECTED_PAYLOAD_BYTES=67108864', 'CLUSTER_CONTEXT="$KUBE_CONTEXT"',
            'RTT_MS="$PERF_RTT_MS"', 'PATH_LABEL="$PERF_PATH_LABEL"',
            'TLS="$PERF_TLS_STATE"', 'OBFUSCATION="$PERF_OBFUSCATION_STATE"',
        ):
            self.assertEqual(self.scenarios.count(assignment), 7, assignment)

    def run_scenario_steps(self, steps, extra_env=None, input_text='', fake_ps_commands=None):
        tempdir = tempfile.TemporaryDirectory(prefix='task5-scenario-test-')
        self.addCleanup(tempdir.cleanup)
        root = Path(tempdir.name)
        runner = root / 'hack/perf/real-matrix.sh'
        runner.parent.mkdir(parents=True)
        runner.write_text(textwrap.dedent('''\
            #!/usr/bin/env bash
            printf '%s|%s|%s\\n' "$SCENARIO" "$TRANSPORT" "$PATH_LABEL" >>"$RUNNER_CALLS"
        '''))
        runner.chmod(0o755)
        calls = root / 'calls'
        prefix = textwrap.dedent('''\
            refresh_path_metadata() {
              PERF_PATH_LABEL="$1"
              PERF_RTT_MS=1
              PERF_TLS_STATE="$OBSERVED_TLS_STATE"
              PERF_OBFUSCATION_STATE="$OBSERVED_OBFUSCATION_STATE"
              unset OBSERVED_TLS_STATE OBSERVED_OBFUSCATION_STATE
            }
            record_scenario_provenance() { :; }
            validate_proxy_provenance() { :; }
        ''')
        script = prefix + '\n' + '\n'.join(
            extract_task_bash_step(5, step) for step in steps
        ) + '\nprintf \'later-scenarios-reached\\n\'\n'
        env = os.environ.copy()
        if fake_ps_commands is not None:
            fakebin = root / 'bin'
            fakebin.mkdir()
            ps = fakebin / 'ps'
            ps.write_text(textwrap.dedent('''\
                #!/usr/bin/env bash
                count=0
                if [[ -f "$FAKE_PS_COUNT" ]]; then read -r count <"$FAKE_PS_COUNT"; fi
                count=$((count + 1))
                printf '%s\\n' "$count" >"$FAKE_PS_COUNT"
                if ((count == 1)); then printf '%s\\n' "$FAKE_PS_FIRST"; else printf '%s\\n' "$FAKE_PS_SECOND"; fi
            '''))
            ps.chmod(0o755)
            env['PATH'] = str(fakebin) + os.pathsep + env['PATH']
            env['FAKE_PS_COUNT'] = str(root / 'ps-count')
            env['FAKE_PS_FIRST'], env['FAKE_PS_SECOND'] = fake_ps_commands
        for name in (
            'SERVICE_URL', 'POD_URL', 'CLIENT_B_PAYLOAD_URL', 'PROXY_URL',
            'PROXY_LISTENER_PID', 'PERF_SSH_PATH_READY',
        ):
            env.pop(name, None)
        env.update({'KUBE_CONTEXT': 'context.test', 'RUNNER_CALLS': str(calls)})
        if extra_env:
            env.update(extra_env)
        result = subprocess.run(
            ['bash', '-euo', 'pipefail', '-c', script], cwd=root, env=env,
            input=input_text, text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=10,
        )
        return result, calls

    def test_missing_targets_skip_only_their_own_scenarios(self):
        result, calls = self.run_scenario_steps([2, 3, 4, 5])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('later-scenarios-reached', result.stdout)
        for scenario in ('service', 'pod', 'crossclient', 'proxy', 'ssh'):
            self.assertIn(scenario, result.stdout.lower())
        self.assertFalse(calls.exists() and calls.read_text())

    def test_pod_runs_and_later_steps_survive_unset_client_b(self):
        result, calls = self.run_scenario_steps([3, 4, 5], {
            'POD_URL': 'http://pod.invalid/payload',
            'POD_PORT_FORWARD_TLS': 'enabled',
            'POD_PORT_FORWARD_OBFUSCATION': 'disabled',
        })
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('later-scenarios-reached', result.stdout)
        self.assertIn('crossclient: NOT VERIFIED', result.stdout)
        self.assertEqual(
            calls.read_text().splitlines(),
            ['cluster|port-forward|pod-port-forward'],
        )

    def test_proxy_modes_require_checkpoint_distinct_live_pid_and_mode_arguments(self):
        proxy_step = self.task5.split('- [ ] **Step 4:', 1)[1].split('- [ ] **Step 5:', 1)[0]
        for required in (
            'OPERATOR CHECKPOINT', 'operator_confirmation', 'listener_observed_live',
            'PROXY_LISTENER_PID', 'kill -0', 'ps -p', 'proxy-out', '--egress',
            'PERF_LAST_PROXY_LISTENER_PID',
        ):
            self.assertIn(required, proxy_step + self.task5.split('- [ ] **Step 1:', 1)[1].split('- [ ] **Step 2:', 1)[0])
        self.assertIn('read -r', proxy_step)
        self.assertIn('validate_proxy_provenance', proxy_step)
        self.assertNotEqual(
            proxy_step.find('proxy-cluster-connector'),
            proxy_step.find('proxy-host-egress'),
        )

    def test_proxy_checkpoint_accepts_distinct_live_mode_proven_listeners(self):
        listeners = [subprocess.Popen(['sleep', '30']) for _ in range(2)]
        for listener in listeners:
            self.addCleanup(listener.wait)
            self.addCleanup(listener.kill)
        result, calls = self.run_scenario_steps([4], {
            'SERVICE_URL': 'http://service.invalid/payload',
            'PROXY_URL': 'http://proxy.invalid:1080',
            'PROXY_LISTENER_PID': str(listeners[0].pid),
            'PROXY_CLUSTER_TLS': 'enabled', 'PROXY_CLUSTER_OBFUSCATION': 'disabled',
            'PROXY_HOST_TLS': 'disabled', 'PROXY_HOST_OBFUSCATION': 'disabled',
        }, input_text=(
            f'cluster-connector\nhttp://proxy.invalid:1081\n{listeners[1].pid}\nhost-egress\n'
        ), fake_ps_commands=(
            '/tmp/kubevpn proxy-out --listen-socks 127.0.0.1:1080',
            '/tmp/kubevpn proxy-out --listen-socks 127.0.0.1:1081 --egress',
        ))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(calls.read_text().splitlines(), [
            'proxy-out|cluster-connector|proxy-cluster-connector',
            'proxy-out|host-egress|proxy-host-egress',
        ])

    def test_proxy_checkpoint_rejects_same_pid_relabelled_as_host_egress(self):
        listener = subprocess.Popen(['sleep', '30'])
        self.addCleanup(listener.wait)
        self.addCleanup(listener.kill)
        result, calls = self.run_scenario_steps([4], {
            'SERVICE_URL': 'http://service.invalid/payload',
            'PROXY_URL': 'http://proxy.invalid:1080',
            'PROXY_LISTENER_PID': str(listener.pid),
            'PROXY_CLUSTER_TLS': 'enabled', 'PROXY_CLUSTER_OBFUSCATION': 'disabled',
            'PROXY_HOST_TLS': 'disabled', 'PROXY_HOST_OBFUSCATION': 'disabled',
        }, input_text=(
            f'cluster-connector\nhttp://proxy.invalid:1080\n{listener.pid}\nhost-egress\n'
        ), fake_ps_commands=(
            '/tmp/kubevpn proxy-out --listen-socks 127.0.0.1:1080',
            '/tmp/kubevpn proxy-out --listen-socks 127.0.0.1:1080 --egress',
        ))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('refusing to relabel the same listener', result.stderr)
        self.assertIn('proxy-host-egress: NOT VERIFIED', result.stdout)
        self.assertEqual(
            calls.read_text().splitlines(),
            ['proxy-out|cluster-connector|proxy-cluster-connector'],
        )

    def test_no_daemon_cluster_or_listener_lifecycle_automation_remains(self):
        for forbidden in (
            'kubectl', 'create_perf_deployment', 'create_perf_service',
            'recover_created_resource', 'cleanup_perf_target', 'deleteByUID',
            'start_proxy_listener', 'stop_proxy_listener', 'PERF_RUN_ID',
        ):
            self.assertNotIn(forbidden, self.task5)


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
            if '--others' in sys.argv and '--ignored' in sys.argv:
                print(os.environ.get('IGNORED_UNTRACKED_PATHS', ''))
            elif '--others' in sys.argv:
                print(os.environ.get('UNTRACKED_PATHS', ''))
            sys.exit(0)
        '''))
        git.chmod(0o755)
        self.script = extract_task_bash_step(6, 3)

    def tearDown(self):
        self.tempdir.cleanup()

    def run_scope(self, changed_paths, untracked_paths=(), ignored_paths=(), errexit=True):
        env = os.environ.copy()
        env['PATH'] = str(self.fakebin) + os.pathsep + env['PATH']
        env['CHANGED_PATHS'] = '\n'.join(changed_paths)
        env['UNTRACKED_PATHS'] = '\n'.join(untracked_paths)
        env['IGNORED_UNTRACKED_PATHS'] = '\n'.join(ignored_paths)
        flags = '-euo' if errexit else '-uo'
        return subprocess.run(
            ['bash', flags, 'pipefail', '-c', self.script], cwd=self.root, env=env,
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

    def test_all_seven_real_jsonl_paths_are_allowed(self):
        result = self.run_scope([
            'docs/superpowers/specs/2026-12-12-real-cluster-port-forward-1.jsonl',
            'docs/superpowers/specs/2026-12-12-real-cluster-port-forward-8.jsonl',
            'docs/superpowers/specs/2026-12-12-real-cluster-pod-port-forward-1.jsonl',
            'docs/superpowers/specs/2026-12-12-real-crossclient-port-forward-1.jsonl',
            'docs/superpowers/specs/2026-12-12-real-proxy-out-cluster-connector-1.jsonl',
            'docs/superpowers/specs/2026-12-12-real-proxy-out-host-egress-1.jsonl',
            'docs/superpowers/specs/2026-12-12-real-cluster-ssh-1.jsonl',
        ])
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_untracked_unauthorized_path_is_rejected(self):
        path = 'cmd/kubevpn/cmds/untracked.go'
        result = self.run_scope([], untracked_paths=[path])
        self.assertNotEqual(result.returncode, 0)
        self.assertIn(path, result.stdout + result.stderr)

    def test_ignored_untracked_unauthorized_path_is_rejected(self):
        path = 'pkg/tunnel/ignored-unauthorized.go'
        result = self.run_scope([], ignored_paths=[path])
        self.assertNotEqual(result.returncode, 0)
        self.assertIn(path, result.stdout + result.stderr)

    def test_validation_failure_exits_nonzero_without_caller_errexit(self):
        path = 'pkg/tunnel/unauthorized.go'
        result = self.run_scope([path], errexit=False)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn(path, result.stdout + result.stderr)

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


if __name__ == '__main__':
    unittest.main(verbosity=2)
