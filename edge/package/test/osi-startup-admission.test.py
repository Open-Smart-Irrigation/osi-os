"""Exercise the shipped rc.common admission boundary with synthetic procd and writers."""

import fcntl
import os
from pathlib import Path
import re
import subprocess
import tempfile
import time
import unittest

ROOT = Path(__file__).resolve().parents[3]
SELECTOR = ROOT / "edge/package/files/usr/sbin/osi-backend"
RC_COMMON = ROOT / "openwrt/package/base-files/files/etc/rc.common"
EDGE_INIT = ROOT / "edge/package/files/etc/init.d/osi-edge"
NODE_RED_INIT = ROOT / "feeds/chirpstack-openwrt-feed/apps/node-red/files/node-red.init"

POLL = """
poll() {
    for i in $(seq 1 120); do
        [ ! -e "$ROOT/$1" ] || return 0
        /bin/sleep 0.025
    done
    exit 99
}
"""


def function(source, name):
    return re.search(rf"^{name}\(\) \{{\n.*?^\}}", source, re.M | re.S).group()


class StartupAdmission(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory(dir=os.environ["OSI_TEST_SCRATCH"])
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name)
        for path in ("bin", "etc/init.d", "etc/rc.d", "lib/functions",
                     "usr/sbin", "var/lock", "var/run", "run", "data/osi-backend"):
            (self.root / path).mkdir(parents=True)
        self.env = dict(os.environ, ROOT=str(self.root), IPKG_INSTROOT=str(self.root),
                        OSI_BACKEND_ROOT=str(self.root),
                        OSI_BACKEND_RUNNING_DIR=str(self.root / "run"),
                        OSI_BACKEND_WAIT_SECONDS="2",
                        OSI_BACKEND_REBOOT=str(self.root / "bin/reboot"),
                        PATH=f"{self.root / 'bin'}:{os.environ['PATH']}")
        (self.root / "usr/sbin/osi-backend").symlink_to(SELECTOR)
        (self.root / "rc.common").symlink_to(RC_COMMON)
        self.put("lib/functions/service.sh")
        self.put("lib/functions.sh", """
list_contains() {
    case " $ALL_COMMANDS " in *" $2 "*) return 0 ;; *) return 1 ;; esac
}
""")
        self.put("lib/functions/procd.sh", POLL + r"""
svc=${initscript##*/}
procd_lock() {
    flock -n 1000 2>/dev/null || {
        exec 1000>"$ROOT/var/lock/procd_$svc.lock"
        flock 1000
    }
}
procd_lock
procd_open_service() { touch "$ROOT/open.$ROLE"; }
procd_close_service() {
    touch "$ROOT/submitting.$ROLE"
    if [ -e "$ROOT/hold-submit.$ROLE" ]; then poll "release-submit.$ROLE"; fi
    if [ -e "$ROOT/work.$ROLE" ]; then
        touch "$ROOT/registered.$svc"
        if [ -e "$ROOT/serve.$ROLE" ]; then
            if [ "$svc" = osi-edge ]; then touch "$ROOT/run/edge"; else touch "$ROOT/run/node-red"; fi
        fi
    else
        rm -f "$ROOT/registered.$svc"
    fi
}
procd_kill() {
    touch "$ROOT/stopped.$ROLE"
    rm -f "$ROOT/registered.$svc" "$ROOT/monitor.$svc"
    if [ "$svc" = osi-edge ]; then rm -f "$ROOT/run/edge"; else rm -f "$ROOT/run/node-red"; fi
}
""")
        for source, service in ((EDGE_INIT, "osi-edge"), (NODE_RED_INIT, "node-red")):
            text = source.read_text()
            if source == EDGE_INIT:
                opt_in = 'BACKEND="$ROOT/usr/sbin/osi-backend"\n' + "\n".join(
                    line for line in text.splitlines() if line.startswith("PROCD_START_LOCK="))
                admission = function(text, "start_admission") if "start_admission()" in text else ""
                start = text.index("start_service() {")
                gate = text.index('logger -t osi-edge "not selected', start)
                startup = text[start:text.index("\n", gate) + 1]
                extra = function(text, "boot") + '\nstart_fallback_monitor() { touch "$ROOT/monitor.osi-edge"; }\n'
                extra += 'tls_check_exec() { :; }\n'
            else:
                opt_in = ""
                admission = ""
                if "start_admission()" in text:
                    opt_in = text[text.index('if [ -x "${OSI_BACKEND_ROOT:-}/usr/sbin/osi-backend"'):
                                  text.index("start_admission()")]
                    admission = function(text, "start_admission")
                startup = text[text.index("start_service() {"):text.index("    mkdir -p /srv/$PACKAGE_NAME", text.index("start_service() {"))]
                extra = ""
            startup = startup.replace("/etc/osi-backend", "$ROOT/etc/osi-backend")
            body = '\n'.join(('USE_PROCD=1', 'START=99', 'STOP=99', POLL, opt_in, extra, admission,
                              startup, 'touch "$ROOT/work.$ROLE"',
                              'if [ -e "$ROOT/hold-work.$ROLE" ]; then poll "release-work.$ROLE"; fi',
                              '}'))
            self.script(f"etc/init.d/{service}", body, f"/bin/sh {self.root / 'rc.common'}")
        self.script("bin/ubus", r"""
if [ "$1" = -S ]; then shift; fi
if [ "$1" = -t ]; then
    [ "$2" = 2 ] || exit 2
    shift 2
fi
[ "$1 $2 $3" = "call service list" ] || exit 2
case "$4" in
    '{"name":"osi-edge"}') svc=osi-edge; name=runtime ;;
    '{"name":"node-red"}') svc=node-red; name=instance1 ;;
    *) exit 2 ;;
esac
if [ -e "$ROOT/registered.$svc" ]; then
    if [ -e "$ROOT/exhausted.$svc" ]; then running=false; else running=true; fi
    printf '{"%s":{"instances":{"%s":{"running":%s}}}}\n' "$svc" "$name" "$running"
elif [ -e "$ROOT/monitor.$svc" ]; then
    printf '{"%s":{"instances":{"fallback-monitor":{"running":true}}}}\n' "$svc"
else
    echo '{}'
fi
""")
        self.script("bin/jsonfilter", """
import json, re, sys
data = json.load(sys.stdin)
try:
    for name in re.findall(r'"([^"]+)"|\\.([\\w-]+)', sys.argv[2]):
        data = data[name[0] or name[1]]
except KeyError:
    sys.exit(1)
if sys.argv[1] == "-t":
    print("object" if isinstance(data, dict) else "string")
else:
    print(json.dumps(data))
""", os.path.realpath("/usr/bin/python3"))
        deploy = function((ROOT / "deploy.sh").read_text(), "repair_health_start")
        self.script("bin/repair", 'recovery_hold_present() { return 0; }\n'
                    'DB_PATH=synthetic\nNODE_RED_INIT="$ROOT/etc/init.d/node-red"\n'
                    + deploy + '\nrepair_health_start restart\n')
        self.script("bin/node", 'touch "$ROOT/read-only-health.$ROLE"\n')
        for command in ("logger", "sync"):
            self.script(f"bin/{command}", "exit 0\n")
        self.script("bin/fsync", r"""
if [ "$1" = "$ROOT/etc" ] && [ -e "$ROOT/fail-flush" ] &&
   [ "$(cat "$ROOT/etc/osi-backend")" = node-red ]; then
    rm "$ROOT/fail-flush" "$ROOT/serving"
    python3 -c 'import time; print(time.monotonic_ns())' > "$ROOT/fault"
    exit 1
fi
[ -e "$1" ]
""")
        self.script("bin/reboot", r"""
touch "$ROOT/reboot-requested"
if [ -e "$ROOT/fail-reboot" ]; then
    rm "$ROOT/fail-reboot" "$ROOT/serving"
    python3 -c 'import time; print(time.monotonic_ns())' > "$ROOT/fault"
    exit 1
fi
""")
        self.script("bin/sleep", r"""
if [ "$ROLE" = worker ]; then touch "$ROOT/worker-waiting"; fi
exec /bin/sleep 0.03
""")

    def put(self, path, text=""):
        (self.root / path).write_text(text)

    def script(self, path, body, interpreter="/bin/sh"):
        self.put(path, f"#!{interpreter}\n" + body)
        (self.root / path).chmod(0o755)

    def spawn(self, command, role):
        process = subprocess.Popen(command, env=dict(self.env, ROLE=role),
                                   stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        self.addCleanup(process.wait, 8)
        return process

    def run_role(self, command, role):
        return self.spawn(command, role).wait(5)

    def init(self, service, action, role):
        return self.run_role([self.root / "etc/init.d" / service, action], role)

    def reached(self, path):
        deadline = time.monotonic() + 3
        while not (self.root / path).exists():
            self.assertLess(time.monotonic(), deadline, path)
            time.sleep(0.01)

    def assert_refused(self, result, role):
        self.assertEqual(result, 75)
        for event in ("work", "open", "submitting", "stopped"):
            self.assertFalse((self.root / f"{event}.{role}").exists(), event)

    def competing_start(self, old, new):
        self.put("etc/osi-backend", old + "\n")
        self.put("hold-work.outgoing")
        self.put("hold-submit.outgoing")
        old_service = "osi-edge" if old == "edge" else old
        new_service = "osi-edge" if new == "edge" else new
        start = self.spawn([self.root / "etc/init.d" / old_service, "boot"], "outgoing")
        self.addCleanup(self.put, "release-work.outgoing")
        self.addCleanup(self.put, "release-submit.outgoing")
        self.reached("work.outgoing")
        # Force the visible choice at the barrier to exercise the guard even
        # when an external choice has become visible before a reboot.
        self.put("etc/osi-backend", new + "\n")
        self.assert_refused(self.init(new_service, "start", "early"), "early")
        if new == "node-red":
            self.assert_refused(self.run_role([self.root / "bin/repair"], "repair"), "repair")
            self.assertTrue((self.root / "read-only-health.repair").exists())
        self.put("release-work.outgoing")
        self.reached("submitting.outgoing")
        self.assert_refused(self.init(new_service, "start", "submit"), "submit")
        self.put("release-submit.outgoing")
        self.assertEqual(start.wait(5), 0)
        self.assertTrue((self.root / f"registered.{old_service}").exists())
        self.assert_refused(self.init(new_service, "restart", "registered"), "registered")
        self.assertTrue((self.root / f"registered.{old_service}").exists())

    def test_go_blocks_node_payload_at_both_startup_boundaries(self):
        self.competing_start("edge", "node-red")

    def test_node_red_blocks_go_boot_writer_at_both_startup_boundaries(self):
        self.competing_start("node-red", "edge")

    def test_refused_or_delayed_reboot_blocks_direct_and_repair_start(self):
        self.put("etc/osi-backend", "edge\n")
        self.put("run/edge")
        self.put("registered.osi-edge")
        self.put("fail-reboot")
        self.script("bin/reboot", """
touch "$ROOT/reboot-requested"
direct_result=0
ROLE=direct "$ROOT/etc/init.d/node-red" start || direct_result=$?
echo "$direct_result" > "$ROOT/result.direct"
repair_result=0
ROLE=repair "$ROOT/bin/repair" || repair_result=$?
echo "$repair_result" > "$ROOT/result.repair"
exit 1
""")
        self.assertEqual(self.run_role([SELECTOR, "use", "node-red"], "selector"), 1)
        self.assertTrue((self.root / "reboot-requested").exists())
        for role in ("direct", "repair"):
            result = int((self.root / f"result.{role}").read_text())
            self.assert_refused(result, role)
        self.assertTrue((self.root / "read-only-health.repair").exists())
        self.assertTrue((self.root / "registered.osi-edge").exists())
        self.assertEqual((self.root / "etc/osi-backend").read_text(), "edge\n")

    def test_delayed_reboot_after_selector_unlock_still_blocks_node_red(self):
        self.put("etc/osi-backend", "edge\n")
        self.put("run/edge")
        self.put("registered.osi-edge")
        self.assertEqual(self.run_role([SELECTOR, "use", "node-red"], "selector"), 0)
        self.assertEqual((self.root / "etc/osi-backend").read_text(), "node-red\n")
        self.assertTrue((self.root / "reboot-requested").exists())
        self.assert_refused(self.init("node-red", "start", "direct"), "direct")
        self.assert_refused(self.run_role([self.root / "bin/repair"], "repair"), "repair")
        self.assertTrue((self.root / "registered.osi-edge").exists())

    def test_legacy_node_red_boot_needs_no_selector(self):
        (self.root / "usr/sbin/osi-backend").unlink()
        (self.root / "etc/init.d/osi-edge").unlink()
        self.put("serve.legacy")
        self.assertEqual(self.init("node-red", "boot", "legacy"), 0)
        self.assertTrue((self.root / "run/node-red").exists())

    def test_boot_worker_rechecks_failure_after_waiting_for_go_lifecycle(self):
        self.put("etc/osi-backend", "edge\n")
        failure = self.root / "var/run/osi-edge-boot.failed"
        failure.write_text("old failure\n")
        with (self.root / "var/lock/procd_osi-edge.lock").open("w") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            worker = self.spawn([SELECTOR, "use", "node-red", "--reason", "boot-runner"], "worker")
            self.reached("worker-waiting")
            failure.unlink()
            self.put("registered.osi-edge")
        self.assertEqual(worker.wait(5), 0)
        self.assertFalse((self.root / "work.worker").exists())
        self.assertFalse((self.root / "data/osi-backend/fallback.log").exists())
        self.assertFalse((self.root / "reboot-requested").exists())
        self.assertTrue((self.root / "registered.osi-edge").exists())
        self.assertEqual((self.root / "etc/osi-backend").read_text(), "edge\n")

    def test_boot_only_monitor_and_node_red_can_start_together(self):
        self.put("etc/osi-backend", "node-red\n")
        self.put("data/osi-backend/fallback.log.pending")
        self.assertEqual(self.init("osi-edge", "boot", "monitor"), 0)
        self.assertTrue((self.root / "monitor.osi-edge").exists())
        self.assertFalse((self.root / "work.monitor").exists())
        self.put("serve.node")
        self.assertEqual(self.init("node-red", "boot", "node"), 0)
        self.assertTrue((self.root / "monitor.osi-edge").exists())
        self.assertTrue((self.root / "run/node-red").exists())

    def test_direct_go_preserves_boot_monitor_during_registered_node_backoff(self):
        self.put("etc/osi-backend", "edge\n")
        self.put("data/osi-backend/fallback.log.pending")
        self.assertEqual(self.init("osi-edge", "boot", "monitor"), 0)
        self.put("registered.node-red")
        self.assert_refused(self.init("osi-edge", "start", "direct"), "direct")
        self.assertTrue((self.root / "monitor.osi-edge").exists())
        self.assertTrue((self.root / "registered.node-red").exists())

    def test_runtime_fallback_reuses_ownership_of_exhausted_registration(self):
        self.put("etc/osi-backend", "edge\n")
        self.put("registered.osi-edge")
        self.put("exhausted.osi-edge")
        self.put("serve.worker")
        self.assertEqual(self.run_role([SELECTOR, "use", "node-red", "--reason", "runtime-crash-loop"], "worker"), 0)
        self.assertTrue((self.root / "run/node-red").exists())
        self.assertFalse((self.root / "registered.osi-edge").exists())
        self.assertFalse((self.root / "reboot-requested").exists())

    def test_boot_runner_fallback_and_selected_restart_reuse_selector_lock(self):
        self.put("etc/osi-backend", "edge\n")
        self.put("var/run/osi-edge-boot.failed", "runner failed\n")
        self.put("serve.worker")
        self.assertEqual(self.run_role([SELECTOR, "use", "node-red", "--reason", "boot-runner"], "worker"), 0)
        self.assertFalse((self.root / "reboot-requested").exists())
        self.assertTrue((self.root / "run/node-red").exists())
        self.put("serve.identity")
        self.assertEqual(self.run_role([SELECTOR, "restart"], "identity"), 0)
        self.assertTrue((self.root / "stopped.identity").exists())
        self.assertTrue((self.root / "run/node-red").exists())

    def check_restore(self, fault, expect_reboot):
        self.put("etc/osi-backend", "edge\n")
        self.put("run/edge")
        self.put("registered.osi-edge")
        self.put("serving")
        self.put(fault)
        script = self.root / "bin/old-runtime"
        self.script("bin/old-runtime", POLL + """
poll fault
while [ "$(cat "$ROOT/etc/osi-backend")" != edge ]; do /bin/sleep 0.01; done
touch "$ROOT/serving"
python3 -c 'import time; print(time.monotonic_ns())' > "$ROOT/ready-time"
""")
        old = self.spawn([script], "old")
        self.assertEqual(self.run_role([SELECTOR, "use", "node-red"], "selector"), 1)
        self.assertEqual(old.wait(5), 0)
        elapsed = int((self.root / "ready-time").read_text()) - int((self.root / "fault").read_text())
        self.assertGreaterEqual(elapsed, 0)
        self.assertLessEqual(elapsed, int(self.env["OSI_BACKEND_WAIT_SECONDS"]) * 10**9)
        self.assertTrue((self.root / "serving").exists())
        self.assertTrue((self.root / "registered.osi-edge").exists())
        self.assertEqual((self.root / "reboot-requested").exists(), expect_reboot)
        self.assertFalse((self.root / "registered.node-red").exists())

    def test_one_shot_post_rename_flush_fault_restores_old_runtime_choice(self):
        self.check_restore("fail-flush", False)

    def test_one_shot_reboot_refusal_restores_old_runtime_choice(self):
        self.check_restore("fail-reboot", True)


if __name__ == "__main__":
    unittest.main()
