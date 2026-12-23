package main

// The held state of an imported card (item 14b): a card that carries a copied
// 0.9 farm has /etc/osi-import.hold until an admin confirms that the old card
// is retired. runActive looks for the file once. While it is there the process
// serves the GUI, reads, the login and the confirmation, and runs the fan
// safety timer; it starts no other timer, no radio ingest and no cloud client.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

const (
	importManifestPath = "/data/osi-import/manifest"
	importStartedPath  = "/data/osi-import/manifest.started"

	importRoute        = "/api/system/import"
	importConfirmRoute = "/api/system/import/confirm"

	importHeldTimer = "fan-thermal-safety"

	importInternalError = "internal_error"
)

var errImportHeld = errors.New("the import is not confirmed; request not sent")

// importConfirmMu lets one confirmation at a time read the list and write
// the record.
var importConfirmMu sync.Mutex

func init() {
	register("GET", importRoute, (*backend).getSystemImport)
	register("POST", importConfirmRoute, (*backend).confirmSystemImport)
}

// importHoldPresent fails closed: only a hold file that certainly does not
// exist means that the gateway is not held.
func importHoldPresent() bool {
	_, err := os.Lstat(imagePath(importHoldPath))
	return !errors.Is(err, fs.ErrNotExist)
}

// enterImportHold reports the held start and closes the one way out that the
// timers, the MQTT clients and wireCloud do not cover: a zone's environment
// GET asks the weather providers and OSI Server through forecastHTTP.
// A transport it cannot close is an error, and the start must stop on it.
func (b *backend) enterImportHold() error {
	f, ok := b.forecastHTTP.(*forecastRoundTripper)
	if !ok || f == nil || f.transport == nil {
		return fmt.Errorf("the import is not confirmed, and the forecast transport (%T) cannot be closed", b.forecastHTTP)
	}
	f.transport.DialContext = func(context.Context, string, string) (net.Conn, error) { return nil, errImportHeld }
	fmt.Fprintln(os.Stdout, importLineHeld)
	return nil
}

// startImportHeldTimers runs the fan safety timer with its own delay and
// period, and no other timer.
func (b *backend) startImportHeldTimers(parent context.Context) (stop func()) {
	if b.testHooks && !eventTraceLiveTimers() {
		return func() {}
	}
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	timer := timers[importHeldTimer]
	go func() {
		defer close(done)
		defer func() {
			if p := recover(); p != nil {
				log.Printf("timer %s scheduler panic: %v\n%s", importHeldTimer, p, debug.Stack())
			}
		}()
		wake := time.NewTimer(timer.boot)
		defer wake.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-wake.C:
			}
			if err := b.tick(ctx, importHeldTimer); err != nil {
				log.Printf("timer %s: %v", importHeldTimer, err)
			}
			wake.Reset(timer.period)
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// importHoldAllows names the requests a held gateway serves. The two POST
// paths are compared exactly, apart from one trailing slash.
func importHoldAllows(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		return true
	case http.MethodPost:
		path := strings.TrimSuffix(requestTargetPath(r), "/")
		return path == "/auth/login" || path == importConfirmRoute
	}
	return false
}

func importRefuse(w http.ResponseWriter, status int, reason string, fields ...jsvalue.Field) {
	settingsRespond(w, status, append([]jsvalue.Field{jsvalue.Property("error", jsvalue.Str(reason))}, fields...)...)
}

// importHoldManifest is what the held state needs from the manifest. Stage A has
// checked the whole file; a value that cannot be read here grants nothing.
type importHoldManifest struct {
	sha256 string // of manifest.started; "" when it cannot be read
	// neverLinked: installationUuid is there and null.
	neverLinked bool
	exceptions  []importValveException
}

