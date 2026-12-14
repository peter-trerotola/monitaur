package grpcsrc

import (
	"context"
	"errors"
	"fmt"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	reflectpb "google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/peter-trerotola/montitaur/internal/source"
)

// maxReflectionRounds bounds the dependency-chasing loop, so a server that
// keeps naming files it will not send cannot hang a Run.
const maxReflectionRounds = 64

// resolve finds the method descriptor, from the descriptor-set file or from
// the server's reflection service.
//
// Everything about a descriptor is configuration: a missing file, a file that
// is not a FileDescriptorSet, a method that is not in it, or a server that
// does not know the symbol are all fatal. The one exception is a server that
// cannot be reached at all, which is reported as retryable so the engine can
// wait for it to come up.
func (s *Source) resolve(ctx context.Context, conn *grpc.ClientConn) (protoreflect.MethodDescriptor, error) {
	if !s.cfg.UseReflection {
		files, err := s.descriptorSet()
		if err != nil {
			return nil, err
		}
		return s.find(files)
	}

	files, err := s.reflect(ctx, conn)
	if classify(err) == kindAuth {
		// The reflection service rejected the credential, which may
		// simply have rotated: fetch it again and ask exactly once more.
		if rerr := s.reresolve(err); rerr != nil {
			return nil, rerr
		}
		files, err = s.reflect(ctx, conn)
		if classify(err) == kindAuth {
			return nil, source.Fatal(fmt.Errorf("grpcsrc: reflection for %s: credentials rejected after re-resolution: %w", s.service, err))
		}
	}
	if err != nil {
		return nil, err
	}
	return s.find(files)
}

// find looks the method up in files.
func (s *Source) find(files *protoregistry.Files) (protoreflect.MethodDescriptor, error) {
	name := protoreflect.FullName(s.service + "." + s.method)
	desc, err := files.FindDescriptorByName(name)
	if err != nil {
		return nil, source.Fatal(fmt.Errorf("grpcsrc: method %s not found in descriptors: %w", name, err))
	}
	md, ok := desc.(protoreflect.MethodDescriptor)
	if !ok {
		return nil, source.Fatal(fmt.Errorf("grpcsrc: %s is a %T, not a method", name, desc))
	}
	return md, nil
}

// descriptorSet loads the FileDescriptorSet named by [Config.Proto].
func (s *Source) descriptorSet() (*protoregistry.Files, error) {
	data, err := readFile(s.cfg.Proto)
	if err != nil {
		return nil, source.Fatal(fmt.Errorf("grpcsrc: read descriptor set %s: %w", s.cfg.Proto, err))
	}
	var fds descriptorpb.FileDescriptorSet
	if err := proto.Unmarshal(data, &fds); err != nil {
		return nil, source.Fatal(fmt.Errorf("grpcsrc: %s is not a FileDescriptorSet (build it with protoc --descriptor_set_out): %w", s.cfg.Proto, err))
	}
	if len(fds.GetFile()) == 0 {
		return nil, source.Fatal(fmt.Errorf("grpcsrc: descriptor set %s contains no files", s.cfg.Proto))
	}
	files, err := protodesc.NewFiles(&fds)
	if err != nil {
		return nil, source.Fatal(fmt.Errorf("grpcsrc: descriptor set %s is incomplete (build it with --include_imports): %w", s.cfg.Proto, err))
	}
	return files, nil
}

