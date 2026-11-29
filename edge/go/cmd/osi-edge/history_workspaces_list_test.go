package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/jsvalue"
)

// GET /api/history/workspaces is the History API Router's list branch. The
// expected bodies below are the Node-RED oracle's wire JSON for the seed steps
// of edge/harness/scenarios/wp13-workspaces-list*.json, recorded on Node
// 20.18.3 with SQLite 3.44.2. generatedAt is checked for its form only.

const historyTestSecret = "synthetic-workspaces-test-secret"

// wp13WorkspacesListSeed is the seed step of wp13-workspaces-list.json: two
// owners, an ordering matrix over raw storage classes, malformed stored
// configuration and orphan rows no ordinary token id reaches.
const wp13WorkspacesListSeed = `PRAGMA foreign_keys=OFF;
PRAGMA ignore_check_constraints=ON;
INSERT INTO users(id,username,password_hash,created_at,role,user_uuid) VALUES(2,'second','synthetic-unused','2026-01-01T00:00:00.000Z','researcher','owner-b-account');
INSERT INTO history_workspaces(id,user_id,owner_user_uuid,zone_id,name,workspace_json,is_default,created_at,updated_at) VALUES
(21,(SELECT id FROM users WHERE username='farmer'),'owner-a',NULL,'Global default','{"view":"line-chart","zones":[1,2],"nested":{"a":true,"b":null}}',1,'2025-12-01T00:00:00.000Z','2026-01-01T00:00:00.000Z'),
(22,(SELECT id FROM users WHERE username='farmer'),NULL,3,'Zone default','{"cards":[{"id":"c1","pinned":true}]}',1,'2025-12-02 00:00:00','2026-01-02 00:00:00'),
(34,(SELECT id FROM users WHERE username='farmer'),NULL,NULL,'Text default','"quoted"','true','2026-01-01','2026-01-19'),
(38,(SELECT id FROM users WHERE username='farmer'),'',2,'Affinity default','{"a":1}','1','2026-01-01','2026-01-19'),
(40,(SELECT id FROM users WHERE username='farmer'),NULL,4,'Real default','  {"padded": [1, 2]}  ',1.0,'2026-01-01','2026-01-19'),
(23,(SELECT id FROM users WHERE username='farmer'),'owner-a',NULL,'Recent','{"view":"calendar"}',0,'2026-01-15T00:00:00.000Z','2026-02-01T00:00:00.000Z'),
(29,(SELECT id FROM users WHERE username='farmer'),NULL,NULL,'Blob stamp','{"k":1,"k":2,"__proto__":{"x":1},"b":1,"1":2,"a":3,"0":4}',0,'2026-01-10',x'32303236'),
(24,(SELECT id FROM users WHERE username='farmer'),'',5,'Tie B','not json {',0,'2026-01-10','2026-01-20T00:00:00.000Z'),
(25,(SELECT id FROM users WHERE username='farmer'),x'','abc','Tie A','',0,1735689600000,'2026-01-20T00:00:00.000Z'),
(26,(SELECT id FROM users WHERE username='farmer'),x'626c6f62',7.5,'Tie C','null',0,x'00','2026-01-20T00:00:00.000Z'),
(28,(SELECT id FROM users WHERE username='farmer'),'0',NULL,'Zoë “zone” \ back','[]',0,'2026-01-10T00:00:00Z','2026-01-20T00:00:00.000Z'),
(30,(SELECT id FROM users WHERE username='farmer'),NULL,NULL,'Num text','{"n":1.0,"m":1e2,"o":9007199254740993,"p":-0,"q":0.1,"r":1e400,"s":"\ud83d","t":"\u00e9"}',0,'2026-01-10','2026-01-20T00:00:00.000Z'),
(31,(SELECT id FROM users WHERE username='farmer'),NULL,NULL,'Blob config',CAST('{"fromBlob":true,"z":"\u00fc"}' AS BLOB),0,'2026-01-10','2026-01-20T00:00:00.000Z'),
(32,(SELECT id FROM users WHERE username='farmer'),NULL,NULL,'Prim','"text"',0,'2026-01-10','2026-01-20T00:00:00.000Z'),
(33,(SELECT id FROM users WHERE username='farmer'),NULL,NULL,'True','true',0,'2026-01-10','2026-01-20T00:00:00.000Z'),
(44,(SELECT id FROM users WHERE username='farmer'),NULL,NULL,CAST('Blob name' AS BLOB),'false',0,'2026-01-10','2026-01-20T00:00:00.000Z'),
(45,(SELECT id FROM users WHERE username='farmer'),NULL,NULL,CAST(x'4bff' AS TEXT),'{"deep":[[{"x":[1,2]}]]}',0,'2026-01-10','2026-01-20T00:00:00.000Z'),
(27,(SELECT id FROM users WHERE username='farmer'),NULL,NULL,'','5',0,'2026-03-01',''),
(35,(SELECT id FROM users WHERE username='farmer'),NULL,NULL,'Text false','{"in":finit}','false','2026-01-01','2026-01-18'),
(36,(SELECT id FROM users WHERE username='farmer'),NULL,NULL,'Two','  ',2,'2026-01-01','2026-01-18'),
(37,(SELECT id FROM users WHERE username='farmer'),NULL,NULL,'Blob flag','[]',x'31','2026-01-01','2026-01-18'),
(39,(SELECT id FROM users WHERE username='farmer'),NULL,NULL,'Text zero','0','0','2026-01-01','2026-01-18'),
(41,(SELECT id FROM users WHERE username='farmer'),NULL,NULL,'Half flag','0.0',0.5,'2026-01-01','2026-01-18'),
(42,(SELECT id FROM users WHERE username='farmer'),NULL,NULL,'Yes flag','-0','yes','2026-01-01','2026-01-18'),
(43,(SELECT id FROM users WHERE username='farmer'),NULL,NULL,'Negative flag','1.5e300',-1,'2026-01-01','2026-01-18'),
(9007199254740993,(SELECT id FROM users WHERE username='farmer'),NULL,NULL,'Large id','{}',0,'2026-01-01','2026-01-17'),
(0,(SELECT id FROM users WHERE username='farmer'),NULL,NULL,'Zero id','{"z":0}',0,'2026-01-01','2026-01-17'),
(-7,(SELECT id FROM users WHERE username='farmer'),NULL,NULL,'Negative id','null',0,'2026-01-01','2026-01-17'),
(51,(SELECT id FROM users WHERE username='second'),'owner-b',NULL,'B default','{"b":1}',1,'2026-01-01','2026-03-01T00:00:00.000Z'),
(52,(SELECT id FROM users WHERE username='second'),NULL,NULL,'B other','{"b":2}',0,'2026-01-01','2026-03-02T00:00:00.000Z'),
(53,'abc',NULL,NULL,'Orphan text user','{}',0,'2026-01-01','2026-04-01'),
(54,9.5,NULL,NULL,'Orphan real user','{"half":true}',0,'2026-01-01','2026-04-01'),
(55,0,NULL,NULL,'Zero user','{"zero":true}',0,'2026-01-01','2026-04-01');`

