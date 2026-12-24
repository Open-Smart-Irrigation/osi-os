package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path"
	"sync"
	"time"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"github.com/eclipse/paho.mqtt.golang/packets"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

// radio is a ChirpStack device service on loopback with one downlink queue.
// Every call is recorded, the ones it does not implement included.
type radio struct {
	api.UnimplementedDeviceServiceServer
	address string
	mu      sync.Mutex
	made    []string
	queue   []*api.DeviceQueueItem
	sent    int
}

func startRadio() (*radio, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	r := &radio{address: listener.Addr().String()}
	server := grpc.NewServer(grpc.UnaryInterceptor(r.record))
	api.RegisterDeviceServiceServer(server, r)
	go func() { _ = server.Serve(listener) }()
	return r, nil
}

func (r *radio) record(ctx context.Context, request any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	call := path.Base(info.FullMethod)
	if q, ok := request.(*api.EnqueueDeviceQueueItemRequest); ok {
		item := q.GetQueueItem()
		call += fmt.Sprintf(" %d %x", item.GetFPort(), item.GetData())
		if item.GetDevEui() != valveEUI {
			call += " for " + item.GetDevEui()
		}
		if q.GetFlushQueue() {
			call += " with FlushQueue"
		}
		// An ordinary valve command carries no gateway-made queue expiry.
		if item.GetExpiresAt() != nil {
			call += " expiring"
		}
	}
	if q, ok := request.(interface{ GetDevEui() string }); ok && q.GetDevEui() != valveEUI {
		call += " for " + q.GetDevEui()
	}
	md, _ := metadata.FromIncomingContext(ctx)
	if key := md.Get("authorization"); len(key) != 1 || key[0] != "Bearer "+apiKey {
		call += " without the API key"
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.made = append(r.made, call)
	return handler(ctx, request)
}

// take returns and clears the recorded calls.
func (r *radio) take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	made := r.made
	r.made = nil
	return made
}

func (r *radio) queued() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.queue)
}

// deliver empties the queue as the valve's receive window does.
func (r *radio) deliver() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queue = nil
}

// The handlers run under mu, which record holds.

func (r *radio) Get(context.Context, *api.GetDeviceRequest) (*api.GetDeviceResponse, error) {
	return nil, status.Error(codes.NotFound, "synthetic: no such device")
}

func (r *radio) Create(context.Context, *api.CreateDeviceRequest) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, nil
}

func (r *radio) GetKeys(context.Context, *api.GetDeviceKeysRequest) (*api.GetDeviceKeysResponse, error) {
	return nil, status.Error(codes.NotFound, "synthetic: no keys")
}

func (r *radio) CreateKeys(context.Context, *api.CreateDeviceKeysRequest) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, nil
}

func (r *radio) Enqueue(_ context.Context, q *api.EnqueueDeviceQueueItemRequest) (*api.EnqueueDeviceQueueItemResponse, error) {
	r.sent++
	item := q.GetQueueItem()
	item.Id = fmt.Sprintf("00000000-0000-4000-8000-%012d", r.sent)
	r.queue = append(r.queue, item)
	return &api.EnqueueDeviceQueueItemResponse{Id: item.Id}, nil
}

func (r *radio) GetQueue(context.Context, *api.GetDeviceQueueItemsRequest) (*api.GetDeviceQueueItemsResponse, error) {
	return &api.GetDeviceQueueItemsResponse{TotalCount: uint32(len(r.queue)), Result: r.queue}, nil
}

func (r *radio) FlushQueue(context.Context, *api.FlushDeviceQueueRequest) (*emptypb.Empty, error) {
	r.queue = nil
	return &emptypb.Empty{}, nil
}

// broker is a loopback MQTT 3.1.1 broker for the backend's one subscription.
type broker struct {
	address    string
	mu         sync.Mutex
	subscriber net.Conn
	acked      chan uint16
	id         uint16
}

func startBroker() (*broker, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	b := &broker{address: listener.Addr().String(), acked: make(chan uint16, 8)}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go b.serve(conn)
		}
	}()
	return b, nil
}

func (b *broker) serve(conn net.Conn) {
	defer conn.Close()
	for {
		packet, err := packets.ReadPacket(conn)
		if err != nil {
			return
		}
		b.mu.Lock()
		switch p := packet.(type) {
		case *packets.ConnectPacket:
			err = packets.NewControlPacket(packets.Connack).Write(conn)
		case *packets.SubscribePacket:
			ack := packets.NewControlPacket(packets.Suback).(*packets.SubackPacket)
			ack.MessageID, ack.ReturnCodes = p.MessageID, p.Qoss
			err = ack.Write(conn)
			b.subscriber = conn
		case *packets.PubackPacket:
			b.acked <- p.MessageID
		case *packets.PingreqPacket:
			err = packets.NewControlPacket(packets.Pingresp).Write(conn)
		}
		b.mu.Unlock()
		if err != nil {
			return
		}
	}
}

// publish delivers one QoS 1 uplink and waits until the backend, which
// acknowledges after its database write, has acknowledged it.
func (b *broker) publish(topic string, payload []byte) error {
	b.mu.Lock()
	if b.subscriber == nil {
		b.mu.Unlock()
		return errors.New("the backend is not subscribed")
	}
	b.id++
	id := b.id
	message := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
	message.Qos, message.MessageID, message.TopicName, message.Payload = 1, id, topic, payload
	err := message.Write(b.subscriber)
	b.mu.Unlock()
	if err != nil {
		return err
	}
	select {
	case got := <-b.acked:
		if got != id {
			return fmt.Errorf("uplink %d acknowledged as %d", id, got)
		}
		return nil
	case <-time.After(15 * time.Second):
		return errors.New("the uplink was not acknowledged in 15 s")
	}
}
