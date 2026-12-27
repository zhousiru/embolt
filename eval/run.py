#!/usr/bin/env python3
"""Compare how versions of Embolt play the same simulated films.

    eval/run.py old=main new=. [--sites steady,shaky] [--seeds 40]
    eval/run.py 'new=.' 'ips6=.:media: {exit_ips: 6}'

Each VERSION is NAME=REF[:CONFIG]: a git ref, "." for the working tree, or the
absolute path of another, and extra YAML config. internal/proxy/eval_test.go
says what is simulated. It is laid over each version with go's -overlay, with
three small patches: nodes dial the simulated network, every block of the
store is one shared array, and memory may hold what the disk cache would.
"""
import argparse, hashlib, json, os, pathlib, random, re, shutil, statistics as st, subprocess, sys
from concurrent.futures import ThreadPoolExecutor

ROOT = pathlib.Path(__file__).resolve().parent.parent
WORK = pathlib.Path(os.environ.get("EVAL_DIR", pathlib.Path.home() / ".cache/embolt-eval"))

PATCHES = {
    "internal/nodes/node.go": [
        ("func (n *Node) Control() http.RoundTripper { n.init(); return n.control }",
         "func (n *Node) Control() http.RoundTripper { if f := Fake(n, true); f != nil { return f }; n.init(); return n.control }"),
        ("func (n *Node) Media() http.RoundTripper { n.init(); return n.media }",
         "func (n *Node) Media() http.RoundTripper { if f := Fake(n, false); f != nil { return f }; n.init(); return n.media }\n\n"
         "var Fake = func(n *Node, control bool) http.RoundTripper { return nil }"),
    ],
    "internal/proxy/store.go": [
        ("blocks = sync.Pool{New: func() any { return new([blockSize]byte) }}",
         "blocks = sync.Pool{New: func() any { return &oneBlock }}\n\toneBlock [blockSize]byte"),
        ("maxHeld   = 512 << 20", "maxHeld   = 1200 << 20"),
    ],
    "internal/proxy/readahead.go": [("maxWindowMem  = 256 << 20", "maxWindowMem  = 512 << 20")],
}


def build(name, ref):
    """Builds the evaluation into ref, and returns the test binary."""
    d = WORK / name
    shutil.rmtree(d, ignore_errors=True)
    d.mkdir(parents=True)
    src = ROOT if ref == "." else pathlib.Path(ref)
    if not src.is_absolute():
        src = d / "src"
        src.mkdir()
        tar = subprocess.run(["git", "-C", ROOT, "archive", ref, "go.mod", "go.sum", "internal", "cmd"], check=True, capture_output=True).stdout
        subprocess.run(["tar", "-x", "-C", src], input=tar, check=True)
    replace = {str(src / "internal/proxy/eval_test.go"): str(ROOT / "internal/proxy/eval_test.go")}
    for path, edits in PATCHES.items():
        text = (src / path).read_text()
        for a, b in edits:
            if text.count(a) != 1:
                sys.exit(f"{name}: {path} no longer has the line eval/run.py patches: {a}")
            text = text.replace(a, b)
        out = d / path.replace("/", "_")
        out.write_text(text)
        replace[str(src / path)] = str(out)
    (d / "overlay.json").write_text(json.dumps({"Replace": replace}))
    subprocess.run(["go", "test", "-trimpath", "-tags", "noui,eval", "-overlay", d / "overlay.json", "-c", "-o", d / "eval.test", "./internal/proxy"],
                   cwd=src, check=True, env=os.environ | {"GOTMPDIR": str(WORK), "TMPDIR": str(WORK)})
    return d / "eval.test"


def play(job):
    name, binary, config, site, lo, hi = job
    # A version that did not change since is not played again.
    key = hashlib.sha256(pathlib.Path(binary).read_bytes() + repr((config, site, lo, hi)).encode()).hexdigest()[:24]
    out = WORK / "played" / f"{key}.jsonl"
    if out.exists():
        return [json.loads(l) | {"version": name} for l in out.read_text().splitlines()]
    out.parent.mkdir(exist_ok=True)
    part = out.with_suffix(".part")
    r = subprocess.run([binary, "-test.run", "^TestEval$", "-test.timeout", "20m"], cwd=WORK, capture_output=True, text=True,
                       env=os.environ | {"EVAL_OUT": str(part), "EVAL_SITES": site, "EVAL_SEEDS": f"{lo}-{hi}", "EVAL_CONFIG": config,
                                         "TMPDIR": str(WORK), "GOMAXPROCS": "2"})
    if r.returncode:
        sys.exit(f"{name} {site} {lo}-{hi} failed:\n{(r.stdout + r.stderr)[-3000:]}")
    part.rename(out)
    return [json.loads(l) | {"version": name} for l in out.read_text().splitlines()]


