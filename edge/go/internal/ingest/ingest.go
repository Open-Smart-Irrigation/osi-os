// Package ingest subscribes to ChirpStack's local uplink topic and hands every
// uplink to every registered handler, in registration order, the way each of
// the flows' MQTT IN nodes receives every uplink. One goroutine processes
// messages in arrival order; a handler panic is recovered and logged, and the
// remaining handlers still run.
package ingest

import (
	"context"
	"fmt"
	"log"
	"runtime/debug"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// Topic is the only subscription the flows use (AGENTS.md, MQTT IN topic rule).
const Topic = "application/+/device/+/event/up"

type Uplink struct {
	Topic    string
	Payload  []byte
	Received time.Time
}

type Handler func(ctx context.Context, u Uplink) error

type named struct {
	name string
	fn   Handler
}

type Service struct {
	mu       sync.Mutex
	handlers []named
	pending  int
	idle     *sync.Cond
	client   mqtt.Client
	ready    chan struct{}
}

func New() *Service {
	s := &Service{ready: make(chan struct{})}
	s.idle = sync.NewCond(&s.mu)
	return s
}

// Handle adds a handler. Call before Start.
func (s *Service) Handle(name string, fn Handler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handlers = append(s.handlers, named{name, fn})
}

// Start connects as the flows' local broker node does: MQTT 3.1.1, client id
// "nodered", clean session off, QoS 1, so queued uplinks survive a restart
// and carry across a backend switch.
func (s *Service) Start(brokerURL, clientID string) error {
	opts := mqtt.NewClientOptions().AddBroker(brokerURL).SetClientID(clientID).
		SetProtocolVersion(4).SetCleanSession(false).SetAutoReconnect(true).
		SetConnectRetry(true).SetConnectRetryInterval(2 * time.Second).SetOrderMatters(true)
	opts.SetOnConnectHandler(func(c mqtt.Client) {
		token := c.Subscribe(Topic, 1, s.receive)
		token.Wait()
		if err := token.Error(); err != nil {
			log.Printf("ingest: subscribe failed: %v", err)
			return
		}
		select {
		case <-s.ready:
		default:
			close(s.ready)
		}
	})
	s.client = mqtt.NewClient(opts)
	token := s.client.Connect()
	if !token.WaitTimeout(30*time.Second) && token.Error() == nil {
		return nil // keeps retrying in the background
	}
	return token.Error()
}

// Ready is closed after the first successful subscription.
func (s *Service) Ready() <-chan struct{} { return s.ready }

func (s *Service) receive(_ mqtt.Client, m mqtt.Message) {
	s.mu.Lock()
	s.pending++
	handlers := append([]named(nil), s.handlers...)
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.pending--
		if s.pending == 0 {
			s.idle.Broadcast()
		}
		s.mu.Unlock()
	}()
	u := Uplink{Topic: m.Topic(), Payload: append([]byte(nil), m.Payload()...), Received: time.Now()}
	for _, h := range handlers {
		if err := run(h, u); err != nil {
			log.Printf("ingest %s: %v", h.name, err)
		}
	}
}

func run(h named, u Uplink) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v\n%s", p, debug.Stack())
		}
	}()
	return h.fn(context.Background(), u)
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
	if s.client != nil {
		s.client.Disconnect(250)
	}
}