// wp13WorkspacesListMutate is the scenario's mutate step.
const wp13WorkspacesListMutate = `UPDATE history_workspaces SET is_default=0, updated_at='2026-05-01' WHERE id=22;
DELETE FROM history_workspaces WHERE id IN (24,29,37);
UPDATE history_workspaces SET workspace_json='{"changed":true,"n":[1,2,3]}', name='Recent renamed' WHERE id=23;
UPDATE history_workspaces SET updated_at=x'32303237', name='Negative renamed' WHERE id=43;`

// wp13WorkspacesListScopedSeed is the seed step of wp13-workspaces-list-scoped.json.
const wp13WorkspacesListScopedSeed = `PRAGMA foreign_keys=OFF;
INSERT INTO users(id,username,password_hash,created_at,role,user_uuid) VALUES(2,'second','synthetic-unused','2026-01-01T00:00:00.000Z','researcher','owner-b-account');
INSERT INTO history_workspaces(id,user_id,owner_user_uuid,zone_id,name,workspace_json,is_default,created_at,updated_at) VALUES
(61,(SELECT id FROM users WHERE username='farmer'),'owner-a',NULL,'A default','{"view":"line-chart"}',1,'2026-01-01','2026-01-02'),
(62,(SELECT id FROM users WHERE username='farmer'),NULL,NULL,'A broken','{not json',0,'2026-01-01','2026-01-03'),
(63,(SELECT id FROM users WHERE username='farmer'),'',NULL,'A primitive','"text"',0,'2026-01-01','2026-01-01'),
(71,(SELECT id FROM users WHERE username='second'),'owner-b',NULL,'B default','{"b":1}',1,'2026-01-01','2026-01-05'),
(72,(SELECT id FROM users WHERE username='second'),NULL,NULL,'B other','null',0,'2026-01-01','2026-01-04'),
(73,'abc',NULL,NULL,'Orphan','{}',0,'2026-01-01','2026-01-09');`

