#!/usr/bin/env python3
"""Synthetic regressions for the relay-buffer A/B experiment tooling."""

import json
import os
from pathlib import Path
import shutil
import shlex
import subprocess
import tempfile
import textwrap
import unittest


REPO = Path(__file__).resolve().parents[2]
SELECTOR = REPO / "hack/perf/relay_buffer_select.py"
RUNNER = REPO / "hack/perf/relay_buffer_ab.sh"
PLAN = REPO / "docs/superpowers/plans/2026-12-13-localproxy-relay-buffer.md"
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


def result_set_order():
    ordered = []
    for candidate in CANDIDATES:
        for pair in range(1, 6):
            arms = (("control", 32), ("candidate", candidate))
            if pair % 2 == 0:
                arms = tuple(reversed(arms))
            ordered.extend((candidate, pair, variant, size) for variant, size in arms)
    return ordered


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
            override = os.environ.get("FAKE_BENCHSTAT_OUTPUT")
            if override:
                print(Path(override).read_text(), end="")
            else:
                print("                                      │    MB/s    │")
                print("RelayBufferThroughput/host-egress/socks5/flows=1-8  +20.00%  (p=0.001 n=5)")
        '''))
        benchstat.chmod(0o755)
        self.old_path = os.environ["PATH"]
        os.environ["PATH"] = str(self.fakebin) + os.pathsep + self.old_path
        os.environ["FAKE_BENCHSTAT_LOG"] = str(self.benchstat_log)

    def tearDown(self):
        os.environ["PATH"] = self.old_path
        os.environ.pop("FAKE_BENCHSTAT_LOG", None)
        os.environ.pop("FAKE_BENCHSTAT_OUTPUT", None)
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

    def test_benchstat_significance_uses_only_the_primary_mbps_table_row(self):
        primary = "RelayBufferThroughput/host-egress/socks5/flows=1-8"
        for label, sec_p, mbps_p, expected in (
            ("significant_sec_op_only", "0.001", "0.200", "SELECTED_BUFFER_KIB=0"),
            ("significant_mbps_only", "0.200", "0.001", "SELECTED_BUFFER_KIB=16"),
        ):
            with self.subTest(case=label):
                if self.results.exists():
                    shutil.rmtree(self.results)
                self.results.mkdir()
                write_matrix(self.results)
                output = self.root / f"benchstat-{label}.txt"
                output.write_text(textwrap.dedent(f'''\
                    name                                  old sec/op     new sec/op     delta
                    {primary}  1.000µ ± 1%   0.800µ ± 1%  -20.00% (p={sec_p} n=5)

                    name                                  old MB/s       new MB/s       delta
                    {primary}    100.0 ± 1%     120.0 ± 1%  +20.00% (p={mbps_p} n=5)

                    name                                  old B/op       new B/op       delta
                    {primary}    1024 ± 0%       1024 ± 0%     ~ (p=1.000 n=5)
                '''))
                os.environ["FAKE_BENCHSTAT_OUTPUT"] = str(output)
                result = self.run_selector()
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIn(expected, result.stdout)
                if mbps_p == "0.200":
                    self.assertIn("benchstat p=0.2 >= 0.05", result.stdout)
                    self.assertNotIn("PASS candidate=", result.stdout)
                else:
                    self.assertIn("PASS candidate=16KiB", result.stdout)

    def test_benchstat_significance_uses_primary_real_bps_table_row(self):
        primary = "RelayBufferThroughput/host-egress/socks5/flows=1-10"
        for label, sec_p, bps_p, other_p, expected in (
            ("significant_bps_only", "0.200", "0.008", "0.200", "SELECTED_BUFFER_KIB=16"),
            ("significant_other_tables_only", "0.001", "0.200", "0.001", "SELECTED_BUFFER_KIB=0"),
        ):
            with self.subTest(case=label):
                if self.results.exists():
                    shutil.rmtree(self.results)
                self.results.mkdir()
                write_matrix(self.results)
                output = self.root / f"benchstat-{label}.txt"
                output.write_text(textwrap.dedent(f'''\
                                                                │ control.txt │ candidate.txt │
                                                                │    sec/op     │ sec/op vs base │
                    {primary}  10.32µ ± ∞ ¹  15.88µ ± ∞ ¹  +53.91% (p={sec_p} n=5)

                                                                │ control.txt │ candidate.txt │
                                                                │      B/s      │   B/s vs base  │
                    {primary}  2.958Gi ± ∞ ¹  1.922Gi ± ∞ ¹  -35.03% (p={bps_p} n=5)

                                                                │ control.txt │ candidate.txt │
                                                                │     B/op      │  B/op vs base  │
                    {primary}    0.000 ± ∞ ¹    0.000 ± ∞ ¹    ~ (p={other_p} n=5)

                                                                │ control.txt │ candidate.txt │
                                                                │  allocs/op    │ allocs/op vs base │
                    {primary}    0.000 ± ∞ ¹    0.000 ± ∞ ¹    ~ (p={other_p} n=5)
                '''))
                os.environ["FAKE_BENCHSTAT_OUTPUT"] = str(output)
                result = self.run_selector()
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIn(expected, result.stdout)
                if bps_p == "0.200":
                    self.assertIn("benchstat p=0.2 >= 0.05", result.stdout)
                    self.assertNotIn("PASS candidate=", result.stdout)
                else:
                    self.assertIn("PASS candidate=16KiB", result.stdout)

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

    def test_every_connect_row_requires_exactly_200_iterations(self):
        for index, scenario in enumerate(CONNECT_SCENARIOS):
            name = f"BenchmarkRelayBufferConnect/{scenario}"
            with self.subTest(benchmark=name):
                variant = "control" if index % 2 == 0 else "candidate"
                def mutate(size, pair, current_variant, rows, name=name, variant=variant):
                    if size == 16 and pair == 1 and current_variant == variant:
                        rows[name]["iterations"] = 10
                self.assert_incomplete_evidence(mutate, "expected 200 iterations")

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

    def test_zero_padded_duplicate_pair_aliases_are_rejected(self):
        write_matrix(self.results, pairs=6)
        for variant in ("control", "candidate"):
            source = self.results / "16" / f"{variant}-6.txt"
            shutil.copyfile(source, source.with_name(f"{variant}-06.txt"))
        result = self.run_selector()
        self.assertNotEqual(result.returncode, 0, result.stdout)
        self.assertIn("duplicate pair alias", result.stderr)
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

    def test_zero_primary_control_median_is_invalid_evidence(self):
        primary = "BenchmarkRelayBufferThroughput/host-egress/socks5/flows=1"
        def mutate(size, pair, variant, rows):
            if size == 16 and variant == "control":
                rows[primary]["MBps"] = 0.0
        self.assert_incomplete_evidence(mutate, "non-positive benchmark byte count")

    def test_non_throughput_zero_to_positive_medians_are_rejected(self):
        connect = "BenchmarkRelayBufferConnect/host-egress/socks5"
        for metric in ("CPUByte", "p99", "B", "allocs"):
            with self.subTest(metric=metric):
                if self.results.exists():
                    shutil.rmtree(self.results)
                self.results.mkdir()
                def mutate(size, pair, variant, rows, metric=metric):
                    if metric == "CPUByte":
                        return {"cpu_scale": 0.0 if variant == "control" else 1.0}
                    rows[connect][metric] = 0.0 if variant == "control" else 1.0
                write_matrix(self.results, mutate=mutate)
                result = self.run_selector()
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIn(f"{metric} median regression from zero to positive", result.stdout)
                self.assertNotIn("PASS candidate=", result.stdout)
                self.assertIn("SELECTED_BUFFER_KIB=0", result.stdout)

    def test_non_throughput_zero_to_zero_medians_are_allowed(self):
        connect = "BenchmarkRelayBufferConnect/host-egress/socks5"
        for metric in ("CPUByte", "p99", "B", "allocs"):
            with self.subTest(metric=metric):
                if self.results.exists():
                    shutil.rmtree(self.results)
                self.results.mkdir()
                def mutate(size, pair, variant, rows, metric=metric):
                    if metric == "CPUByte":
                        return {"cpu_scale": 0.0}
                    rows[connect][metric] = 0.0
                write_matrix(self.results, mutate=mutate)
                result = self.run_selector()
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertNotIn(f"{metric} median regression from zero", result.stdout)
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


class RelayBufferArchiveRegressionTest(unittest.TestCase):
    def test_task3_archive_includes_all_evidence_files_but_no_aggregates_or_directories(self):
        with tempfile.TemporaryDirectory(prefix="relay-buffer-archive-") as tempdir:
            workspace = Path(tempdir)
            root = workspace / ".superpowers/relay-buffer"
            evidence = {
                "provenance.txt": "source_git_revision=archive-provenance\n",
                "timewait.log": "candidate=16 variant=control pair=1 time_wait=0\n",
                "16/control-1.txt": "control result set\n",
                "16/candidate-1.txt": "candidate result set\n",
                "16/control-1-throughput-1.time.txt": "0.00 real 0.00 user 0.00 sys\n",
                "16/control-1-connect.time.txt": "real 0.00\nuser 0.00\nsys 0.00\n",
                "16/scenario-metadata.json": '{"scenario":"flows=1"}\n',
                "16/nested/notes.md": "supplemental evidence\n",
            }
            for relative, content in evidence.items():
                path = root / relative
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_text(content)
            (root / "16/control.txt").write_text("generated control aggregate\n")
            (root / "16/candidate.txt").write_text("generated candidate aggregate\n")
            (root / "16/empty-directory").mkdir()
            output = workspace / "docs/superpowers/specs/2026-12-13-localproxy-relay-buffer-raw.txt"
            output.parent.mkdir(parents=True)

            plan = PLAN.read_text()
            marker = "python3 - <<'PY'\nfrom pathlib import Path\nroot = Path('.superpowers/relay-buffer')"
            start = plan.index(marker) + len("python3 - <<'PY'\n")
            end = plan.index("\nPY", start)
            result = subprocess.run(
                ["python3", "-"], input=plan[start:end], cwd=workspace,
                text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=5,
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            archive = output.read_text()
            headers = [line for line in archive.splitlines() if line.startswith("===== ")]
            self.assertEqual(headers, [f"===== {name} =====" for name in sorted(evidence)])
            for content in evidence.values():
                self.assertIn(content, archive)
            self.assertNotIn("generated control aggregate", archive)
            self.assertNotIn("generated candidate aggregate", archive)
            self.assertNotIn("empty-directory", archive)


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
        benchstat.write_text(textwrap.dedent('''\
            #!/usr/bin/env bash
            printf '                                      │    MB/s    │\\n'
            printf 'RelayBufferThroughput/host-egress/socks5/flows=1-8  +20.00%%  (p=0.001 n=5)\\n'
        '''))
        benchstat.chmod(0o755)

    def tearDown(self):
        self.tempdir.cleanup()

    def run_runner(self, timeout=15):
        return subprocess.run(
            [str(RUNNER)], cwd=REPO, env=self.environment,
            text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=timeout,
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

    def install_fake_workload(self):
        git = self.fakebin / "git"
        git.write_text(textwrap.dedent(f'''\
            #!/usr/bin/env bash
            set -euo pipefail
            case "$*" in
              'rev-parse HEAD') printf '%s\\n' '{"a" * 40}' ;;
              'hash-object pkg/localproxy/relay_bench_test.go') printf '%s\\n' '{ACCEPTED_FIXTURE_BLOB}' ;;
              *) printf 'unexpected git arguments: %s\\n' "$*" >&2; exit 2 ;;
            esac
        '''))
        git.chmod(0o755)

        go = self.fakebin / "go"
        go.write_text(textwrap.dedent('''\
            #!/usr/bin/env bash
            set -euo pipefail
            benchmark=
            benchtime=
            while (($#)); do
              case "$1" in
                -bench) benchmark=$2; shift 2 ;;
                -benchtime=*) benchtime=${1#*=}; shift ;;
                *) shift ;;
              esac
            done
            time_command=$(ps -o command= -p "$PPID")
            wait_line=
            if [[ $benchmark == '^BenchmarkRelayBufferConnect$' ]]; then
              while IFS= read -r line; do wait_line=$line; done <"$RELAY_BUFFER_ROOT/timewait.log"
            fi
            printf '%s\\t%s\\t%s\\t%s\\t%s\\n' \
              "$KUBEVPN_BENCH_RELAY_BUFFER_SIZE" "$benchmark" "$benchtime" \
              "$time_command" "$wait_line" >>"$FAKE_GO_LOG"
            if [[ $benchmark == *BenchmarkRelayBufferThroughput/* ]]; then
              scenario=${benchmark#^BenchmarkRelayBufferThroughput/}
              scenario=${scenario%$}
              mbps=100
              if [[ $scenario == 'host-egress/socks5/flows=1' && $KUBEVPN_BENCH_RELAY_BUFFER_SIZE != 32 ]]; then
                mbps=120
              fi
              printf 'BenchmarkRelayBufferThroughput/%s-8 1000 1000.0 ns/op %s.0 MB/s 1024.0 B/op 10.0 allocs/op\\n' \
                "$scenario" "$mbps"
            elif [[ $benchmark == '^BenchmarkRelayBufferConnect$' ]]; then
              for scenario in \
                host-egress/socks5 host-egress/http-connect \
                cluster-connector/socks5 cluster-connector/http-connect; do
                printf 'BenchmarkRelayBufferConnect/%s-8 200 1000.0 ns/op 1.0 MB/s 90.0 request-p95-us 100.0 request-p99-us 1024.0 B/op 10.0 allocs/op\\n' \
                  "$scenario"
              done
            else
              printf 'unexpected benchmark: %s\\n' "$benchmark" >&2
              exit 2
            fi
        '''))
        go.chmod(0o755)

        netstat = self.fakebin / "netstat"
        netstat.write_text(textwrap.dedent('''\
            #!/usr/bin/env bash
            set -euo pipefail
            printf 'poll\\n' >>"$FAKE_NETSTAT_LOG"
        '''))
        netstat.chmod(0o755)
        self.environment["FAKE_GO_LOG"] = str(self.root / "go-events.tsv")
        self.environment["FAKE_NETSTAT_LOG"] = str(self.root / "netstat-events.txt")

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

    def test_runner_behavior_preserves_phases_waits_and_scenario_time_sidecars(self):
        self.install_fake_workload()
        result = self.run_runner(timeout=30)
        self.assertEqual(result.returncode, 0, result.stderr)
        raw = Path(self.environment["RELAY_BUFFER_ROOT"])
        events = []
        for line in Path(self.environment["FAKE_GO_LOG"]).read_text().splitlines():
            size, benchmark, benchtime, time_command, wait_line = line.split("\t", 4)
            events.append({
                "size": size,
                "benchmark": benchmark,
                "benchtime": benchtime,
                "time_command": time_command,
                "wait_line": wait_line,
            })
        self.assertEqual(len(events), 450)
        self.assertTrue(all("Throughput" in event["benchmark"] for event in events[:400]))
        self.assertTrue(all(event["benchmark"] == "^BenchmarkRelayBufferConnect$" for event in events[400:]))

        expected_sets = result_set_order()
        for set_index, (candidate, pair, variant, size) in enumerate(expected_sets):
            for scenario_index, scenario in enumerate(THROUGHPUT_SCENARIOS, 1):
                event = events[set_index * 8 + scenario_index - 1]
                self.assertEqual(event["size"], str(size))
                self.assertEqual(event["benchmark"], f"^BenchmarkRelayBufferThroughput/{scenario}$")
                self.assertEqual(event["benchtime"], "2s")
                command = shlex.split(event["time_command"])
                self.assertIn("-o", command, event)
                time_file = Path(command[command.index("-o") + 1])
                expected_time_file = raw / str(candidate) / f"{variant}-{pair}-throughput-{scenario_index}.time.txt"
                self.assertEqual(time_file, expected_time_file)
                timing = time_file.read_text()
                self.assertIn("user", timing)
                self.assertIn("sys", timing)

        wait_lines = (raw / "timewait.log").read_text().splitlines()
        self.assertEqual(len(wait_lines), len(expected_sets))
        for index, (candidate, pair, variant, _size) in enumerate(expected_sets):
            event = events[400 + index]
            self.assertEqual(event["benchtime"], "200x")
            expected_wait = f"candidate={candidate} variant={variant} pair={pair} time_wait=0"
            self.assertEqual(wait_lines[index], expected_wait)
            self.assertEqual(event["wait_line"], expected_wait)
            connect_time = raw / str(candidate) / f"{variant}-{pair}-connect.time.txt"
            self.assertIn("user", connect_time.read_text())
        self.assertIn("SELECTED_BUFFER_KIB=", Path(self.environment["RELAY_BUFFER_SELECTION"]).read_text())

    def test_time_wait_polling_retries_and_enforces_its_deadline_behaviorally(self):
        self.install_fake_workload()
        functions = self.root / "runner-functions.sh"
        functions.write_text(RUNNER.read_text().rsplit("\nrun_matrix\n", 1)[0] + "\n")
        netstat = self.fakebin / "netstat"
        netstat.write_text(textwrap.dedent('''\
            #!/usr/bin/env bash
            set -euo pipefail
            count_path=$FAKE_NETSTAT_COUNT
            count=0
            if [[ -f $count_path ]]; then count=$(<"$count_path"); fi
            count=$((count + 1))
            printf '%s\\n' "$count" >"$count_path"
            printf 'poll\\n' >>"$FAKE_NETSTAT_LOG"
            if [[ $FAKE_NETSTAT_MODE == always || $count == 1 ]]; then
              for ((index = 0; index < 11; index++)); do
                printf 'tcp4 0 0 local remote TIME_WAIT\\n'
              done
            fi
        '''))
        netstat.chmod(0o755)
        sleep = self.fakebin / "sleep"
        sleep.write_text("#!/usr/bin/env bash\nprintf '%s\\n' \"$*\" >>\"$FAKE_SLEEP_LOG\"\n")
        sleep.chmod(0o755)
        self.environment["FAKE_NETSTAT_COUNT"] = str(self.root / "netstat-count")
        self.environment["FAKE_SLEEP_LOG"] = str(self.root / "sleep-events.txt")

        def run_wait(mode, timeout):
            for name in ("netstat-count", "netstat-events.txt", "sleep-events.txt"):
                path = self.root / name
                if path.exists():
                    path.unlink()
            self.environment["FAKE_NETSTAT_MODE"] = mode
            self.environment["RELAY_BUFFER_TIME_WAIT_TIMEOUT"] = str(timeout)
            return subprocess.run(
                ["bash", "-c", 'source "$1"; wait_for_time_wait 16 control 1', "_", str(functions)],
                cwd=REPO, env=self.environment, text=True,
                stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=5,
            )

        recovered = run_wait("sequence", 5)
        self.assertEqual(recovered.returncode, 0, recovered.stderr)
        self.assertEqual(Path(self.environment["FAKE_NETSTAT_COUNT"]).read_text(), "2\n")
        self.assertEqual(Path(self.environment["FAKE_SLEEP_LOG"]).read_text(), "1\n")
        wait_log = Path(self.environment["RELAY_BUFFER_ROOT"]) / "timewait.log"
        self.assertEqual(
            wait_log.read_text().splitlines(),
            [
                "candidate=16 variant=control pair=1 time_wait=11",
                "candidate=16 variant=control pair=1 time_wait=0",
            ],
        )

        timed_out = run_wait("always", 0)
        self.assertNotEqual(timed_out.returncode, 0)
        self.assertIn("exceeds 10 before Connect after 0s bounded poll", timed_out.stderr)
        self.assertEqual(Path(self.environment["FAKE_NETSTAT_COUNT"]).read_text(), "1\n")
        self.assertFalse(Path(self.environment["FAKE_SLEEP_LOG"]).exists())


if __name__ == "__main__":
    unittest.main(verbosity=2)
