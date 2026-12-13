#!/usr/bin/env python3
"""Synthetic regressions for the relay-buffer A/B experiment tooling."""

import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import textwrap
import unittest


REPO = Path(__file__).resolve().parents[2]
SELECTOR = REPO / "hack/perf/relay_buffer_select.py"
RUNNER = REPO / "hack/perf/relay_buffer_ab.sh"
ACCEPTED_FIXTURE_BLOB = "f3d5bfab6865cd9aebdeff88b0ebb2869a7b5399"
SOURCE_REVISION = "a" * 40
CANDIDATES = (16, 64, 128, 256, 512)
THROUGHPUT_SCENARIOS = tuple(
    f"{mode}/{protocol}/flows={flows}"
    for mode in ("host-egress", "cluster-connector")
    for protocol in ("socks5", "http-connect")
    for flows in (1, 8)
)
CONNECT_SCENARIOS = tuple(
    f"{mode}/{protocol}"
    for mode in ("host-egress", "cluster-connector")
    for protocol in ("socks5", "http-connect")
)


def result_rows(size, variant, pair, primary=None):
    rows = {}
    for scenario in THROUGHPUT_SCENARIOS:
        name = f"BenchmarkRelayBufferThroughput/{scenario}"
        mbps = 100.0
        if scenario == "host-egress/socks5/flows=1":
            control, candidate = (primary or {}).get(size, (100.0, 120.0))
            mbps = control if variant == "control" else candidate
        rows[name] = {
            "iterations": 1000,
            "ns": 1000.0,
            "MBps": mbps,
            "B": 1024.0,
            "allocs": 10.0,
        }
    for scenario in CONNECT_SCENARIOS:
        name = f"BenchmarkRelayBufferConnect/{scenario}"
        rows[name] = {
            "iterations": 200,
            "ns": 1000.0,
            "MBps": 1.0,
            "p95": 90.0,
            "p99": 100.0,
            "B": 1024.0,
            "allocs": 10.0,
        }
    return rows


def format_row(name, metrics):
    fields = [f"{name}-8"]
    if "iterations" in metrics:
        fields.append(str(metrics["iterations"]))
    if "ns" in metrics:
        fields.append(f"{metrics['ns']} ns/op")
    if "MBps" in metrics:
        fields.append(f"{metrics['MBps']} MB/s")
    if "p95" in metrics:
        fields.append(f"{metrics['p95']} request-p95-us")
    if "p99" in metrics:
        fields.append(f"{metrics['p99']} request-p99-us")
    if "B" in metrics:
        fields.append(f"{metrics['B']} B/op")
    if "allocs" in metrics:
        fields.append(f"{metrics['allocs']} allocs/op")
    return " ".join(fields)


def write_matrix(root, pairs=5, primary=None, mutate=None):
    for size in CANDIDATES:
        directory = root / str(size)
        directory.mkdir(parents=True)
        for pair in range(1, pairs + 1):
            for variant in ("control", "candidate"):
                rows = result_rows(size, variant, pair, primary)
                time_formats = {name: "darwin" for name in rows if "Throughput" in name}
                cpu_scale = 1.0
                if mutate:
                    mutation = mutate(size, pair, variant, rows) or {}
                    cpu_scale = mutation.get("cpu_scale", cpu_scale)
                    time_formats.update(mutation.get("time_formats", {}))
                lines = [
                    f"source_git_revision={SOURCE_REVISION}",
                    "fixture_path=pkg/localproxy/relay_bench_test.go",
                    f"fixture_git_blob={ACCEPTED_FIXTURE_BLOB}",
                ]
                lines.extend(format_row(name, metrics) for name, metrics in rows.items())
                (directory / f"{variant}-{pair}.txt").write_text("\n".join(lines) + "\n")
                for index, scenario in enumerate(THROUGHPUT_SCENARIOS, 1):
                    name = f"BenchmarkRelayBufferThroughput/{scenario}"
                    if name not in rows:
                        continue
                    time_path = directory / f"{variant}-{pair}-throughput-{index}.time.txt"
                    if time_formats[name] == "missing":
                        continue
                    if time_formats[name] == "posix":
                        time_path.write_text(
                            f"real {cpu_scale:.6f}\n"
                            f"user {0.6 * cpu_scale:.6f}\n"
                            f"sys {0.4 * cpu_scale:.6f}\n"
                        )
                    else:
                        time_path.write_text(
                            f"{cpu_scale:.6f} real {0.6 * cpu_scale:.6f} user "
                            f"{0.4 * cpu_scale:.6f} sys\n"
                        )


