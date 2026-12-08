// Package reposerver implements the gRPC repository server.
package reposerver

import (
	"context"
	"encoding/json"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/kopia/kopia/internal/auth"
	"github.com/kopia/kopia/internal/contentlog"
	"github.com/kopia/kopia/internal/contentlog/logparam"
	"github.com/kopia/kopia/internal/gather"
	"github.com/kopia/kopia/internal/grpcapi"
	"github.com/kopia/kopia/notification"
	"github.com/kopia/kopia/notification/notifydata"
	"github.com/kopia/kopia/notification/notifytemplate"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/compression"
	"github.com/kopia/kopia/repo/content"
	"github.com/kopia/kopia/repo/logging"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/repo/object"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/policy"
)

var userLog = logging.Module("kopia/reposerver")

// Provider is the small surface the gRPC server needs from its host.
type Provider interface {
	Repository() repo.Repository // may return nil when disconnected
	Authenticator() auth.Authenticator
	Authorizer() auth.Authorizer
	NotificationTemplateOptions() notifytemplate.Options
}

// ImageLister is implemented by a Provider that works out what listing disk
// images shows beyond their manifests, once for all clients
// (GetImageListingRequest). The server tells clients it answers such
// requests only when its Provider implements it.
type ImageLister interface {
	// ImageListing returns the listing of the images with the given IDs that
	// authz may read, JSON-encoded.
	ImageListing(ctx context.Context, authz auth.AuthorizationInfo, ids []manifest.ID) ([]byte, error)
}

// ImageService is implemented by a Provider that works out things about disk
// images for all clients (CallImageServiceRequest), such as the comparison of
// two images. The server tells clients the methods it answers.
type ImageService interface {
	// ImageServiceMethods lists the methods CallImageService answers.
	ImageServiceMethods() []string

	// CallImageService calls method with JSON-encoded args on behalf of a
	// client with access authz, and returns the JSON-encoded result. The
	// method checks the access it needs.
	CallImageService(ctx context.Context, authz auth.AuthorizationInfo, method string, args []byte) ([]byte, error)
}

// ErrAccessDenied is returned by an ImageService method that the client's
// access does not allow.
var ErrAccessDenied = errors.New("access denied")

// FlushObserver is implemented by a Provider that is told when a client's
// writes were flushed, for example to work out what changed while the
// storage is awake.
type FlushObserver interface {
	SessionFlushed()
}

// Options encompasses the gRPC server options.
type Options struct {
	// MaxConcurrency is how many requests are handled at once across all
	// sessions; 0 picks a default.
	MaxConcurrency int

	GRPCKeepaliveMinTime time.Duration
	GRPCKeepaliveTime    time.Duration
	GRPCKeepaliveTimeout time.Duration

	// SessionAuthRecheckInterval is how often a client's open session checks
	// its user and access again; 0 means defaultSessionAuthRecheckInterval.
	SessionAuthRecheckInterval time.Duration
}

// Server implements the gRPC repository service.
type Server struct {
	grpcapi.UnimplementedKopiaRepositoryServer

	provider Provider
	options  Options

	// sem limits requests handled at once across all sessions, and
	// perSessionLimit how many of them one session may hold.
	sem             *semaphore.Weighted
	perSessionLimit int64

	// GRPC server instance for graceful shutdown
	grpcServer *grpc.Server
	grpcMutex  sync.RWMutex
}

// minDefaultConcurrency is the fewest requests the server handles at once by
// default. Requests mostly wait for storage, not for a processor: an image
// restore fetches 64 chunks of 1 MiB at once, and on a server with few cores
// twice their number would make it wait for the server instead.
//
// It is a little above 64 so that one such client still gets all 64 within
// the per-session share below.
const minDefaultConcurrency = 72

// sessionShareOfConcurrency is the fraction of the server's request slots one
// session may hold: the rest stays available to other clients.
const sessionShareOfConcurrency = 7.0 / 8

// New creates a new gRPC repository server.
func New(p Provider, opt Options) *Server {
	maxConcurrency := opt.MaxConcurrency
	if maxConcurrency == 0 {
		maxConcurrency = max(2*runtime.NumCPU(), minDefaultConcurrency) //nolint:mnd
	}

	return &Server{
		provider:        p,
		options:         opt,
		sem:             semaphore.NewWeighted(int64(maxConcurrency)),
		perSessionLimit: max(1, int64(float64(maxConcurrency)*sessionShareOfConcurrency)),
	}
}

