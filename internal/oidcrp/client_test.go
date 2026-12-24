package oidcrp_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/oidcrp"
	"github.com/tehomio/lotan/internal/oidcrp/oidcrptest"
)

const (
	testSecret  = "client-secret-7f3a9d"
	callbackURL = "https://hub.example.test/api/v1/auth/oidc/callback"
)

// harness is a fake provider plus a Client configured for it.
type harness struct {
	idp    *oidcrptest.Provider
	client *oidcrp.Client
}

func newHarness(t *testing.T, appendTOML string) *harness {
	t.Helper()
	idp, err := oidcrptest.New("hub", testSecret)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(idp.Close)
	cfg, err := oidcrp.ParseConfig(baseDoc(idp.Issuer(), writeSecret(t, testSecret)) + appendTOML)
	if err != nil {
		t.Fatal(err)
	}
	idp.SetUser(oidcrptest.User{Subject: "sub-1", Username: "ada", Groups: []string{"ops"}})
	return &harness{idp: idp, client: oidcrp.New(cfg)}
}

// signIn runs one sign-in through the fake provider as a browser would.
func (h *harness) signIn(t *testing.T) (*oidcrp.Identity, error) {
	t.Helper()
	start, err := h.client.Begin(context.Background(), oidcrp.BeginRequest{RedirectURL: callbackURL, ReturnTo: "/runs"})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	cb, err := h.idp.Authorize(start.AuthURL)
	if err != nil {
		t.Fatalf("Authorize: %v", err)
	}
	return h.client.Finish(context.Background(), oidcrp.FinishRequest{
		State: cb.Query().Get("state"), Code: cb.Query().Get("code"), Binding: start.Binding,
	})
}

func TestSignInMapsAVerifiedUserToTheirRole(t *testing.T) {
	h := newHarness(t, "")
	id, err := h.signIn(t)
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if id.Role != oidcrp.RoleOperator || id.Subject != "sub-1" || id.Username != "ada" ||
		id.PublicURL != "https://hub.example.test" || id.ReturnTo != "/runs" || id.AuthTime.IsZero() {
		t.Fatalf("identity = %+v", id)
	}
}

func TestForgedSignInResponsesAreRefused(t *testing.T) {
	for name, f := range map[string]oidcrptest.Forgery{
		"wrong issuer":    {Issuer: "https://elsewhere.example.test"},
		"wrong audience":  {Audience: "another-client"},
		"wrong nonce":     {Nonce: "replayed-nonce"},
		"wrong signature": {ForeignKey: true},
		"expired":         {Expired: true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, "")
			h.idp.SetForgery(f)
			if id, err := h.signIn(t); !errors.Is(err, oidcrp.ErrInvalidToken) {
				t.Fatalf("Finish = %+v, %v; want ErrInvalidToken", id, err)
			}
		})
	}
}

func TestSignInStateIsSingleUseAndBoundToTheBrowser(t *testing.T) {
	h := newHarness(t, "")
	ctx := context.Background()
	start, err := h.client.Begin(ctx, oidcrp.BeginRequest{RedirectURL: callbackURL})
	if err != nil {
		t.Fatal(err)
	}
	cb, err := h.idp.Authorize(start.AuthURL)
	if err != nil {
		t.Fatal(err)
	}
	q := cb.Query()
	if _, err := h.client.Finish(ctx, oidcrp.FinishRequest{State: q.Get("state"), Code: q.Get("code"), Binding: "another-browser"}); !errors.Is(err, oidcrp.ErrInvalidState) {
		t.Fatalf("foreign binding: %v, want ErrInvalidState", err)
	}
	if _, err := h.client.Finish(ctx, oidcrp.FinishRequest{State: q.Get("state"), Code: q.Get("code"), Binding: start.Binding}); !errors.Is(err, oidcrp.ErrInvalidState) {
		t.Fatalf("reused state: %v, want ErrInvalidState", err)
	}
	if _, err := h.client.Finish(ctx, oidcrp.FinishRequest{State: "made-up", Code: q.Get("code"), Binding: start.Binding}); !errors.Is(err, oidcrp.ErrInvalidState) {
		t.Fatalf("unknown state: %v, want ErrInvalidState", err)
	}
}

