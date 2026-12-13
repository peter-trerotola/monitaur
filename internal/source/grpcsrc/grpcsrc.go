// Package grpcsrc observes a gRPC method without any generated code for it.
//
// The method is described at runtime — either from a FileDescriptorSet written
// by `protoc --descriptor_set_out` or from the server's own reflection service
// — and requests and responses are built as dynamic messages. That makes the
// source configurable from YAML: a target, a "pkg.Service/Method" name, and a
// request in JSON.
//
// Two shapes of method are supported, and [Config.Mode] picks between them:
//
//   - A unary method is polled on [Config.Interval], emitting one observation
//     per response with the response rendered as JSON in Body.
//   - A server-streaming method is opened once and every message the server
//     pushes becomes an observation. The end of the stream is
//     [ErrStreamEnded], a retryable error, because a monitor's stream is not
//     meant to finish.
//
// Client-streaming and bidirectional methods have no sensible observation
// semantics here and are rejected as fatal.
//
// In keeping with the source contract this package holds no retry or backoff
// policy. A dropped stream is reconnected immediately exactly once per Run,
// after which the error goes to the engine. Rejected credentials
// (Unauthenticated, PermissionDenied) are first treated as a possibly rotated
// token: if [Config.Reresolve] is set the token is fetched again and the call
// retried once, and a second rejection is a [source.FatalError]. The token is
// sent as an "authorization: Bearer …" metadata header and never appears in
// the source's identity, target or observation metadata.
package grpcsrc

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/peter-trerotola/monitaurus/internal/clock"
	"github.com/peter-trerotola/monitaurus/internal/source"
)

// SourceKind is the value every observation carries in its Source field.
const SourceKind = "grpc"

// AuthHeader is the metadata key the bearer token is sent under.
const AuthHeader = "authorization"

// ErrStreamEnded reports that the server closed a server-streaming call. A
// monitored stream is not supposed to end, so this is returned as a plain
// (retryable) error for the engine to back off on.
var ErrStreamEnded = errors.New("grpcsrc: stream ended")

// Mode selects how a method is observed.
type Mode string

const (
	// ModeAuto streams server-streaming methods and polls unary ones. It
	// is the default.
	ModeAuto Mode = "auto"
	// ModeStream requires a server-streaming method and opens it.
	ModeStream Mode = "stream"
	// ModePoll requires a unary method and calls it on every tick.
	ModePoll Mode = "poll"
)

// Config describes a gRPC source.
type Config struct {
	// Addr is the server address, such as "api.example.com:443". It is
	// required, and is what the identity and target are built from even
	// when [Config.DialTarget] overrides how the connection is made.
	Addr string
	// Method is the fully-qualified method, "pkg.Service/Method". It is
	// required.
	Method string
	// Mode selects stream or poll observation. Empty means [ModeAuto].
	Mode Mode
	// RequestJSON is the request message in protobuf JSON form. Empty
	// means an empty message.
	RequestJSON string
	// Proto is the path to a FileDescriptorSet file, as produced by
	// `protoc --descriptor_set_out=…`, describing the method. Exactly one
	// of Proto and UseReflection must be set.
	Proto string
	// UseReflection resolves the method from the server's reflection
	// service instead of a descriptor file.
	UseReflection bool
	// Interval is the delay between the start of one poll and the next. It
	// must be positive unless Mode is [ModeStream].
	Interval time.Duration
	// Clock drives the poll ticker and the observation timestamps. Nil
	// means the wall clock.
	Clock clock.Clock
	// TokenValue is the resolved credential sent as a bearer token. Empty
	// sends no authorization metadata.
	TokenValue string
	// Reresolve, when non-nil, fetches the credential again after the
	// server rejects it. It is normally a closure over
	// (secret.Resolved).Reresolve.
	Reresolve func() (string, error)
	// TLS dials with transport credentials instead of in the clear.
	TLS bool
	// InsecureSkipVerify disables server certificate verification. It
	// applies only when TLS is set.
	InsecureSkipVerify bool
	// DialTarget overrides the gRPC target string. Tests use it together
	// with DialOptions to reach an in-memory listener; production leaves
	// it empty so that Addr is dialled.
	DialTarget string
	// DialOptions are appended to the options the source dials with. A
	// transport-credentials option here wins over TLS.
	DialOptions []grpc.DialOption
}

// Source observes one gRPC method. It satisfies [source.Source].
type Source struct {
	// Kicker lets an operator trigger an immediate poll; see
	// [source.Poker]. A streaming-mode run has no interval and ignores it.
	source.Kicker

	cfg     Config
	clk     clock.Clock
	service string
	method  string
	// full is the wire form of the method, "/pkg.Service/Method".
	full string
	// token is the credential in force, replaced in place when the server
	// rejects it and [Config.Reresolve] produces a new one.
	token string
}