// sessionSender serializes sends on one session's stream.
//
// Each session has its own: a send blocks while the client is slow to read
// (HTTP/2 flow control), and with one lock for the whole server a single
// stalled client blocked every other session's responses.
type sessionSender struct {
	mu  sync.Mutex
	srv grpcapi.KopiaRepository_SessionServer
}

// send sends the provided session response with the provided request ID.
func (ss *sessionSender) send(requestID int64, resp *grpcapi.SessionResponse) error {
	ss.mu.Lock()
	defer ss.mu.Unlock()

	srv := ss.srv

	resp.RequestId = requestID

	if err := srv.Send(resp); err != nil {
		return errors.Wrap(err, "unable to send response")
	}

	return nil
}

// authenticateGRPCSession returns the user and password a client logged in
// with, once they are found valid.
func (s *Server) authenticateGRPCSession(ctx context.Context, rep repo.Repository) (username, password string, err error) {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return "", "", status.Errorf(codes.PermissionDenied, "metadata not found in context")
	}

	if u, h, p := md.Get("kopia-username"), md.Get("kopia-hostname"), md.Get("kopia-password"); len(u) == 1 && len(p) == 1 && len(h) == 1 {
		username := u[0] + "@" + h[0]
		password := p[0]

		if s.provider.Authenticator().IsValid(ctx, rep, username, password) {
			return username, password, nil
		}

		return "", "", status.Errorf(codes.PermissionDenied, "access denied for %v", username)
	}

	return "", "", status.Errorf(codes.PermissionDenied, "missing credentials")
}

// Session handles GRPC session from a repository client.
func (s *Server) Session(srv grpcapi.KopiaRepository_SessionServer) error {
	ctx := srv.Context()

	dr, ok := s.provider.Repository().(repo.DirectRepository)
	if !ok {
		return status.Errorf(codes.Unavailable, "not connected to a direct repository")
	}

	log := dr.LogManager().NewLogger("grpc-session")
	ctx = contentlog.WithParams(ctx, logparam.String("span:server-session", contentlog.RandomSpanID()))

	usernameAtHostname, password, err := s.authenticateGRPCSession(ctx, dr)
	if err != nil {
		return err
	}

	// the user and access are checked again while the connection is open
	sessAuth := s.newSessionAuth(ctx, dr, usernameAtHostname, password)

	p, ok := peer.FromContext(ctx)
	if !ok {
		return status.Errorf(codes.PermissionDenied, "peer not found in context")
	}

	userLog(ctx).Infof("starting session for user %q from %v", usernameAtHostname, p.Addr)
	defer userLog(ctx).Infof("session ended for user %q from %v", usernameAtHostname, p.Addr)

	sender := &sessionSender{srv: srv}

	opt, err := s.handleInitialSessionHandshake(srv, sender, dr)
	if err != nil {
		userLog(ctx).Errorf("session handshake error: %v", err)
		return err
	}

	streamCtx := ctx

	// The stream context is canceled as soon as the client disconnects, but the
	// write session is flushed after that. Flushing with a canceled context fails
	// and drops every content and manifest the client wrote, and was told were
	// written, since its last flush. So the session is flushed with a context
	// that the end of the stream does not cancel.
	err = repo.DirectWriteSession(context.WithoutCancel(ctx), dr, opt, func(writerCtx context.Context, dw repo.DirectRepositoryWriter) error {
		// request handlers are still canceled when the stream ends.
		ctx, cancel := context.WithCancel(writerCtx)
		defer cancel()

		stopCancelOnStreamEnd := context.AfterFunc(streamCtx, cancel)
		defer stopCancelOnStreamEnd()

		// channel to which workers will be sending errors, only holds 1 slot and sends are non-blocking.
		lastErr := make(chan error, 1)

		// one session may hold only part of the server's capacity, so a client
		// that stalls with requests in flight can't take every slot.
		sessionSem := semaphore.NewWeighted(s.perSessionLimit)

		// handlers still running when the stream ends must finish before the
		// write session is flushed and closed. Only on a normal end: after an
		// error a handler may be blocked sending to a stalled client, which
		// unblocks only once this function returns.
		var handlers sync.WaitGroup

		for req, err := srv.Recv(); err == nil; req, err = srv.Recv() {
			// propagate any error from the goroutines
			select {
			case err := <-lastErr:
				userLog(ctx).Errorf("error handling session request: %v", err)

				contentlog.Log1(ctx, log,
					"error handling session request",
					logparam.Error("error", err))

				return err

			default:
			}

			// a removed user, or one whose password changed, has to log in
			// again; the access rules may have changed too
			authz, err := sessAuth.current(ctx)
			if err != nil {
				userLog(ctx).Infof("ending session of user %q: %v", usernameAtHostname, err)

				return err
			}

			// enforce limits on concurrent handling
			if err := sessionSem.Acquire(ctx, 1); err != nil {
				return errors.Wrap(err, "unable to acquire session semaphore")
			}

			if err := s.sem.Acquire(ctx, 1); err != nil {
				sessionSem.Release(1)
				return errors.Wrap(err, "unable to acquire semaphore")
			}

			handlers.Go(func() {
				defer sessionSem.Release(1)
				defer s.sem.Release(1)

				s.handleSessionRequest(ctx, dw, authz, usernameAtHostname, req, func(resp *grpcapi.SessionResponse) {
					if err := sender.send(req.GetRequestId(), resp); err != nil {
						select {
						case lastErr <- err:
						default:
						}
					}
				})
			})
		}

		handlers.Wait()

		return nil
	})
	if err != nil && streamCtx.Err() != nil {
		// the client is gone and will never see this error.
		userLog(ctx).Errorf("error finishing session for user %q from %v: %v", usernameAtHostname, p.Addr, err)
	}

	//nolint:wrapcheck
	return err
}

