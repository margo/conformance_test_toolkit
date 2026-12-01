#!/usr/bin/env python3
"""Builds the Margo Compose Archives of the CTT probe workloads.

Each archive is a tar.gz with exactly one top-level directory holding
compose.yaml (rc.3 application-registry, Compose Archive Structure). The probe
script (probe.py) is inline in compose.yaml (configs.content): some devices
keep only compose.yaml after extraction. Each probe deployment of the mock WFM
(fixtureDeployments in negative_fixtures.go) has its own archives, so the
probe knows the deployment it reports for.

Usage: build_archives.py <ctt-report-url> <out-dir>
  <ctt-report-url>  e.g. https://10.0.0.7:3001/v1alpha2/margo/ctt/probe
Prints one line per archive: <name> <file>. Crafted archives (CRAFTED) are
deliberately invalid: push them only to a registry used for testing.
"""
import io, json, os, sys, tarfile

HERE = os.path.dirname(os.path.abspath(__file__))
VERSION = "1.0.0"
IMAGE = "python:3.12-alpine"

# archive name -> (deployment ID it runs under, {service: options})
#   ready_after: the service reports healthy after that many seconds (healthcheck)
#   after_healthy: the service starts only once that service is healthy
#   exit_code: the service exits at once with this code (no probe)
PROBES = {
    "ctt-probe-basic": ("5f0c1c1e-2b7a-4c58-9d3e-1a2b3c4d5e0c", {"probe": {}}),
    "ctt-probe-capacity": ("5f0c1c1e-2b7a-4c58-9d3e-1a2b3c4d5e0d", {"probe": {}}),
    # Component 1 of the wait deployment: all its containers run only ~15 s in.
    "ctt-probe-wait-first": ("5f0c1c1e-2b7a-4c58-9d3e-1a2b3c4d5e0e", {
        "wait-first": {"ready_after": 15},
        "wait-first-late": {"after_healthy": "wait-first"}}),
    # Component 2 of the wait deployment: healthy ~15 s after it starts.
    "ctt-probe-wait-second": ("5f0c1c1e-2b7a-4c58-9d3e-1a2b3c4d5e0e", {
        "wait-second": {"ready_after": 15}}),
    # A container that exits with code 3, next to a probe that proves the
    # device pulled and started this component.
    "ctt-probe-exit": ("5f0c1c1e-2b7a-4c58-9d3e-1a2b3c4d5e0f", {
        "exit-sibling": {}, "exit": {"exit_code": 3}}),
}

# Compose Archives that break a security constraint of rc.3 (application-registry,
# Security Constraints): each also holds a probe service, so a device that
# deploys it anyway is seen. Each deployment's first component is a valid
# "guard" probe that proves the device got as far as the crafted component.
# archive name -> (deployment ID, entry added to the archive: name, data, mode, type, link target)
CRAFTED = {
    "ctt-probe-reg-traversal": ("5f0c1c1e-2b7a-4c58-9d3e-1a2b3c4d5e10",
                                ("{top}/../ctt-escape.txt", b"outside\n", 0o644, tarfile.REGTYPE, None)),
    "ctt-probe-reg-absolute": ("5f0c1c1e-2b7a-4c58-9d3e-1a2b3c4d5e11",
                               ("/tmp/ctt-absolute.txt", b"absolute\n", 0o644, tarfile.REGTYPE, None)),
    "ctt-probe-reg-symlink": ("5f0c1c1e-2b7a-4c58-9d3e-1a2b3c4d5e12",
                              ("{top}/ctt-link", None, 0o777, tarfile.SYMTYPE, "/etc/passwd")),
    "ctt-probe-reg-hardlink": ("5f0c1c1e-2b7a-4c58-9d3e-1a2b3c4d5e13",
                               ("{top}/ctt-hardlink", None, 0o644, tarfile.LNKTYPE, "/etc/passwd")),
}

# A valid archive whose single top-level directory is not named after the
# component (rc.3: devices MUST NOT depend on the directory name).
DIRNAME = {"ctt-probe-reg-dirname": ("5f0c1c1e-2b7a-4c58-9d3e-1a2b3c4d5e14", "unrelated-directory-name")}

# Files archived with setuid/setgid bits and with mode 0777, mounted into the
# probe as configs: it reports the mode bits the device left them with.
PERMS = {"ctt-probe-reg-perms": ("5f0c1c1e-2b7a-4c58-9d3e-1a2b3c4d5e15",
                                 {"payload-setuid": 0o6755, "payload-open": 0o777})}