class RelayBufferSelectorRegressionTest(unittest.TestCase):
    def setUp(self):
        self.tempdir = tempfile.TemporaryDirectory(prefix="relay-buffer-selector-")
        self.root = Path(self.tempdir.name)
        self.results = self.root / "results"
        self.results.mkdir()
        self.fakebin = self.root / "bin"
        self.fakebin.mkdir()
        self.benchstat_log = self.root / "benchstat.jsonl"
        benchstat = self.fakebin / "benchstat"
        benchstat.write_text(textwrap.dedent('''\
            #!/usr/bin/env python3
            import json
            import os
            from pathlib import Path
            import sys

            counts = [
                sum(line.startswith("Benchmark") for line in Path(path).read_text().splitlines())
                for path in sys.argv[1:]
            ]
            with open(os.environ["FAKE_BENCHSTAT_LOG"], "a") as stream:
                stream.write(json.dumps(counts) + "\\n")
            print("RelayBufferThroughput/host-egress/socks5/flows=1  +20.00%  p=0.001")
        '''))
        benchstat.chmod(0o755)
        self.old_path = os.environ["PATH"]
        os.environ["PATH"] = str(self.fakebin) + os.pathsep + self.old_path
        os.environ["FAKE_BENCHSTAT_LOG"] = str(self.benchstat_log)

    def tearDown(self):
        os.environ["PATH"] = self.old_path
        os.environ.pop("FAKE_BENCHSTAT_LOG", None)
        self.tempdir.cleanup()

    def run_selector(self):
        return subprocess.run(
            ["python3", str(SELECTOR), str(self.results)],
            cwd=REPO,
            text=True,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            timeout=15,
        )

    def test_complete_evidence_finds_normalized_benchstat_primary_p_value(self):
        write_matrix(self.results)
        result = self.run_selector()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("SELECTED_BUFFER_KIB=16", result.stdout)

    def assert_incomplete_evidence(self, mutate, expected_error):
        if self.results.exists():
            shutil.rmtree(self.results)
        self.results.mkdir()
        write_matrix(self.results, mutate=mutate)
        result = self.run_selector()
        self.assertNotEqual(result.returncode, 0, result.stdout)
        self.assertIn(expected_error, result.stderr)
        self.assertNotIn("SELECTED_BUFFER_KIB=", result.stdout)

    def test_missing_throughput_and_connect_benchmarks_fail_closed(self):
        cases = (
            ("BenchmarkRelayBufferThroughput/cluster-connector/http-connect/flows=8", "throughput"),
            ("BenchmarkRelayBufferConnect/host-egress/socks5", "connect"),
        )
        for name, label in cases:
            with self.subTest(benchmark=name):
                def mutate(size, pair, variant, rows, name=name):
                    if size == 16 and pair == 1 and variant == "control":
                        rows.pop(name)
                self.assert_incomplete_evidence(mutate, "missing benchmark")

    def test_missing_required_secondary_metrics_fail_closed(self):
        connect = "BenchmarkRelayBufferConnect/host-egress/socks5"
        throughput = "BenchmarkRelayBufferThroughput/host-egress/http-connect/flows=8"
        cases = (
            (connect, "p99"),
            (connect, "p95"),
            (connect, "B"),
            (connect, "allocs"),
            (connect, "ns"),
            (throughput, "MBps"),
            (throughput, "B"),
            (throughput, "allocs"),
            (throughput, "ns"),
            (throughput, "iterations"),
        )
        for name, metric in cases:
            with self.subTest(benchmark=name, metric=metric):
                def mutate(size, pair, variant, rows, name=name, metric=metric):
                    if size == 16 and pair == 2 and variant == "candidate":
                        rows[name].pop(metric)
                self.assert_incomplete_evidence(mutate, f"missing metric {metric}")

    def test_missing_cpu_time_evidence_fails_closed(self):
        name = "BenchmarkRelayBufferThroughput/host-egress/socks5/flows=1"
        def mutate(size, pair, variant, rows):
            if size == 16 and pair == 1 and variant == "control":
                return {"time_formats": {name: "missing"}}
        self.assert_incomplete_evidence(mutate, "CPU time")

    def test_posix_time_output_is_a_supported_portable_fallback(self):
        formats = {
            f"BenchmarkRelayBufferThroughput/{scenario}": "posix"
            for scenario in THROUGHPUT_SCENARIOS
        }
        write_matrix(self.results, mutate=lambda *_args: {"time_formats": formats})
        result = self.run_selector()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("SELECTED_BUFFER_KIB=16", result.stdout)

    def test_selector_reruns_rebuild_identical_aggregates_and_sample_counts(self):
        write_matrix(self.results)
        first = self.run_selector()
        self.assertEqual(first.returncode, 0, first.stderr)
        aggregates = {
            path: path.read_bytes()
            for path in self.results.glob("*/*.txt")
            if path.stem in ("control", "candidate")
        }
        second = self.run_selector()
        self.assertEqual(second.returncode, 0, second.stderr)
        self.assertEqual(second.stdout, first.stdout)
        for path, content in aggregates.items():
            self.assertEqual(path.read_bytes(), content, path)
        observations = [json.loads(line) for line in self.benchstat_log.read_text().splitlines()]
        self.assertEqual(len(observations), 2 * len(CANDIDATES))
        self.assertTrue(all(counts == [60, 60] for counts in observations), observations)

    def test_supplemental_pair_affects_medians_and_benchstat(self):
        connect = "BenchmarkRelayBufferConnect/host-egress/socks5"
        def mutate(size, pair, variant, rows):
            if size != 16:
                return
            values = {1: 90.0, 2: 90.0, 3: 110.0, 4: 110.0, 5: 110.0}
            if pair <= 5:
                rows[connect]["p99"] = values[pair]
            else:
                rows[connect]["p99"] = 90.0 if variant == "control" else 200.0
        write_matrix(self.results, pairs=6, mutate=mutate)
        result = self.run_selector()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("p99 median 10.00%", result.stdout)
        first_candidate_observation = json.loads(self.benchstat_log.read_text().splitlines()[0])
        self.assertEqual(first_candidate_observation, [72, 72])

    def test_supplemental_pair_affects_direction_gate(self):
        primary = "BenchmarkRelayBufferThroughput/host-egress/socks5/flows=1"
        def mutate(size, pair, variant, rows):
            if size == 16 and pair >= 5 and variant == "candidate":
                rows[primary]["MBps"] = 50.0
        write_matrix(self.results, pairs=6, mutate=mutate)
        result = self.run_selector()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("only 4/6 pairs improved", result.stdout)

    def test_at_least_five_matched_pairs_are_required(self):
        write_matrix(self.results, pairs=4)
        result = self.run_selector()
        self.assertNotEqual(result.returncode, 0, result.stdout)
        self.assertIn("at least five matched pairs", result.stderr)
        self.assertNotIn("SELECTED_BUFFER_KIB=", result.stdout)

    def test_unmatched_supplemental_pair_is_rejected(self):
        write_matrix(self.results, pairs=6)
        (self.results / "16" / "candidate-6.txt").unlink()
        result = self.run_selector()
        self.assertNotEqual(result.returncode, 0, result.stdout)
        self.assertIn("matched pairs", result.stderr)
        self.assertNotIn("SELECTED_BUFFER_KIB=", result.stdout)

    def test_near_best_selection_uses_absolute_median_throughput(self):
        write_matrix(self.results, primary={
            16: (100.0, 112.0),
            64: (200.0, 228.0),
            128: (100.0, 100.0),
            256: (100.0, 100.0),
            512: (100.0, 100.0),
        })
        result = self.run_selector()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("PASS candidate=16KiB", result.stdout)
        self.assertIn("PASS candidate=64KiB", result.stdout)
        self.assertIn("SELECTED_BUFFER_KIB=64", result.stdout)

    def test_cpu_per_byte_regression_above_five_percent_rejects_candidates(self):
        write_matrix(
            self.results,
            mutate=lambda _size, _pair, variant, _rows: {
                "cpu_scale": 1.10 if variant == "candidate" else 1.0,
            },
        )
        result = self.run_selector()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("CPUByte median 10.00%", result.stdout)
        self.assertNotIn("PASS candidate=", result.stdout)
        self.assertIn("SELECTED_BUFFER_KIB=0", result.stdout)

    def test_cpu_per_byte_regression_at_five_percent_is_allowed(self):
        write_matrix(
            self.results,
            mutate=lambda _size, _pair, variant, _rows: {
                "cpu_scale": 1.05 if variant == "candidate" else 1.0,
            },
        )
        result = self.run_selector()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("SELECTED_BUFFER_KIB=16", result.stdout)

    def test_provenance_change_within_or_across_candidates_is_rejected(self):
        for label, size, pair in (("within", 16, 2), ("across", 64, 1)):
            with self.subTest(change=label):
                if self.results.exists():
                    shutil.rmtree(self.results)
                self.results.mkdir()
                write_matrix(self.results)
                paths = sorted((self.results / str(size)).glob(f"*-{pair}.txt"))
                if label == "across":
                    paths = sorted((self.results / str(size)).glob("*-[0-9].txt"))
                for path in paths:
                    path.write_text(path.read_text().replace(SOURCE_REVISION, "b" * 40))
                result = self.run_selector()
                self.assertNotEqual(result.returncode, 0, result.stdout)
                self.assertIn("provenance", result.stderr)
                self.assertNotIn("SELECTED_BUFFER_KIB=", result.stdout)

    def test_missing_or_wrong_accepted_fixture_header_is_rejected(self):
        for label, old, new in (
            ("missing", f"fixture_git_blob={ACCEPTED_FIXTURE_BLOB}\n", ""),
            ("wrong", ACCEPTED_FIXTURE_BLOB, "f" * 40),
        ):
            with self.subTest(change=label):
                if self.results.exists():
                    shutil.rmtree(self.results)
                self.results.mkdir()
                write_matrix(self.results)
                path = self.results / "16" / "control-1.txt"
                path.write_text(path.read_text().replace(old, new))
                result = self.run_selector()
                self.assertNotEqual(result.returncode, 0, result.stdout)
                self.assertIn("provenance", result.stderr)
                self.assertNotIn("SELECTED_BUFFER_KIB=", result.stdout)


