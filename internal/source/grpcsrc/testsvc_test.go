package grpcsrc_test

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/reflection"
	reflectpb "google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/peter-trerotola/montitaur/internal/testkit"
)

// The test service is described by a descriptor built here rather than by
// generated code, which is the point: the source under test never links
// against the service it observes either. The same descriptor is served over
// reflection and written out as a FileDescriptorSet, so both resolution paths
// see exactly the same proto.
const (
	testPkg  = "montitaur.grpcsrc.testsvc"
	testFile = "montitaur/grpcsrc/testsvc.proto"
	testSvc  = testPkg + ".TestSvc"
)

// goodToken is the only bearer token the Guarded method accepts.
const goodToken = "good-token"

func strptr(s string) *string { return &s }

// testFileProto describes a service with one method per behaviour the source
// has to handle: unary, server-streaming, bidirectional, always-failing, and
// credential-checking.
func testFileProto() *descriptorpb.FileDescriptorProto {
	lbl := descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL
	str := descriptorpb.FieldDescriptorProto_TYPE_STRING
	i32 := descriptorpb.FieldDescriptorProto_TYPE_INT32
	in, out := strptr("."+testPkg+".Req"), strptr("."+testPkg+".Resp")

	return &descriptorpb.FileDescriptorProto{
		Name:    strptr(testFile),
		Package: strptr(testPkg),
		Syntax:  strptr("proto3"),
		MessageType: []*descriptorpb.DescriptorProto{
			{
				Name: strptr("Req"),
				Field: []*descriptorpb.FieldDescriptorProto{
					{Name: strptr("name"), JsonName: strptr("name"), Number: proto.Int32(1), Label: &lbl, Type: &str},
				},
			},
			{
				Name: strptr("Resp"),
				Field: []*descriptorpb.FieldDescriptorProto{
					{Name: strptr("text"), JsonName: strptr("text"), Number: proto.Int32(1), Label: &lbl, Type: &str},
					{Name: strptr("n"), JsonName: strptr("n"), Number: proto.Int32(2), Label: &lbl, Type: &i32},
				},
			},
		},
		Service: []*descriptorpb.ServiceDescriptorProto{{
			Name: strptr("TestSvc"),
			Method: []*descriptorpb.MethodDescriptorProto{
				{Name: strptr("Unary"), InputType: in, OutputType: out},
				{Name: strptr("Stream"), InputType: in, OutputType: out, ServerStreaming: proto.Bool(true)},
				{Name: strptr("Bidi"), InputType: in, OutputType: out, ClientStreaming: proto.Bool(true), ServerStreaming: proto.Bool(true)},
				{Name: strptr("Flaky"), InputType: in, OutputType: out},
				{Name: strptr("Guarded"), InputType: in, OutputType: out},
			},
		}},
	}
}

// testDescriptors returns the compiled file descriptor and a registry holding
// it, built fresh per test so nothing is shared through the global registry.
func testDescriptors(t *testing.T) (protoreflect.FileDescriptor, *protoregistry.Files) {
	t.Helper()
	set := &descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{testFileProto()}}
	files, err := protodesc.NewFiles(set)
	if err != nil {
		t.Fatalf("compile test descriptors: %v", err)
	}
	fd, err := files.FindFileByPath(testFile)
	if err != nil {
		t.Fatalf("find test file: %v", err)
	}
	return fd, files
}

// writeDescriptorSet writes the test proto out the way
// `protoc --descriptor_set_out` would, for the Config.Proto path.
func writeDescriptorSet(t *testing.T) string {
	t.Helper()
	data, err := proto.Marshal(&descriptorpb.FileDescriptorSet{
		File: []*descriptorpb.FileDescriptorProto{testFileProto()},
	})
	if err != nil {
		t.Fatalf("marshal descriptor set: %v", err)
	}
	path := filepath.Join(t.TempDir(), "testsvc.pb")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write descriptor set: %v", err)
	}
	return path
}

// testServer implements the test service over dynamic messages.
type testServer struct {
	req, resp protoreflect.MessageDescriptor

	// streamMsgs is how many messages Stream sends before ending.
	streamMsgs int

	mu sync.Mutex
	// auths is every authorization metadata value the server has seen, in
	// order, so a test can assert the bearer token reached the wire.
	auths []string
	// calls counts accepted unary calls, which is what numbers the
	// responses.
	calls int
}

// record notes the credential a call arrived with.
func (t *testServer) record(ctx context.Context) string {
	var got string
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if v := md.Get("authorization"); len(v) > 0 {
			got = v[0]
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.auths = append(t.auths, got)
	return got
}

// Auths returns the credentials seen so far.
func (t *testServer) Auths() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.auths...)
}