// reflect asks the server to describe the service, chasing imports until the
// descriptor set is self-contained.
//
// Dependencies the server declines to send are taken from the locally linked
// descriptors, which covers the well-known types a server may assume every
// client already has.
func (s *Source) reflect(ctx context.Context, conn *grpc.ClientConn) (*protoregistry.Files, error) {
	stream, err := reflectpb.NewServerReflectionClient(conn).ServerReflectionInfo(s.authCtx(ctx))
	if err != nil {
		return nil, s.reflectErr("open reflection stream", err)
	}
	defer func() { _ = stream.CloseSend() }()

	collected := map[string]*descriptorpb.FileDescriptorProto{}
	req := &reflectpb.ServerReflectionRequest{
		MessageRequest: &reflectpb.ServerReflectionRequest_FileContainingSymbol{FileContainingSymbol: s.service},
	}
	for round := 0; ; round++ {
		if round > maxReflectionRounds {
			return nil, source.Fatal(fmt.Errorf("grpcsrc: reflection for %s did not converge after %d rounds", s.service, maxReflectionRounds))
		}
		if req != nil {
			if err := exchange(stream, req, collected); err != nil {
				return nil, s.reflectErr("reflection", err)
			}
			req = nil
		}
		missing := missingDeps(collected)
		if len(missing) == 0 {
			break
		}
		name := missing[0]
		if fdp, ok := linkedFile(name); ok {
			collected[name] = fdp
			continue
		}
		req = &reflectpb.ServerReflectionRequest{
			MessageRequest: &reflectpb.ServerReflectionRequest_FileByFilename{FileByFilename: name},
		}
	}

	set := &descriptorpb.FileDescriptorSet{File: make([]*descriptorpb.FileDescriptorProto, 0, len(collected))}
	for _, fdp := range collected {
		set.File = append(set.File, fdp)
	}
	files, err := protodesc.NewFiles(set)
	if err != nil {
		return nil, source.Fatal(fmt.Errorf("grpcsrc: descriptors from reflection for %s are unusable: %w", s.service, err))
	}
	return files, nil
}

// exchange sends one reflection request and files away every descriptor the
// response carried.
func exchange(stream grpc.BidiStreamingClient[reflectpb.ServerReflectionRequest, reflectpb.ServerReflectionResponse], req *reflectpb.ServerReflectionRequest, into map[string]*descriptorpb.FileDescriptorProto) error {
	if err := stream.Send(req); err != nil {
		return err
	}
	resp, err := stream.Recv()
	if err != nil {
		return err
	}
	switch m := resp.GetMessageResponse().(type) {
	case *reflectpb.ServerReflectionResponse_FileDescriptorResponse:
		for _, raw := range m.FileDescriptorResponse.GetFileDescriptorProto() {
			fdp := &descriptorpb.FileDescriptorProto{}
			if err := proto.Unmarshal(raw, fdp); err != nil {
				return fmt.Errorf("decode file descriptor: %w", err)
			}
			into[fdp.GetName()] = fdp
		}
		return nil
	case *reflectpb.ServerReflectionResponse_ErrorResponse:
		return status.Error(codes.Code(m.ErrorResponse.GetErrorCode()), m.ErrorResponse.GetErrorMessage())
	default:
		return fmt.Errorf("unexpected reflection response %T", m)
	}
}

// missingDeps returns the names collected files import but do not contain,
// sorted only by discovery order so the loop makes steady progress.
func missingDeps(collected map[string]*descriptorpb.FileDescriptorProto) []string {
	var missing []string
	seen := map[string]bool{}
	for _, fdp := range collected {
		for _, dep := range fdp.GetDependency() {
			if collected[dep] == nil && !seen[dep] {
				seen[dep] = true
				missing = append(missing, dep)
			}
		}
	}
	return missing
}

// linkedFile returns the descriptor for a file compiled into this binary,
// which is how well-known imports get satisfied without a round trip.
func linkedFile(name string) (*descriptorpb.FileDescriptorProto, bool) {
	fd, err := protoregistry.GlobalFiles.FindFileByPath(name)
	if err != nil {
		return nil, false
	}
	return protodesc.ToFileDescriptorProto(fd), true
}

// reflectErr classifies a reflection failure. A server that is down or
// rejecting the credential is not a configuration error; a server that does
// not know the symbol, or has no reflection service, is.
func (s *Source) reflectErr(what string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	msg := fmt.Errorf("grpcsrc: %s for %s: %w", what, s.service, err)
	switch classify(err) {
	case kindRetryable, kindAuth:
		// Auth errors stay unwrapped so that resolve can recognise
		// them and re-resolve the credential once.
		return msg
	default:
		return source.Fatal(msg)
	}
}
