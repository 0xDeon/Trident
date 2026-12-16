#!/usr/bin/env python3
"""Fail if an internal-only Fly app declares a public service (issue #778).

On Fly, `[http_service]` and `[[services]]`/`[[services.ports]]` make the edge
proxy accept connections on the app's public addresses. That is how the
unauthenticated gRPC API and the indexer's /metrics ended up on the internet.

Apps are internal unless listed in PUBLIC_APPS, so a newly added config is
covered by default. Internal apps are reached over 6PN (`<app>.internal`) and
health-checked through the top-level `[checks]` section.

Usage: scripts/check-fly-internal-services.py [DIR]   (default: fly/)
Requires Python 3.11+ (tomllib), or the `tomli` package on older versions.
"""

import pathlib
import sys

try:
    import tomllib
except ModuleNotFoundError:  # Python < 3.11
    import tomli as tomllib

# The only apps meant to be reachable from outside Fly. Adding an entry
# publishes that app: it needs its own authentication and rate limiting.
PUBLIC_APPS = {"trident-api"}


def public_declarations(config: dict) -> list[str]:
    found = []
    if "http_service" in config:
        found.append("[http_service]")
    services = config.get("services", [])
    if isinstance(services, dict):
        services = [services]
    for service in services:
        ports = [str(p.get("port", p)) for p in service.get("ports", [])]
        detail = f"public port(s) {', '.join(ports)}" if ports else "no ports yet"
        found.append(f"[[services]] internal_port={service.get('internal_port')} ({detail})")
    return found


def main() -> int:
    default = pathlib.Path(__file__).resolve().parent.parent / "fly"
    directory = pathlib.Path(sys.argv[1]) if len(sys.argv) > 1 else default
    files = sorted(directory.glob("*.toml"))
    if not files:
        print(f"error: no Fly configs found in {directory}", file=sys.stderr)
        return 2

    failed = False
    for path in files:
        try:
            # utf-8-sig: the configs carry a BOM, which tomllib rejects.
            config = tomllib.loads(path.read_text(encoding="utf-8-sig"))
        except tomllib.TOMLDecodeError as err:
            print(f"FAIL {path}: invalid TOML: {err}", file=sys.stderr)
            failed = True
            continue

        app = config.get("app")
        if app in PUBLIC_APPS:
            print(f"ok   {path}: {app} is public by design")
            continue
        found = public_declarations(config)
        for item in found:
            print(f"FAIL {path}: internal-only app {app!r} declares {item}", file=sys.stderr)
        if found:
            failed = True
        else:
            print(f"ok   {path}: {app} is internal only")

    if failed:
        print(
            "\nUse top-level [checks] for health checks and reach the app at "
            "<app>.internal. See docs/deployment.md (Fly.io Deployment).",
            file=sys.stderr,
        )
    return int(failed)


if __name__ == "__main__":
    sys.exit(main())
