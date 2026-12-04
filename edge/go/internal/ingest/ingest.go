// Package ingest subscribes to ChirpStack uplinks. Telemetry can run on
// receipt while an ordered worker handles history and other database writes.
package ingest

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"runtime/debug"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"osi-edge/internal/jsvalue"
)

// Topic is the only subscription the flows use (AGENTS.md, MQTT IN topic rule).
const Topic = "application/+/device/+/event/up"

const dispatchBacklog = 1024
const maxAdmitted = dispatchBacklog + 1
const replayBackoff = 250 * time.Millisecond

var errReplay = errors.New("durable uplink needs broker redelivery")

type Uplink struct {
	Topic    string
	Payload  []byte
	Received time.Time
	replay   *localConnection // set for broker QoS 1 deliveries
}

// ReplayOnError marks a failed durable effect. Malformed input and the
// legacy ordered handler errors do not request broker redelivery.
func ReplayOnError(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", errReplay, err)
}

// WithDeviceReplay must run under the device writer. Once a durable write
// fails, leave later reports for that device to the broker, in arrival order.
// A different device can still write before this connection is recycled.
func (u Uplink) WithDeviceReplay(device string, write func() error) error {
	if u.replay == nil {
		return write()
	}
	c := u.replay
	c.mu.Lock()
	_, failed := c.failedDevices[device]
	c.mu.Unlock()
	if failed {
		return errReplay
	}
	err := write()
	if errors.Is(err, errReplay) {
		c.mu.Lock()
		if c.failedDevices == nil {
			c.failedDevices = make(map[string]struct{})
		}
		c.failedDevices[device] = struct{}{}
		c.mu.Unlock()
	}
	return err
}

type Handler func(ctx context.Context, u Uplink) error

// Prepare registers work with its existing device writer in dispatch order.
// A returned function owns that registration and must run even after cancellation.
type Prepare func(ctx context.Context, u Uplink) (func() error, error)

type named struct {
	name string
	fn   Handler
}

type delivery struct {
	uplink Uplink
	ack    func()
	conn   *localConnection
}

type Service struct {
	mu        sync.Mutex
	pending   int
	admitted  int
	stopped   bool
	idle      *sync.Cond
	receivers sync.WaitGroup

	handlers  []named
	onReceipt []named
	deferred  string
	prepare   Prepare
	queue     chan delivery
	done      chan struct{}
	ctx       context.Context
	cancel    context.CancelFunc
	client    mqtt.Client
	conn      *localConnection
	ready     chan struct{}
	readyOnce sync.Once
}

func New() *Service {
	s := &Service{ready: make(chan struct{})}
	s.idle = sync.NewCond(&s.mu)
	return s
}

// Handle adds an ordered writer. Call before Start.
func (s *Service) Handle(name string, fn Handler) {
	s.handlers = append(s.handlers, named{name, fn})
}

// HandleDeferred sets the device-writer branch. Call once before Start.
func (s *Service) HandleDeferred(name string, prepare Prepare) {
	s.deferred, s.prepare = name, prepare
}

// HandleOnReceipt adds a branch that runs without waiting for the writer or
// the broker. Call before Start.
func (s *Service) HandleOnReceipt(name string, fn Handler) {
	s.onReceipt = append(s.onReceipt, named{name, fn})
}

