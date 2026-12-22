#!/usr/bin/env python3
"""Dependency closure and sizes of the Browser runtime from Alpine APKINDEX files.

Usage: closure.py <APKINDEX>... -- <root packages>...
Prints the closure's download (S:) and installed (I:) totals, and with --groups, what each
group adds on top of the others (its marginal cost).
"""
import re
import sys
from collections import defaultdict


def parse(paths):
    pkgs = {}
    provides = defaultdict(list)
    for path in paths:
        rec = {}
        for line in open(path, encoding="utf-8", errors="replace"):
            line = line.rstrip("\n")
            if not line:
                if rec.get("P"):
                    add(rec, pkgs, provides)
                rec = {}
                continue
            if len(line) > 2 and line[1] == ":":
                rec[line[0]] = line[2:]
        if rec.get("P"):
            add(rec, pkgs, provides)
    return pkgs, provides


def add(rec, pkgs, provides):
    name = rec["P"]
    if name in pkgs:
        return  # first repo listed wins (main before community)
    p = {
        "name": name,
        "S": int(rec.get("S", 0)),
        "I": int(rec.get("I", 0)),
        "D": rec.get("D", "").split(),
        "i": rec.get("i", "").split(),
        "p": rec.get("p", "").split(),
    }
    pkgs[name] = p
    provides[name].append(name)
    for pv in p["p"]:
        provides[strip(pv)].append(name)


def strip(dep):
    # the name ends at the first version operator: =, <, >, ~ and their pairs (=~, >=, ~=)
    m = re.search(r"[<>=~]", dep)
    return dep[: m.start()] if m and m.start() > 0 else dep


def resolve(dep, pkgs, provides):
    name = strip(dep)
    if name in pkgs:
        return name
    cands = provides.get(name, [])
    return cands[0] if cands else None


def met(cond, pkgs, provides, seen):
    # an install_if condition: a package installed, or with "!", one that is not
    if cond.startswith("!"):
        return resolve(cond[1:], pkgs, provides) not in seen
    r = resolve(cond, pkgs, provides)
    return r is not None and r in seen


def closure(roots, pkgs, provides):
    seen = set()
    todo = list(roots)
    while True:
        while todo:
            n = todo.pop()
            if n in seen:
                continue
            if n not in pkgs:
                print("missing:", n, file=sys.stderr)
                continue
            seen.add(n)
            for d in pkgs[n]["D"]:
                if d.startswith("!"):
                    continue
                r = resolve(d, pkgs, provides)
                if r and r not in seen:
                    todo.append(r)
        # install_if: a package comes in by itself once all its conditions are installed
        added = False
        for n, p in pkgs.items():
            if n in seen or not p["i"]:
                continue
            if all(met(c, pkgs, provides, seen) for c in p["i"]):
                todo.append(n)
                added = True
        if not added:
            return seen


def totals(names, pkgs):
    return sum(pkgs[n]["S"] for n in names), sum(pkgs[n]["I"] for n in names)


def mb(b):
    return f"{b / 1e6:8.1f} MB"


def main():
    args = sys.argv[1:]
    i = args.index("--")
    idx, rest = args[:i], args[i + 1:]
    groups = {}
    if rest and rest[0] == "--groups":
        # groups as name=pkg,pkg ...
        for g in rest[1:]:
            k, v = g.split("=", 1)
            groups[k] = v.split(",")
        roots = [p for v in groups.values() for p in v]
    else:
        roots = rest
    pkgs, provides = parse(idx)
    full = closure(roots, pkgs, provides)
    s, inst = totals(full, pkgs)
    print(f"ALL {len(full):4d} packages  download {mb(s)}  installed {mb(inst)}")
    if groups:
        for k, v in groups.items():
            others = [p for kk, vv in groups.items() if kk != k for p in vv]
            without = closure(others, pkgs, provides)
            extra = full - without
            es, ei = totals(extra, pkgs)
            print(f"  {k:22s} adds {len(extra):4d} pkgs  download {mb(es)}  installed {mb(ei)}")
            big = sorted(extra, key=lambda n: -pkgs[n]["S"])[:6]
            print("      biggest:", ", ".join(f"{n} {pkgs[n]['S']/1e6:.1f}/{pkgs[n]['I']/1e6:.1f}" for n in big))


if __name__ == "__main__":
    main()