var tracer = otel.Tracer("kopia/grpc")

//nolint:gocyclo // one case for each request type
func (s *Server) handleSessionRequest(ctx context.Context, dw repo.DirectRepositoryWriter, authz auth.AuthorizationInfo, usernameAtHostname string, req *grpcapi.SessionRequest, respond func(*grpcapi.SessionResponse)) {
	if req.GetTraceContext() != nil {
		var tc propagation.TraceContext

		ctx = tc.Extract(ctx, propagation.MapCarrier(req.GetTraceContext()))
	}

	switch inner := req.GetRequest().(type) {
	case *grpcapi.SessionRequest_GetContentInfo:
		respond(handleGetContentInfoRequest(ctx, dw, authz, inner.GetContentInfo))

	case *grpcapi.SessionRequest_GetContent:
		respond(handleGetContentRequest(ctx, dw, authz, inner.GetContent))

	case *grpcapi.SessionRequest_WriteContent:
		respond(handleWriteContentRequest(ctx, dw, authz, inner.WriteContent))

	case *grpcapi.SessionRequest_Flush:
		respond(handleFlushRequest(ctx, dw, authz, inner.Flush))

		if fo, ok := s.provider.(FlushObserver); ok {
			fo.SessionFlushed()
		}

	case *grpcapi.SessionRequest_GetManifest:
		respond(handleGetManifestRequest(ctx, dw, authz, inner.GetManifest))

	case *grpcapi.SessionRequest_PutManifest:
		respond(handlePutManifestRequest(ctx, dw, authz, inner.PutManifest))

	case *grpcapi.SessionRequest_FindManifests:
		handleFindManifestsRequest(ctx, dw, authz, inner.FindManifests, respond)

	case *grpcapi.SessionRequest_DeleteManifest:
		respond(handleDeleteManifestRequest(ctx, dw, authz, inner.DeleteManifest))

	case *grpcapi.SessionRequest_PrefetchContents:
		respond(handlePrefetchContentsRequest(ctx, dw, authz, inner.PrefetchContents))

	case *grpcapi.SessionRequest_ApplyRetentionPolicy:
		respond(handleApplyRetentionPolicyRequest(ctx, dw, authz, usernameAtHostname, inner.ApplyRetentionPolicy))

	case *grpcapi.SessionRequest_SendNotification:
		respond(s.handleSendNotificationRequest(ctx, dw, authz, inner.SendNotification))

	case *grpcapi.SessionRequest_GetCapacity:
		respond(s.handleGetCapacityRequest(ctx, dw, authz, inner.GetCapacity))

	case *grpcapi.SessionRequest_GetImageListing:
		respond(s.handleGetImageListingRequest(ctx, authz, inner.GetImageListing))

	case *grpcapi.SessionRequest_CallImageService:
		respond(s.handleCallImageServiceRequest(ctx, authz, inner.CallImageService))

	case *grpcapi.SessionRequest_InitializeSession:
		respond(errorResponse(errors.New("InitializeSession must be the first request in a session")))

	default:
		respond(errorResponse(errors.New("unhandled session request")))
	}
}

