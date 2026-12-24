// Command osi-release-smoke is the 1.0 release smoke. It starts a built
// osi-edge as the gateway does (fresh card, test hooks off) against loopback
// stand-ins for ChirpStack and the local MQTT broker, and drives a synthetic
// valve over HTTP: timed open, close and cancel.
//
// It then builds osi-edge four more times, each with one valve path broken,
// and requires the same run to fail at exactly that step. It is a program and
// not a go test: a test run that matches no test passes, and this must not.
//
// scripts/go-release-smoke.sh is the entry point. It must run as root (a user
// namespace is enough), because the farm boot accepts only root-owned paths.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	gatewayEUI = "0016C001F1000001"
	valveEUI   = "A840410000000001"
	valvePath  = "/api/valve/" + valveEUI
	apiKey     = "synthetic-key"
	actuators  = "synthetic-actuators"
	profile    = "synthetic-strega"
)

// controls are the negative controls: one edit of the product source each,
// and the step that must notice it.
var controls = []struct{ step, fault, file, old, new string }{
	{"open", "the timed open sends the timed-close opcode", "valve_transport.go",
		"port, frame := uint32(2), []byte{0x41, byte(minutes)}", "port, frame := uint32(2), []byte{0x40, byte(minutes)}"},
	{"open", "wrong device on enqueue", "valve_transport.go",
		`DevEui: eui, FPort: port, Data: frame`, `DevEui: "` + gatewayEUI + `", FPort: port, Data: frame`},
	{"close", "the close sends the open byte", "valve_transport.go",
		"port, frame = 1, []byte{0x30}", "port, frame = 1, []byte{0x31}"},
	{"cancel", "the cancel answers without flushing the queue", "valve_cancel.go",
		`if scope != "not_queued" {`, `if scope == "disabled by the smoke control" {`},
}

// failure is a failed check, named by its step.
type failure struct{ step, detail string }

func main() {
	binary := flag.String("binary", "", "the osi-edge under test")
	repo := flag.String("repo", "", "the repository root")
	work := flag.String("work", "", "an existing scratch directory")
	flag.Parse()
	if *binary == "" || *repo == "" || *work == "" || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(*binary, *repo, *work); err != nil {
		fmt.Fprintln(os.Stderr, "RELEASE SMOKE FAILED:", err)
		os.Exit(1)
	}
	fmt.Printf("RELEASE SMOKE PASSED: open, close and cancel; %d of %d broken builds refused\n", len(controls), len(controls))
}

func run(binary, repo, work string) error {
	fmt.Println("candidate:")
	if f := smoke(binary, repo, filepath.Join(work, "candidate")); f != nil {
		return fmt.Errorf("%s: %s", f.step, f.detail)
	}
	for i, c := range controls {
		fmt.Printf("negative control: %s\n", c.fault)
		dir := filepath.Join(work, fmt.Sprintf("control-%d-%s", i, c.step))
		broken, err := buildBroken(repo, dir, c.file, c.old, c.new)
		if err != nil {
			return fmt.Errorf("control %s: %w", c.step, err)
		}
		f := smoke(broken, repo, filepath.Join(dir, "card"))
		if f == nil {
			return fmt.Errorf("control %s: the smoke passed although %s", c.step, c.fault)
		}
		if f.step != c.step {
			return fmt.Errorf("control %s: failed at %s instead: %s", c.step, f.step, f.detail)
		}
		fmt.Printf("  refused at %s: %s\n", f.step, f.detail)
	}
	return nil
}

// buildBroken builds osi-edge with one edit applied through -overlay, so the
// repository itself is never changed. GOARCH comes from the environment.
func buildBroken(repo, dir, file, old, edit string) (string, error) {
	module := filepath.Join(repo, "edge/go")
	source := filepath.Join(module, "cmd/osi-edge", file)
	text, err := os.ReadFile(source)
	if err != nil {
		return "", err
	}
	if n := strings.Count(string(text), old); n != 1 {
		return "", fmt.Errorf("%s has %d matches for %q, want 1; update the control", file, n, old)
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		return "", err
	}
	edited := filepath.Join(dir, file)
	if err := os.WriteFile(edited, []byte(strings.Replace(string(text), old, edit, 1)), 0o644); err != nil {
		return "", err
	}
	overlay, err := json.Marshal(map[string]map[string]string{"Replace": {source: edited}})
	if err != nil {
		return "", err
	}
	list, binary := filepath.Join(dir, "overlay.json"), filepath.Join(dir, "osi-edge")
	if err := os.WriteFile(list, overlay, 0o644); err != nil {
		return "", err
	}
	build := exec.Command("go", "build", "-buildvcs=false", "-mod=readonly", "-overlay", list, "-o", binary, "./cmd/osi-edge")
	build.Dir = module
	if out, err := build.CombinedOutput(); err != nil {
		return "", fmt.Errorf("build: %w\n%s", err, out)
	}
	return binary, nil
}

