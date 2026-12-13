#!/usr/bin/env python3
import math
import pathlib
import re
import statistics
import subprocess
import sys

CANDIDATES = (16, 64, 128, 256, 512)
PRIMARY = "host-egress/socks5/flows=1"
FIXTURE_PATH = "pkg/localproxy/relay_bench_test.go"
ACCEPTED_FIXTURE_BLOB = "f3d5bfab6865cd9aebdeff88b0ebb2869a7b5399"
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
THROUGHPUT_NAMES = tuple(f"BenchmarkRelayBufferThroughput/{name}" for name in THROUGHPUT_SCENARIOS)
CONNECT_NAMES = tuple(f"BenchmarkRelayBufferConnect/{name}" for name in CONNECT_SCENARIOS)
EXPECTED_NAMES = frozenset(THROUGHPUT_NAMES + CONNECT_NAMES)
THROUGHPUT_METRICS = ("iterations", "ns", "MBps", "B", "allocs")
CONNECT_METRICS = ("iterations", "ns", "MBps", "p95", "p99", "B", "allocs")
NUMBER = r"[-+]?(?:\d+(?:\.\d*)?|\.\d+)(?:[eE][-+]?\d+)?"
ROW = re.compile(r"^(Benchmark\S+)")


def result_set_provenance(path):
    headers = {}
    for line in pathlib.Path(path).read_text().splitlines():
        for key in ("source_git_revision", "fixture_path", "fixture_git_blob"):
            prefix = key + "="
            if line.startswith(prefix):
                if key in headers:
                    raise ValueError(f"duplicate provenance header {key} in {path}")
                headers[key] = line[len(prefix):]
    expected = {
        "fixture_path": FIXTURE_PATH,
        "fixture_git_blob": ACCEPTED_FIXTURE_BLOB,
    }
    for key in ("source_git_revision", "fixture_path", "fixture_git_blob"):
        if key not in headers:
            raise ValueError(f"missing provenance header {key} in {path}")
    if not re.fullmatch(r"[0-9a-f]{40}", headers["source_git_revision"]):
        raise ValueError(f"invalid source revision provenance in {path}")
    for key, value in expected.items():
        if headers[key] != value:
            raise ValueError(f"invalid fixture provenance {key}={headers[key]} in {path}")
    return headers["source_git_revision"], headers["fixture_git_blob"]


def rows(path):
    result = {}
    for line in pathlib.Path(path).read_text().splitlines():
        match = ROW.match(line)
        if not match:
            continue
        name = match.group(1).rsplit("-", 1)[0]
        metrics = {}
        fields = line.split()
        if len(fields) > 1 and fields[1].isdigit():
            metrics["iterations"] = int(fields[1])
        for key, pattern in {
            "ns": rf"({NUMBER}) ns/op",
            "MBps": rf"({NUMBER}) MB/s",
            "B": rf"({NUMBER}) B/op",
            "allocs": rf"({NUMBER}) allocs/op",
            "p95": rf"({NUMBER}) request-p95-us",
            "p99": rf"({NUMBER}) request-p99-us",
        }.items():
            found = re.search(pattern, line)
            if found:
                metrics[key] = float(found.group(1))
        if name in result:
            raise ValueError(f"duplicate benchmark {name} in {path}")
        result[name] = metrics
    return result


def validate_rows(path, values):
    missing = EXPECTED_NAMES - values.keys()
    extra = values.keys() - EXPECTED_NAMES
    if missing:
        raise ValueError(f"missing benchmark {sorted(missing)[0]} in {path}")
    if extra:
        raise ValueError(f"unexpected benchmark {sorted(extra)[0]} in {path}")
    for name in THROUGHPUT_NAMES + CONNECT_NAMES:
        required = THROUGHPUT_METRICS if name in THROUGHPUT_NAMES else CONNECT_METRICS
        for key in required:
            if key not in values[name]:
                raise ValueError(f"missing metric {key} for {name} in {path}")
        if name in CONNECT_NAMES and values[name]["iterations"] != 200:
            raise ValueError(f"expected 200 iterations for {name} in {path}")


def cpu_seconds(path):
    try:
        text = pathlib.Path(path).read_text()
    except FileNotFoundError as error:
        raise ValueError(f"missing CPU time evidence: {path}") from error
    darwin = re.search(rf"^\s*({NUMBER}) real\s+({NUMBER}) user\s+({NUMBER}) sys\s*$", text, re.MULTILINE)
    if darwin:
        return float(darwin.group(2)) + float(darwin.group(3))
    user = re.search(rf"^\s*user\s+({NUMBER})\s*$", text, re.MULTILINE)
    system = re.search(rf"^\s*sys\s+({NUMBER})\s*$", text, re.MULTILINE)
    if user and system:
        return float(user.group(1)) + float(system.group(1))
    raise ValueError(f"invalid CPU time evidence: {path}")


def add_cpu_per_byte(directory, variant, pair, values):
    for index, name in enumerate(THROUGHPUT_NAMES, 1):
        metrics = values[name]
        seconds = cpu_seconds(directory / f"{variant}-{pair}-throughput-{index}.time.txt")
        benchmark_bytes = metrics["iterations"] * metrics["ns"] * metrics["MBps"] * 1e-3
        if benchmark_bytes <= 0:
            raise ValueError(f"non-positive benchmark byte count for {name} in pair {pair}")
        metrics["CPUByte"] = seconds / benchmark_bytes


def median(values, key):
    return statistics.median(value[key] for value in values)