const (
	historyErrorUnauthorized   = `{"error":"Unauthorized"}`
	historyErrorInvalidToken   = `{"error":"Invalid token"}`
	historyErrorTokenExpired   = `{"error":"Token expired"}`
	historyErrorNullPayload    = `{"error":"Cannot read properties of null (reading 'userId')"}`
	historyErrorNotFound       = `{"error":"History endpoint not found"}`
	historyErrorNoTable        = `{"error":"SQLITE_ERROR: no such table: history_workspaces"}`
	historyErrorForbidden      = `{"error":"forbidden"}`
	historyWorkspacesEmptyJSON = `[]`

	historyWorkspacesFarmerJSON       = `[{"id":37,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"Blob flag","isDefault":false,"workspace":[],"createdAt":"2026-01-01","updatedAt":"2026-01-18"},{"id":42,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"Yes flag","isDefault":false,"workspace":0,"createdAt":"2026-01-01","updatedAt":"2026-01-18"},{"id":34,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"Text default","isDefault":true,"workspace":"quoted","createdAt":"2026-01-01","updatedAt":"2026-01-19"},{"id":35,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"Text false","isDefault":false,"workspace":{},"createdAt":"2026-01-01","updatedAt":"2026-01-18"},{"id":36,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"Two","isDefault":false,"workspace":{},"createdAt":"2026-01-01","updatedAt":"2026-01-18"},{"id":40,"userId":1,"ownerUserUuid":null,"zoneId":4,"name":"Real default","isDefault":true,"workspace":{"padded":[1,2]},"createdAt":"2026-01-01","updatedAt":"2026-01-19"},{"id":38,"userId":1,"ownerUserUuid":null,"zoneId":2,"name":"Affinity default","isDefault":true,"workspace":{"a":1},"createdAt":"2026-01-01","updatedAt":"2026-01-19"},{"id":22,"userId":1,"ownerUserUuid":null,"zoneId":3,"name":"Zone default","isDefault":true,"workspace":{"cards":[{"id":"c1","pinned":true}]},"createdAt":"2025-12-02 00:00:00","updatedAt":"2026-01-02 00:00:00"},{"id":21,"userId":1,"ownerUserUuid":"owner-a","zoneId":null,"name":"Global default","isDefault":true,"workspace":{"view":"line-chart","zones":[1,2],"nested":{"a":true,"b":null}},"createdAt":"2025-12-01T00:00:00.000Z","updatedAt":"2026-01-01T00:00:00.000Z"},{"id":41,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"Half flag","isDefault":false,"workspace":0,"createdAt":"2026-01-01","updatedAt":"2026-01-18"},{"id":29,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"Blob stamp","isDefault":false,"workspace":{"0":4,"1":2,"k":2,"__proto__":{"x":1},"b":1,"a":3},"createdAt":"2026-01-10","updatedAt":{"type":"Buffer","data":[50,48,50,54]}},{"id":23,"userId":1,"ownerUserUuid":"owner-a","zoneId":null,"name":"Recent","isDefault":false,"workspace":{"view":"calendar"},"createdAt":"2026-01-15T00:00:00.000Z","updatedAt":"2026-02-01T00:00:00.000Z"},{"id":45,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"K�","isDefault":false,"workspace":{"deep":[[{"x":[1,2]}]]},"createdAt":"2026-01-10","updatedAt":"2026-01-20T00:00:00.000Z"},{"id":44,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":{"type":"Buffer","data":[66,108,111,98,32,110,97,109,101]},"isDefault":false,"workspace":false,"createdAt":"2026-01-10","updatedAt":"2026-01-20T00:00:00.000Z"},{"id":33,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"True","isDefault":false,"workspace":true,"createdAt":"2026-01-10","updatedAt":"2026-01-20T00:00:00.000Z"},{"id":32,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"Prim","isDefault":false,"workspace":"text","createdAt":"2026-01-10","updatedAt":"2026-01-20T00:00:00.000Z"},{"id":31,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"Blob config","isDefault":false,"workspace":{"fromBlob":true,"z":"ü"},"createdAt":"2026-01-10","updatedAt":"2026-01-20T00:00:00.000Z"},{"id":30,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"Num text","isDefault":false,"workspace":{"n":1,"m":100,"o":9007199254740992,"p":0,"q":0.1,"r":null,"s":"\ud83d","t":"é"},"createdAt":"2026-01-10","updatedAt":"2026-01-20T00:00:00.000Z"},{"id":28,"userId":1,"ownerUserUuid":"0","zoneId":null,"name":"Zoë “zone” \\ back","isDefault":false,"workspace":[],"createdAt":"2026-01-10T00:00:00Z","updatedAt":"2026-01-20T00:00:00.000Z"},{"id":26,"userId":1,"ownerUserUuid":{"type":"Buffer","data":[98,108,111,98]},"zoneId":7.5,"name":"Tie C","isDefault":false,"workspace":null,"createdAt":{"type":"Buffer","data":[0]},"updatedAt":"2026-01-20T00:00:00.000Z"},{"id":25,"userId":1,"ownerUserUuid":{"type":"Buffer","data":[]},"zoneId":null,"name":"Tie A","isDefault":false,"workspace":{},"createdAt":"1735689600000","updatedAt":"2026-01-20T00:00:00.000Z"},{"id":24,"userId":1,"ownerUserUuid":null,"zoneId":5,"name":"Tie B","isDefault":false,"workspace":{},"createdAt":"2026-01-10","updatedAt":"2026-01-20T00:00:00.000Z"},{"id":39,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"Text zero","isDefault":false,"workspace":0,"createdAt":"2026-01-01","updatedAt":"2026-01-18"},{"id":9007199254740992,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"Large id","isDefault":false,"workspace":{},"createdAt":"2026-01-01","updatedAt":"2026-01-17"},{"id":0,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"Zero id","isDefault":false,"workspace":{"z":0},"createdAt":"2026-01-01","updatedAt":"2026-01-17"},{"id":-7,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"Negative id","isDefault":false,"workspace":null,"createdAt":"2026-01-01","updatedAt":"2026-01-17"},{"id":27,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"","isDefault":false,"workspace":5,"createdAt":"2026-03-01","updatedAt":""},{"id":43,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"Negative flag","isDefault":false,"workspace":1.5e+300,"createdAt":"2026-01-01","updatedAt":"2026-01-18"}]`
	historyWorkspacesAfterMutateJSON  = `[{"id":42,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"Yes flag","isDefault":false,"workspace":0,"createdAt":"2026-01-01","updatedAt":"2026-01-18"},{"id":34,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"Text default","isDefault":true,"workspace":"quoted","createdAt":"2026-01-01","updatedAt":"2026-01-19"},{"id":35,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"Text false","isDefault":false,"workspace":{},"createdAt":"2026-01-01","updatedAt":"2026-01-18"},{"id":36,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"Two","isDefault":false,"workspace":{},"createdAt":"2026-01-01","updatedAt":"2026-01-18"},{"id":40,"userId":1,"ownerUserUuid":null,"zoneId":4,"name":"Real default","isDefault":true,"workspace":{"padded":[1,2]},"createdAt":"2026-01-01","updatedAt":"2026-01-19"},{"id":38,"userId":1,"ownerUserUuid":null,"zoneId":2,"name":"Affinity default","isDefault":true,"workspace":{"a":1},"createdAt":"2026-01-01","updatedAt":"2026-01-19"},{"id":21,"userId":1,"ownerUserUuid":"owner-a","zoneId":null,"name":"Global default","isDefault":true,"workspace":{"view":"line-chart","zones":[1,2],"nested":{"a":true,"b":null}},"createdAt":"2025-12-01T00:00:00.000Z","updatedAt":"2026-01-01T00:00:00.000Z"},{"id":41,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"Half flag","isDefault":false,"workspace":0,"createdAt":"2026-01-01","updatedAt":"2026-01-18"},{"id":22,"userId":1,"ownerUserUuid":null,"zoneId":3,"name":"Zone default","isDefault":false,"workspace":{"cards":[{"id":"c1","pinned":true}]},"createdAt":"2025-12-02 00:00:00","updatedAt":"2026-05-01"},{"id":23,"userId":1,"ownerUserUuid":"owner-a","zoneId":null,"name":"Recent renamed","isDefault":false,"workspace":{"changed":true,"n":[1,2,3]},"createdAt":"2026-01-15T00:00:00.000Z","updatedAt":"2026-02-01T00:00:00.000Z"},{"id":45,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"K�","isDefault":false,"workspace":{"deep":[[{"x":[1,2]}]]},"createdAt":"2026-01-10","updatedAt":"2026-01-20T00:00:00.000Z"},{"id":44,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":{"type":"Buffer","data":[66,108,111,98,32,110,97,109,101]},"isDefault":false,"workspace":false,"createdAt":"2026-01-10","updatedAt":"2026-01-20T00:00:00.000Z"},{"id":33,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"True","isDefault":false,"workspace":true,"createdAt":"2026-01-10","updatedAt":"2026-01-20T00:00:00.000Z"},{"id":32,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"Prim","isDefault":false,"workspace":"text","createdAt":"2026-01-10","updatedAt":"2026-01-20T00:00:00.000Z"},{"id":31,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"Blob config","isDefault":false,"workspace":{"fromBlob":true,"z":"ü"},"createdAt":"2026-01-10","updatedAt":"2026-01-20T00:00:00.000Z"},{"id":30,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"Num text","isDefault":false,"workspace":{"n":1,"m":100,"o":9007199254740992,"p":0,"q":0.1,"r":null,"s":"\ud83d","t":"é"},"createdAt":"2026-01-10","updatedAt":"2026-01-20T00:00:00.000Z"},{"id":28,"userId":1,"ownerUserUuid":"0","zoneId":null,"name":"Zoë “zone” \\ back","isDefault":false,"workspace":[],"createdAt":"2026-01-10T00:00:00Z","updatedAt":"2026-01-20T00:00:00.000Z"},{"id":26,"userId":1,"ownerUserUuid":{"type":"Buffer","data":[98,108,111,98]},"zoneId":7.5,"name":"Tie C","isDefault":false,"workspace":null,"createdAt":{"type":"Buffer","data":[0]},"updatedAt":"2026-01-20T00:00:00.000Z"},{"id":25,"userId":1,"ownerUserUuid":{"type":"Buffer","data":[]},"zoneId":null,"name":"Tie A","isDefault":false,"workspace":{},"createdAt":"1735689600000","updatedAt":"2026-01-20T00:00:00.000Z"},{"id":39,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"Text zero","isDefault":false,"workspace":0,"createdAt":"2026-01-01","updatedAt":"2026-01-18"},{"id":9007199254740992,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"Large id","isDefault":false,"workspace":{},"createdAt":"2026-01-01","updatedAt":"2026-01-17"},{"id":0,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"Zero id","isDefault":false,"workspace":{"z":0},"createdAt":"2026-01-01","updatedAt":"2026-01-17"},{"id":-7,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"Negative id","isDefault":false,"workspace":null,"createdAt":"2026-01-01","updatedAt":"2026-01-17"},{"id":27,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"","isDefault":false,"workspace":5,"createdAt":"2026-03-01","updatedAt":""},{"id":43,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"Negative renamed","isDefault":false,"workspace":1.5e+300,"createdAt":"2026-01-01","updatedAt":{"type":"Buffer","data":[50,48,50,55]}}]`
	historyWorkspacesSecondJSON       = `[{"id":51,"userId":2,"ownerUserUuid":"owner-b","zoneId":null,"name":"B default","isDefault":true,"workspace":{"b":1},"createdAt":"2026-01-01","updatedAt":"2026-03-01T00:00:00.000Z"},{"id":52,"userId":2,"ownerUserUuid":null,"zoneId":null,"name":"B other","isDefault":false,"workspace":{"b":2},"createdAt":"2026-01-01","updatedAt":"2026-03-02T00:00:00.000Z"}]`
	historyWorkspacesRealUserJSON     = `[{"id":54,"userId":9.5,"ownerUserUuid":null,"zoneId":null,"name":"Orphan real user","isDefault":false,"workspace":{"half":true},"createdAt":"2026-01-01","updatedAt":"2026-04-01"}]`
	historyWorkspacesZeroUserJSON     = `[{"id":55,"userId":0,"ownerUserUuid":null,"zoneId":null,"name":"Zero user","isDefault":false,"workspace":{"zero":true},"createdAt":"2026-01-01","updatedAt":"2026-04-01"}]`
	historyWorkspacesScopedFarmerJSON = `[{"id":61,"userId":1,"ownerUserUuid":"owner-a","zoneId":null,"name":"A default","isDefault":true,"workspace":{"view":"line-chart"},"createdAt":"2026-01-01","updatedAt":"2026-01-02"},{"id":62,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"A broken","isDefault":false,"workspace":{},"createdAt":"2026-01-01","updatedAt":"2026-01-03"},{"id":63,"userId":1,"ownerUserUuid":null,"zoneId":null,"name":"A primitive","isDefault":false,"workspace":"text","createdAt":"2026-01-01","updatedAt":"2026-01-01"}]`
	historyWorkspacesScopedSecondJSON = `[{"id":71,"userId":2,"ownerUserUuid":"owner-b","zoneId":null,"name":"B default","isDefault":true,"workspace":{"b":1},"createdAt":"2026-01-01","updatedAt":"2026-01-05"},{"id":72,"userId":2,"ownerUserUuid":null,"zoneId":null,"name":"B other","isDefault":false,"workspace":null,"createdAt":"2026-01-01","updatedAt":"2026-01-04"}]`
)