// reply builds a response message.
func (t *testServer) reply(text string, n int32) *dynamicpb.Message {
	msg := dynamicpb.NewMessage(t.resp)
	msg.Set(t.resp.Fields().ByName("text"), protoreflect.ValueOfString(text))
	msg.Set(t.resp.Fields().ByName("n"), protoreflect.ValueOfInt32(n))
	return msg
}

// nextCall returns the ordinal of this call.
func (t *testServer) nextCall() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.calls++
	return t.calls
}

// serviceDesc wires the handlers to the method names in the descriptor. gRPC
// needs no generated stubs for this: a handler that decodes into a dynamic
// message is a perfectly ordinary handler.
func (t *testServer) serviceDesc() *grpc.ServiceDesc {
	unary := func(handle func(*testServer, context.Context, *dynamicpb.Message) (any, error)) func(any, context.Context, func(any) error, grpc.UnaryServerInterceptor) (any, error) {
		return func(srv any, ctx context.Context, dec func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
			ts := srv.(*testServer)
			req := dynamicpb.NewMessage(ts.req)
			if err := dec(req); err != nil {
				return nil, err
			}
			return handle(ts, ctx, req)
		}
	}

	return &grpc.ServiceDesc{
		ServiceName: testSvc,
		HandlerType: (*any)(nil),
		Methods: []grpc.MethodDesc{
			{
				MethodName: "Unary",
				Handler: unary(func(ts *testServer, ctx context.Context, _ *dynamicpb.Message) (any, error) {
					ts.record(ctx)
					return ts.reply("pong", int32(ts.nextCall())), nil
				}),
			},
			{
				MethodName: "Flaky",
				Handler: unary(func(ts *testServer, ctx context.Context, _ *dynamicpb.Message) (any, error) {
					ts.record(ctx)
					return nil, status.Error(codes.Unavailable, "try again later")
				}),
			},
			{
				MethodName: "Guarded",
				Handler: unary(func(ts *testServer, ctx context.Context, _ *dynamicpb.Message) (any, error) {
					if ts.record(ctx) != "Bearer "+goodToken {
						return nil, status.Error(codes.Unauthenticated, "bad token")
					}
					return ts.reply("welcome", int32(ts.nextCall())), nil
				}),
			},
		},
		Streams: []grpc.StreamDesc{
			{
				StreamName:    "Stream",
				ServerStreams: true,
				Handler: func(srv any, ss grpc.ServerStream) error {
					ts := srv.(*testServer)
					req := dynamicpb.NewMessage(ts.req)
					if err := ss.RecvMsg(req); err != nil {
						return err
					}
					ts.record(ss.Context())
					for i := 0; i < ts.streamMsgs; i++ {
						if err := ss.SendMsg(ts.reply("tick", int32(i))); err != nil {
							return err
						}
					}
					return nil
				},
			},
			{
				StreamName:    "Bidi",
				ServerStreams: true,
				ClientStreams: true,
				Handler: func(srv any, ss grpc.ServerStream) error {
					srv.(*testServer).record(ss.Context())
					return nil
				},
			},
		},
	}
}

// resolverOver serves the test descriptors to the reflection service, falling
// back to the linked-in descriptors for the reflection protos themselves.
type resolverOver struct{ files *protoregistry.Files }

func (r resolverOver) FindFileByPath(path string) (protoreflect.FileDescriptor, error) {
	if fd, err := r.files.FindFileByPath(path); err == nil {
		return fd, nil
	}
	return protoregistry.GlobalFiles.FindFileByPath(path)
}

func (r resolverOver) FindDescriptorByName(name protoreflect.FullName) (protoreflect.Descriptor, error) {
	if d, err := r.files.FindDescriptorByName(name); err == nil {
		return d, nil
	}
	return protoregistry.GlobalFiles.FindDescriptorByName(name)
}

// harness is a running test server plus the dial options that reach it.
type harness struct {
	srv  *testServer
	opts []grpc.DialOption
}

// newHarness starts the test service on an in-memory listener, with the
// reflection service backed by the same descriptors.
func newHarness(t *testing.T, streamMsgs int) *harness {
	t.Helper()
	fd, files := testDescriptors(t)
	msgs := fd.Messages()
	impl := &testServer{
		req:        msgs.ByName("Req"),
		resp:       msgs.ByName("Resp"),
		streamMsgs: streamMsgs,
	}

	g := testkit.NewGRPCServer(t, func(srv *grpc.Server) {
		srv.RegisterService(impl.serviceDesc(), impl)
		reflectpb.RegisterServerReflectionServer(srv, reflection.NewServerV1(reflection.ServerOptions{
			Services:           srv,
			DescriptorResolver: resolverOver{files: files},
		}))
	})

	return &harness{
		srv: impl,
		opts: []grpc.DialOption{grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return g.Listener.DialContext(ctx)
		})},
	}
}

// dialTarget is the target string that pairs with the harness's dialer.
const dialTarget = "passthrough:///bufconn"