// Start connects as the flows' local broker node does: MQTT 3.1.1, client id
// "nodered", clean session off, keepalive 0 (no PINGREQ), QoS 1, so queued
// uplinks survive a restart and carry across a backend switch.
func (s *Service) Start(ctx context.Context, brokerURL, clientID string, beforeDial func() error) error {
	opts := mqtt.NewClientOptions().AddBroker(brokerURL).SetClientID(clientID).
		SetProtocolVersion(4).SetCleanSession(false).SetAutoReconnect(true).
		SetConnectRetry(true).SetConnectRetryInterval(2 * time.Second).SetOrderMatters(true).
		SetAutoAckDisabled(true).SetKeepAlive(0)
	if len(opts.Servers) != 1 || (opts.Servers[0].Scheme != "tcp" && opts.Servers[0].Scheme != "mqtt") {
		return fmt.Errorf("expected a TCP URL for the local broker")
	}
	s.startDispatch(ctx)
	opts.SetCustomOpenConnectionFn(func(uri *url.URL, opts mqtt.ClientOptions) (net.Conn, error) {
		if err := beforeDial(); err != nil {
			return nil, err
		}
		dialer := net.Dialer{Timeout: opts.ConnectTimeout}
		conn, err := dialer.DialContext(s.ctx, "tcp", uri.Host)
		if err != nil {
			return nil, err
		}
		// Paho v1.5.1 stops the old ordered router before dialing again.
		// Bind even PUBLISH before SUBACK to the socket that received it.
		connCtx, cancel := context.WithCancel(s.ctx)
		local := &localConnection{Conn: conn, ctx: connCtx, cancel: cancel}
		context.AfterFunc(connCtx, func() {
			s.wakeReceivers()
			// Disconnect cannot reach a socket still waiting for CONNACK.
			defer func() {
				if p := recover(); p != nil {
					log.Printf("close local MQTT panic: %v", p)
				}
			}()
			conn.Close()
		})
		s.mu.Lock()
		s.conn = local
		s.mu.Unlock()
		return local, nil
	})
	opts.SetOnConnectHandler(func(c mqtt.Client) {
		token := c.Subscribe(Topic, 1, nil)
		token.Wait()
		if err := token.Error(); err != nil {
			log.Printf("ingest: subscribe failed: %v", err)
			return
		}
		s.readyOnce.Do(func() { close(s.ready) })
	})
	s.client = mqtt.NewClient(opts)
	// A persistent session can deliver PUBLISH immediately after CONNACK,
	// before OnConnect runs or the broker handles the new SUBSCRIBE.
	s.client.AddRoute(Topic, s.receive)
	s.client.Connect()
	return nil
}

type localConnection struct {
	net.Conn
	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	// Bounded by the reports dispatched on this socket before recycling it.
	failedDevices map[string]struct{}
}

func (c *localConnection) Close() error {
	c.cancel()
	return c.Conn.Close()
}

func (s *Service) wakeReceivers() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.idle.Broadcast()
}

func (s *Service) startDispatch(ctx context.Context) {
	s.ctx, s.cancel = context.WithCancel(ctx)
	s.queue = make(chan delivery, dispatchBacklog)
	s.done = make(chan struct{})
	context.AfterFunc(s.ctx, s.wakeReceivers)
	go func() {
		defer close(s.done)
		defer func() {
			if p := recover(); p != nil {
				log.Printf("ingest worker panic: %v\n%s", p, debug.Stack())
			}
		}()
		var previous <-chan struct{}
		for d := range s.queue {
			previous = s.write(d, previous)
		}
		if previous != nil {
			<-previous
		}
	}()
}

// Ready is closed after the first successful subscription.
func (s *Service) Ready() <-chan struct{} { return s.ready }

func (s *Service) receive(_ mqtt.Client, m mqtt.Message) {
	s.mu.Lock()
	conn := s.conn
	ctx := s.ctx
	if conn != nil {
		ctx = conn.ctx
	}
	if s.stopped || ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	s.receivers.Add(1)
	s.pending++
	s.mu.Unlock()
	defer s.receivers.Done()

	u := Uplink{Topic: m.Topic(), Payload: append([]byte(nil), m.Payload()...), Received: time.Now()}
	if conn != nil && m.Qos() == 1 {
		u.replay = conn
	}
	s.dispatch(s.onReceipt, u)
	if !s.admit(ctx) {
		s.finish(false)
		return
	}
	select {
	case s.queue <- delivery{uplink: u, ack: m.Ack, conn: conn}:
	case <-ctx.Done():
		s.finish(true)
	}
}