func handleGetContentInfoRequest(ctx context.Context, dw repo.DirectRepositoryWriter, authz auth.AuthorizationInfo, req *grpcapi.GetContentInfoRequest) *grpcapi.SessionResponse {
	ctx, span := tracer.Start(ctx, "GRPCSession.GetContentInfo")
	defer span.End()

	if authz.ContentAccessLevel() < auth.AccessLevelRead {
		return accessDeniedResponse()
	}

	contentID, err := content.ParseID(req.GetContentId())
	if err != nil {
		return errorResponse(err)
	}

	ci, err := dw.ContentManager().ContentInfo(ctx, contentID)
	if err != nil {
		return errorResponse(err)
	}

	return &grpcapi.SessionResponse{
		Response: &grpcapi.SessionResponse_GetContentInfo{
			GetContentInfo: &grpcapi.GetContentInfoResponse{
				Info: &grpcapi.ContentInfo{
					Id:               ci.ContentID.String(),
					PackedLength:     ci.PackedLength,
					TimestampSeconds: ci.TimestampSeconds,
					PackBlobId:       string(ci.PackBlobID),
					PackOffset:       ci.PackOffset,
					Deleted:          ci.Deleted,
					FormatVersion:    uint32(ci.FormatVersion),
					OriginalLength:   ci.OriginalLength,
				},
			},
		},
	}
}

func handleGetContentRequest(ctx context.Context, dw repo.DirectRepositoryWriter, authz auth.AuthorizationInfo, req *grpcapi.GetContentRequest) *grpcapi.SessionResponse {
	ctx, span := tracer.Start(ctx, "GRPCSession.GetContent")
	defer span.End()

	if authz.ContentAccessLevel() < auth.AccessLevelRead {
		return accessDeniedResponse()
	}

	contentID, err := content.ParseID(req.GetContentId())
	if err != nil {
		return errorResponse(err)
	}

	data, err := dw.ContentManager().GetContent(ctx, contentID)
	if err != nil {
		return errorResponse(err)
	}

	return &grpcapi.SessionResponse{
		Response: &grpcapi.SessionResponse_GetContent{
			GetContent: &grpcapi.GetContentResponse{
				Data: data,
			},
		},
	}
}

func handleWriteContentRequest(ctx context.Context, dw repo.DirectRepositoryWriter, authz auth.AuthorizationInfo, req *grpcapi.WriteContentRequest) *grpcapi.SessionResponse {
	ctx, span := tracer.Start(ctx, "GRPCSession.WriteContent")
	defer span.End()

	if authz.ContentAccessLevel() < auth.AccessLevelAppend {
		return accessDeniedResponse()
	}

	if strings.HasPrefix(req.GetPrefix(), manifest.ContentPrefix) {
		// it's not allowed to create contents prefixed with 'm' since those could be mistaken for manifest contents.
		return accessDeniedResponse()
	}

	contentID, err := dw.ContentManager().WriteContent(ctx, gather.FromSlice(req.GetData()), content.IDPrefix(req.GetPrefix()), compression.HeaderID(req.GetCompression()))
	if err != nil {
		return errorResponse(err)
	}

	return &grpcapi.SessionResponse{
		Response: &grpcapi.SessionResponse_WriteContent{
			WriteContent: &grpcapi.WriteContentResponse{
				ContentId: contentID.String(),
			},
		},
	}
}

func handleFlushRequest(ctx context.Context, dw repo.DirectRepositoryWriter, authz auth.AuthorizationInfo, _ *grpcapi.FlushRequest) *grpcapi.SessionResponse {
	if authz.ContentAccessLevel() < auth.AccessLevelAppend {
		return accessDeniedResponse()
	}

	err := dw.Flush(ctx)
	if err != nil {
		return errorResponse(err)
	}

	// the new data this session stored, before and after compression, for
	// the client to record in its snapshots
	cm := dw.ContentManager()
	packed, newBytes := cm.PackedBytes(), cm.NewBytes()

	return &grpcapi.SessionResponse{
		Response: &grpcapi.SessionResponse_Flush{
			Flush: &grpcapi.FlushResponse{PackedBytes: &packed, NewBytes: &newBytes},
		},
	}
}