func readImportHoldManifest() (m importHoldManifest) {
	raw, err := os.ReadFile(imagePath(importStartedPath))
	if err == nil {
		sum := sha256.Sum256(raw)
		m.sha256 = hex.EncodeToString(sum[:])
	} else if errors.Is(err, fs.ErrNotExist) {
		raw, err = os.ReadFile(imagePath(importManifestPath))
	}
	if err != nil {
		log.Printf("import manifest: %v", err)
		return m
	}
	v, err := jsvalue.Parse(raw)
	if err != nil || v.Kind != jsvalue.Object {
		log.Print("import manifest: not a JSON object")
		return m
	}
	id, present := objectField(v, "installationUuid")
	m.neverLinked = present && id.Kind == jsvalue.Null
	if list := v.Get("valveExceptions"); list.Kind == jsvalue.Array {
		for _, e := range list.List {
			// A value that is not a string becomes empty, which approves nothing.
			text := func(key string) string {
				if v := e.Get(key); v.Kind == jsvalue.String {
					return v.MustString()
				}
				return ""
			}
			m.exceptions = append(m.exceptions, importValveException{DeviceEUI: text("deviceEui"), Kind: text("kind"),
				RecordedBy: text("recordedBy"), ApprovedBy: text("approvedBy"), RecordedAt: text("recordedAt")})
		}
	}
	return m
}

// importList is what the person confirms, as it is sent. It is taken from the
// report of checkUnsafeWatering, so the page shows what the verdict read.
type importList struct {
	Schedules  []importScheduleEntry     `json:"schedules"`
	Openings   []importOpening           `json:"pendingOpenings"`
	Downlinks  []importQueuedDownlink    `json:"queuedDownlinks"` // nil: the ChirpStack database could not be read
	Pushes     []importQueuedPush        `json:"queuedSchedulePushes"`
	Exceptions []importReportedException `json:"valveExceptions"`
}

func (r unsafeWateringReport) list() importList {
	schedules := slices.Clone(r.Schedules)
	slices.SortStableFunc(schedules, func(a, b importScheduleEntry) int { return strings.Compare(a.Kind, b.Kind) })
	return importList{Schedules: schedules, Openings: r.Openings, Downlinks: r.QueuedDownlinks,
		Pushes: append(slices.Clone(r.QueuedPushes), r.PendingSnapshots...), Exceptions: r.Exceptions}
}

// importSnapshot reads one database on a private read-only connection, in one
// transaction. Live WAL databases are read with their WAL.
func importSnapshot(ctx context.Context, db *farmDB, read func(importQuerier) error) error {
	return db.withReadSnapshot(ctx, func(queries farmReadQueries) error {
		snapshot, ok := queries.(farmReadSnapshot)
		if !ok {
			return errors.New("not a read snapshot")
		}
		return read(snapshot.tx)
	})
}

// importWatering asks checkUnsafeWatering about the live databases. When
// ChirpStack's cannot be read, the refusal is internal_error and the list of
// its frames is nil; the farm's own lists are still shown.
func (b *backend) importWatering(ctx context.Context, exceptions []importValveException) (list importList, unsafe []string, err error) {
	var profileIDs []string
	for _, raw := range []string{
		os.Getenv("CHIRPSTACK_PROFILE_STREGA"),
		os.Getenv("CHIRPSTACK_PROFILE_STREGA_GEN2"),
		os.Getenv("CHIRPSTACK_PROFILE_UC512"),
	} {
		if id := jsvalue.Trim(raw); id != "" {
			profileIDs = append(profileIDs, id)
		}
	}
	var report unsafeWateringReport
	var unread error
	err = importSnapshot(ctx, b.db, func(farm importQuerier) (err error) {
		check := func(chirpstack importQuerier) error {
			report, err = checkUnsafeWatering(ctx, farm, chirpstack, exceptions, profileIDs...)
			return err
		}
		path := imagePath(importChirpStackPath)
		if _, unread = os.Stat(path); unread == nil {
			unread = importSnapshot(ctx, &farmDB{path: path}, check)
		}
		if unread != nil {
			return check(nil)
		}
		return nil
	})
	if err != nil {
		return list, nil, err
	}
	list = report.list()
	if unread != nil {
		log.Printf("import: the watering state is unknown: ChirpStack database: %v", unread)
		list.Downlinks = nil
		return list, []string{importInternalError}, nil
	}
	unsafe = []string{}
	for _, reason := range report.Reasons {
		unsafe = append(unsafe, string(reason))
	}
	return list, unsafe, nil
}

