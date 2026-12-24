package hubsupervisor_test

import (
	"context"
	"testing"

	"google.golang.org/grpc"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/supervisorrun"
)

type wakeBridgeHub struct {
	hubpb.UnimplementedHubServiceServer
	in  chan *hubpb.SupervisorConnectRequest
	out chan *hubpb.SupervisorConnectResponse
}

func (h *wakeBridgeHub) SupervisorConnect(stream grpc.BidiStreamingServer[hubpb.SupervisorConnectRequest, hubpb.SupervisorConnectResponse]) error {
	go func() {
		for {
			m, err := stream.Recv()
			if err != nil {
				return
			}
			h.in <- m
		}
	}()
	for {
		select {
		case m := <-h.out:
			if err := stream.Send(m); err != nil {
				return err
			}
		case <-stream.Context().Done():
			return nil
		}
	}
}

func (h *wakeBridgeHub) recv(t *testing.T, ctx context.Context, what string) *hubpb.SupervisorConnectRequest {
	t.Helper()
	select {
	case m := <-h.in:
		return m
	case <-ctx.Done():
		t.Fatalf("timed out waiting for %s from hub bridge: %v", what, ctx.Err())
		return nil
	}
}

type nopInputSink struct{}

func (nopInputSink) Send(context.Context, supervisorrun.Input) error { return nil }