func handleGetManifestRequest(ctx context.Context, dw repo.DirectRepositoryWriter, authz auth.AuthorizationInfo, req *grpcapi.GetManifestRequest) *grpcapi.SessionResponse {
	ctx, span := tracer.Start(ctx, "GRPCSession.GetManifest")
	defer span.End()

	var data json.RawMessage

	em, err := dw.GetManifest(ctx, manifest.ID(req.GetManifestId()), &data)
	if err != nil {
		return errorResponse(err)
	}

	if authz.ManifestAccessLevel(em.Labels) < auth.AccessLevelRead {
		return accessDeniedResponse()
	}

	return &grpcapi.SessionResponse{
		Response: &grpcapi.SessionResponse_GetManifest{
			GetManifest: &grpcapi.GetManifestResponse{
				JsonData: data,
				Metadata: makeEntryMetadata(em),
			},
		},
	}
}

func handlePutManifestRequest(ctx context.Context, dw repo.DirectRepositoryWriter, authz auth.AuthorizationInfo, req *grpcapi.PutManifestRequest) *grpcapi.SessionResponse {
	ctx, span := tracer.Start(ctx, "GRPCSession.PutManifest")
	defer span.End()

	if authz.ManifestAccessLevel(req.GetLabels()) < auth.AccessLevelAppend {
		return accessDeniedResponse()
	}

	manifestID, err := dw.PutManifest(ctx, req.GetLabels(), json.RawMessage(req.GetJsonData()))
	if err != nil {
		return errorResponse(err)
	}

	return &grpcapi.SessionResponse{
		Response: &grpcapi.SessionResponse_PutManifest{
			PutManifest: &grpcapi.PutManifestResponse{
				ManifestId: string(manifestID),
			},
		},
	}
}

func handleFindManifestsRequest(ctx context.Context, dw repo.DirectRepositoryWriter, authz auth.AuthorizationInfo, req *grpcapi.FindManifestsRequest, respond func(*grpcapi.SessionResponse)) {
	ctx, span := tracer.Start(ctx, "GRPCSession.FindManifests")
	defer span.End()

	em, err := dw.FindManifests(ctx, req.GetLabels())
	if err != nil {
		respond(errorResponse(err))
		return
	}

	// only return manifests which the caller can read
	var filtered []*manifest.EntryMetadata

	for _, m := range em {
		if authz.ManifestAccessLevel(m.Labels) < auth.AccessLevelRead {
			continue
		}

		// if pagination was requested and we've already reached the page size,
		// send a response with the current batch of manifests and reset the batch.
		if ps := int(req.GetPageSize()); ps > 0 && len(filtered) >= ps {
			respond(&grpcapi.SessionResponse{
				HasMore: true,
				Response: &grpcapi.SessionResponse_FindManifests{
					FindManifests: &grpcapi.FindManifestsResponse{
						Metadata: makeEntryMetadataList(filtered),
					},
				},
			})

			filtered = nil
		}

		filtered = append(filtered, m)
	}

	// respond with the final page of manifests
	respond(&grpcapi.SessionResponse{
		Response: &grpcapi.SessionResponse_FindManifests{
			FindManifests: &grpcapi.FindManifestsResponse{
				Metadata: makeEntryMetadataList(filtered),
			},
		},
	})
}

func handleDeleteManifestRequest(ctx context.Context, dw repo.DirectRepositoryWriter, authz auth.AuthorizationInfo, req *grpcapi.DeleteManifestRequest) *grpcapi.SessionResponse {
	ctx, span := tracer.Start(ctx, "GRPCSession.DeleteManifest")
	defer span.End()

	var data json.RawMessage

	em, err := dw.GetManifest(ctx, manifest.ID(req.GetManifestId()), &data)
	if err != nil {
		return errorResponse(err)
	}

	if authz.ManifestAccessLevel(em.Labels) < auth.AccessLevelFull {
		return accessDeniedResponse()
	}

	if err := dw.DeleteManifest(ctx, manifest.ID(req.GetManifestId())); err != nil {
		return errorResponse(err)
	}

	return &grpcapi.SessionResponse{
		Response: &grpcapi.SessionResponse_DeleteManifest{
			DeleteManifest: &grpcapi.DeleteManifestResponse{},
		},
	}
}