// fields is the list as it is sent, with the digest over exactly these bytes.
func (l importList) fields() ([]jsvalue.Field, string, error) {
	data, err := json.Marshal(l)
	if err != nil {
		return nil, "", err
	}
	v, err := jsvalue.Parse(data)
	if err != nil {
		return nil, "", err
	}
	canonical, err := jsvalue.Stringify(v)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(canonical)
	return v.Fields, hex.EncodeToString(sum[:]), nil
}

// importNeverLinked proves DESIGN 4.3 on the farm database: every trace of a
// link is absent. The edge gives its own commands a UUID and the cloud a
// number, so a number in the ledger came from the cloud. So did a row whose
// originator is neither the edge nor a local user.
func importNeverLinked(ctx context.Context, farm scheduleQueryer) (bool, error) {
	var linked bool
	err := farm.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM installation_identity)
	 OR EXISTS(SELECT 1 FROM sync_link_state WHERE linked<>0 OR COALESCE(server_url,cloud_user_id,gateway_device_eui,installation_uuid,
	  peer_capabilities_json,peer_capabilities_context_json,peer_capabilities_request_id,link_attempt_json) IS NOT NULL)
	 OR EXISTS(SELECT 1 FROM users WHERE server_linked_at IS NOT NULL OR auth_mode<>'local')
	 OR EXISTS(SELECT 1 FROM applied_commands WHERE command_id NOT GLOB '*[^0-9]*' OR COALESCE(originator,'')<>'edge'
	  AND COALESCE(originator,'') NOT IN (SELECT user_uuid FROM users WHERE user_uuid IS NOT NULL))
	 OR EXISTS(SELECT 1 FROM command_ack_outbox WHERE command_id NOT GLOB '*-*-*-*-*')
	 OR EXISTS(SELECT 1 FROM sync_outbox WHERE delivered_at IS NOT NULL)`).Scan(&linked)
	return err == nil && !linked, err
}

// importState is one reading of everything the confirmation decides on.
type importState struct {
	fields      []jsvalue.Field // the GET answer
	digest      string
	unsafe      []string // refusal codes; internal_error when they cannot be known
	neverLinked bool
	manifestSHA string
}

func (b *backend) readImportState(ctx context.Context) (importState, error) {
	s := importState{unsafe: []string{}}
	list := newUnsafeWateringReport().list()
	if b.importHeld {
		m := readImportHoldManifest()
		s.manifestSHA = m.sha256
		var err error
		if list, s.unsafe, err = b.importWatering(ctx, m.exceptions); err != nil {
			return s, err
		}
		if m.neverLinked {
			if s.neverLinked, err = importNeverLinked(ctx, b.db); err != nil {
				return s, err
			}
		}
	}
	fields, digest, err := list.fields()
	if err != nil {
		return s, err
	}
	reasons := make([]jsvalue.Value, len(s.unsafe))
	for i, reason := range s.unsafe {
		reasons[i] = jsvalue.Str(reason)
	}
	s.digest = digest
	s.fields = append([]jsvalue.Field{
		jsvalue.Property("held", jsvalue.Bool(b.importHeld)),
		jsvalue.Property("digest", jsvalue.Str(digest)),
	}, fields...)
	s.fields = append(s.fields, jsvalue.Property("unsafeReasons", jsvalue.Arr(reasons...)),
		jsvalue.Property("neverLinked", jsvalue.Bool(s.neverLinked)))
	return s, nil
}

// getSystemImport serves any signed-in account, as GET /api/system/settings
// does. On a gateway that is not held it reads nothing and the lists are empty.
func (b *backend) getSystemImport(w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
	if _, ok := b.settingsSession(w, r); !ok {
		return
	}
	state, err := b.readImportState(r.Context())
	if err != nil {
		log.Printf("import list: %v", err)
		importRefuse(w, http.StatusInternalServerError, importInternalError)
		return
	}
	settingsRespond(w, http.StatusOK, state.fields...)
}

// confirmSystemImport ends the hold. Every refusal leaves the hold file alone.
func (b *backend) confirmSystemImport(w http.ResponseWriter, r *http.Request, _ params, body httpbody.Body) {
	session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), time.Now().UnixMilli(), b.authSecret)
	if failure != nil {
		importRefuse(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	ctx := r.Context()
	fault := func(what string, err error) {
		log.Printf("import confirmation: %s: %v", what, err)
		importRefuse(w, http.StatusInternalServerError, importInternalError)
	}
	// An enabled admin, whether or not scoped access is on.
	admin, denied, err := freshAdmin(ctx, b.db, session.UserID, session.Username.MustString())
	if err != nil {
		fault("account", err)
		return
	}
	if denied != 0 {
		importRefuse(w, denied, http.StatusText(denied))
		return
	}

	importConfirmMu.Lock()
	defer importConfirmMu.Unlock()
	if !b.importHeld || !importHoldPresent() {
		importRefuse(w, http.StatusConflict, "not_held")
		return
	}
	if retired := body.Value.Get("old_card_retired"); retired.Kind != jsvalue.Boolean || !retired.Bool {
		importRefuse(w, http.StatusConflict, "old_card_not_retired")
		return
	}
	state, err := b.readImportState(ctx)
	if err != nil {
		fault("list", err)
		return
	}
	if digest := body.Value.Get("digest"); digest.Kind != jsvalue.String || digest.MustString() != state.digest {
		importRefuse(w, http.StatusConflict, "list_changed", state.fields...)
		return
	}
	if len(state.unsafe) > 0 {
		status := http.StatusConflict
		if state.unsafe[0] == importInternalError {
			status = http.StatusInternalServerError
		}
		importRefuse(w, status, state.unsafe[0])
		return
	}
	// The time and the verdict come from the same read of the clock.
	clock, at := "never_linked", eventTraceNow()
	if !state.neverLinked {
		read := b.checkValveObservationClock()
		if read.reason != "trusted" {
			log.Printf("import confirmation: %s", read.reason)
			importRefuse(w, http.StatusConflict, "clock_untrusted")
			return
		}
		clock, at = "trusted", read.now
	}
	if state.manifestSHA == "" {
		fault("manifest", errors.New("manifest.started cannot be read"))
		return
	}

	confirmedAt := jsvalue.Property("confirmedAt", jsvalue.Str(jsdate.ISOString(at)))
	clockField := jsvalue.Property("clock", jsvalue.Str(clock))
	record, err := jsvalue.Stringify(jsvalue.Obj(confirmedAt, clockField,
		jsvalue.Property("confirmedBy", admin.json()), jsvalue.Property("manifestSha256", jsvalue.Str(state.manifestSHA))))
	if err != nil {
		fault("record", err)
		return
	}
	if err := writeImportConfirmation(record); err != nil {
		fault("record", err)
		return
	}
	if _, err := readImportAgeConfirmation(); err != nil {
		fault("record-readback", err)
		return
	}
	hold := imagePath(importHoldPath)
	if err := os.Remove(hold); err != nil {
		fault("hold", err)
		return
	}
	// The hold is gone, so the reboot must follow. If this flush fails and the
	// power is cut, the gateway comes back held and the person confirms again.
	if err := syncDirectory(filepath.Dir(hold)); err != nil {
		log.Printf("import confirmation: flush after the hold: %v", err)
	}
	fmt.Fprintln(os.Stdout, "OSI_IMPORT CONFIRMED")
	b.scheduleReboot()
	settingsRespond(w, http.StatusOK, confirmedAt, clockField)
}

// writeImportConfirmation puts confirmed.json in place whole: a private
// temporary file, flushed and renamed, then the folder flushed.
func writeImportConfirmation(data []byte) error {
	target := imagePath(importConfirmedPath)
	temporary := target + "." + uuid.NewString() + ".tmp"
	file, err := os.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer os.Remove(temporary) // gone after the rename
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		return err
	}
	if err := os.Rename(temporary, target); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(target))
}
