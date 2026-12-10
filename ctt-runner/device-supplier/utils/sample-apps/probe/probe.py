# CTT probe workload: reports to the CTT what the device gave this container,
# every 30 seconds. build_archives.py puts it into each probe's compose.yaml
# (configs.content), so a Compose Archive needs no other file.
import json, os, ssl, struct, sys, threading, time, urllib.request

def read(path):
    try:
        with open(path) as f:
            return f.read().strip()
    except OSError:
        return None

def meminfo():
    out = {}
    for line in (read("/proc/meminfo") or "").splitlines():
        key, _, rest = line.partition(":")
        if key in ("MemTotal", "MemAvailable"):
            out[key] = int(rest.split()[0]) * 1024
    return out

def number(text):
    try:
        return float(text)
    except (TypeError, ValueError):
        return None

def effective_memory(mem):
    # The smaller of the cgroup limit and the memory of the host.
    limit = number(mem["cgroupMax"])
    total = mem.get("MemTotal")
    return min(x for x in (limit, total) if x is not None) if (limit or total) else None

def effective_cores(cpu):
    # The CPUs the container may run on, capped by its CFS quota.
    cores = float(cpu["affinity"])
    quota, _, period = (cpu["cgroupMax"] or "max").partition(" ")
    if number(quota) and number(period):
        cores = min(cores, number(quota) / number(period))
    return cores

def field(num, wire, payload):
    return bytes([(num << 3) | wire]) + (bytes([len(payload)]) + payload if wire == 2 else payload)

def otlp_span():
    now = time.time_ns()
    span = (field(1, 2, os.urandom(16)) + field(2, 2, os.urandom(8)) + field(5, 2, b"ctt-probe")
            + field(7, 1, struct.pack("<Q", now)) + field(8, 1, struct.pack("<Q", now + 1000)))
    return field(1, 2, field(2, 2, field(2, 2, span)))

def send_otlp(endpoint):
    url = endpoint.rstrip("/")
    if not url.endswith("/v1/traces"):
        url += "/v1/traces"
    ctx = None
    if url.startswith("https"):
        cert = os.environ.get("OTEL_EXPORTER_OTLP_CERTIFICATE")
        ctx = ssl.create_default_context(cafile=cert) if cert else ssl._create_unverified_context()
    req = urllib.request.Request(url, data=otlp_span(), method="POST",
                                 headers={"Content-Type": "application/x-protobuf"})
    try:
        with urllib.request.urlopen(req, timeout=10, context=ctx) as r:
            return {"url": url, "result": "accepted" if 200 <= r.status < 300 else "HTTP %d" % r.status}
    except Exception as e:
        return {"url": url, "result": "error: %s" % e}

def file_modes():
    # With CTT_STAT_PATHS=<path>,...: the mode bits of files the device extracted
    # from the Compose Archive and mounted into this container (configs).
    out = {}
    for path in filter(None, os.environ.get("CTT_STAT_PATHS", "").split(",")):
        try:
            mode = os.stat(path).st_mode
        except OSError as e:
            out[os.path.basename(path)] = {"error": str(e)}
            continue
        special = [n for bit, n in ((0o4000, "setuid"), (0o2000, "setgid"), (0o1000, "sticky")) if mode & bit]
        out[os.path.basename(path)] = {"mode": oct(mode & 0o7777),
                                       "specialBits": ",".join(special) or "none",
                                       "groupOrOtherWritable": "yes" if mode & 0o022 else "no"}
    return out

# Variables that make a runtime load code the workload did not ship, as the
# OpenTelemetry operator does when it injects auto-instrumentation. Neither the
# probe's compose.yaml nor its image sets any of them. Each entry: the variable
# and the words of its value that load code (None: any value does).
LOADER_VARS = (
    ("LD_PRELOAD", None), ("PYTHONPATH", None), ("PYTHONSTARTUP", None),
    ("JAVA_TOOL_OPTIONS", ("-javaagent", "-agentpath", "-agentlib")),
    ("JDK_JAVA_OPTIONS", ("-javaagent", "-agentpath", "-agentlib")),
    ("_JAVA_OPTIONS", ("-javaagent", "-agentpath", "-agentlib")),
    ("NODE_OPTIONS", ("--require", "-r ", "--import", "--loader", "--experimental-loader")),
    ("DOTNET_STARTUP_HOOKS", None), ("DOTNET_ADDITIONAL_DEPS", None),
    ("CORECLR_ENABLE_PROFILING", ("1",)), ("COR_ENABLE_PROFILING", ("1",)),
    ("RUBYOPT", ("-r",)),
)