func handlePrefetchContentsRequest(ctx context.Context, rep repo.Repository, authz auth.AuthorizationInfo, req *grpcapi.PrefetchContentsRequest) *grpcapi.SessionResponse {
	ctx, span := tracer.Start(ctx, "GRPCSession.PrefetchContents")
	defer span.End()

	if authz.ContentAccessLevel() < auth.AccessLevelRead {
		return accessDeniedResponse()
	}

	contentIDs, err := content.IDsFromStrings(req.GetContentIds())
	if err != nil {
		return errorResponse(err)
	}

	cids := rep.PrefetchContents(ctx, contentIDs, req.GetHint())

	return &grpcapi.SessionResponse{
		Response: &grpcapi.SessionResponse_PrefetchContents{
			PrefetchContents: &grpcapi.PrefetchContentsResponse{
				ContentIds: content.IDsToStrings(cids),
			},
		},
	}
}

func handleApplyRetentionPolicyRequest(ctx context.Context, rep repo.RepositoryWriter, authz auth.AuthorizationInfo, usernameAtHostname string, req *grpcapi.ApplyRetentionPolicyRequest) *grpcapi.SessionResponse {
	ctx, span := tracer.Start(ctx, "GRPCSession.ApplyRetentionPolicy")
	defer span.End()

	parts := strings.Split(usernameAtHostname, "@")
	if len(parts) != 2 { //nolint:mnd
		return errorResponse(errors.Errorf("invalid username@hostname: %q", usernameAtHostname))
	}

	username := parts[0]
	hostname := parts[1]

	// only allow users to apply retention policy if they have permission to add snapshots
	// for a particular path.
	if authz.ManifestAccessLevel(map[string]string{
		manifest.TypeLabelKey:  snapshot.ManifestType,
		snapshot.UsernameLabel: username,
		snapshot.HostnameLabel: hostname,
		snapshot.PathLabel:     req.GetSourcePath(),
	}) < auth.AccessLevelAppend {
		return accessDeniedResponse()
	}

	manifestIDs, err := policy.ApplyRetentionPolicy(ctx, rep, snapshot.SourceInfo{
		Host:     hostname,
		UserName: username,
		Path:     req.GetSourcePath(),
	}, req.GetReallyDelete())
	if err != nil {
		return errorResponse(err)
	}

	return &grpcapi.SessionResponse{
		Response: &grpcapi.SessionResponse_ApplyRetentionPolicy{
			ApplyRetentionPolicy: &grpcapi.ApplyRetentionPolicyResponse{
				ManifestIds: manifest.IDsToStrings(manifestIDs),
			},
		},
	}
}

func (s *Server) handleSendNotificationRequest(ctx context.Context, rep repo.RepositoryWriter, authz auth.AuthorizationInfo, req *grpcapi.SendNotificationRequest) *grpcapi.SessionResponse {
	ctx, span := tracer.Start(ctx, "GRPCSession.SendNotification")
	defer span.End()

	if authz.ContentAccessLevel() < auth.AccessLevelAppend {
		return accessDeniedResponse()
	}

	eventArgs, err := notifydata.UnmarshalEventArgs(req.GetEventArgs(), req.GetEventArgsType())
	if err != nil {
		return errorResponse(err)
	}

	if err := notification.SendInternal(ctx, rep,
		req.GetTemplateName(),
		eventArgs,
		notification.Severity(req.GetSeverity()),
		s.provider.NotificationTemplateOptions()); err != nil {
		return errorResponse(err)
	}

	return &grpcapi.SessionResponse{
		Response: &grpcapi.SessionResponse_SendNotification{
			SendNotification: &grpcapi.SendNotificationResponse{},
		},
	}
}

func (s *Server) handleGetCapacityRequest(ctx context.Context, dw repo.DirectRepositoryWriter, authz auth.AuthorizationInfo, _ *grpcapi.GetCapacityRequest) *grpcapi.SessionResponse {
	ctx, span := tracer.Start(ctx, "GRPCSession.GetCapacity")
	defer span.End()

	if authz.ContentAccessLevel() < auth.AccessLevelRead {
		return accessDeniedResponse()
	}

	capacity, err := dw.BlobVolume().GetCapacity(ctx)
	if err != nil {
		return errorResponse(err)
	}

	return &grpcapi.SessionResponse{
		Response: &grpcapi.SessionResponse_GetCapacity{
			GetCapacity: &grpcapi.GetCapacityResponse{
				Capacity: &grpcapi.Capacity{
					SizeB: capacity.SizeB,
					FreeB: capacity.FreeB,
				},
			},
		},
	}
}

// answersImageListing reports whether the server answers GetImageListingRequest.
func (s *Server) answersImageListing() bool {
	_, ok := s.provider.(ImageLister)
	return ok
}