// gateway is one synthetic card with its stand-ins and running backend.
type gateway struct {
	binary, root, address, token string
	step                         string
	radio                        *radio
	broker                       *broker
	backend                      *exec.Cmd
	exited                       chan error
	log                          *os.File
	frames                       int
}

// smoke runs the whole scenario on a fresh card and returns the first failed
// check, or nil. Every ChirpStack call is accounted for: each step compares
// all calls since the previous one, so an extra or late frame fails too.
func smoke(binary, repo, root string) (failed *failure) {
	g := &gateway{binary: binary, root: root, step: "setup"}
	defer func() {
		if g.backend != nil {
			_ = g.backend.Process.Kill()
			<-g.exited
		}
		if p := recover(); p != nil {
			f, ok := p.(failure)
			if !ok {
				panic(p)
			}
			failed = &f
			fmt.Printf("  backend log:\n%s", g.output())
		}
	}()
	g.prepareCard(repo)

	g.begin("start")
	g.start()
	g.check(strings.Contains(g.output(), "created the database from the 0.9 seed"), "no fresh database was created")

	g.begin("sign-in")
	account := map[string]any{"username": "synthetic-admin", "password": "synthetic-password"}
	g.request("POST", "/auth/register", account, 201)
	g.token, _ = g.request("POST", "/auth/login", account, 200)["token"].(string)
	g.check(g.token != "", "login returned no token")

	g.begin("claim")
	g.request("POST", "/api/devices", map[string]any{"deveui": valveEUI, "name": "Synthetic valve", "type_id": "STREGA_VALVE",
		"appkey": "0123456789ABCDEF0123456789ABCDEF"}, 201)
	g.calls("Get", "Create", "GetKeys", "CreateKeys")

	g.begin("open")
	token := g.token
	g.token = ""
	g.request("POST", valvePath, map[string]any{"action": "OPEN_FOR_DURATION", "duration_minutes": 5}, 401)
	g.token = token
	g.request("POST", valvePath, map[string]any{"action": "OPEN"}, 400) // no duration
	g.calls()
	reply := g.request("POST", valvePath, map[string]any{"action": "OPEN_FOR_DURATION", "duration_minutes": 5}, 202)
	g.check(reply["status"] == "queued" && reply["transportPhase"] == "ACCEPTED", "reply %v", reply)
	g.calls("Enqueue 2 4105")
	g.await("OPEN_COMMANDED", func(v map[string]any) bool { return actuation(v, "PENDING_OBSERVATION", 300) })
	g.report("1")
	g.await("OPEN", func(v map[string]any) bool {
		return v["current_state"] == "OPEN" && actuation(v, "OBSERVED_RUNNING", 300)
	})

	g.begin("close")
	reply = g.request("POST", valvePath, map[string]any{"action": "CLOSE"}, 202)
	g.check(reply["status"] == "queued" && reply["transportPhase"] == "ACCEPTED", "reply %v", reply)
	g.calls("Enqueue 1 30")
	g.report("0")
	g.await("CLOSED", func(v map[string]any) bool { return v["current_state"] == "CLOSED" && v["active_actuation"] == nil })

	// The second open is still queued when the backend restarts on the same
	// card: it must be remembered, and not sent again.
	g.begin("restart")
	g.request("POST", valvePath, map[string]any{"action": "OPEN_FOR_DURATION", "duration_minutes": 2}, 202)
	g.calls("Enqueue 2 4102")
	g.stop()
	g.start()
	// Leave the open queued across the 10, 20, 35 and 90 second timers.
	fmt.Println("  watching for a replay for 100 seconds")
	time.Sleep(100 * time.Second)
	g.await("OPEN_COMMANDED", func(v map[string]any) bool { return actuation(v, "PENDING_OBSERVATION", 120) })
	g.calls()
	g.check(g.radio.queued() == 1, "%d queued frames, want the open", g.radio.queued())

	g.begin("cancel")
	const cancel = "/api/v1/valves/" + valveEUI + "/cancel"
	reply = g.request("POST", cancel, map[string]any{"reason": "release smoke"}, 200)
	g.check(reply["outcome"] == "cancelled" && reply["queue_scope"] == "target_only", "reply %v", reply)
	g.calls("GetQueue", "FlushQueue")
	g.check(g.radio.queued() == 0, "%d frames still queued after the cancel", g.radio.queued())
	g.await("CANCELLED", func(v map[string]any) bool { return v["target_state"] == "CLOSED" && v["active_actuation"] == nil })
	g.request("POST", cancel, map[string]any{}, 404) // nothing left to cancel
	g.calls()

	g.check(g.radio.queued() == 0, "%d frames queued before stop", g.radio.queued())
	g.begin("stop")
	g.stop()
	g.calls()
	return nil
}

