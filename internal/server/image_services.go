package server

import (
	"context"
	"encoding/json"

	"github.com/pkg/errors"

	"github.com/kopia/kopia/internal/auth"
	"github.com/kopia/kopia/internal/clock"
	"github.com/kopia/kopia/internal/reposerver"
	"github.com/kopia/kopia/internal/serverapi"
	"github.com/kopia/kopia/repo"
)

// The image services a server answers for the clients of its repository
// server (reposerver.ImageService), so that they get what it works out from
// the repository rather than each reading it.
const (
	imageServiceComputers = "computers"
	imageServiceCompare   = "compare"
)

// ImageServiceMethods implements reposerver.ImageService.
func (s *Server) ImageServiceMethods() []string {
	return []string{imageServiceComputers, imageServiceCompare}
}

// CallImageService implements reposerver.ImageService.
func (s *Server) CallImageService(ctx context.Context, authz auth.AuthorizationInfo, method string, args []byte) ([]byte, error) {
	rep := s.Repository()
	if rep == nil {
		return nil, errors.New("not connected to a repository")
	}

	var (
		result any
		err    error
	)

	switch method {
	case imageServiceComputers:
		result, err = buildImageComputers(ctx, s, rep, func(labels map[string]string) bool {
			return authz.ManifestAccessLevel(labels) >= auth.AccessLevelRead
		}, clock.Now())

	case imageServiceCompare:
		var req serverapi.ImageCompareRequest

		if err := json.Unmarshal(args, &req); err != nil {
			return nil, errors.Wrap(err, "invalid image comparison request")
		}

		result, err = requestImageCompare(ctx, s, rep, authz, req)

	default:
		return nil, errors.Errorf("unknown image service method %q", method)
	}

	if err != nil {
		return nil, err
	}

	b, err := json.Marshal(result)

	return b, errors.Wrap(err, "unable to encode the result")
}

// callImageService calls method of rep's repository server with args and
// decodes its result into result. It reports false when the server does not
// answer method, so the caller works it out itself.
func callImageService(ctx context.Context, rep repo.Repository, method string, args, result any) (bool, error) {
	rs, ok := rep.(repo.RemoteImageService)
	if !ok || !rs.SupportsImageService(method) {
		return false, nil
	}

	a, err := json.Marshal(args)
	if err != nil {
		return true, errors.Wrap(err, "unable to encode the request")
	}

	b, err := rs.CallImageService(ctx, method, a)
	if err != nil {
		return true, errors.Wrap(err, "the repository server")
	}

	return true, errors.Wrap(json.Unmarshal(b, result), "invalid answer of the repository server")
}

// handleImagesComputers summarizes the computers that create images: from
// the repository server if it works it out, otherwise from the repository.
func handleImagesComputers(ctx context.Context, rc requestContext) (any, *apiError) {
	resp := &serverapi.ImageComputersResponse{}

	asked, err := callImageService(ctx, rc.rep, imageServiceComputers, struct{}{}, resp)
	if !asked {
		resp, err = buildImageComputers(ctx, rc.srv, rc.rep, nil, clock.Now())
	}

	if err != nil {
		return nil, internalServerError(err)
	}

	co := rc.rep.ClientOptions()
	resp.LocalHost, resp.LocalUsername = co.Hostname, co.Username

	return resp, nil
}

// handleImagesCompare returns the comparison of two images as far as it got,
// starting it when asked: worked out by the repository server if it does so,
// otherwise by this server.
func handleImagesCompare(ctx context.Context, rc requestContext) (any, *apiError) {
	var req serverapi.ImageCompareRequest

	if err := json.Unmarshal(rc.body, &req); err != nil {
		return nil, unableToDecodeRequest(err)
	}

	if req.Older == "" || req.Newer == "" {
		return nil, requestError(serverapi.ErrorMalformedRequest, "two images are needed")
	}

	job := &serverapi.ImageCompareJob{}

	asked, err := callImageService(ctx, rc.rep, imageServiceCompare, req, job)
	if !asked {
		job, err = requestImageCompare(ctx, rc.srv, rc.rep, nil, req)
	}

	if err != nil {
		return nil, internalServerError(err)
	}

	return job, nil
}

var _ reposerver.ImageService = (*Server)(nil)
