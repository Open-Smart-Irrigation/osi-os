package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"slices"
	"sync"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jstimezone"
)

// F-TZ-1 (osi-daily-scheduler/index.js at e1274a8c): the 06:00 irrigation
// check runs in the saved gateway time zone, app_settings.gateway_timezone.
// An edit takes effect after the next check has run in the old zone, and the
// first check in the new zone carries the zone-change flag (decision.js).
// app_settings.daily_irrigation_tick keeps the zone in use and its first
// check across restarts. The other crons stay in the process zone.

const (
	dailyCronName  = "daily-schedule-0600"
	dailyTickReads = 13 // the first read and twelve retries: 60 s
	dailyTickWait  = 5 * time.Second
	dailyZonePoll  = time.Minute
)

// zoneChangeKey is the context form of msg._zoneChangeCheck.
type zoneChangeKey struct{}

func dailyMessage(ctx context.Context, zoneChange bool) context.Context {
	if zoneChange {
		return context.WithValue(ctx, zoneChangeKey{}, true)
	}
	return ctx
}

// dailyZone is the module's state. mu is never held across a database call:
// next and fire run inside the calendar loop's timers pass.
type dailyZone struct {
	mu           sync.Mutex
	zone, wanted string    // "" is the process zone
	at, firstAt  time.Time // the task's timestamp; the first check in a new zone
	target, late time.Time // 06:00 from the arm's start; the same, if the task missed it
	fired, flag  bool
	pending      bool // zone and firstAt are not stored yet

	started, changed chan struct{}
}

func newDailyZone() *dailyZone {
	return &dailyZone{started: make(chan struct{}), changed: make(chan struct{}, 1)}
}

// dailyLocation is the zone of an accepted name, or the process zone.
func dailyLocation(zone string) *time.Location {
	if zone == "" {
		return dailyScheduleLocation()
	}
	return jstimezone.Location(zone)
}

// crons is nodeRedCrons with the 06:00 task on c's zone.
func (c *dailyZone) crons() []nodeRedCron {
	crons := slices.Clone(nodeRedCrons)
	for i := range crons {
		if crons[i].name == dailyCronName {
			crons[i].next = c.next
		}
	}
	return crons
}

// next is index.js computeNextDate: the first 06:00 after `after`. The call
// that follows an emit adopts an edited zone.
func (c *dailyZone) next(after time.Time) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	change := c.fired && c.wanted != c.zone
	c.fired = false
	if change {
		c.zone = c.wanted
	}
	c.at = nextDailyScheduleIn(after, dailyLocation(c.zone))
	if change {
		c.firstAt, c.pending = c.at, true
		select {
		case c.changed <- struct{}{}:
		default:
		}
	}
	// The first call creates the task. It will not run a 06:00 that passed
	// while the zones were read; the late run does.
	if !c.target.IsZero() {
		if !c.target.After(after) {
			c.late = c.target
		}
		c.target = time.Time{}
		close(c.started)
	}
	return c.at
}

// fire is the inject's emit of the task's occurrence.
func (c *dailyZone) fire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fired = true
	c.flag = !c.firstAt.IsZero() && c.at.Equal(c.firstAt)
}

// flagged is the flag of the message fire emitted last.
func (c *dailyZone) flagged() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.flag
}

// armed reports the started task's next check, whether the 06:00 it missed
// is still to run, and that late message's flag.
func (c *dailyZone) armed() (next time.Time, late, zoneChange bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	late = !c.late.IsZero()
	return c.at, late, late && c.late.Equal(c.firstAt)
}

// readDailyTick is the stored row, or zero values when there is none or it
// is not a version 1 row. An error means it is unreadable.
func readDailyTick(ctx context.Context, db scheduleQueryer) (zone string, firstAt time.Time, err error) {
	var value storedValue
	err = db.QueryRowContext(ctx, "SELECT value FROM app_settings WHERE key='daily_irrigation_tick'").Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", time.Time{}, nil
	}
	if err != nil {
		return "", time.Time{}, err
	}
	text, ok := value.text()
	if !ok {
		return "", time.Time{}, nil
	}
	var row map[string]any
	if err := json.Unmarshal([]byte(text), &row); err != nil {
		log.Printf("F-TZ-1: stored daily_irrigation_tick ignored: %v", err)
		return "", time.Time{}, nil
	}
	if row["v"] != float64(1) {
		return "", time.Time{}, nil
	}
	if name, ok := row["zone"].(string); ok && jstimezone.Canonical(name) != "" {
		zone = name
	}
	if raw, ok := row["firstAt"].(string); ok {
		if at, ok := jsdate.Parse(raw, dailyScheduleLocation()); ok {
			firstAt = at
		}
	}
	return zone, firstAt, nil
}

