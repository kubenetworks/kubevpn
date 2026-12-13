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
            'UNREGISTERED_CURL_PID', 'BASH_ENV',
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


class Task5RealScenarioRegressionTest(unittest.TestCase):
    def setUp(self):
        self.task5 = PLAN.read_text().split('### Task 5:', 1)[1].split('### Task 6:', 1)[0]
        self.scenarios = self.task5.split('- [ ] **Step 2:', 1)[1].split('- [ ] **Step 6:', 1)[0]

    def test_clean_checkout_and_binary_identity_are_explicit_prerequisites(self):
        for required in (
            'git status --porcelain --untracked-files=all',
            "git ls-files --others --ignored --exclude-standard -- '*.go'",
            'PERF_BINARY_SHA256',
            'PERF_CHECKOUT_REVISION',
            'PERF_KUBEVPN_PROCESS_PIDS',
            'PERF_PROVENANCE_LOG',
            'ps -p',
            'shasum -a 256',
        ):
            self.assertIn(required, self.task5)
        self.assertNotIn('make kubevpn', self.task5)
        self.assertNotIn('kubevpn quit', self.task5)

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
        self.assertEqual(len(re.findall(r'^\s+hack/perf/real-matrix\.sh$', self.scenarios, re.MULTILINE)), 7)
        provenance_calls = re.findall(r'^record_scenario_provenance\s+\S+', self.scenarios, re.MULTILINE)
        self.assertEqual(len(provenance_calls), 7)
        for assignment in (
            'RUNS=5', 'EXPECTED_PAYLOAD_BYTES=67108864', 'CLUSTER_CONTEXT="$KUBE_CONTEXT"',
            'RTT_MS="$PERF_RTT_MS"', 'PATH_LABEL="$PERF_PATH_LABEL"',
            'TLS="$PERF_TLS_STATE"', 'OBFUSCATION="$PERF_OBFUSCATION_STATE"',
        ):
            self.assertEqual(self.scenarios.count(assignment), 7, assignment)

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
            if '--others' in sys.argv:
                print(os.environ.get('UNTRACKED_PATHS', ''))
            sys.exit(0)
        '''))
        git.chmod(0o755)
        self.script = extract_task_bash_step(6, 3)

    def tearDown(self):
        self.tempdir.cleanup()

    def run_scope(self, changed_paths, untracked_paths=(), errexit=True):
        env = os.environ.copy()
        env['PATH'] = str(self.fakebin) + os.pathsep + env['PATH']
        env['CHANGED_PATHS'] = '\n'.join(changed_paths)
        env['UNTRACKED_PATHS'] = '\n'.join(untracked_paths)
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