def instrumentation():
    # Signs that something injected auto-instrumentation into this container:
    # code-loading variables, a preload file, instrumentation modules loaded
    # into this Python process, files mounted or mapped from an instrumentation
    # agent, or an instrumentation process sharing this container's processes.
    signs = []
    for name, words in LOADER_VARS:
        value = os.environ.get(name)
        if value and (words is None or any(w in value for w in words)):
            signs.append("%s=%s" % (name, value[:200]))
    if read("/etc/ld.so.preload"):
        signs.append("/etc/ld.so.preload lists " + read("/etc/ld.so.preload").replace("\n", " ")[:200])
    loaded = sorted({m.split(".")[0] for m in sys.modules if m.split(".")[0] in ("opentelemetry", "sitecustomize", "usercustomize")})
    signs += ["Python module %s loaded" % m for m in loaded]
    marks = ("auto-instrumentation", "opentelemetry", "otel-instrumentation")
    for line in (read("/proc/self/mountinfo") or "").splitlines():
        point = line.split()[4] if len(line.split()) > 4 else ""
        if any(m in point.lower() for m in marks):
            signs.append("mounted " + point)
    mapped = {l.split()[-1] for l in (read("/proc/self/maps") or "").splitlines() if l.split()[-1].startswith("/")}
    signs += ["mapped " + p for p in sorted(mapped) if any(m in p.lower() for m in marks)]
    for pid in filter(str.isdigit, os.listdir("/proc")):
        cmd = (read("/proc/%s/cmdline" % pid) or "").replace("\0", " ").strip()
        if pid != str(os.getpid()) and "instrumentation" in cmd.lower():
            signs.append("process %s: %s" % (pid, cmd[:200]))
    return {"signs": "; ".join(signs) or "none"}

def facts():
    env = {k: os.environ.get(k) for k in ("HTTP_OTEL_EXPORTER_OTLP_ENDPOINT",
                                          "GRPC_OTEL_EXPORTER_OTLP_ENDPOINT",
                                          "OTEL_EXPORTER_OTLP_CERTIFICATE")}
    st = os.statvfs("/")
    report = {
        "deploymentId": os.environ.get("CTT_DEPLOYMENT_ID"),
        "service": os.environ.get("CTT_SERVICE"),
        "startedAt": STARTED,
        "readyAt": READY_AT,
        "reportedAt": time.time(),
        "env": env,
        "memory": {"cgroupMax": read("/sys/fs/cgroup/memory.max") or read("/sys/fs/cgroup/memory/memory.limit_in_bytes"), **meminfo()},
        "cpu": {"cgroupMax": read("/sys/fs/cgroup/cpu.max"), "count": os.cpu_count(),
                "affinity": len(os.sched_getaffinity(0))},
        "storage": {"freeBytes": st.f_bavail * st.f_frsize},
        "instrumentation": instrumentation(),
    }
    report["memory"]["effectiveBytes"] = effective_memory(report["memory"])
    report["cpu"]["effectiveCores"] = effective_cores(report["cpu"])
    if os.environ.get("CTT_STAT_PATHS"):
        report["files"] = file_modes()
    if env["HTTP_OTEL_EXPORTER_OTLP_ENDPOINT"]:
        report["otlp"] = send_otlp(env["HTTP_OTEL_EXPORTER_OTLP_ENDPOINT"])
    return report

def process_start():
    # When this process started (it is the container's first process), from
    # /proc: exact, unlike the time of the first report.
    try:
        ticks = int(read("/proc/self/stat").rsplit(")", 1)[1].split()[19])
        boot = next(int(l.split()[1]) for l in read("/proc/stat").splitlines() if l.startswith("btime"))
        return boot + ticks / os.sysconf("SC_CLK_TCK")
    except Exception:
        return time.time()

def get_ready():
    # With CTT_READY_AFTER=<s>, the container reports itself healthy after that
    # long: its healthcheck tests for /tmp/ready.
    global READY_AT
    time.sleep(float(os.environ["CTT_READY_AFTER"]))
    open("/tmp/ready", "w").close()
    READY_AT = time.time()

# Reports every 30 seconds while it runs, so a scenario sees a fresh report
# also when the deployment was already running before it started.
STARTED = process_start()
READY_AT = None
if os.environ.get("CTT_READY_AFTER"):
    threading.Thread(target=get_ready, daemon=True).start()
url = "%s/%s/%s" % (os.environ["CTT_REPORT_URL"].rstrip("/"), os.environ.get("CTT_DEPLOYMENT_ID"), os.environ.get("CTT_SERVICE"))
while True:
    try:
        req = urllib.request.Request(url, data=json.dumps(facts()).encode(), method="POST",
                                     headers={"Content-Type": "application/json"})
        with urllib.request.urlopen(req, timeout=10, context=ssl._create_unverified_context()) as r:
            print("reported to the CTT:", r.status, flush=True)
    except Exception as e:
        print("report to the CTT failed:", e, flush=True)
    time.sleep(30)
