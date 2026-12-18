//go:build linux && bootoracle

package farmboot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// ApplyBootDML against the shipped boot node under real Node-RED, on two
// synthetic inputs built from the accepted fixtures. The oracle is
// edge/boot/parity.js's oracleBoot (through oracle-bridge.js): the whole
// canonical flows.json under the pinned Node 20 runtime, booted twice per
// input. Selected without that runtime this test fails; it never skips.
//
// The two engines differ on purpose and are reported: the oracle runs the
// gateway line's SQLite, the Go side its own. A residual difference is a
// finding and fails the test; nothing is waived by table or by list.
//
// Known and not compared here: a statement error rolls back the whole Go
// update, while the source swallows it and keeps the earlier effects.

const (
	oracleNodeSHA    = "1608cc77d2bea1f19ba9185c9fcd32468947e31997182bcc690fcde94b108a91"
	oracleAddonSHA   = "c9bd0419f77efb3b5d3a691fda04e265f740ad8dc195f0b56003cdeac92e9a34"
	oraclePackageSHA = "a214a2173b20b324a83d5b63e7149038a6cfaff65459526586127d876d8152de"
	oracleLockSHA    = "9758786024931e89c61978d1ba629ab426aaaf4f87f6febe0984c9b56bd64161"
	oracleRepo       = "../../../.."
	oracleSmoke      = "scripts/fixtures/release-smoke"
	oracleComplete   = "sync-init: schema init complete"
)

type oracleLine struct {
	Level string `json:"level"`
	Msg   string `json:"msg"`
}

type oracleRun struct {
	Name        string       `json:"name"`
	DB          string       `json:"db"`
	StartedMs   int64        `json:"startedMs"`
	FinishedMs  int64        `json:"finishedMs"`
	Node        string       `json:"node"`
	SQLite      string       `json:"sqlite"`
	NodeRed     string       `json:"nodeRed"`
	SQLiteAddon string       `json:"sqliteAddon"`
	NativePaths []string     `json:"nativePaths"`
	SyncInit    []oracleLine `json:"syncInit"`
	Other       []oracleLine `json:"other"`
}

// oracleBinding checks the runtime pins and that the node the oracle will run,
// in the shipped flows, is the body the Go statements were taken from. It
// returns the repository root and the addon path.
func oracleBinding(t *testing.T, node string) (root, addon string) {
	t.Helper()
	root, err := filepath.Abs(oracleRepo)
	if err != nil {
		t.Fatal(err)
	}
	addon = filepath.Join(root, oracleSmoke, "node_modules/sqlite3/build/Release/node_sqlite3.node")
	readPinned(t, node, oracleNodeSHA)
	readPinned(t, addon, oracleAddonSHA) // the retained dependencies must be bound here
	readPinned(t, filepath.Join(root, oracleSmoke, "package.json"), oraclePackageSHA)
	readPinned(t, filepath.Join(root, oracleSmoke, "package-lock.json"), oracleLockSHA)
	dmlSource(t) // the generated boot JSON and its body are the pinned ones

	raw, err := os.ReadFile(filepath.Join(root, "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/flows.json"))
	if err != nil {
		t.Fatal(err)
	}
	var nodes []struct {
		ID   string `json:"id"`
		Func string `json:"func"`
	}
	if err := json.Unmarshal(raw, &nodes); err != nil {
		t.Fatal(err)
	}
	for _, n := range nodes {
		if n.ID == "sync-init-fn" {
			sum := sha256.Sum256([]byte(n.Func))
			if hex.EncodeToString(sum[:]) != bootFuncSHA {
				t.Fatal("the shipped sync-init node differs from the pinned boot body")
			}
			return root, addon
		}
	}
	t.Fatal("the shipped flows have no sync-init node")
	return "", ""
}

func oracleTail(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "(no log)"
	}
	return string(raw[max(0, len(raw)-4000):])
}

