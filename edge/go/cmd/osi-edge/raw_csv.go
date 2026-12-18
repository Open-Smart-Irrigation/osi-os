package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// The raw downloads at 86d3e16c have distinct access checks and share
// fn_rows_to_csv's byte format. The SELECT aliases are the CSV headers.
var rawCSVRoutes = []route{rawCSVRoute("sensordata")}

// The Field testing tab, and with it this download, is disabled in 0.9.
var fieldTestCSVRoutes = []route{rawCSVRoute("fieldtest")}

// rawCSVRefusal answers a sensor download 401, 403 or 500 as 0.9 does
// (fn_build_sensor_sql_params' catch, fn_http500): JSON with only its
// Content-Type, no CORS headers (as today-liters).
func rawCSVRefusal(w http.ResponseWriter, status int, text string) {
	sendJSON(w, status, jsvalue.Obj(jsvalue.Property("message", jsvalue.Str(text))))
}

func rawCSVRoute(name string) route {
	field := name == "fieldtest"
	fail := func(w http.ResponseWriter, _ *jsvalue.JSError) {
		if field {
			message(w, 500, "Unable to export field test data")
			return
		}
		rawCSVRefusal(w, 500, "Unable to export sensor data")
	}
	return route{method: "GET", segments: split("/download-" + name), catch: fail,
		handler: func(b *backend, w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
			if b.rawCSVNow == nil {
				http.NotFound(w, r)
				return
			}
			now := b.rawCSVNow()
			session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), now.UnixMilli(), recentActuationsSecret)
			if failure != nil {
				if signedNullPayload(failure) || failure.Status >= 500 {
					fail(w, nil)
				} else {
					rawCSVRefusal(w, failure.Status, failure.Message)
				}
				return
			}
			ctx := r.Context()
			if scopedAccess() {
				check := b.rawSensorAccess
				if field {
					check = b.gatewayLocationAdmin
				}
				if problem := check(ctx, session); problem != nil {
					if problem.status >= 500 {
						fail(w, nil)
					} else {
						rawCSVRefusal(w, problem.status, problem.message)
					}
					return
				}
			}
			body, err := b.rawCSV(ctx, field, httpbody.ParseQuery(r.URL.RawQuery))
			if err != nil {
				fail(w, nil)
				return
			}
			stamp := strings.ReplaceAll(jsdate.ISOString(now), ":", "-")
			w.Header().Set("Content-Disposition", `attachment; filename="`+name+"_"+stamp+`.csv"`)
			sendText(w, 200, "text/csv", body)
		}}
}

func (b *backend) rawSensorAccess(ctx context.Context, session auth.Session) *scopeProblem {
	var uuid storedValue
	err := b.db.QueryRowContext(ctx, "SELECT user_uuid FROM users WHERE id=? AND username=?", session.UserID, session.Username.MustString()).Scan(&uuid)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !uuid.truthy() {
		return &scopeProblem{403, "forbidden"}
	}
	if err != nil {
		return &scopeProblem{500, "authorization database read failed"}
	}
	return b.assertEnabledAccount(ctx, uuid)
}

func (b *backend) rawCSV(ctx context.Context, field bool, q jsvalue.Value) (string, error) {
	// Only the ten emitted sensor fields, including the original swt_wm columns.
	query := `SELECT dd.recorded_at AS ts,dd.deveui,d.name AS device_name,d.type_id AS device_type,
 d.irrigation_zone_id AS zone_id,dd.swt_wm1,dd.swt_wm2,dd.light_lux,dd.ambient_temperature,dd.relative_humidity
 FROM device_data dd LEFT JOIN devices d ON dd.deveui=d.deveui
 LEFT JOIN irrigation_zones iz ON iz.id=d.irrigation_zone_id AND iz.deleted_at IS NULL WHERE 1=1`
	stamp := "dd.recorded_at"
	if field {
		query = `SELECT u.ts,u.dev_eui,u.f_cnt,u.dr,u.spreading_factor,u.frequency_hz,u.bandwidth_hz,u.code_rate,u.confirmed,
 u.latitude,u.longitude,u.altitude_m,u.hdop,u.sats,u.accuracy_m,r.gateway_id,r.rssi_dbm,r.snr_db,r.channel,r.crc_status
 FROM field_tester_uplinks u LEFT JOIN field_tester_rxinfo r ON u.deduplication_id=r.deduplication_id WHERE 1=1`
		stamp = "u.ts"
	}
	var args []any
	filter := func(key, expr string) {
		if v := q.Get(key); v.Kind == jsvalue.String {
			if s := jsvalue.Trim(v.MustString()); s != "" {
				query += " AND " + expr + " ?"
				args = append(args, s)
			}
		}
	}
	filter("from", stamp+" >=")
	filter("to", stamp+" <=")
	if field {
		filter("dev_eui", "u.dev_eui =")
		filter("gateway_id", "r.gateway_id =")
	} else {
		filter("deveui", "dd.deveui =")
		filter("zone_id", "d.irrigation_zone_id =")
	}
	rows, err := b.db.QueryContext(ctx, query+" ORDER BY "+stamp, args...)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return "", err
	}
	var out strings.Builder
	out.WriteString(strings.Join(cols, ","))
	out.WriteByte('\n')
	values := make([]storedValue, len(cols))
	dest := make([]any, len(cols))
	for i := range values {
		dest[i] = &values[i]
	}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return "", err
		}
		for i, v := range values {
			if i != 0 {
				out.WriteByte(',')
			}
			if !v.notNull() {
				continue
			}
			text := v.jsString()
			if text != "" && strings.IndexByte("=+-@", text[0]) >= 0 {
				text = "'" + text
			}
			if strings.ContainsAny(text, "\r\n,\"") {
				text = `"` + strings.ReplaceAll(text, `"`, `""`) + `"`
			}
			out.WriteString(text)
		}
		out.WriteByte('\n')
	}
	return out.String(), rows.Err()
}