var _ source.Source = (*Source)(nil)

// New validates cfg and returns the source it describes.
func New(cfg Config) (*Source, error) {
	if strings.TrimSpace(cfg.Addr) == "" {
		return nil, errors.New("grpcsrc: Addr is required")
	}
	svc, meth, err := ParseMethod(cfg.Method)
	if err != nil {
		return nil, err
	}
	switch cfg.Mode {
	case "", ModeAuto, ModeStream, ModePoll:
	default:
		return nil, fmt.Errorf("grpcsrc: unknown Mode %q", cfg.Mode)
	}
	if cfg.Mode != ModeStream && cfg.Interval <= 0 {
		return nil, fmt.Errorf("grpcsrc: Interval must be positive for mode %q, got %s", mode(cfg), cfg.Interval)
	}
	switch {
	case cfg.Proto == "" && !cfg.UseReflection:
		return nil, errors.New("grpcsrc: one of Proto or UseReflection is required")
	case cfg.Proto != "" && cfg.UseReflection:
		return nil, errors.New("grpcsrc: Proto and UseReflection are mutually exclusive")
	}

	clk := cfg.Clock
	if clk == nil {
		clk = clock.New()
	}
	return &Source{
		cfg:     cfg,
		clk:     clk,
		service: svc,
		method:  meth,
		full:    "/" + svc + "/" + meth,
		token:   cfg.TokenValue,
	}, nil
}

// ParseMethod splits a "pkg.Service/Method" name into its service and method
// parts, rejecting anything that cannot name a gRPC method.
func ParseMethod(s string) (service, method string, err error) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "/")
	if s == "" {
		return "", "", errors.New("grpcsrc: Method is required")
	}
	svc, meth, ok := strings.Cut(s, "/")
	if !ok || svc == "" || meth == "" || strings.Contains(meth, "/") {
		return "", "", fmt.Errorf("grpcsrc: Method %q is not of the form pkg.Service/Method", s)
	}
	if !protoreflect.FullName(svc).IsValid() || !protoreflect.Name(meth).IsValid() {
		return "", "", fmt.Errorf("grpcsrc: Method %q is not of the form pkg.Service/Method", s)
	}
	return svc, meth, nil
}

// mode returns the effective mode for cfg.
func mode(cfg Config) Mode {
	if cfg.Mode == "" {
		return ModeAuto
	}
	return cfg.Mode
}

// Identity returns a stable identifier such as
// "grpc:api.example.com:443/pkg.Service/Method". It never contains the
// credential.
func (s *Source) Identity() string { return SourceKind + ":" + s.Target() }

// Target returns the observed thing: the address and method, without the
// credential.
func (s *Source) Target() string { return s.cfg.Addr + "/" + s.service + "/" + s.method }

