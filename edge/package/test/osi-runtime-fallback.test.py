"""Exercise the packaged init and selector with a host model of procd."""

import fcntl
import json
import os
from pathlib import Path
import shutil
import signal
import subprocess
import tempfile
import time
import unittest


FILES = Path(__file__).resolve().parents[1] / "files"
INIT = Path(os.environ.get("OSI_EDGE_TEST_INIT", FILES / "etc/init.d/osi-edge"))
BACKEND = FILES / "usr/sbin/osi-backend"
NODE = Path(shutil.which("node")).resolve()


class RuntimeFallback(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory(dir=os.environ["OSI_TEST_SCRATCH"])
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name)
        for directory in ("bin", "etc/init.d", "var/lock", "var/run", "run"):
            (self.root / directory).mkdir(parents=True, exist_ok=True)
        node = NODE
        if node.name != "node":
            # Match the package's executable name even on hosts with a versioned Node binary.
            node = self.root / "bin/node-stand-in/node"
            node.parent.mkdir()
            shutil.copy2(NODE, node)
        self.env = dict(os.environ, ROOT=str(self.root), OSI_BACKEND_ROOT=str(self.root),
                        OSI_BACKEND_WAIT_SECONDS="1", TEST_NODE=str(node),
                        PATH=f"{self.root}/bin:{os.environ['PATH']}")
        self.env.pop("OSI_BACKEND_RUNNING_DIR", None)
        self.choice = self.root / "etc/osi-backend"
        self.choice.write_text("edge\n")
        self.marker = self.root / "data/osi-backend/fallback.log"
        self.pending = self.marker.with_suffix(".log.pending")
        self.status = self.root / "status.json"
        self.status.write_text("{}")
        self.monitor = None

        init = INIT.read_text()
        for path in ("/etc/osi-backend", "/var/", "/data/db/", "/srv/",
                     "/usr/libexec/osi-gateway-identity.sh", "/usr/bin/osi-edge"):
            init = init.replace(path, f"{self.root}{path}")
        init = init.replace("/usr/sbin/osi-backend", str(BACKEND))
        (self.root / "edge.init").write_text(init)
        self.script("usr/bin/osi-edge", """
            if [ "${1:-}" = tls-check ]; then
                [ ! -e "$ROOT/tls-fail" ] || { echo 'synthetic TLS check failed'; exit 1; }
                exit 0
            fi
            if [ -e "$ROOT/edge.healthy" ]; then exec /bin/sleep 60; fi
            exit 23
        """)
        self.script("bin/ubus", """
            [ "$*" = 'call service list {"name":"osi-edge"}' ]
            echo poll >> "$ROOT/ubus.calls"
            cat "$ROOT/status.json"
        """)
        self.script("bin/sleep", "exec /bin/sleep 0.05\n")
        self.script("bin/pgrep", """
            case "$*" in
                '-x node-red')
                    found=1
                    for file in "$ROOT/run/node-red" "$ROOT/run/node-red.init"; do
                        [ -f "$file" ] || continue
                        pid=$(cat "$file")
                        if [ "$(cat "/proc/$pid/comm" 2>/dev/null || true)" = node-red ]; then
                            printf '%s\\n' "$pid"
                            found=0
                        fi
                    done
                    exit "$found"
                    ;;
                *) exit 1 ;;
            esac
        """)
        self.script("bin/mv", """
            for destination do :; done
            case "$destination" in
                "$ROOT/etc/osi-backend") [ ! -e "$ROOT/choice.blocked" ] ;;
                "$ROOT/data/osi-backend/fallback.log") [ ! -e "$ROOT/record.blocked" ] ;;
                "$ROOT/data/osi-backend/fallback.log.previous") [ ! -e "$ROOT/archive.blocked" ] ;;
            esac
            exec /bin/mv "$@"
        """)
        for command in ("node", "sync", "logger"):
            self.script(f"bin/{command}", "exit 0\n")
        self.script("bin/jsonfilter", """import json, sys
try:
    assert sys.argv[1] == '-e' and len(sys.argv) == 3
    expression = sys.argv[2]
    value = json.load(sys.stdin)
    for part in expression.replace('["osi-edge"]', '.osi-edge').split('.')[1:]:
        value = value[part]
    print(value if isinstance(value, str) else json.dumps(value))
except (KeyError, ValueError):
    sys.exit(1)
""", interpreter=os.path.realpath("/usr/bin/python3"))
        self.script("etc/init.d/osi-edge", """
            exec 6>"$ROOT/var/lock/procd_osi-edge.lock"
            flock -w 2 6
            uci() { return 1; }
            procd_open_instance() { instance=${1:-instance1}; }
            procd_set_param() {
                kind=$1; shift
                case "$kind" in
                    command|respawn) printf '%s\\n' "$@" > "$ROOT/$instance.$kind" ;;
                esac
            }
            procd_close_instance() { :; }
            . "$ROOT/edge.init"
            start() { start_service; }
            case "$1" in
                start|boot|tls_check) "$1" ;;
                stop) echo '{}' > "$ROOT/status.json" ;;
                enable) touch "$ROOT/edge.enabled" ;;
                disable) rm -f "$ROOT/edge.enabled" ;;
            esac
        """)
        self.script("etc/init.d/node-red", """
            case "$1" in
                start)
                    [ ! -e "$ROOT/run/edge" ]
                    echo start >> "$ROOT/node-red.starts"
                    # rc.common succeeds at procd registration even when start_service refuses.
                    [ ! -e "$ROOT/node-red.held" ] || exit 0
                    setsid "$TEST_NODE" -e 'process.title = "node-red"; setInterval(() => {}, 1000)' \
                        </dev/null >/dev/null 2>&1 &
                    echo "$!" > "$ROOT/run/node-red"
                    while [ "$(cat "/proc/$!/comm")" != node-red ]; do /bin/sleep 0.02; done
                    ;;
                stop)
                    if [ -f "$ROOT/run/node-red" ]; then
                        kill "$(cat "$ROOT/run/node-red")" 2>/dev/null || true
                        rm "$ROOT/run/node-red"
                    fi
                    ;;
                enable) [ ! -e "$ROOT/enable.blocked" ]; touch "$ROOT/node-red.enabled" ;;
                enabled) [ -e "$ROOT/node-red.enabled" ] ;;
                disable) rm -f "$ROOT/node-red.enabled" ;;
            esac
        """)
        self.addCleanup(self.service, "node-red", "stop")
        self.addCleanup(self.stop_monitor)
        self.service("osi-edge", "enable")

    def script(self, path, body, interpreter="/bin/sh"):
        path = self.root / path
        path.parent.mkdir(parents=True, exist_ok=True)
        flags = " -e" if interpreter == "/bin/sh" else ""
        path.write_text(f"#!{interpreter}{flags}\n" + body)
        path.chmod(0o755)

    def run_command(self, *args, check=True):
        return subprocess.run(args, env=self.env, check=check, timeout=5,
                              text=True, capture_output=True)

    def service(self, name, command):
        return self.run_command(self.root / "etc/init.d" / name, command)

    def register(self, command="start"):
        self.service("osi-edge", command)
        monitor = self.root / "fallback-monitor.command"
        if monitor.exists():
            self.monitor = subprocess.Popen(monitor.read_text().splitlines(),
                                            env=self.env, start_new_session=True)

    def stop_monitor(self):
        if self.monitor and self.monitor.poll() is None:
            os.killpg(self.monitor.pid, signal.SIGTERM)
            self.monitor.wait(timeout=5)

    def set_runtime_status(self, *, running=False, retry=None):
        instance = {"running": running}
        if retry is not None:
            instance["respawn"] = {"retry": retry}
        temporary = self.status.with_suffix(".new")
        temporary.write_text(json.dumps({"osi-edge": {"instances": {"runtime": instance}}}))
        temporary.replace(self.status)

    def crashes(self, count):
        instance = "runtime" if (self.root / "runtime.command").exists() else "instance1"
        program = (self.root / f"{instance}.command").read_text().splitlines()
        threshold, delay, retry = map(int, (self.root / f"{instance}.respawn").read_text().splitlines())
        for attempt in range(1, count + 1):
            self.set_runtime_status(running=True, retry=retry)
            started = time.monotonic()
            result = self.run_command(*program, check=False)
            self.assertEqual(result.returncode, 23)
            self.assertLess(time.monotonic() - started, threshold)
            exhausted = retry > 0 and attempt > retry
            self.set_runtime_status(retry=None if exhausted else retry)
            if exhausted:
                break
            time.sleep(delay / 50)  # retain a visible respawn delay in the host model

    def wait_for(self, predicate, description):
        deadline = time.monotonic() + 4
        while time.monotonic() < deadline:
            if predicate():
                return
            time.sleep(0.05)
        self.fail(description)

    def assert_node_red_running(self):
        pid = int((self.root / "run/node-red").read_text())
        state = Path(f"/proc/{pid}/stat").read_text().rsplit(")", 1)[1].split()[0]
        self.assertNotEqual(state, "Z")

    def start_healthy_edge(self):
        (self.root / "edge.healthy").touch()
        program = (self.root / "runtime.command").read_text().splitlines()
        process = subprocess.Popen(program, env=self.env)
        self.addCleanup(self.stop_process, process)
        self.set_runtime_status(running=True, retry=2)
        return process

    @staticmethod
    def stop_process(process):
        process.terminate()
        process.wait(timeout=5)

    def test_repeated_crashes_fall_back_and_remain_sticky_until_explicit_switch(self):
        self.register()
        self.crashes(4)
        self.wait_for(lambda: (self.root / "run/node-red").exists()
                      and not (self.root / "edge.enabled").exists() and not self.pending.exists(),
                      "repeated Go exits did not leave Node-RED running")
        self.assert_node_red_running()
        self.assertEqual(self.choice.read_text(), "node-red\n")
        record = self.marker.read_text()
        self.assertIn("reason=runtime-crash-loop", record)
        status = self.run_command(BACKEND, "status").stdout
        self.assertIn("running: node-red", status)
        self.assertIn(record, status)
        self.stop_monitor()
        self.service("node-red", "stop")
        self.status.write_text("{}")  # procd state is volatile across reboot
        self.assertTrue((self.root / "node-red.enabled").exists())
        self.service("node-red", "start")
        self.assert_node_red_running()
        self.assertEqual(self.marker.read_text(), record)

        (self.root / "tls-fail").touch()
        result = self.run_command(BACKEND, "use", "edge", check=False)
        self.assertEqual(result.returncode, 1)
        self.assertEqual(self.marker.read_text(), record)
        self.assert_node_red_running()
        (self.root / "tls-fail").unlink()
        self.run_command(BACKEND, "use", "edge")
        self.assertEqual(self.choice.read_text(), "edge\n")
        self.assertTrue((self.root / "edge.enabled").exists())
        self.assertFalse((self.root / "run/node-red").exists())
        self.assertFalse(self.marker.exists())
        self.assertEqual(self.marker.with_suffix(".log.previous").read_text(), record)
        (self.root / "runtime.command").unlink()
        self.service("osi-edge", "boot")
        process = self.start_healthy_edge()
        self.assertIsNone(process.poll())

    def test_one_crash_and_intentional_service_restarts_stay_on_go(self):
        self.register()
        self.crashes(1)
        process = self.start_healthy_edge()
        time.sleep(0.2)
        self.assertIsNone(process.poll())
        for _ in range(4):
            self.set_runtime_status(running=True)  # procd stop disables respawn while Go exits
            time.sleep(0.1)
            self.status.write_text("{}")          # the stopped instance has been removed
            self.service("osi-edge", "start")
            self.set_runtime_status(running=True, retry=2)
        self.assertEqual(self.choice.read_text(), "edge\n")
        self.assertFalse(self.marker.exists())
        self.assertFalse((self.root / "run/node-red").exists())

    def test_restart_can_replace_exhausted_instance_before_fallback(self):
        self.register()
        calls = self.root / "ubus.calls"
        self.wait_for(calls.exists, "monitor did not query procd")
        with (self.root / "var/lock/procd_osi-edge.lock").open("r+") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            polls = calls.stat().st_size
            self.set_runtime_status()  # exhaustion while rc.common owns the lifecycle lock
            self.wait_for(lambda: calls.stat().st_size > polls + len("poll\n"),
                          "monitor did not see the exhausted instance during restart")
            self.assertFalse(self.marker.exists())
            self.set_runtime_status(running=True, retry=2)
        time.sleep(0.2)
        self.assertEqual(self.choice.read_text(), "edge\n")
        self.assertFalse(self.marker.exists())

    def test_refused_start_does_not_mistake_init_process_for_node_red(self):
        held = self.root / "node-red.held"
        held.touch()
        self.register()
        self.script("admin/node-red", "read -r input\n")
        command = subprocess.Popen([self.root / "admin/node-red", "restart"], stdin=subprocess.PIPE)
        self.addCleanup(self.stop_process, command)
        self.addCleanup(command.stdin.close)
        comm = Path(f"/proc/{command.pid}/comm")
        self.wait_for(lambda: comm.read_text().strip() == "node-red", "fixture init has the wrong comm")
        (self.root / "run/node-red.init").write_text(str(command.pid))
        self.crashes(4)
        starts = self.root / "node-red.starts"
        enabled = self.root / "edge.enabled"
        self.wait_for(lambda: not enabled.exists() or (starts.exists() and len(starts.read_text().splitlines()) >= 2),
                      "monitor did not handle the refused start")
        self.assertTrue(enabled.exists(), "Go was disabled with only a Node-RED init command running")
        self.assertNotIn("running: node-red", self.run_command(BACKEND, "status").stdout)
        held.unlink()
        self.wait_for(lambda: not enabled.exists(), "monitor did not finish after Node-RED became runnable")
        self.assert_node_red_running()
        self.assertIsNone(command.poll())

    def test_node_red_runs_while_choice_publication_is_blocked(self):
        choice_blocked = self.root / "choice.blocked"
        enable_blocked = self.root / "enable.blocked"
        choice_blocked.touch()
        enable_blocked.touch()
        self.register()
        self.crashes(4)
        self.wait_for((self.root / "run/node-red").exists, "Node-RED never started with an unwritable choice")
        self.assert_node_red_running()
        self.assertTrue(self.marker.exists())
        self.assertTrue(self.pending.exists())
        self.assertEqual(self.choice.read_text(), "edge\n")
        enabled = self.root / "edge.enabled"
        self.assertTrue(enabled.exists(), "Go was disabled before the Node-RED choice was published")
        enable_blocked.unlink()
        self.wait_for((self.root / "node-red.enabled").exists, "Node-RED boot enable was not retried")
        self.assertTrue(enabled.exists())
        choice_blocked.unlink()
        self.wait_for(lambda: not enabled.exists() and not self.pending.exists(),
                      "monitor did not retry choice publication")
        self.assert_node_red_running()
        self.assertEqual(self.choice.read_text(), "node-red\n")
        self.assertFalse(self.pending.exists())
        self.assertEqual((self.root / "node-red.starts").read_text().splitlines(), ["start"])

    def test_stale_record_does_not_trip_one_crash_or_block_switch_back(self):
        self.marker.parent.mkdir(parents=True)
        self.marker.write_text("prior reason=runtime-crash-loop previous=edge\n")
        self.pending.touch()
        (self.root / "archive.blocked").touch()
        self.choice.write_text("node-red\n")
        self.service("node-red", "start")
        self.run_command(BACKEND, "use", "edge")
        self.assertTrue(self.marker.exists(), "fixture did not retain the stale record")
        (self.root / "runtime.command").unlink()
        self.register("boot")
        self.crashes(1)
        time.sleep(0.3)
        self.assertEqual(self.choice.read_text(), "edge\n")
        self.assertFalse((self.root / "run/node-red").exists())
        self.assertFalse(self.pending.exists())

    def test_failed_fallback_record_write_cleans_temporary_file(self):
        (self.root / "record.blocked").touch()
        self.register()
        self.crashes(4)
        self.wait_for(lambda: not (self.root / "edge.enabled").exists(), "record failure blocked fallback")
        self.assert_node_red_running()
        self.assertFalse(self.marker.exists())
        self.assertFalse(list(self.marker.parent.glob("fallback.log.tmp.*")))

    def test_reboot_during_handoff_retries_node_red_start(self):
        (self.root / "node-red.held").touch()
        (self.root / "choice.blocked").touch()
        self.register()
        self.crashes(4)
        self.wait_for(lambda: (self.root / "node-red.starts").exists(), "fallback never attempted Node-RED")
        self.assertTrue((self.root / "edge.enabled").exists())
        self.assertTrue(self.marker.exists())
        self.assertTrue(self.pending.exists())
        self.assertEqual(self.choice.read_text(), "edge\n")
        self.stop_monitor()
        self.status.write_text("{}")
        (self.root / "fallback-monitor.command").unlink()
        (self.root / "runtime.command").unlink()
        self.register("boot")
        self.assertFalse((self.root / "runtime.command").exists())
        (self.root / "node-red.held").unlink()
        (self.root / "choice.blocked").unlink()
        self.wait_for(lambda: (self.root / "run/node-red").exists()
                      and not (self.root / "edge.enabled").exists() and not self.pending.exists(),
                      "boot did not finish fallback")
        self.assert_node_red_running()
        self.assertEqual(self.marker.read_text().count("reason=runtime-crash-loop"), 1)


if __name__ == "__main__":
    unittest.main(verbosity=2)
