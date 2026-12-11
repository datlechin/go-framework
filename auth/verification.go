package auth

import (
	"context"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"time"

	"go.laravel.com/internal/hooks"
	"go.laravel.com/mail"
	"go.laravel.com/urls"
	"go.laravel.com/web"
)

const verificationLifetime = time.Hour

// ErrInvalidVerificationLink is the HTTP 403 error returned by [VerifyEmail]
// when a signed link belongs to a different user or to an email address the
// user no longer has. Match it with [errors.Is] to show a page that offers to
// resend the verification link.
var ErrInvalidVerificationLink error = &web.Error{Status: http.StatusForbidden, Message: "This verification link is invalid."}

// VerificationLink generates a 60-minute signed URL for the route named
// "verification.verify". That route must declare {id} and {hash} parameters
// holding the user's ID and a hash of their email address, so changing the
// email invalidates existing links.
func VerificationLink[U MustVerifyEmail](r *web.Request, user *U) (string, error) {
	return VerificationLinkTo(r, "verification.verify", user)
}

// VerificationLinkTo generates a 60-minute signed URL like [VerificationLink]
// for the route called name, such as an API's own verify route, whose
// handler calls [VerifyEmail]. The route must declare {id} and {hash}
// parameters:
//
//	link, err := auth.VerificationLinkTo(ctx, "api.verification.verify", user)
func VerificationLinkTo[U MustVerifyEmail](ctx context.Context, name string, user *U) (string, error) {
	return urls.TemporarySignedRoute(ctx, name, verificationLifetime, "id", (*user).AuthIdentifier(), "hash", emailHash((*user).EmailForVerification()))
}

// SendVerificationLink queues a [VerificationEmail] containing
// [VerificationLink] to user unless their email address is already verified:
//
//	err := auth.SendVerificationLink(r, user)
//
// Queuing lets a background worker send the email without blocking the HTTP
// request. To send a custom mailable, use [SendVerificationLinkWith].
func SendVerificationLink[U MustVerifyEmail, P interface {
	*U
	mail.Recipient
}](r *web.Request, user P) error {
	return SendVerificationLinkWith(r, (*U)(user), func(ctx context.Context, user *U, link string) error {
		return mail.To(P(user)).Queue(ctx, VerificationEmail{URL: link})
	})
}

// SendVerificationLinkWith generates a [VerificationLink] for user and passes
// it to send unless the user's email address is already verified:
//
//	err := auth.SendVerificationLinkWith(r, user, func(ctx context.Context, user *models.User, link string) error {
//		return mail.To(user).Send(ctx, mails.VerifyEmail{Link: link})
//	})
func SendVerificationLinkWith[U MustVerifyEmail](r *web.Request, user *U, send func(ctx context.Context, user *U, link string) error) error {
	if (*user).HasVerifiedEmail() {
		return nil
	}
	link, err := VerificationLink(r, user)
	if err != nil {
		return err
	}

	return send(r.Context(), user, link)
}

// VerificationEmail is the default mailable queued by [SendVerificationLink],
// rendering a verification button for URL and noting how long the link remains
// valid.
type VerificationEmail struct {
	// URL is the signed email verification link shown in the email.
	URL string
}

// Build constructs the verification [mail.Message] with the subject "Verify
// your email address".
func (m VerificationEmail) Build() mail.Message {
	return mail.Message{Subject: "Verify your email address", View: "auth::verify-email", Data: linkEmail{URL: m.URL, Minutes: int(verificationLifetime.Minutes())}}
}

// linkEmail is what the reset and verification emails show: the link, and
// how many minutes it works.
type linkEmail struct {
	URL     string
	Minutes int
}

// VerifyEmail validates the signed verification link on r for the
// authenticated user, marks their email as verified, and returns the updated
// user. Call it inside the handler for the route named "verification.verify",
// or for the route a [VerificationLinkTo] link names.
//
// Guests receive [ErrUnauthenticated]. Expired or tampered links return an
// HTTP 403 error wrapping [urls.ErrExpired] or [urls.ErrInvalidSignature], and
// links belonging to another user or an old email address return
// [ErrInvalidVerificationLink]. If the user is already verified, VerifyEmail
// returns them unchanged.
//
// The application's [Users] provider for U must implement [EmailVerifier], as
// [ModelUsers] does. VerifyEmail panics if r has no authentication guard for
// type U.
func VerifyEmail[U MustVerifyEmail](r *web.Request) (*U, error) {
	ctx := r.Context()
	g := guardOf[U](ctx)
	user := g.currentUser()
	if user == nil {
		return nil, ErrUnauthenticated
	}

	if err := checkVerificationLink(r, (*user).AuthIdentifier(), (*user).EmailForVerification()); err != nil {
		return nil, err
	}
	if (*user).HasVerifiedEmail() {
		return user, nil
	}

	a, err := accountsOf[U](r)
	if err != nil {
		return nil, err
	}
	verifier, ok := a.users.(EmailVerifier[U])
	if !ok {
		return nil, fmt.Errorf("auth: VerifyEmail stores the verification with the application's Users, but %T has no MarkEmailAsVerified method: add one, or embed auth.ModelUsers", a.users)
	}
	if err := verifier.MarkEmailAsVerified(ctx, user); err != nil {
		return nil, err
	}
	fresh, err := a.users.Find(ctx, (*user).AuthIdentifier())
	if err != nil {
		return nil, err
	}
	if fresh == nil {
		return nil, ErrUnauthenticated
	}
	g.set(fresh)
	hooks.DispatchReported(ctx, EmailVerified[U]{User: *fresh})

	return fresh, nil
}

func checkVerificationLink(r *web.Request, id, email string) error {
	switch err := urls.Verify(r, r.URL); {
	case errors.Is(err, urls.ErrExpired):
		return &web.Error{Status: http.StatusForbidden, Message: "This link has expired.", Err: err}
	case errors.Is(err, urls.ErrInvalidSignature):
		return &web.Error{Status: http.StatusForbidden, Message: "Invalid signature.", Err: err}
	case err != nil:
		return err
	}

	matches := func(name, expected string) int {
		return subtle.ConstantTimeCompare([]byte(r.PathValue(name)), []byte(expected))
	}
	if matches("id", id)&matches("hash", emailHash(email)) != 1 {
		return ErrInvalidVerificationLink
	}

	return nil
}

func emailHash(email string) string {
	sum := sha1.Sum([]byte(email))

	return hex.EncodeToString(sum[:])
}