// imageServiceMethods lists the methods of CallImageServiceRequest the server
// answers.
func (s *Server) imageServiceMethods() []string {
	if is, ok := s.provider.(ImageService); ok {
		return is.ImageServiceMethods()
	}

	return nil
}

// recoverImageRequest turns a panic answering a request about images into
// an error response. The images may be crafted by any client that may read
// them, and gRPC does not recover panics: one would end the server.
func recoverImageRequest(resp **grpcapi.SessionResponse) {
	if r := recover(); r != nil {
		*resp = errorResponse(errors.Errorf("the request about images failed: %v", r))
	}
}

func (s *Server) handleCallImageServiceRequest(ctx context.Context, authz auth.AuthorizationInfo, req *grpcapi.CallImageServiceRequest) (resp *grpcapi.SessionResponse) {
	defer recoverImageRequest(&resp)

	ctx, span := tracer.Start(ctx, "GRPCSession.CallImageService")
	defer span.End()

	is, ok := s.provider.(ImageService)
	if !ok || !slices.Contains(is.ImageServiceMethods(), req.GetMethod()) {
		return errorResponse(errors.Errorf("unknown image service method %q", req.GetMethod()))
	}

	b, err := is.CallImageService(ctx, authz, req.GetMethod(), req.GetArgs())

	switch {
	case errors.Is(err, ErrAccessDenied):
		return accessDeniedResponse()
	case err != nil:
		return errorResponse(err)
	}

	return &grpcapi.SessionResponse{
		Response: &grpcapi.SessionResponse_CallImageService{
			CallImageService: &grpcapi.CallImageServiceResponse{Result: b},
		},
	}
}

func (s *Server) handleGetImageListingRequest(ctx context.Context, authz auth.AuthorizationInfo, req *grpcapi.GetImageListingRequest) (resp *grpcapi.SessionResponse) {
	defer recoverImageRequest(&resp)

	ctx, span := tracer.Start(ctx, "GRPCSession.GetImageListing")
	defer span.End()

	il, ok := s.provider.(ImageLister)
	if !ok {
		return errorResponse(errors.New("unhandled session request"))
	}

	// the listing is read from the contents of the images
	if authz.ContentAccessLevel() < auth.AccessLevelRead {
		return accessDeniedResponse()
	}

	ids := make([]manifest.ID, 0, len(req.GetManifestIds()))
	for _, id := range req.GetManifestIds() {
		ids = append(ids, manifest.ID(id))
	}

	b, err := il.ImageListing(ctx, authz, ids)
	if err != nil {
		return errorResponse(err)
	}

	return &grpcapi.SessionResponse{
		Response: &grpcapi.SessionResponse_GetImageListing{
			GetImageListing: &grpcapi.GetImageListingResponse{Listing: b},
		},
	}
}

func accessDeniedResponse() *grpcapi.SessionResponse {
	return &grpcapi.SessionResponse{
		Response: &grpcapi.SessionResponse_Error{
			Error: &grpcapi.ErrorResponse{
				Code:    grpcapi.ErrorResponse_ACCESS_DENIED,
				Message: "access denied",
			},
		},
	}
}

func errorResponse(err error) *grpcapi.SessionResponse {
	var errorCode grpcapi.ErrorResponse_Code

	switch {
	case errors.Is(err, content.ErrContentNotFound):
		errorCode = grpcapi.ErrorResponse_CONTENT_NOT_FOUND
	case errors.Is(err, manifest.ErrNotFound):
		errorCode = grpcapi.ErrorResponse_MANIFEST_NOT_FOUND
	case errors.Is(err, object.ErrObjectNotFound):
		errorCode = grpcapi.ErrorResponse_OBJECT_NOT_FOUND
	case errors.Is(err, blob.ErrNotAVolume):
		errorCode = grpcapi.ErrorResponse_NOT_A_VOLUME
	default:
		errorCode = grpcapi.ErrorResponse_UNKNOWN_ERROR
	}

	return &grpcapi.SessionResponse{
		Response: &grpcapi.SessionResponse_Error{
			Error: &grpcapi.ErrorResponse{
				Code:    errorCode,
				Message: err.Error(),
			},
		},
	}
}

func makeEntryMetadataList(em []*manifest.EntryMetadata) []*grpcapi.ManifestEntryMetadata {
	var result []*grpcapi.ManifestEntryMetadata

	for _, v := range em {
		result = append(result, makeEntryMetadata(v))
	}

	return result
}

