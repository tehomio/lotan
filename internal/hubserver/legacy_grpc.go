package hubserver

import (
	"context"

	"google.golang.org/grpc"

	"github.com/tehomio/lotan/internal/hubpb"
)

// LegacyServiceName is the gRPC service a pre-rename shachar loop dials. Its
// proto package shachar.hub.v1 is wire-identical to lotan.hub.v1 (same
// messages, same field numbers), so the hub serves it from the same Service
// and the same hubpb types under an alias ServiceDesc: no second generated
// package, no re-encoding. Removed when the rename is contracted.
const LegacyServiceName = "shachar.hub.v1.HubService"

const (
	legacyRegisterMethod = "/" + LegacyServiceName + "/Register"
	legacyConnectMethod  = "/" + LegacyServiceName + "/Connect"
)

// legacyHubServiceDesc mirrors hubpb.HubService_ServiceDesc under
// LegacyServiceName. Registered on the same grpc.Server, its calls pass
// through the same auth interceptors as the current service's.
var legacyHubServiceDesc = grpc.ServiceDesc{
	ServiceName: LegacyServiceName,
	HandlerType: (*hubpb.HubServiceServer)(nil),
	Methods: []grpc.MethodDesc{{
		MethodName: "Register",
		Handler:    legacyRegisterHandler,
	}},
	Streams: []grpc.StreamDesc{{
		StreamName:    "Connect",
		Handler:       legacyConnectHandler,
		ServerStreams: true,
		ClientStreams: true,
	}},
	Metadata: "shachar/hub/v1/hub.proto",
}

func legacyRegisterHandler(srv any, ctx context.Context, dec func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) { //nolint:revive // grpc.MethodHandler's parameter order
	in := new(hubpb.RegisterRequest)
	if err := dec(in); err != nil {
		return nil, err
	}
	handler := func(ctx context.Context, req any) (any, error) {
		return srv.(hubpb.HubServiceServer).Register(ctx, req.(*hubpb.RegisterRequest))
	}
	if interceptor == nil {
		return handler(ctx, in)
	}
	return interceptor(ctx, in, &grpc.UnaryServerInfo{Server: srv, FullMethod: legacyRegisterMethod}, handler)
}

func legacyConnectHandler(srv any, stream grpc.ServerStream) error {
	return srv.(hubpb.HubServiceServer).Connect(&grpc.GenericServerStream[hubpb.ConnectRequest, hubpb.ConnectResponse]{ServerStream: stream})
}

// registerLegacyHubService serves svc under LegacyServiceName on gs.
func registerLegacyHubService(gs *grpc.Server, svc hubpb.HubServiceServer) {
	gs.RegisterService(&legacyHubServiceDesc, svc)
}