// Run observes until ctx is done.
//
// It dials, resolves the method descriptor, and then either streams or polls.
// A configuration that cannot work — an unresolvable method, a malformed
// request, a client-streaming method — is a [source.FatalError]; a server that
// is merely unreachable is a plain error for the engine to retry.
func (s *Source) Run(ctx context.Context, out chan<- source.Observation) error {
	conn, err := s.dial()
	if err != nil {
		return source.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	md, err := s.resolve(ctx, conn)
	if err != nil {
		return err
	}
	if md.IsStreamingClient() {
		return source.Fatal(fmt.Errorf("grpcsrc: %s: client/bidi streaming not supported", s.full))
	}

	switch mode(s.cfg) {
	case ModeStream:
		if !md.IsStreamingServer() {
			return source.Fatal(fmt.Errorf("grpcsrc: %s: mode stream needs a server-streaming method", s.full))
		}
		return s.runStream(ctx, conn, md, out)
	case ModePoll:
		if md.IsStreamingServer() {
			return source.Fatal(fmt.Errorf("grpcsrc: %s: mode poll needs a unary method", s.full))
		}
		return s.runPoll(ctx, conn, md, out)
	default:
		if md.IsStreamingServer() {
			return s.runStream(ctx, conn, md, out)
		}
		if s.cfg.Interval <= 0 {
			return source.Fatal(fmt.Errorf("grpcsrc: %s: mode auto chose poll but Interval is %s", s.full, s.cfg.Interval))
		}
		return s.runPoll(ctx, conn, md, out)
	}
}

// dial creates the client connection. grpc.NewClient does not block, so this
// fails only on an unusable target or option set.
func (s *Source) dial() (*grpc.ClientConn, error) {
	target := s.cfg.DialTarget
	if target == "" {
		target = s.cfg.Addr
	}
	creds := insecure.NewCredentials()
	if s.cfg.TLS {
		creds = credentials.NewTLS(&tls.Config{
			MinVersion: tls.VersionTLS12,
			//nolint:gosec // opt-in, mirrors the http source's insecure switch
			InsecureSkipVerify: s.cfg.InsecureSkipVerify,
		})
	}
	opts := append([]grpc.DialOption{grpc.WithTransportCredentials(creds)}, s.cfg.DialOptions...)
	conn, err := grpc.NewClient(target, opts...)
	if err != nil {
		return nil, fmt.Errorf("grpcsrc: dial %s: %w", target, err)
	}
	return conn, nil
}

// authCtx attaches the bearer token, if any, as outgoing metadata.
func (s *Source) authCtx(ctx context.Context) context.Context {
	if s.token == "" {
		return ctx
	}
	return metadata.AppendToOutgoingContext(ctx, AuthHeader, "Bearer "+s.token)
}

// request builds the dynamic request message from [Config.RequestJSON]. A
// request that does not fit the method's input type is a configuration
// mistake, so the error is fatal.
func (s *Source) request(md protoreflect.MethodDescriptor) (*dynamicpb.Message, error) {
	msg := dynamicpb.NewMessage(md.Input())
	body := strings.TrimSpace(s.cfg.RequestJSON)
	if body == "" {
		return msg, nil
	}
	if err := protojson.Unmarshal([]byte(body), msg); err != nil {
		return nil, source.Fatal(fmt.Errorf("grpcsrc: %s: RequestJSON does not fit %s: %w", s.full, md.Input().FullName(), err))
	}
	return msg, nil
}

// runPoll calls a unary method on every tick, emitting one observation per
// response.
func (s *Source) runPoll(ctx context.Context, conn *grpc.ClientConn, md protoreflect.MethodDescriptor, out chan<- source.Observation) error {
	tick := s.clk.After(0)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick:
		case <-s.Kicked():
			// An operator poked --check: poll now, and restart the
			// cadence from here.
		}
		tick = s.clk.After(s.cfg.Interval)
		obs, err := s.pollOnce(ctx, conn, md)
		if err != nil {
			return err
		}
		select {
		case out <- *obs:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// pollOnce issues one call, re-resolving the credential and retrying exactly
// once if the server rejects it.
func (s *Source) pollOnce(ctx context.Context, conn *grpc.ClientConn, md protoreflect.MethodDescriptor) (*source.Observation, error) {
	obs, err := s.call(ctx, conn, md)
	if classify(err) != kindAuth {
		return obs, err
	}
	if rerr := s.reresolve(err); rerr != nil {
		return nil, rerr
	}
	obs, err = s.call(ctx, conn, md)
	if classify(err) == kindAuth {
		return nil, source.Fatal(fmt.Errorf("grpcsrc: %s: credentials rejected after re-resolution: %w", s.full, err))
	}
	return obs, err
}

// call performs one unary invocation.
func (s *Source) call(ctx context.Context, conn *grpc.ClientConn, md protoreflect.MethodDescriptor) (*source.Observation, error) {
	req, err := s.request(md)
	if err != nil {
		return nil, err
	}
	resp := dynamicpb.NewMessage(md.Output())
	start := s.clk.Now()
	if err := conn.Invoke(s.authCtx(ctx), s.full, req, resp); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, s.wrap("call", err)
	}
	body, err := s.render(resp)
	if err != nil {
		return nil, err
	}
	return &source.Observation{
		Source: SourceKind,
		Target: s.Target(),
		At:     s.clk.Now(),
		Body:   body,
		Meta: map[string]string{
			"method":      s.service + "/" + s.method,
			"duration_ms": strconv.FormatInt(int64(s.clk.Now().Sub(start)/time.Millisecond), 10),
		},
	}, nil
}

// runStream opens the stream, reconnecting immediately exactly once if it
// drops. Backoff beyond that single retry is the engine's business.
func (s *Source) runStream(ctx context.Context, conn *grpc.ClientConn, md protoreflect.MethodDescriptor, out chan<- source.Observation) error {
	reconnected := false
	for {
		err := s.streamOnce(ctx, conn, md, out)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil {
			err = ErrStreamEnded
		}
		if source.IsFatal(err) || reconnected {
			return err
		}
		reconnected = true
	}
}

// streamOnce consumes one stream, re-resolving the credential and reopening
// exactly once if the server rejects it before any message arrived.
func (s *Source) streamOnce(ctx context.Context, conn *grpc.ClientConn, md protoreflect.MethodDescriptor, out chan<- source.Observation) error {
	seen, err := s.consume(ctx, conn, md, out)
	if classify(err) != kindAuth {
		return err
	}
	if seen > 0 {
		// The credential worked for a while and then stopped. That is
		// not a rotation we can paper over by reconnecting.
		return source.Fatal(fmt.Errorf("grpcsrc: %s: credentials rejected mid-stream: %w", s.full, err))
	}
	if rerr := s.reresolve(err); rerr != nil {
		return rerr
	}
	_, err = s.consume(ctx, conn, md, out)
	if classify(err) == kindAuth {
		return source.Fatal(fmt.Errorf("grpcsrc: %s: credentials rejected after re-resolution: %w", s.full, err))
	}
	return err
}

// consume opens the server stream and emits one observation per message. It
// reports how many messages it emitted, so the caller can tell an immediate
// rejection from a failure part-way through.
func (s *Source) consume(ctx context.Context, conn *grpc.ClientConn, md protoreflect.MethodDescriptor, out chan<- source.Observation) (emitted int, err error) {
	req, err := s.request(md)
	if err != nil {
		return 0, err
	}
	desc := &grpc.StreamDesc{StreamName: string(md.Name()), ServerStreams: true}
	stream, err := grpc.NewClientStream(s.authCtx(ctx), desc, conn, s.full)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, s.wrap("open stream", err)
	}
	if err := stream.SendMsg(req); err != nil && !errors.Is(err, io.EOF) {
		// A send failure's real cause shows up on the first receive, so
		// fall through rather than guessing at it here.
		_ = err
	}
	if err := stream.CloseSend(); err != nil {
		return 0, s.wrap("close send", err)
	}

	for index := 0; ; index++ {
		msg := dynamicpb.NewMessage(md.Output())
		if err := stream.RecvMsg(msg); err != nil {
			if ctx.Err() != nil {
				return emitted, ctx.Err()
			}
			if errors.Is(err, io.EOF) {
				return emitted, ErrStreamEnded
			}
			return emitted, s.wrap("recv", err)
		}
		body, rerr := s.render(msg)
		if rerr != nil {
			return emitted, rerr
		}
		obs := source.Observation{
			Source: SourceKind,
			Target: s.Target(),
			At:     s.clk.Now(),
			Body:   body,
			Meta: map[string]string{
				"method":    s.service + "/" + s.method,
				"msg_index": strconv.Itoa(index),
			},
		}
		select {
		case out <- obs:
			emitted++
		case <-ctx.Done():
			return emitted, ctx.Err()
		}
	}
}

