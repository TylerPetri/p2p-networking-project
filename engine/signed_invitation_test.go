package engine

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestSignedInvitationCanonicalScopeAndJoin(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	netID := qualificationNetwork(t)
	a, _ := qualificationEngine(t, netID, nil, nil)
	b, _ := qualificationEngine(t, netID, nil, nil)
	public, issuer, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	invitation, err := a.Invitation(nil, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	link, err := SignInvitation(invitation, "qualification", issuer)
	if err != nil {
		t.Fatal(err)
	}
	badPublic := append(ed25519.PublicKey(nil), public...)
	badPublic[0] ^= 1
	if _, err := VerifySignedInvitation(link, "qualification", badPublic); !errors.Is(err, ErrInvitationSignature) {
		t.Fatal("wrong trust anchor", err)
	}
	if _, err := VerifySignedInvitation(link, "other", public); err == nil {
		t.Fatal("cross-application link accepted")
	}
	beforeSig, signature, _ := strings.Cut(link, ".")
	tampered := beforeSig[:len(beforeSig)-1] + "!" + "." + signature
	if _, err := VerifySignedInvitation(tampered, "qualification", public); !errors.Is(err, ErrInvitationSignature) {
		t.Fatal("tampered link accepted", err)
	}
	if _, err := verifySignedInvitationAt(link, "qualification", public, time.Unix(invitation.ExpiresUnix, 0)); !errors.Is(err, ErrInvitationExpired) {
		t.Fatal("expired link accepted", err)
	}
	if _, err := SignInvitation(Invitation{Version: InvitationVersion}, "qualification", issuer); err == nil {
		t.Fatal("unsigned expiry accepted")
	}
	result, err := b.JoinSigned(ctx, link, public, JoinOptions{AllowedCIDRs: []string{"127.0.0.1/32"}})
	if err != nil || len(result.Connected) != 1 {
		t.Fatal(result, err)
	}
	dotted, err := SignInvitation(invitation, "example.demo", issuer)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifySignedInvitation(dotted, "example.demo", public); err != nil {
		t.Fatal(err)
	}
	// A valid issuer signature describes discovery only. It cannot enroll a
	// caller whose keys the restricted receiver does not approve.
	restricted, err := New(Config{NetworkID: netID, Application: "qualification", Admission: Restricted})
	if err != nil {
		t.Fatal(err)
	}
	defer restricted.Close()
	if err := restricted.Start(ctx); err != nil {
		t.Fatal(err)
	}
	i, err := restricted.Invitation(nil, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	signed, err := SignInvitation(i, "qualification", issuer)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.JoinSigned(ctx, signed, public, JoinOptions{AllowedCIDRs: []string{"127.0.0.1/32"}}); err == nil {
		t.Fatal("signed discovery link bypassed admission")
	}
}