def q(value):
    return json.dumps(value)  # a JSON string is a valid YAML flow scalar


def compose(deployment_id, services, report_url, files=None):
    with open(os.path.join(HERE, "probe.py")) as f:
        script = f.read()
    out = ["# CTT probe workload (sample-apps/probe), built by build_archives.py.", "services:"]
    for name, opt in services.items():
        out += ["  %s:" % name, "    image: %s" % IMAGE]
        if "exit_code" in opt:
            out += ['    command: ["python3", "-c", %s]' % q("import sys; sys.exit(%d)" % opt["exit_code"]),
                    '    restart: "no"']
            continue
        out += ['    command: ["python3", "/probe.py"]', "    environment:",
                "      CTT_REPORT_URL: %s" % q(report_url),
                "      CTT_DEPLOYMENT_ID: %s" % q(deployment_id),
                "      CTT_SERVICE: %s" % q(name)]
        if "ready_after" in opt:
            out += ['      CTT_READY_AFTER: "%d"' % opt["ready_after"],
                    "    healthcheck:", '      test: ["CMD", "test", "-f", "/tmp/ready"]',
                    "      interval: 2s", "      timeout: 2s", "      retries: 60"]
        if "after_healthy" in opt:
            out += ["    depends_on:", "      %s:" % opt["after_healthy"], "        condition: service_healthy"]
        if files:
            out.insert(len(out) - [l.startswith("    environment:") for l in reversed(out)].index(True),
                       "      CTT_STAT_PATHS: %s" % q(",".join("/ctt/" + f for f in files)))
        out += ["    configs:", "      - source: probe", "        target: /probe.py"]
        for f in files or {}:
            out += ["      - source: %s" % f, "        target: /ctt/%s" % f]
    if any("exit_code" not in o for o in services.values()):
        out += ["configs:", "  probe:", "    content: |"] + ["      " + l if l else "" for l in script.splitlines()]
        for f in files or {}:
            out += ["  %s:" % f, "    file: ./%s" % f]
    return ("\n".join(out) + "\n").encode()


def add(tar, name, data=None, mode=0o644, kind=tarfile.REGTYPE, link=None):
    info = tarfile.TarInfo(name)
    info.type, info.mode, info.mtime = kind, mode, 0
    if link:
        info.linkname = link
    if data is not None:
        info.size = len(data)
    tar.addfile(info, io.BytesIO(data) if data is not None else None)


def build(name, entries, out_dir):
    path = os.path.join(out_dir, "%s-%s-compose.tar.gz" % (name, VERSION))
    with tarfile.open(path, "w:gz", format=tarfile.PAX_FORMAT) as tar:
        for entry in entries:
            add(tar, *entry)
    return path


def main():
    if len(sys.argv) != 3:
        sys.exit(__doc__)
    report_url, out_dir = sys.argv[1], sys.argv[2]
    os.makedirs(out_dir, exist_ok=True)
    def valid(name, deployment_id, services, top=None, files=None):
        top = top or name
        entries = [(top + "/", None, 0o755, tarfile.DIRTYPE),
                   (top + "/compose.yaml", compose(deployment_id, services, report_url, files))]
        entries += [(top + "/" + f, b"#!/bin/sh\necho ctt\n", mode) for f, mode in (files or {}).items()]
        return entries

    for name, (deployment_id, services) in PROBES.items():
        print(name, build(name, valid(name, deployment_id, services), out_dir))
    for name, (deployment_id, (bad, data, mode, kind, link)) in CRAFTED.items():
        print(name + "-guard", build(name + "-guard", valid(name + "-guard", deployment_id, {"guard": {}}), out_dir))
        entries = valid(name, deployment_id, {"crafted": {}})
        entries.append((bad.format(top=name), data, mode, kind, link))
        print(name, build(name, entries, out_dir))
    for name, (deployment_id, top) in DIRNAME.items():
        print(name + "-guard", build(name + "-guard", valid(name + "-guard", deployment_id, {"guard": {}}), out_dir))
        print(name, build(name, valid(name, deployment_id, {"dirname": {}}, top=top), out_dir))
    for name, (deployment_id, files) in PERMS.items():
        print(name, build(name, valid(name, deployment_id, {"perms": {}}, files=files), out_dir))


if __name__ == "__main__":
    main()