// output is what the backend has written so far, over all its starts.
func (g *gateway) output() string {
	if g.log == nil {
		return ""
	}
	text, _ := os.ReadFile(g.log.Name())
	return string(text)
}

func (g *gateway) begin(step string) {
	g.step = step
	fmt.Println("  " + step)
}

func (g *gateway) check(ok bool, format string, args ...any) {
	if !ok {
		panic(failure{g.step, fmt.Sprintf(format, args...)})
	}
}

func (g *gateway) must(err error) { g.check(err == nil, "%v", err) }

// calls requires exactly these ChirpStack calls since the last comparison.
func (g *gateway) calls(want ...string) {
	got := g.radio.take()
	g.check(slices.Equal(got, want), "ChirpStack calls %q, want %q", got, want)
}

// prepareCard stages what the image carries: the 0.9 seed and its manifest
// (the binary pins both digests), the ChirpStack file and the NTP marker. It
// creates no database.
func (g *gateway) prepareCard(repo string) {
	for to, from := range map[string]string{
		"usr/share/db/farming.db":           "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/db/farming.db",
		"usr/share/osi-edge/CHECKSUMS.json": "database/migrations/ordered/CHECKSUMS.json",
	} {
		data, err := os.ReadFile(filepath.Join(repo, from))
		g.must(err)
		g.write(to, data)
	}
	for _, dir := range []string{"tmp/lock", "tmp/run"} {
		g.must(os.MkdirAll(filepath.Join(g.root, dir), 0o755))
	}
	var err error
	g.log, err = os.Create(filepath.Join(g.root, "backend.log"))
	g.must(err)
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	g.must(err)
	uptime, err := os.ReadFile("/proc/uptime")
	g.must(err)
	seconds, err := strconv.ParseFloat(strings.Fields(string(uptime))[0], 64)
	g.must(err)
	marker, err := json.Marshal(map[string]any{"boot_id": strings.TrimSpace(string(boot)),
		"epoch_ms": time.Now().UnixMilli(), "uptime_ms": int64(seconds * 1000), "stratum": 2})
	g.must(err)
	g.write("var/run/osi-irrigation-clock.json", marker)

	g.radio, err = startRadio()
	g.must(err)
	g.broker, err = startBroker()
	g.must(err)
	g.write("srv/node-red/.chirpstack.env", []byte("CHIRPSTACK_API_URL=http://"+g.radio.address+"\nCHIRPSTACK_API_KEY="+apiKey+"\n"))
}

func (g *gateway) write(path string, data []byte) {
	path = filepath.Join(g.root, path)
	g.must(os.MkdirAll(filepath.Dir(path), 0o755))
	g.must(os.WriteFile(path, data, 0o644))
}