// Count work that left the channel and is awaiting a writer or PUBACK against
// the same budget as the original channel plus its one active delivery.
func (s *Service) admit(ctx context.Context) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.admitted == maxAdmitted && ctx.Err() == nil {
		s.idle.Wait()
	}
	if ctx.Err() != nil {
		return false
	}
	s.admitted++
	return true
}

func (s *Service) write(d delivery, previous <-chan struct{}) <-chan struct{} {
	s.dispatch(s.handlers, d.uplink)
	var work func() error
	if s.prepare != nil && s.ctx.Err() == nil {
		s.handle(named{s.deferred, func(ctx context.Context, u Uplink) (err error) {
			work, err = s.prepare(ctx, u)
			return err
		}}, d.uplink)
	}
	if work == nil {
		// Keep ordered handlers and uncontended acknowledgements on the dispatcher.
		select {
		case <-previous:
			previous = nil
		default:
		}
		if previous == nil {
			s.complete(d, nil)
			return nil
		}
	}

	// Work may finish out of order, but MQTT 3.1.1 §4.6 orders PUBACKs by
	// receive order. Link completion to the preceding delivery; the dispatcher
	// never waits for that link and at most maxAdmitted deliveries can own one.
	done := make(chan struct{})
	go func() {
		defer close(done)
		var err error
		if work != nil {
			err = s.handle(named{s.deferred, func(context.Context, Uplink) error { return work() }}, d.uplink)
		}
		if previous != nil {
			<-previous
		}
		s.complete(d, err)
	}()
	return done
}

func (s *Service) complete(d delivery, err error) {
	defer s.finish(true)
	if s.ctx.Err() != nil || (d.conn != nil && d.conn.ctx.Err() != nil) {
		return
	}
	if c := d.uplink.replay; c != nil && errors.Is(err, errReplay) {
		// At the head of the completion chain, leave this packet and its
		// suffix unacknowledged. Back off outside the device writer. Paho
		// resumes the persistent session after the transport closes.
		timer := time.NewTimer(replayBackoff)
		defer timer.Stop()
		select {
		case <-timer.C:
			c.Close()
		case <-c.ctx.Done():
		}
		return
	}
	s.handle(named{"PUBACK", func(context.Context, Uplink) error {
		d.ack()
		return nil
	}}, d.uplink)
}

func (s *Service) dispatch(handlers []named, u Uplink) {
	for _, h := range handlers {
		if s.ctx.Err() != nil {
			return
		}
		s.handle(h, u)
	}
}

func (s *Service) handle(h named, u Uplink) error {
	err := run(s.ctx, h, u)
	if err != nil && err != errReplay {
		log.Printf("ingest %s: %v", h.name, err)
	}
	return err
}

func (s *Service) finish(admitted bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	wasFull := s.admitted == maxAdmitted
	if admitted {
		s.admitted--
	}
	s.pending--
	if s.pending == 0 || (admitted && wasFull) {
		s.idle.Broadcast()
	}
}

func run(ctx context.Context, h named, u Uplink) (err error) {
	defer func() {
		if p := recover(); p != nil {
			if exception, ok := p.(*jsvalue.JSError); ok {
				err = exception
				return
			}
			err = fmt.Errorf("panic: %v\n%s", p, debug.Stack())
		}
	}()
	return h.fn(ctx, u)
}

// Settle waits until every uplink received so far has been handled.
// A counter with a condition variable, not a WaitGroup: a new uplink may
// arrive while a settle waiter is waking, which a WaitGroup forbids.
func (s *Service) Settle() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.pending > 0 {
		s.idle.Wait()
	}
}

func (s *Service) Stop() {
	s.mu.Lock()
	s.stopped = true
	s.mu.Unlock()
	s.cancel()
	if s.client != nil {
		s.client.Disconnect(1)
	}
	s.receivers.Wait()
	close(s.queue)
	<-s.done
}