// savedDailyZone is the saved OSI zone. A read error or a rejected zone keeps
// the one in use.
func savedDailyZone(ctx context.Context, db scheduleQueryer, inUse string) string {
	var value storedValue
	err := db.QueryRowContext(ctx, "SELECT value FROM app_settings WHERE key='gateway_timezone'").Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}
	if err != nil {
		log.Printf("F-TZ-1: gateway_timezone read failed: %v", err)
		return inUse
	}
	text, ok := value.text()
	switch {
	case !ok || text == "":
		return ""
	case jstimezone.Canonical(text) == "":
		return inUse
	}
	return text
}

// armDailyCheck reads the stored and the saved zone before the task starts.
// An unreadable row is retried, then the process zone arms. base is when the
// arm began. wait sleeps between reads; false (shutdown) abandons the arm.
func (b *backend) armDailyCheck(ctx context.Context, c *dailyZone, base time.Time, wait func() bool) bool {
	var zone string
	var firstAt time.Time
	for attempt := 1; ; attempt++ {
		var err error
		if zone, firstAt, err = readDailyTick(ctx, b.db); err == nil {
			break
		}
		if ctx.Err() != nil {
			return false
		}
		if attempt == 1 {
			log.Printf("F-TZ-1: db read failed on arm — retrying for 60 s: %v", err)
		}
		if attempt >= dailyTickReads {
			break
		}
		if !wait() {
			return false
		}
	}
	wanted := savedDailyZone(ctx, b.db, zone)
	if ctx.Err() != nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.zone, c.wanted, c.firstAt = zone, wanted, firstAt
	c.target = nextDailyScheduleIn(base, dailyLocation(zone))
	return true
}

// writeDailyTick stores a pending change-over; a failure stays pending.
func (b *backend) writeDailyTick(ctx context.Context, c *dailyZone) {
	c.mu.Lock()
	pending, zone, firstAt := c.pending, c.zone, c.firstAt
	c.mu.Unlock()
	if !pending {
		return
	}
	row := struct {
		V       int     `json:"v"`
		Zone    *string `json:"zone"`
		FirstAt string  `json:"firstAt"`
	}{V: 1, FirstAt: valveISO(firstAt)}
	if zone != "" {
		row.Zone = &zone
	}
	raw, err := json.Marshal(row)
	if err != nil {
		log.Printf("F-TZ-1: row encode failed: %v", err)
		return
	}
	b.writes.RLock()
	defer b.writes.RUnlock()
	if _, err := b.db.ExecContext(ctx, `INSERT INTO app_settings (key, value) VALUES ('daily_irrigation_tick', ?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, string(raw)); err != nil {
		log.Printf("F-TZ-1: row write failed: %v", err)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.zone == zone && c.firstAt.Equal(firstAt) {
		c.pending = false
	}
}

// pollDailyCheck re-reads the saved zone and retries a pending row.
func (b *backend) pollDailyCheck(ctx context.Context, c *dailyZone) {
	c.mu.Lock()
	inUse := c.wanted
	c.mu.Unlock()
	wanted := savedDailyZone(ctx, b.db, inUse)
	c.mu.Lock()
	c.wanted = wanted
	c.mu.Unlock()
	b.writeDailyTick(ctx, c)
}

// runDailyCheck arms, starts the shared scheduler, then serves the late run,
// the 60 s poll and the row writes until ctx is done.
func (b *backend) runDailyCheck(ctx context.Context, c *dailyZone, start func([]nodeRedCron) func(), run func(name string, zoneChange bool)) {
	wait := func() bool {
		wake, stop := edgeWake(ctx, dailyTickWait, false)
		defer stop()
		select {
		case <-ctx.Done():
			return false
		case <-wake:
			return true
		}
	}
	if !b.armDailyCheck(ctx, c, b.calendarNow(), wait) {
		return
	}
	stop := start(c.crons())
	defer stop()
	poll, stopPoll := edgeWake(ctx, dailyZonePoll, true)
	defer stopPoll()
	started := c.started
	for {
		select {
		case <-ctx.Done():
			return
		case <-started:
			started = nil
			next, late, zoneChange := c.armed()
			log.Printf("F-TZ-1: armed, next check %s", valveISO(next))
			if late {
				run(dailyCronName, zoneChange)
			}
		case <-c.changed:
			b.writeDailyTick(ctx, c)
		case <-poll:
			b.pollDailyCheck(ctx, c)
		}
	}
}