func TestSignInRefusesUnmappedUsersAndAMissingSecondFactor(t *testing.T) {
	t.Run("no mapped group", func(t *testing.T) {
		h := newHarness(t, "")
		h.idp.SetUser(oidcrptest.User{Subject: "sub-2", Groups: []string{"strangers"}})
		if id, err := h.signIn(t); !errors.Is(err, oidcrp.ErrNoAccess) || id == nil || id.Role != "" {
			t.Fatalf("Finish = %+v, %v; want ErrNoAccess with the identity", id, err)
		}
	})
	sf := "[second_factor]\nroles = [\"operator\"]\namr = [\"mfa\"]\n"
	t.Run("second factor missing", func(t *testing.T) {
		h := newHarness(t, sf)
		h.idp.SetUser(oidcrptest.User{Subject: "sub-3", Groups: []string{"ops"}, AMR: []string{"pwd"}})
		if _, err := h.signIn(t); !errors.Is(err, oidcrp.ErrSecondFactorRequired) {
			t.Fatalf("Finish: %v, want ErrSecondFactorRequired", err)
		}
	})
	t.Run("second factor present", func(t *testing.T) {
		h := newHarness(t, sf)
		h.idp.SetUser(oidcrptest.User{Subject: "sub-3", Groups: []string{"ops"}, AMR: []string{"pwd", "mfa"}})
		if id, err := h.signIn(t); err != nil || id.Role != oidcrp.RoleOperator || !id.SecondFactor {
			t.Fatalf("Finish = %+v, %v", id, err)
		}
	})
}

func TestAnUnreachableProviderIsRetriedLazily(t *testing.T) {
	h := newHarness(t, "")
	h.idp.SetDown(true)
	if _, err := h.client.Begin(context.Background(), oidcrp.BeginRequest{RedirectURL: callbackURL}); !errors.Is(err, oidcrp.ErrUnavailable) {
		t.Fatalf("Begin while down: %v, want ErrUnavailable", err)
	}
	h.idp.SetDown(false)
	if _, err := h.signIn(t); err != nil {
		t.Fatalf("sign-in after recovery: %v", err)
	}
}

func TestBeginRefusesACallbackOffTheConfiguredPublicURLs(t *testing.T) {
	h := newHarness(t, "")
	for _, u := range []string{"https://evil.example.test/cb", "http://hub.example.test/cb", "/relative"} {
		if _, err := h.client.Begin(context.Background(), oidcrp.BeginRequest{RedirectURL: u}); !errors.Is(err, oidcrp.ErrUnknownPublicURL) {
			t.Fatalf("Begin(%s): %v, want ErrUnknownPublicURL", u, err)
		}
	}
}

func TestBeginRefusesAnOverlongReturnAddressAndHoldsNothingForIt(t *testing.T) {
	h := newHarness(t, "")
	long := "/" + strings.Repeat("a", oidcrp.MaxReturnLen)
	// Far more refusals than the pending cap: none may be retained, so a
	// sign-in is still accepted afterwards.
	for i := 0; i < 5000; i++ {
		_, err := h.client.Begin(context.Background(), oidcrp.BeginRequest{RedirectURL: callbackURL, ReturnTo: long})
		if !errors.Is(err, oidcrp.ErrReturnTooLong) {
			t.Fatalf("Begin(overlong return) #%d: %v, want ErrReturnTooLong", i, err)
		}
	}
	if _, err := h.signIn(t); err != nil {
		t.Fatalf("sign-in after the refusals: %v", err)
	}
}

func TestTheClientSecretNeverReachesAnErrorOrALog(t *testing.T) {
	h := newHarness(t, "")
	// A misbehaving provider echoes the client's credentials in its error.
	h.idp.SetTokenError(`{"error":"invalid_grant","error_description":"bad client ` + testSecret + `"}`)
	_, err := h.signIn(t)
	if !errors.Is(err, oidcrp.ErrProvider) {
		t.Fatalf("Finish: %v, want ErrProvider", err)
	}
	var logged strings.Builder
	slog.New(slog.NewTextHandler(&logged, nil)).Error("sign-in failed", "err", err, "config", h.client.Config())
	_, _ = fmt.Fprintf(&logged, "%v %+v %#v", err, h.client.Config(), h.client.Config())
	if strings.Contains(logged.String(), testSecret) {
		t.Fatalf("the client secret leaked: %s", logged.String())
	}
}