// historyContractHeaders is what the router's respond() leaves on the wire.
var historyContractHeaders = http.Header{
	"Content-Type":                 {"application/json; charset=utf-8"},
	"Access-Control-Allow-Origin":  {"*"},
	"Access-Control-Allow-Methods": {"GET,POST,PUT,DELETE,OPTIONS"},
	"Access-Control-Allow-Headers": {"Content-Type,Authorization"},
}

// newHistoryWorkspacesBackend serves the seed database with farmer registered,
// as /auth/register leaves it, plus the scenario statements given.
func newHistoryWorkspacesBackend(t *testing.T, scoped string, statements ...string) *backend {
	t.Helper()
	t.Setenv("AUTH_TOKEN_SECRET", historyTestSecret)
	t.Setenv("JWT_SECRET", "")
	t.Setenv("OSI_SCOPED_ACCESS", scoped)
	db, err := openDB(copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	b := &backend{db: db}
	b.historyExec(t, `INSERT INTO users(id,username,password_hash,created_at,role,user_uuid)
		VALUES(1,'farmer','synthetic-unused','2026-01-01T00:00:00.000Z','researcher','owner-a-account')`)
	historyRun(t, b, statements...)
	return b
}

// historyRun runs a scenario step statement by statement.
func historyRun(t *testing.T, b *backend, statements ...string) {
	t.Helper()
	for _, statement := range statements {
		for _, line := range strings.Split(strings.TrimSuffix(statement, ";"), ";\n") {
			b.historyExec(t, line)
		}
	}
}

func (b *backend) historyExec(t *testing.T, statement string) {
	t.Helper()
	if _, err := b.db.Exec(statement); err != nil {
		t.Fatalf("fixture %q: %v", statement, err)
	}
}

// historySignedToken is a token in the router's format over a raw payload.
func historySignedToken(payload string) string {
	part := base64.RawURLEncoding.EncodeToString([]byte(payload))
	mac := hmac.New(sha256.New, []byte(historyTestSecret))
	mac.Write([]byte(part))
	return "Bearer " + part + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func historySessionToken(t *testing.T, userID float64, username string) string {
	t.Helper()
	token, err := auth.Issue(historyTestSecret, jsvalue.Num(userID), jsvalue.Str(username), jsvalue.Obj(), time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	return "Bearer " + token
}

func historyRequest(b *backend, method, target, authorization string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(method, target, nil)
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	b.ServeHTTP(w, r)
	return w
}

// historyCheck asserts an exact status, body and header set.
func historyCheck(t *testing.T, w *httptest.ResponseRecorder, status int, body string) {
	t.Helper()
	if w.Code != status || w.Body.String() != body || !reflect.DeepEqual(w.Header(), historyContractHeaders) {
		t.Fatalf("response = %d %.200q %v, want %d %.200q %v", w.Code, w.Body.String(), w.Header(), status, body, historyContractHeaders)
	}
}

// historyCheckList asserts a 200 whose body is generatedAt plus exactly the
// expected workspaces JSON, with generatedAt in toISOString() form.
func historyCheckList(t *testing.T, w *httptest.ResponseRecorder, workspaces string) {
	t.Helper()
	generatedAt, rest, ok := strings.Cut(w.Body.String(), `","workspaces":`)
	if !ok || !strings.HasPrefix(generatedAt, `{"generatedAt":"`) || rest != workspaces+"}" {
		t.Fatalf("list body = %.200q, want workspaces %.200q", w.Body.String(), workspaces)
	}
	if _, err := time.Parse(time.RFC3339Nano, strings.TrimPrefix(generatedAt, `{"generatedAt":"`)); err != nil {
		t.Fatalf("generatedAt is not toISOString(): %v", err)
	}
	if w.Code != http.StatusOK || !reflect.DeepEqual(w.Header(), historyContractHeaders) {
		t.Fatalf("list response = %d %v", w.Code, w.Header())
	}
}

func TestHistoryWorkspacesListEmptyThenSeededMatchesOracle(t *testing.T) {
	b := newHistoryWorkspacesBackend(t, "0")
	farmer := historySessionToken(t, 1, "farmer")
	second := historySessionToken(t, 2, "second")
	historyCheckList(t, historyRequest(b, http.MethodGet, historyWorkspacesPath, farmer), historyWorkspacesEmptyJSON)

	for _, example := range []struct {
		name, authorization string
		status              int
		body                string
	}{
		{"no token", "", http.StatusUnauthorized, historyErrorUnauthorized},
		{"another scheme", "Basic c3ludGhldGlj", http.StatusUnauthorized, historyErrorUnauthorized},
		{"one part", "Bearer onlyonepart", http.StatusUnauthorized, historyErrorInvalidToken},
		{"three parts", "Bearer a.b.c", http.StatusUnauthorized, historyErrorInvalidToken},
		{"empty payload part", "Bearer .aaa", http.StatusUnauthorized, historyErrorInvalidToken},
		{"bad signature", "Bearer abc.def", http.StatusUnauthorized, historyErrorInvalidToken},
		{"expired", historySignedToken(`{"userId":1,"username":"farmer","iat":1700000000000,"exp":1}`), http.StatusUnauthorized, historyErrorTokenExpired},
		{"text exp", historySignedToken(`{"userId":1,"username":"farmer","iat":1700000000000,"exp":"1"}`), http.StatusUnauthorized, historyErrorTokenExpired},
		{"signed null", historySignedToken(`null`), http.StatusInternalServerError, historyErrorNullPayload},
		{"signed non-JSON", historySignedToken(`not json`), http.StatusUnauthorized, historyErrorInvalidToken},
		{"NaN user id", historySignedToken(`{"userId":"abc","username":"farmer","iat":1700000000000}`), http.StatusUnauthorized, historyErrorInvalidToken},
		{"no username", historySignedToken(`{"userId":1,"iat":1700000000000}`), http.StatusUnauthorized, historyErrorInvalidToken},
	} {
		t.Run(example.name, func(t *testing.T) {
			historyCheck(t, historyRequest(b, http.MethodGet, historyWorkspacesPath, example.authorization), example.status, example.body)
		})
	}
	// Flag off: the null exp is 0 and nothing looks the account up.
	historyCheckList(t, historyRequest(b, http.MethodGet, historyWorkspacesPath,
		historySignedToken(`{"userId":1,"username":"farmer","iat":1700000000000,"exp":null}`)), historyWorkspacesEmptyJSON)

	historyRun(t, b, wp13WorkspacesListSeed)
	historyCheckList(t, historyRequest(b, http.MethodGet, historyWorkspacesPath, farmer), historyWorkspacesFarmerJSON)
	historyCheckList(t, historyRequest(b, http.MethodGet, historyWorkspacesPath, second), historyWorkspacesSecondJSON)
	// Flag off has no account check: Number() of the claim is the whole rule.
	historyCheckList(t, historyRequest(b, http.MethodGet, historyWorkspacesPath, historySessionToken(t, 424242, "ghost")), historyWorkspacesEmptyJSON)
	historyCheckList(t, historyRequest(b, http.MethodGet, historyWorkspacesPath, historySessionToken(t, 1, "someone-else")), historyWorkspacesFarmerJSON)
	historyCheckList(t, historyRequest(b, http.MethodGet, historyWorkspacesPath,
		historySignedToken(`{"userId":"1","username":"farmer","iat":1700000000000}`)), historyWorkspacesFarmerJSON)
	historyCheckList(t, historyRequest(b, http.MethodGet, historyWorkspacesPath,
		historySignedToken(`{"userId":true,"username":"farmer","iat":1700000000000}`)), historyWorkspacesFarmerJSON)
	historyCheckList(t, historyRequest(b, http.MethodGet, historyWorkspacesPath, historySessionToken(t, 9.5, "half")), historyWorkspacesRealUserJSON)
	historyCheckList(t, historyRequest(b, http.MethodGet, historyWorkspacesPath, historySessionToken(t, 0, "zero")), historyWorkspacesZeroUserJSON)

	for _, target := range []string{"/api/HISTORY/Workspaces", "/api/history/workspaces/"} {
		historyCheck(t, historyRequest(b, http.MethodGet, target, farmer), http.StatusNotFound, historyErrorNotFound)
		historyCheck(t, historyRequest(b, http.MethodGet, target, ""), http.StatusUnauthorized, historyErrorUnauthorized)
	}
	// Express answers HEAD on a GET route; the router dispatches GET only.
	historyCheck(t, historyRequest(b, http.MethodHead, historyWorkspacesPath, farmer), http.StatusNotFound, historyErrorNotFound)

	historyRun(t, b, wp13WorkspacesListMutate)
	historyCheckList(t, historyRequest(b, http.MethodGet, historyWorkspacesPath, farmer), historyWorkspacesAfterMutateJSON)

	b.historyExec(t, "DROP TABLE history_workspaces")
	historyCheck(t, historyRequest(b, http.MethodGet, historyWorkspacesPath, farmer), http.StatusInternalServerError, historyErrorNoTable)
	historyCheck(t, historyRequest(b, http.MethodGet, historyWorkspacesPath, ""), http.StatusUnauthorized, historyErrorUnauthorized)
}

// Workspaces stay owner-only in both scope modes although zone history is
// account-wide: every listed row carries the caller's id, in any spelling of
// it, and the orphan text owner is listed for nobody.
func TestHistoryWorkspacesListStaysOwnerOnly(t *testing.T) {
	for _, scoped := range []string{"0", "1"} {
		t.Run("scoped="+scoped, func(t *testing.T) {
			b := newHistoryWorkspacesBackend(t, scoped, wp13WorkspacesListSeed)
			for _, example := range []struct {
				authorization string
				owner         string
				ids           []string
			}{
				{historySessionToken(t, 1, "farmer"), `"userId":1,`, []string{"37", "42", "34", "35", "36", "40", "38", "22", "21", "41", "29", "23", "45", "44", "33", "32", "31", "30", "28", "26", "25", "24", "39", "9007199254740992", "0", "-7", "27", "43"}},
				{historySignedToken(`{"userId":"1","username":"farmer","iat":1700000000000}`), `"userId":1,`, []string{"37", "21", "43"}},
				{historySessionToken(t, 2, "second"), `"userId":2,`, []string{"51", "52"}},
			} {
				w := historyRequest(b, http.MethodGet, historyWorkspacesPath, example.authorization)
				body := w.Body.String()
				if w.Code != http.StatusOK {
					t.Fatalf("status = %d %s", w.Code, body)
				}
				for _, id := range example.ids {
					if !strings.Contains(body, `{"id":`+id+`,`) {
						t.Errorf("scoped=%s: row %s missing from %.120q", scoped, id, body)
					}
				}
				for _, id := range []string{"53", "54", "55"} {
					if strings.Contains(body, `{"id":`+id+`,`) {
						t.Errorf("scoped=%s: orphan row %s leaked into %.120q", scoped, id, body)
					}
				}
				for _, owner := range []string{`"userId":1,`, `"userId":2,`, `"userId":9.5,`, `"userId":0,`} {
					listed := strings.Contains(body, owner)
					if listed != (owner == example.owner) {
						t.Errorf("scoped=%s: %s listed=%t for owner %s", scoped, owner, listed, example.owner)
					}
				}
			}
		})
	}
}

func TestHistoryWorkspacesListScopedAccountGate(t *testing.T) {
	b := newHistoryWorkspacesBackend(t, "1", wp13WorkspacesListScopedSeed)
	farmer := historySessionToken(t, 1, "farmer")
	second := historySessionToken(t, 2, "second")

	// scopeCheckForRoute runs once the bearer check passed: the token's id and
	// username must name one enabled account.
	for _, example := range []struct {
		name, authorization string
		status              int
		body                string
	}{
		{"no token", "", http.StatusUnauthorized, historyErrorUnauthorized},
		{"bad signature", "Bearer abc.def", http.StatusUnauthorized, historyErrorInvalidToken},
		{"expired", historySignedToken(`{"userId":1,"username":"farmer","iat":1700000000000,"exp":1}`), http.StatusUnauthorized, historyErrorTokenExpired},
		{"NaN user id", historySignedToken(`{"userId":"abc","username":"farmer","iat":1700000000000}`), http.StatusUnauthorized, historyErrorInvalidToken},
		{"signed null", historySignedToken(`null`), http.StatusInternalServerError, historyErrorNullPayload},
		{"unknown user", historySignedToken(`{"userId":424242,"username":"ghost","iat":1700000000000}`), http.StatusForbidden, historyErrorForbidden},
		{"other username", historySignedToken(`{"userId":1,"username":"someone-else","iat":1700000000000}`), http.StatusForbidden, historyErrorForbidden},
		{"number username", historySignedToken(`{"userId":1,"username":123,"iat":1700000000000}`), http.StatusForbidden, historyErrorForbidden},
		{"real user id", historySignedToken(`{"userId":9.5,"username":"half","iat":1700000000000}`), http.StatusForbidden, historyErrorForbidden},
		{"zero user id", historySignedToken(`{"userId":0,"username":"zero","iat":1700000000000}`), http.StatusForbidden, historyErrorForbidden},
	} {
		t.Run(example.name, func(t *testing.T) {
			historyCheck(t, historyRequest(b, http.MethodGet, historyWorkspacesPath, example.authorization), example.status, example.body)
		})
	}
	historyCheckList(t, historyRequest(b, http.MethodGet, historyWorkspacesPath, farmer), historyWorkspacesScopedFarmerJSON)
	historyCheckList(t, historyRequest(b, http.MethodGet, historyWorkspacesPath, second), historyWorkspacesScopedSecondJSON)
	// Number('1'), Number(true) and String(['farmer']) all resolve the account.
	historyCheckList(t, historyRequest(b, http.MethodGet, historyWorkspacesPath,
		historySignedToken(`{"userId":"1","username":"farmer","iat":1700000000000}`)), historyWorkspacesScopedFarmerJSON)
	historyCheckList(t, historyRequest(b, http.MethodGet, historyWorkspacesPath,
		historySignedToken(`{"userId":true,"username":"farmer","iat":1700000000000}`)), historyWorkspacesScopedFarmerJSON)
	historyCheckList(t, historyRequest(b, http.MethodGet, historyWorkspacesPath,
		historySignedToken(`{"userId":1,"username":["farmer"],"iat":1700000000000}`)), historyWorkspacesScopedFarmerJSON)

	for _, example := range []struct {
		name, statement string
		status          int
	}{
		{"disabled", `UPDATE users SET disabled_at='2026-01-01T00:00:00.000Z' WHERE username='farmer'`, http.StatusForbidden},
		{"empty text is falsy", `UPDATE users SET disabled_at='' WHERE username='farmer'`, http.StatusOK},
		{"text zero is truthy", `UPDATE users SET disabled_at='0' WHERE username='farmer'`, http.StatusForbidden},
	} {
		b.historyExec(t, example.statement)
		t.Run(example.name, func(t *testing.T) {
			w := historyRequest(b, http.MethodGet, historyWorkspacesPath, farmer)
			if example.status == http.StatusForbidden {
				historyCheck(t, w, http.StatusForbidden, historyErrorForbidden)
			} else {
				historyCheckList(t, w, historyWorkspacesScopedFarmerJSON)
			}
		})
	}
	// The gate precedes the dispatch and the query; another account is unaffected.
	historyCheck(t, historyRequest(b, http.MethodGet, "/api/HISTORY/Workspaces", farmer), http.StatusForbidden, historyErrorForbidden)
	historyCheckList(t, historyRequest(b, http.MethodGet, historyWorkspacesPath, second), historyWorkspacesScopedSecondJSON)

	b.historyExec(t, `UPDATE users SET disabled_at=NULL, username='farmer-renamed' WHERE username='farmer'`)
	historyCheck(t, historyRequest(b, http.MethodGet, historyWorkspacesPath, farmer), http.StatusForbidden, historyErrorForbidden)
	historyCheck(t, historyRequest(b, http.MethodGet, "/api/history/workspaces/", second), http.StatusNotFound, historyErrorNotFound)
	historyCheck(t, historyRequest(b, http.MethodHead, historyWorkspacesPath, second), http.StatusNotFound, historyErrorNotFound)
}

// The route is mounted once, by its own init, on the router's catch: the
// History API Router answers every thrown error itself, as { error: message }.
func TestHistoryWorkspacesListMountsOnTheRoutersCatch(t *testing.T) {
	found := 0
	for _, rt := range routes {
		if rt.method != http.MethodGet || strings.Join(rt.segments, "/") != strings.TrimPrefix(historyWorkspacesPath, "/") {
			continue
		}
		found++
		if reflect.ValueOf(rt.handler).Pointer() != reflect.ValueOf((*backend).listHistoryWorkspaces).Pointer() {
			t.Errorf("handler = %s, want (*backend).listHistoryWorkspaces", runtime.FuncForPC(reflect.ValueOf(rt.handler).Pointer()).Name())
		}
		if reflect.ValueOf(rt.catch).Pointer() != reflect.ValueOf(historyRouterCatch).Pointer() {
			t.Errorf("catch = %s, want historyRouterCatch", runtime.FuncForPC(reflect.ValueOf(rt.catch).Pointer()).Name())
		}
	}
	if found != 1 {
		t.Fatalf("GET /api/history/workspaces is registered %d times, want once", found)
	}
	w := httptest.NewRecorder()
	historyRouterCatch(w, &jsvalue.JSError{Name: "TypeError", Message: "Cannot read properties of undefined (reading 'x')"})
	historyCheck(t, w, http.StatusInternalServerError, `{"error":"Cannot read properties of undefined (reading 'x')"}`)
}