def discover_pairs(directory):
    numbered = {"control": {}, "candidate": {}}
    for variant in ("control", "candidate"):
        for path in directory.iterdir():
            match = re.fullmatch(rf"{variant}-(\d+)\.txt", path.name)
            if not match:
                continue
            pair = int(match.group(1))
            if pair in numbered[variant]:
                previous = numbered[variant][pair]
                raise ValueError(
                    f"duplicate pair alias {pair} in {directory}: {previous} and {path.name}"
                )
            numbered[variant][pair] = path.name
    if numbered["control"].keys() != numbered["candidate"].keys():
        raise ValueError(f"expected matched pairs in {directory}: {numbered}")
    pairs = sorted(numbered["control"])
    if len(pairs) < 5:
        raise ValueError(f"expected at least five matched pairs in {directory}, got {len(pairs)}")
    return pairs


def primary_name(values):
    matches = [name for name in values if PRIMARY in name and "Throughput" in name]
    if len(matches) != 1:
        raise ValueError(f"primary benchmark match count {len(matches)}")
    return matches[0]


def benchstat_p(directory, primary):
    output = subprocess.check_output(
        ["benchstat", str(directory / "control.txt"), str(directory / "candidate.txt")],
        text=True,
    )
    normalized_primary = primary.removeprefix("Benchmark")
    table = None
    primary_row = re.compile(rf"^\s*{re.escape(normalized_primary)}(?:-\d+)?\s")
    for line in output.splitlines():
        if primary_row.match(line):
            if table in ("B/s", "MB/s"):
                match = re.search(r"p=([0-9.]+)", line)
                if match:
                    return float(match.group(1)), output
            continue
        header = re.search(r"(?<!\S)(sec/op|B/s|MB/s|B/op|allocs/op)(?!\S)", line)
        if header:
            table = header.group(1)
    raise ValueError(f"benchstat B/s or MB/s p-value not found for {primary}:\n{output}")


def evaluate(root, size):
    directory = root / str(size)
    pairs = []
    aggregate = {"control": [], "candidate": []}
    provenance = None
    for pair in discover_pairs(directory):
        control_path = directory / f"control-{pair}.txt"
        candidate_path = directory / f"candidate-{pair}.txt"
        for path in (control_path, candidate_path):
            current = result_set_provenance(path)
            if provenance is None:
                provenance = current
            elif current != provenance:
                raise ValueError(f"mid-matrix provenance change in {path}")
        control = rows(control_path)
        candidate = rows(candidate_path)
        validate_rows(control_path, control)
        validate_rows(candidate_path, candidate)
        add_cpu_per_byte(directory, "control", pair, control)
        add_cpu_per_byte(directory, "candidate", pair, candidate)
        pairs.append((control, candidate))
        for variant in ("control", "candidate"):
            aggregate[variant].append((directory / f"{variant}-{pair}.txt").read_text())

    for variant, contents in aggregate.items():
        (directory / f"{variant}.txt").write_text("".join(contents))

    primary = primary_name(pairs[0][0])
    improvements = sum(candidate[primary]["MBps"] > control[primary]["MBps"] for control, candidate in pairs)
    control_primary = median([control[primary] for control, _ in pairs], "MBps")
    candidate_primary = median([candidate[primary] for _, candidate in pairs], "MBps")
    if control_primary <= 0:
        raise ValueError(f"primary control median MB/s must be positive, got {control_primary}")
    gain = (candidate_primary / control_primary - 1) * 100
    p_value, benchstat_output = benchstat_p(directory, primary)
    failures = []
    if improvements < math.ceil(0.8 * len(pairs)):
        failures.append(f"only {improvements}/{len(pairs)} pairs improved")
    if gain < 10:
        failures.append(f"primary median gain {gain:.2f}% < 10%")
    if p_value >= 0.05:
        failures.append(f"benchstat p={p_value} >= 0.05")

    for name in THROUGHPUT_NAMES + CONNECT_NAMES:
        for key, limit in (("MBps", -5.0), ("CPUByte", 5.0), ("p99", 5.0), ("B", 5.0), ("allocs", 5.0)):
            if key in ("p99", "B", "allocs") and "Connect" not in name:
                continue
            if key == "CPUByte" and "Throughput" not in name:
                continue
            before = median([control[name] for control, _ in pairs], key)
            after = median([candidate[name] for _, candidate in pairs], key)
            if before == 0:
                if key != "MBps" and after > 0:
                    failures.append(f"{name} {key} median regression from zero to positive")
                continue
            delta = (after / before - 1) * 100
            if key == "MBps" and delta < limit and not math.isclose(delta, limit, abs_tol=1e-9):
                failures.append(f"{name} {key} median {delta:.2f}%")
            if key != "MBps" and delta > limit and not math.isclose(delta, limit, abs_tol=1e-9):
                failures.append(f"{name} {key} median {delta:.2f}%")
    return gain, candidate_primary, failures, benchstat_output, provenance


def main():
    root = pathlib.Path(sys.argv[1])
    passing = []
    matrix_provenance = None
    for size in CANDIDATES:
        gain, primary_median, failures, benchstat_output, provenance = evaluate(root, size)
        if matrix_provenance is None:
            matrix_provenance = provenance
        elif provenance != matrix_provenance:
            raise ValueError(f"mid-matrix provenance change at candidate {size}")
        print(f"candidate={size}KiB primary_gain={gain:.2f}% primary_median={primary_median:.6f}MB/s")
        print(benchstat_output)
        if failures:
            print("REJECT " + "; ".join(failures))
        else:
            print(f"PASS candidate={size}KiB")
            passing.append((size, primary_median))
    if not passing:
        print("SELECTED_BUFFER_KIB=0")
        return
    best = max(median for _, median in passing)
    eligible = [size for size, median in passing if median >= 0.98 * best]
    print(f"SELECTED_BUFFER_KIB={min(eligible)}")


if __name__ == "__main__":
    main()
