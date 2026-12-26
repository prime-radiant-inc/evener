#!/usr/bin/env python3
"""Lays out the Linux package: assemble.py <kit dir> <ios/Packages> <package dir>.

Writes only files whose bytes changed, so an incremental build stays one.
With --digest it writes nothing and prints what identifies these sources.
"""
import hashlib
import pathlib
import re
import sys

digest = sys.argv[1] == "--digest"
kit, packages, *rest = (pathlib.Path(p).resolve() for p in sys.argv[1 + digest:])
production = packages / "EvenerKit/Sources"
MODULES = ["AppWireTypes", "AppWire", "CTweetNaCl", "HubPairing", "EvenerMarkdown", "EvenerCore"]

wanted: dict[pathlib.Path, bytes] = {pathlib.Path("Package.swift"): (kit / "Package.swift").read_bytes()}


def mirror(source: pathlib.Path, into: str) -> None:
    for path in source.rglob("*"):
        if path.is_file():
            wanted[pathlib.Path(into) / path.relative_to(source)] = path.read_bytes()


def excerpt(source: pathlib.Path, *names: str) -> bytes:
    """The named top-level types and extensions of a file whose other half is
    SwiftUI, as they stand there. Each ends at the first brace in the first
    column."""
    text = source.read_text()
    types = []
    for name in names:
        found = re.search(rf"^(?:@\w+\n)*(?:public |final )*(?:class|struct|enum|extension) {name}\b.*?^}}$", text, re.M | re.S)
        if not found:
            sys.exit(f"{source} no longer declares {name}, which the iPhone host runs")
        types.append(found[0])
    return "\n\n".join(["import AppWireTypes\nimport EvenerCore\nimport Foundation\nimport Observation", *types, ""]).encode()


for module in MODULES:
    mirror(production / module, f"Sources/{module}")
    mirror(kit / "overlay" / module, f"Sources/{module}/SimOverlay")
mirror(kit / "Sources", "Sources")
mirror(kit / "shims", "shims")
transcript = packages / "EvenerUI/Sources/EvenerUI/Transcript"
wanted[pathlib.Path("Sources/EvenerIOSHost/TranscriptImageLoad.swift")] = excerpt(
    transcript / "TranscriptImages.swift", "TranscriptImageLoad", "TranscriptImageShelf")
wanted[pathlib.Path("Sources/EvenerIOSHost/Fork.swift")] = excerpt(transcript / "SessionCommandSheet.swift", "AppModel")

if digest:
    total = hashlib.sha256()
    for relative in sorted(wanted):
        total.update(f"{relative} {len(wanted[relative])}\n".encode() + wanted[relative])
    print(total.hexdigest())
    sys.exit()
package = rest[0]

for relative, content in wanted.items():
    target = package / relative
    if target.is_file() and target.read_bytes() == content:
        continue
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_bytes(content)

for top in ("Sources", "shims"):
    for path in (package / top).rglob("*"):
        if path.is_file() and path.relative_to(package) not in wanted:
            path.unlink()