# Chance a minute that the server cuts a link, by the exit IPs that read it in
# the last 15 min: what one server's logs of a week show (9 cuts in 909 min).
def cut(ips):
    return 0 if ips <= 4 else 1 / 313 if ips <= 6 else 6 / 200 if ips <= 9 else 2 / 30


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("versions", nargs="+")
    ap.add_argument("--sites", default="steady,shaky,rough,4k,storm")
    ap.add_argument("--seeds", type=int, default=40)
    ap.add_argument("--first", type=int, default=0, help="the first seed: judge a tuned version on films it was not tuned on")
    ap.add_argument("--jobs", type=int, default=10)
    ap.add_argument("--json")
    a = ap.parse_args()
    versions, built = [], {}
    for v in a.versions:
        name, _, rest = v.partition("=")
        ref, _, config = rest.partition(":")
        built[ref] = built.get(ref) or build(name, ref)
        (WORK / name).mkdir(exist_ok=True)
        versions.append((name, built[ref], config))
    sites, step = a.sites.split(","), 5
    jobs = [(n, b, c, s, lo, min(a.first + a.seeds, lo + step)) for s in sites for lo in range(a.first, a.first + a.seeds, step) for n, b, c in versions]
    with ThreadPoolExecutor(a.jobs) as ex:
        rows = [r for rs in ex.map(play, jobs) for r in rs]
    if a.json:
        pathlib.Path(a.json).write_text(json.dumps(rows))
    report(rows, [v[0] for v in versions], sites)


def report(rows, names, sites):
    by = {(r["version"], r["site"], r["seed"]): r for r in rows}
    head = ["version", "stall s/h", "stalls/h", "films cut short", "start s", "seek s", "moves/h", "tests/h", "fails/h", "IPs/15min max", "cuts/h", "ahead>=60s"]
    for site in sites + (["all"] if len(sites) > 1 else []):
        print(f"\n== {site}")
        table = [head]
        for n in names:
            rs = [r for r in rows if r["version"] == n and site in (r["site"], "all")]
            h = sum(r["secs"] for r in rs) / 3600
            log = lambda r, k: sum(c for m, c in r["log"].items() if m.startswith(k))
            table.append([n, f"{sum(r['stall_s'] for r in rs) / h:.1f}", f"{sum(r['stalls'] for r in rs) / h:.2f}",
                          f"{sum(r['stalls'] > 0 for r in rs)}/{len(rs)}",
                          f"{st.mean(r['start_s'] for r in rs):.1f}", f"{st.mean(r['seek_s'] for r in rs) / 2:.1f}",
                          f"{sum(log(r, 'switched') for r in rs) / h:.1f}", f"{sum(r['log'].get('explore', 0) for r in rs) / h:.1f}",
                          f"{sum(r['log'].get('media attempt failed', 0) for r in rs) / h:.1f}",
                          f"{st.mean(max(r['ips']) for r in rs):.1f}", f"{sum(cut(i) for r in rs for i in r['ips']) / h:.2f}",
                          f"{st.mean(r['calm'] for r in rs):.0%}"])
        w = [max(len(r[i]) for r in table) for i in range(len(head))]
        for r in table:
            print("  ".join(c.rjust(k) for c, k in zip(r, w)))
        base = names[0]
        for n in names[1:]:
            d = [(by[n, s, k]["stall_s"] - r["stall_s"]) * 3600 / r["secs"] for (v, s, k), r in by.items() if v == base and site in (s, "all")]
            rnd = random.Random(1)
            boot = sorted(st.mean(rnd.choices(d, k=len(d))) for _ in range(2000))
            print(f"  {n} - {base}: {st.mean(d):+.1f} s/h stalled, 95% [{boot[50]:+.1f}, {boot[1949]:+.1f}];"
                  f" better in {sum(x < -1 for x in d)}, worse in {sum(x > 1 for x in d)} of {len(d)}")


if __name__ == "__main__":
    main()
