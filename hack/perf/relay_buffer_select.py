#!/usr/bin/env python3
import pathlib
import re
import statistics
import subprocess
import sys

CANDIDATES = (16, 64, 128, 256, 512)
PRIMARY = "host-egress/socks5/flows=1"
NUMBER = r"[-+]?(?:\d+(?:\.\d*)?|\.\d+)(?:[eE][-+]?\d+)?"
ROW = re.compile(r"^(Benchmark\S+)")


def rows(path):
    result = {}
    for line in pathlib.Path(path).read_text().splitlines():
        match = ROW.match(line)
        if not match:
            continue
        name = match.group(1).rsplit("-", 1)[0]
        metrics = {}
        for key, pattern in {
            "MBps": rf"({NUMBER}) MB/s",
            "B": rf"({NUMBER}) B/op",
            "allocs": rf"({NUMBER}) allocs/op",
            "p99": rf"({NUMBER}) request-p99-us",
        }.items():
            found = re.search(pattern, line)
            if found:
                metrics[key] = float(found.group(1))
        result[name] = metrics
    return result


def median(values, key):
    selected = [value[key] for value in values if key in value]
    if len(selected) != 5:
        raise ValueError(f"expected five {key} samples, got {len(selected)}")
    return statistics.median(selected)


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
    for line in output.splitlines():
        if primary in line:
            match = re.search(r"p=([0-9.]+)", line)
            if match:
                return float(match.group(1)), output
    raise ValueError(f"benchstat p-value not found for {primary}:\n{output}")


def evaluate(root, size):
    directory = root / str(size)
    pairs = []
    for pair in range(1, 6):
        control = rows(directory / f"control-{pair}.txt")
        candidate = rows(directory / f"candidate-{pair}.txt")
        pairs.append((control, candidate))
        for filename, target in ((f"control-{pair}.txt", "control"), (f"candidate-{pair}.txt", "candidate")):
            with (directory / f"{target}.txt").open("a") as stream:
                stream.write((directory / filename).read_text())

    primary = primary_name(pairs[0][0])
    improvements = sum(candidate[primary]["MBps"] > control[primary]["MBps"] for control, candidate in pairs)
    control_primary = median([control[primary] for control, _ in pairs], "MBps")
    candidate_primary = median([candidate[primary] for _, candidate in pairs], "MBps")
    gain = (candidate_primary / control_primary - 1) * 100
    p_value, benchstat_output = benchstat_p(directory, primary)
    failures = []
    if improvements < 4:
        failures.append(f"only {improvements}/5 pairs improved")
    if gain < 10:
        failures.append(f"primary median gain {gain:.2f}% < 10%")
    if p_value >= 0.05:
        failures.append(f"benchstat p={p_value} >= 0.05")

    for name in pairs[0][0]:
        for key, limit in (("MBps", -5.0), ("p99", 5.0), ("B", 5.0), ("allocs", 5.0)):
            if key in ("B", "allocs") and "Connect" not in name:
                continue
            if any(key not in control[name] or key not in candidate[name] for control, candidate in pairs):
                continue
            before = median([control[name] for control, _ in pairs], key)
            after = median([candidate[name] for _, candidate in pairs], key)
            if before == 0:
                continue
            delta = (after / before - 1) * 100
            if key == "MBps" and delta < limit:
                failures.append(f"{name} {key} median {delta:.2f}%")
            if key != "MBps" and delta > limit:
                failures.append(f"{name} {key} median {delta:.2f}%")
    return gain, failures, benchstat_output


def main():
    root = pathlib.Path(sys.argv[1])
    passing = []
    for size in CANDIDATES:
        gain, failures, benchstat_output = evaluate(root, size)
        print(f"candidate={size}KiB primary_gain={gain:.2f}%")
        print(benchstat_output)
        if failures:
            print("REJECT " + "; ".join(failures))
        else:
            print(f"PASS candidate={size}KiB")
            passing.append((size, gain))
    if not passing:
        print("SELECTED_BUFFER_KIB=0")
        return
    best = max(gain for _, gain in passing)
    eligible = [size for size, gain in passing if gain >= best - 2.0]
    print(f"SELECTED_BUFFER_KIB={min(eligible)}")


if __name__ == "__main__":
    main()