class RelayBufferRunnerRegressionTest(unittest.TestCase):
    def setUp(self):
        self.tempdir = tempfile.TemporaryDirectory(prefix="relay-buffer-runner-")
        self.root = Path(self.tempdir.name)
        self.fakebin = self.root / "bin"
        self.fakebin.mkdir()
        self.environment = os.environ.copy()
        self.environment.update({
            "PATH": str(self.fakebin) + os.pathsep + self.environment["PATH"],
            "RELAY_BUFFER_ROOT": str(self.root / "raw"),
            "RELAY_BUFFER_SELECTION": str(self.root / "selection.txt"),
            "RELAY_BUFFER_SELECTED": str(self.root / "selected.txt"),
            "RELAY_BUFFER_TIME_WAIT_TIMEOUT": "1",
        })
        benchstat = self.fakebin / "benchstat"
        benchstat.write_text("#!/usr/bin/env bash\nexit 0\n")
        benchstat.chmod(0o755)

    def tearDown(self):
        self.tempdir.cleanup()

    def run_runner(self):
        return subprocess.run(
            [str(RUNNER)], cwd=REPO, env=self.environment,
            text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=15,
        )

    def install_fake_git(self, change_after=None):
        git = self.fakebin / "git"
        git.write_text(textwrap.dedent(f'''\
            #!/usr/bin/env python3
            import os
            from pathlib import Path
            import sys

            if sys.argv[1:] == ["rev-parse", "HEAD"]:
                count_path = Path(os.environ["FAKE_GIT_COUNT"])
                count = int(count_path.read_text()) if count_path.exists() else 0
                count += 1
                count_path.write_text(str(count))
                revision = "b" * 40 if {change_after!r} is not None and count > {change_after!r} else "a" * 40
                print(revision)
            elif sys.argv[1:] == ["hash-object", "pkg/localproxy/relay_bench_test.go"]:
                print("{ACCEPTED_FIXTURE_BLOB}")
            else:
                raise SystemExit(f"unexpected git arguments: {{sys.argv[1:]}}")
        '''))
        git.chmod(0o755)
        self.environment["FAKE_GIT_COUNT"] = str(self.root / "git-count")

    def test_failed_rerun_deletes_stale_selection_before_benchmark(self):
        script = RUNNER.read_text()
        self.assertIn("RELAY_BUFFER_ROOT", script)
        self.assertIn("RELAY_BUFFER_SELECTION", script)
        self.assertIn("RELAY_BUFFER_SELECTED", script)
        (self.root / "raw").mkdir()
        (self.root / "raw" / "stale.txt").write_text("stale")
        selection = Path(self.environment["RELAY_BUFFER_SELECTION"])
        selected = Path(self.environment["RELAY_BUFFER_SELECTED"])
        selection.write_text("SELECTED_BUFFER_KIB=512\n")
        selected.write_text("512\n")
        go = self.fakebin / "go"
        go.write_text("#!/usr/bin/env bash\nexit 1\n")
        go.chmod(0o755)
        result = self.run_runner()
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse(selection.exists())
        self.assertFalse(selected.exists())
        self.assertFalse((self.root / "raw" / "stale.txt").exists())
        result_set = self.root / "raw" / "16" / "control-1.txt"
        self.assertIn("source_git_revision=", result_set.read_text())
        self.assertIn(f"fixture_git_blob={ACCEPTED_FIXTURE_BLOB}", result_set.read_text())

    def test_mid_matrix_source_revision_change_aborts_without_selection(self):
        script = RUNNER.read_text()
        self.assertIn("RELAY_BUFFER_ROOT", script)
        self.install_fake_git(change_after=3)
        go = self.fakebin / "go"
        go.write_text("#!/usr/bin/env bash\nprintf 'synthetic benchmark output\\n'\n")
        go.chmod(0o755)
        result = self.run_runner()
        self.assertNotEqual(result.returncode, 0, result.stdout)
        self.assertIn("mid-matrix", result.stderr)
        self.assertFalse(Path(self.environment["RELAY_BUFFER_SELECTION"]).exists())

    def test_runner_separates_phases_and_bounds_every_connect_wait(self):
        script = RUNNER.read_text()
        for marker in ("run_matrix() {", "run_connect() {", "wait_for_time_wait() {"):
            self.assertIn(marker, script)
        matrix = script.split("run_matrix() {", 1)[1].split("\n}", 1)[0]
        self.assertLess(matrix.find("run_throughput"), matrix.find("run_connect"))
        self.assertNotIn("run_throughput", matrix[matrix.find("run_connect"):])
        connect = script.split("run_connect() {", 1)[1].split("\n}", 1)[0]
        self.assertIn("wait_for_time_wait", connect)
        wait = script.split("wait_for_time_wait() {", 1)[1].split("\n}", 1)[0]
        self.assertIn("deadline", wait)
        self.assertIn("TIME_WAIT", wait)
        self.assertIn("sleep", wait)
        self.assertIn("RELAY_BUFFER_TIME_WAIT_TIMEOUT", script)

    def test_runner_times_each_throughput_scenario_with_portable_fallback(self):
        script = RUNNER.read_text()
        self.assertIn("run_throughput() {", script)
        throughput = script.split("run_throughput() {", 1)[1].split("\n}", 1)[0]
        self.assertIn("throughput_scenarios", throughput)
        self.assertIn("throughput-${index}.time.txt", throughput)
        self.assertIn("/usr/bin/time", script)
        self.assertIn("-l", script)
        self.assertIn("-p", script)
        self.assertIn("run_timed", throughput)
        timed = script.split("run_timed() {", 1)[1].split("\n}", 1)[0]
        self.assertIn("verify_provenance", timed)


if __name__ == "__main__":
    unittest.main(verbosity=2)
