package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"

	"github.com/kopia/kopia/repo"
)

// credentialVersioner is implemented by authenticators that can tell
// cheaply, without hashing a password, whether a user's credentials have
// changed.
type credentialVersioner interface {
	// credentialVersion returns a value that changes when the user's
	// password changes, or "" when the user is unknown.
	credentialVersion(ctx context.Context, rep repo.Repository, username string) string
}

// CredentialVersion returns a value that changes when the password of a user
// changes, or "" when the user no longer exists, and whether the
// authenticator can tell. A repository server records it when a client logs
// in, to end the client's connection once the user is removed or its
// password changed. Where it returns false, only checking the password again
// tells.
func CredentialVersion(ctx context.Context, a Authenticator, rep repo.Repository, username string) (string, bool) {
	v, ok := a.(credentialVersioner)
	if !ok {
		return "", false
	}

	if c, isCombined := a.(combinedAuthenticator); isCombined && !c.canVersion() {
		return "", false
	}

	return v.credentialVersion(ctx, rep, username), true
}

func (ac *repositoryUserAuthenticator) credentialVersion(ctx context.Context, rep repo.Repository, username string) string {
	profile := ac.loadProfile(ctx, rep, username)
	if profile == nil {
		return ""
	}

	// the hash of the hash, not to keep the stored hash around
	h := sha256.Sum256(append([]byte(strconv.Itoa(profile.PasswordHashVersion)+":"), profile.PasswordHash...))

	return hex.EncodeToString(h[:])
}

func (a *singleUserAuthenticator) credentialVersion(_ context.Context, _ repo.Repository, username string) string {
	// the user and password are fixed for the life of the server
	if username != string(a.expectedUsernameBytes) {
		return ""
	}

	return "single-user"
}

func (c combinedAuthenticator) credentialVersion(ctx context.Context, rep repo.Repository, username string) string {
	for i, a := range c {
		if v, _ := CredentialVersion(ctx, a, rep, username); v != "" {
			return strconv.Itoa(i) + ":" + v
		}
	}

	return ""
}

// combinedCanVersion reports whether every authenticator combined can tell
// credential versions; if one cannot, the combination cannot either.
func (c combinedAuthenticator) canVersion() bool {
	for _, a := range c {
		if cc, ok := a.(combinedAuthenticator); ok {
			if !cc.canVersion() {
				return false
			}

			continue
		}

		if _, ok := a.(credentialVersioner); !ok {
			return false
		}
	}

	return true
}