// oracleBridge boots the input twice. The bridge runs in its own process group,
// which is killed on timeout and checked empty afterwards, so no oracle child
// outlives the call.
func oracleBridge(t *testing.T, root, node, input, out string) []oracleRun {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 9*time.Minute)
	defer cancel()
	if deadline, ok := t.Deadline(); ok {
		var stop context.CancelFunc
		ctx, stop = context.WithDeadline(ctx, deadline.Add(-time.Minute))
		defer stop()
	}
	cmd := exec.CommandContext(ctx, node, filepath.Join(root, "edge/boot/oracle-bridge.js"), input, out)
	cmd.Dir = root
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + out, "TMPDIR=" + out, "LANG=C.UTF-8", "TZ=UTC", "OSI_ORACLE_NODE=" + node}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 10 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if cmd.Process != nil && syscall.Kill(-cmd.Process.Pid, 0) == nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		t.Error("a process of the oracle outlived the bridge and was killed")
	}
	if err != nil {
		t.Fatalf("oracle bridge: %v\n%s\nlog A:\n%s\nlog B:\n%s", err, stderr.String(),
			oracleTail(filepath.Join(out, "A", "oracle.log")), oracleTail(filepath.Join(out, "B", "oracle.log")))
	}
	var result struct {
		Runs []oracleRun `json:"runs"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil || len(result.Runs) != 2 {
		t.Fatalf("oracle bridge output is not two runs: %v", err)
	}
	return result.Runs
}

// oracleSettled copies a booted database, with its WAL if any, and converts the
// copy to the rollback journal so the strict preflight can read it. The rows
// and rowids are not rewritten.
func oracleSettled(t *testing.T, dbPath string) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "farming.db")
	for _, suffix := range []string{"", "-wal"} {
		raw, err := os.ReadFile(dbPath + suffix)
		if errors.Is(err, fs.ErrNotExist) && suffix != "" {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(out+suffix, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	db := dmlOpen(t, out, "rw", "busy_timeout(5000)")
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode=DELETE").Scan(&mode); err != nil || mode != "delete" {
		t.Fatalf("settle the oracle database: mode %q, %v", mode, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return out
}

// oracleCell names one differing cell; col is empty when a row is on one side only.
type oracleCell struct {
	table string
	row   int64
	col   string
}

func oracleCells(a, b dmlState) map[oracleCell]bool {
	out := map[oracleCell]bool{}
	one := func(x, y dmlState) {
		for table, rows := range x {
			for id, row := range rows {
				other, ok := y[table][id]
				if !ok {
					out[oracleCell{table, id, ""}] = true
					continue
				}
				for col, cell := range row {
					if value, ok := other[col]; !ok || value != cell {
						out[oracleCell{table, id, col}] = true
					}
				}
			}
		}
	}
	one(a, b)
	one(b, a)
	return out
}

// oracleShape is the storage class and the length of a typed cell, so a value
// inside the floor still has the form of a UUID or a stamp.
func oracleShape(cell string) string {
	class, _, _ := strings.Cut(cell, ":")
	return class + "/" + strconv.Itoa(len(cell))
}

// oracleCompare reports every difference between the oracle (run A) and the Go
// result after the accepted correlated-UUID and timestamp normalization. The
// floor is what A and B still differ in; inside it only the shape must agree.
// It returns the floor size.
func oracleCompare(t *testing.T, rawA, rawB, rawGo, normA, normB, normGo dmlState) int {
	t.Helper()
	var findings []string
	floor := oracleCells(normA, normB)
	for k := range floor {
		if k.col == "" {
			findings = append(findings, fmt.Sprintf("%s/%d: oracle runs A and B disagree on the row's presence", k.table, k.row))
			continue
		}
		if a, b, g := oracleShape(rawA[k.table][k.row][k.col]), oracleShape(rawB[k.table][k.row][k.col]), oracleShape(rawGo[k.table][k.row][k.col]); a != b || a != g {
			findings = append(findings, fmt.Sprintf("%s/%d/%s: shape inside the A-B floor: A %s, B %s, Go %s", k.table, k.row, k.col, a, b, g))
		}
	}
	for k := range oracleCells(normA, normGo) {
		switch {
		case k.col == "":
			findings = append(findings, fmt.Sprintf("%s/%d: row present in only one of oracle and Go", k.table, k.row))
		case !floor[k]:
			findings = append(findings, fmt.Sprintf("%s/%d/%s: oracle %s, Go %s", k.table, k.row, k.col, normA[k.table][k.row][k.col], normGo[k.table][k.row][k.col]))
		}
	}
	for table := range normA {
		if _, ok := normGo[table]; !ok {
			findings = append(findings, table+": table missing on the Go side")
		}
	}
	for table := range normGo {
		if _, ok := normA[table]; !ok {
			findings = append(findings, table+": table missing on the oracle side")
		}
	}
	slices.Sort(findings)
	if len(findings) != 0 {
		t.Errorf("%d residual differences from the real oracle:\n%s", len(findings), strings.Join(findings[:min(40, len(findings))], "\n"))
	}
	return len(floor)
}

func TestBootDMLRealOracle(t *testing.T) {
	node := os.Getenv("OSI_ORACLE_NODE")
	if node == "" {
		t.Fatal("the real oracle was selected without OSI_ORACLE_NODE (the pinned Node 20 binary)")
	}
	root, addon := oracleBinding(t, node)

	for _, sc := range []dmlScenario{
		{name: "fresh", linked: -1, input: dmlGateway},
		{name: "linked", linked: 1, peer: dmlPeer, emit: 1, input: dmlGateway},
	} {
		t.Run(sc.name, func(t *testing.T) {
			// The runtime sets DEVICE_EUI to this value; the Go input is the same.
			if sc.input != dmlGateway {
				t.Fatal("the oracle's gateway is fixed")
			}
			fixture := append(dmlRich(), dmlPartialRows...)
			if sc.linked == 1 {
				// As in the accepted linked fixture, before the link is set.
				fixture = append(fixture, "UPDATE irrigation_zones SET sync_version = 0 WHERE id = 2")
			}
			staged := dmlStage(t, fixture, sc)
			before := dmlSnapshot(t, staged)

			// OSI_ORACLE_OUT keeps the databases and logs of a run for findings.
			out := t.TempDir()
			if keep := os.Getenv("OSI_ORACLE_OUT"); keep != "" {
				out = filepath.Join(keep, sc.name)
				if err := os.Mkdir(out, 0o700); err != nil {
					t.Fatalf("the retained output directory must be new: %v", err)
				}
			}
			runs := oracleBridge(t, root, node, dmlCopy(t, staged), out)

			realAddon, err := filepath.EvalSymlinks(addon)
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range runs {
				if r.Node != "20.18.3" || r.SQLite != "3.44.2" || r.NodeRed != "3.1.15" || r.SQLiteAddon != "5.1.7" || len(r.NativePaths) != 1 {
					t.Fatalf("oracle %s engine: Node %s SQLite %s Node-RED %s addon %s, %d native paths", r.Name, r.Node, r.SQLite, r.NodeRed, r.SQLiteAddon, len(r.NativePaths))
				}
				if mapped, err := filepath.EvalSymlinks(r.NativePaths[0]); err != nil || mapped != realAddon {
					t.Fatalf("oracle %s mapped another SQLite addon", r.Name)
				}
				complete := false
				for _, line := range r.SyncInit {
					if line.Level == "error" || line.Level == "warn" {
						t.Errorf("oracle %s boot node %s: %s", r.Name, line.Level, line.Msg)
					}
					complete = complete || line.Msg == oracleComplete
				}
				if !complete {
					t.Errorf("oracle %s boot node did not report completion", r.Name)
				}
				for _, line := range r.Other {
					t.Logf("oracle %s other node %s: %s", r.Name, line.Level, line.Msg)
				}
			}

			goPath := dmlCopy(t, staged)
			goStarted := time.Now()
			db := dmlRuntime(t, goPath)
			if err := dmlApply(db, sc.input); err != nil {
				t.Fatalf("ApplyBootDML: %v", err)
			}
			var goSQLite string
			if err := db.QueryRow("SELECT sqlite_version()").Scan(&goSQLite); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			goFinished := time.Now()
			t.Logf("distinct pinned engines: oracle Node %s with SQLite %s; %s with SQLite %s", runs[0].Node, runs[0].SQLite, runtime.Version(), goSQLite)

			settledA, settledB := oracleSettled(t, runs[0].DB), oracleSettled(t, runs[1].DB)
			ref := pinnedReference(t)
			for name, path := range map[string]string{"Go": goPath, "oracle A": settledA, "oracle B": settledB} {
				if err := Preflight(context.Background(), path, ref); err != nil {
					t.Errorf("%s: the schema or ledger differs from the pinned reference: %v", name, err)
				}
			}

			rawGo, rawA, rawB := dmlSnapshot(t, goPath), dmlSnapshot(t, settledA), dmlSnapshot(t, settledB)
			normalize := func(state dmlState, started, finished time.Time) dmlState {
				return dmlNormalize(state, dmlRandoms(before, state), started.UTC().Add(-2*time.Second), finished.UTC().Add(2*time.Second))
			}
			normGo := normalize(rawGo, goStarted, goFinished)
			normA := normalize(rawA, time.UnixMilli(runs[0].StartedMs), time.UnixMilli(runs[0].FinishedMs))
			normB := normalize(rawB, time.UnixMilli(runs[1].StartedMs), time.UnixMilli(runs[1].FinishedMs))
			floor := oracleCompare(t, rawA, rawB, rawGo, normA, normB, normGo)
			t.Logf("compared %d tables; A-B floor after normalization: %d cells", len(rawGo), floor)
		})
	}
}