func makeEntryMetadata(em *manifest.EntryMetadata) *grpcapi.ManifestEntryMetadata {
	return &grpcapi.ManifestEntryMetadata{
		Id:           string(em.ID),
		Length:       int32(em.Length), //nolint:gosec
		ModTimeNanos: em.ModTime.UnixNano(),
		Labels:       em.Labels,
	}
}

func (s *Server) handleInitialSessionHandshake(srv grpcapi.KopiaRepository_SessionServer, sender *sessionSender, dr repo.DirectRepository) (repo.WriteSessionOptions, error) {
	initializeReq, err := srv.Recv()
	if err != nil {
		return repo.WriteSessionOptions{}, errors.Wrap(err, "unable to read initialization request")
	}

	ir := initializeReq.GetInitializeSession()
	if ir == nil {
		return repo.WriteSessionOptions{}, errors.New("missing initialization request")
	}

	scc := dr.ContentReader().SupportsContentCompression()

	if err := sender.send(initializeReq.GetRequestId(), &grpcapi.SessionResponse{
		Response: &grpcapi.SessionResponse_InitializeSession{
			InitializeSession: &grpcapi.InitializeSessionResponse{
				Parameters: &grpcapi.RepositoryParameters{
					HashFunction:               dr.ContentReader().ContentFormat().GetHashFunction(),
					HmacSecret:                 dr.ContentReader().ContentFormat().GetHmacSecret(),
					Splitter:                   dr.ObjectFormat().Splitter,
					SupportsContentCompression: scc,
					SupportsImageListing:       s.answersImageListing(),
					ImageServices:              s.imageServiceMethods(),
				},
			},
		},
	}); err != nil {
		return repo.WriteSessionOptions{}, errors.Wrap(err, "unable to send response")
	}

	return repo.WriteSessionOptions{
		Purpose: ir.GetPurpose(),
	}, nil
}

// RegisterGRPCHandlers registers server gRPC handler.
func (s *Server) RegisterGRPCHandlers(r grpc.ServiceRegistrar) {
	grpcapi.RegisterKopiaRepositoryServer(r, s)
}

// GRPCRouterHandler returns HTTP handler that supports GRPC services and
// routes non-GRPC calls to the provided handler.
func (s *Server) GRPCRouterHandler(handler http.Handler) http.Handler {
	s.grpcMutex.Lock()
	defer s.grpcMutex.Unlock()

	if s.grpcServer == nil {
		keepaliveMinTime := 15 * time.Second
		if s.options.GRPCKeepaliveMinTime > 0 {
			keepaliveMinTime = s.options.GRPCKeepaliveMinTime
		}

		keepaliveTime := 30 * time.Second
		if s.options.GRPCKeepaliveTime > 0 {
			keepaliveTime = s.options.GRPCKeepaliveTime
		}

		keepaliveTimeout := 10 * time.Second
		if s.options.GRPCKeepaliveTimeout > 0 {
			keepaliveTimeout = s.options.GRPCKeepaliveTimeout
		}

		s.grpcServer = grpc.NewServer(
			grpc.MaxSendMsgSize(repo.MaxGRPCMessageSize),
			grpc.MaxRecvMsgSize(repo.MaxGRPCMessageSize),
			// Keepalive enforcement allows clients to send pings at up to 2x the
			// server's own ping interval (MinTime=15s vs client Time=30s).
			// PermitWithoutStream allows pings during idle periods so dead
			// connections are detected even between backup operations.
			// See https://github.com/kopia/kopia/issues/3073
			grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
				MinTime:             keepaliveMinTime,
				PermitWithoutStream: true,
			}),
			grpc.KeepaliveParams(keepalive.ServerParameters{
				Time:    keepaliveTime,
				Timeout: keepaliveTimeout,
			}),
		)

		s.RegisterGRPCHandlers(s.grpcServer)
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 && strings.Contains(r.Header.Get("Content-Type"), "application/grpc") {
			s.grpcServer.ServeHTTP(w, r)
		} else {
			handler.ServeHTTP(w, r)
		}
	})
}

// ShutdownGRPCServer shuts down the GRPC server.
// Note: Since the GRPC server runs over HTTP handler transport,
// GracefulStop() doesn't work. We use Stop() instead.
func (s *Server) ShutdownGRPCServer() {
	s.grpcMutex.Lock()
	defer s.grpcMutex.Unlock()

	if s.grpcServer != nil {
		s.grpcServer.Stop()
		s.grpcServer = nil
	}
}