// render marshals a dynamic message to JSON for the observation body.
func (s *Source) render(msg *dynamicpb.Message) ([]byte, error) {
	body, err := protojson.Marshal(msg)
	if err != nil {
		// The message came off the wire against this very descriptor,
		// so a failure here means the descriptor itself is unusable.
		return nil, source.Fatal(fmt.Errorf("grpcsrc: %s: render response: %w", s.full, err))
	}
	return body, nil
}

// reresolve fetches the credential again after cause was rejected. It returns
// a fatal error when no re-resolution is possible or it fails, and nil when
// the caller should retry once with the new token.
func (s *Source) reresolve(cause error) error {
	if s.cfg.Reresolve == nil {
		return source.Fatal(fmt.Errorf("grpcsrc: %s: credentials rejected: %w", s.full, cause))
	}
	token, err := s.cfg.Reresolve()
	if err != nil {
		return source.Fatal(fmt.Errorf("grpcsrc: %s: re-resolve credential: %w", s.full, err))
	}
	s.token = token
	return nil
}

// wrap turns a gRPC error into the error the engine should see: fatal for a
// method or request the server will never accept, plain for anything a retry
// might fix.
func (s *Source) wrap(what string, err error) error {
	msg := fmt.Errorf("grpcsrc: %s %s: %w", what, s.full, err)
	if classify(err) == kindPermanent {
		return source.Fatal(msg)
	}
	return msg
}

// kind classifies an RPC failure.
type kind int

const (
	// kindNone is a nil error.
	kindNone kind = iota
	// kindRetryable is a failure a later attempt may survive.
	kindRetryable
	// kindAuth is a rejected credential, which may simply have rotated.
	kindAuth
	// kindPermanent is a failure no amount of waiting will fix.
	kindPermanent
)

// classify maps an error to its kind. A non-status error is treated as
// retryable: the conservative choice, since fatality stops the whole run.
func classify(err error) kind {
	if err == nil {
		return kindNone
	}
	st, ok := status.FromError(err)
	if !ok {
		return kindRetryable
	}
	switch st.Code() {
	case codes.OK:
		return kindNone
	case codes.Unauthenticated, codes.PermissionDenied:
		return kindAuth
	case codes.Unimplemented, codes.NotFound, codes.InvalidArgument:
		return kindPermanent
	default:
		return kindRetryable
	}
}

// readFile is indirected so that resolution errors can be reported uniformly.
func readFile(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return data, nil
}