// start runs the binary with the variables the init script sets, plus the
// card's root. OSI_EDGE_TEST_HOOKS is not set, so its own timers run.
func (g *gateway) start() {
	probe, err := net.Listen("tcp4", "127.0.0.1:0")
	g.must(err)
	g.address = probe.Addr().String()
	g.must(probe.Close())
	cmd := exec.Command(g.binary)
	cmd.Dir = g.root
	cmd.Stdout, cmd.Stderr = g.log, g.log
	cmd.Env = []string{
		"PATH=/nonexistent", "TZ=UTC",
		"OSI_EDGE_DATA_ROOT=" + g.root, "OSI_EDGE_DB=" + filepath.Join(g.root, "data/db/farming.db"),
		"OSI_EDGE_GUI_DIR=" + filepath.Join(g.root, "gui"),
		"OSI_EDGE_HTTP_ADDR=" + g.address, "OSI_EDGE_MQTT_URL=tcp://" + g.broker.address,
		"DEVICE_EUI=" + gatewayEUI, "OSI_SCOPED_ACCESS=0",
		"CHIRPSTACK_APP_ACTUATORS=" + actuators, "CHIRPSTACK_PROFILE_STREGA=" + profile,
	}
	g.must(cmd.Start())
	g.backend, g.exited = cmd, make(chan error, 1)
	exited := g.exited
	go func() { exited <- cmd.Wait() }()
	// The backend listens only once its MQTT subscription is up.
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if conn, err := net.Dial("tcp4", g.address); err == nil {
			conn.Close()
			return
		}
		select {
		case err := <-exited:
			g.backend = nil
			g.check(false, "the backend exited before it listened: %v", err)
		default:
		}
		g.check(time.Now().Before(deadline), "the backend does not listen after 60 s")
	}
}

// stop asks the backend to end as procd does and requires a clean exit.
func (g *gateway) stop() {
	g.must(g.backend.Process.Signal(syscall.SIGTERM))
	select {
	case err := <-g.exited:
		g.backend = nil
		g.check(err == nil, "the backend ended with %v", err)
	case <-time.After(30 * time.Second):
		g.check(false, "the backend still runs 30 s after SIGTERM")
	}
}

var client = &http.Client{Timeout: 30 * time.Second}

func (g *gateway) request(method, path string, body any, status int) map[string]any {
	data, err := json.Marshal(body)
	g.must(err)
	request, err := http.NewRequest(method, "http://"+g.address+path, bytes.NewReader(data))
	g.must(err)
	request.Header.Set("Content-Type", "application/json")
	if g.token != "" {
		request.Header.Set("Authorization", "Bearer "+g.token)
	}
	response, err := client.Do(request)
	g.must(err)
	defer response.Body.Close()
	text, err := io.ReadAll(response.Body)
	g.must(err)
	g.check(response.StatusCode == status, "%s %s answered %d, want %d: %s", method, path, response.StatusCode, status, text)
	var reply map[string]any
	g.must(json.Unmarshal(text, &reply))
	return reply
}

// await polls GET /api/valves, as the dashboard does, until ok accepts it.
func (g *gateway) await(want string, ok func(map[string]any) bool) {
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		valves, _ := g.request("GET", "/api/valves", nil, 200)["valves"].([]any)
		g.check(len(valves) == 1, "%d valves listed, want 1", len(valves))
		valve, _ := valves[0].(map[string]any)
		if ok(valve) {
			return
		}
		g.check(time.Now().Before(deadline), "the valve never showed %s: %v", want, valve)
	}
}

func actuation(valve map[string]any, state string, seconds float64) bool {
	active, _ := valve["active_actuation"].(map[string]any)
	return active["reconciliation_state"] == state && active["duration_seconds"] == seconds
}

// report is the valve's next uplink: it takes the queued frames, as a class A
// downlink window does, and reports its position on the local broker.
func (g *gateway) report(position string) {
	g.radio.deliver()
	g.frames++
	uplink, err := json.Marshal(map[string]any{
		"deduplicationId": fmt.Sprintf("00000000-0000-4000-8000-%012d", g.frames),
		"time":            time.Now().UTC().Format(time.RFC3339Nano),
		"deviceInfo": map[string]any{"applicationId": actuators, "deviceProfileId": profile,
			"deviceProfileName": "STREGA", "devEui": valveEUI},
		"fCnt": g.frames, "fPort": 1, "object": map[string]any{"Valve": position},
	})
	g.must(err)
	g.must(g.broker.publish("application/"+actuators+"/device/"+valveEUI+"/event/up", uplink))
}
