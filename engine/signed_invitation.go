package engine

import (
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
	"time"
)

const (
	signedInvitationPrefix  = "p2p://signed-invite/v1/"
	signedInvitationDomain  = "p2p-engine signed discovery invitation v1\x00"
	MaxSignedInvitationSize = MaxInvitationSize + 192
)

var ErrInvitationSignature = errors.New("engine: invalid signed invitation issuer or signature")

// SignInvitation wraps canonical v1 discovery data for sharing as a link or QR
// payload. Its issuer must be trusted separately from the link. The application
// value scopes the invitation but confers no membership or application role.
func SignInvitation(i Invitation, application string, issuer crypto.Signer) (string, error) {
	if !validApplication(application) || i.ExpiresUnix == 0 {
		return "", invitationError("signed invitation requires an application and expiry")
	}
	if issuer == nil {
		return "", ErrInvitationSignature
	}
	key, ok := issuer.Public().(ed25519.PublicKey)
	if !ok || len(key) != ed25519.PublicKeySize {
		return "", ErrInvitationSignature
	}
	uri, err := i.Encode()
	if err != nil {
		return "", err
	}
	unsigned := signedInvitationPrefix + application + "/" + strings.TrimPrefix(uri, invitationPrefix)
	message := []byte(signedInvitationDomain + unsigned)
	signature, err := issuer.Sign(rand.Reader, message, crypto.Hash(0))
	if err != nil {
		return "", err
	}
	if !ed25519.Verify(key, message, signature) {
		return "", ErrInvitationSignature
	}
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

// VerifySignedInvitation verifies the exact encoded link offline before parsing
// its bounded discovery data. expectedIssuer comes from local trust, not the link.
func VerifySignedInvitation(link, application string, expectedIssuer ed25519.PublicKey) (Invitation, error) {
	return verifySignedInvitationAt(link, application, expectedIssuer, time.Now())
}

func verifySignedInvitationAt(link, application string, expectedIssuer ed25519.PublicKey, now time.Time) (Invitation, error) {
	prefix := signedInvitationPrefix + application + "/"
	if !validApplication(application) || len(link) > MaxSignedInvitationSize || !strings.HasPrefix(link, prefix) {
		return Invitation{}, invitationError("invalid signed invitation application, version, or size")
	}
	// The application can contain dots. Only the final one separates the signature.
	index := strings.LastIndexByte(link, '.')
	if index < len(prefix) {
		return Invitation{}, ErrInvitationSignature
	}
	unsigned, encoded := link[:index], link[index+1:]
	if len(expectedIssuer) != ed25519.PublicKeySize ||
		len(encoded) != base64.RawURLEncoding.EncodedLen(ed25519.SignatureSize) {
		return Invitation{}, ErrInvitationSignature
	}
	signature, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if err != nil || base64.RawURLEncoding.EncodeToString(signature) != encoded ||
		!ed25519.Verify(expectedIssuer, []byte(signedInvitationDomain+unsigned), signature) {
		return Invitation{}, ErrInvitationSignature
	}
	invitation, err := parseInvitationAt(invitationPrefix+strings.TrimPrefix(unsigned, prefix), now)
	if err == nil && invitation.ExpiresUnix == 0 {
		return Invitation{}, invitationError("signed invitation requires expiry")
	}
	return invitation, err
}

// JoinSigned verifies the issuer and application before applying normal Join
// policy, including overlay, target scopes and paired bootstrap keys.
func (e *Engine) JoinSigned(ctx context.Context, link string, issuer ed25519.PublicKey, options JoinOptions) (JoinResult, error) {
	invitation, err := VerifySignedInvitation(link, e.application, issuer)
	if err != nil {
		return JoinResult{}, err
	}
	return e.Join(ctx, invitation, options)
}
