#!/usr/bin/env python3
"""Lays out the Linux package: assemble.py <kit dir> <EvenerKit Sources> <package dir>.

Writes only files whose bytes changed, so an incremental build stays one.
"""
import pathlib
import sys

kit, production, package = (pathlib.Path(p).resolve() for p in sys.argv[1:4])
MODULES = ["AppWireTypes", "AppWire", "CTweetNaCl", "HubPairing", "EvenerMarkdown", "EvenerCore"]

wanted: dict[pathlib.Path, pathlib.Path] = {pathlib.Path("Package.swift"): kit / "Package.swift"}


def mirror(source: pathlib.Path, into: str) -> None:
    for path in source.rglob("*"):
        if path.is_file():
            wanted[pathlib.Path(into) / path.relative_to(source)] = path


for module in MODULES:
    mirror(production / module, f"Sources/{module}")
    mirror(kit / "overlay" / module, f"Sources/{module}/SimOverlay")
mirror(kit / "Sources", "Sources")
mirror(kit / "shims", "shims")

for relative, source in wanted.items():
    target = package / relative
    content = source.read_bytes()
    if target.is_file() and target.read_bytes() == content:
        continue
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_bytes(content)

for top in ("Sources", "shims"):
    for path in (package / top).rglob("*"):
        if path.is_file() and path.relative_to(package) not in wanted:
            path.unlink()
