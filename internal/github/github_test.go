package github

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func testKey(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	b := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)})
	return k, string(b)
}

type fakeGitHub struct {
	// shift drops the first repository after the first page is served, as a removal while listing does.
	shift    bool
	served   atomic.Int32
	t        *testing.T
	key      *rsa.PrivateKey
	repos    []Repository
	policies map[string]string
	tokens   atomic.Int32

	metadataTokens atomic.Int32
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/app/installations/42/access_tokens":
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		claims := &jwt.RegisteredClaims{}
		if _, err := jwt.ParseWithClaims(tok, claims, func(*jwt.Token) (any, error) { return &f.key.PublicKey, nil }, jwt.WithValidMethods([]string{"RS256"}), jwt.WithoutClaimsValidation()); !ok || err != nil || claims.Issuer != "Iv23test" {
			http.Error(w, "bad JWT", http.StatusUnauthorized)
			return
		}
		b, _ := io.ReadAll(r.Body)
		var req struct {
			Permissions map[string]string `json:"permissions"`
		}
		if err := json.Unmarshal(b, &req); err != nil {
			f.t.Errorf("token request %s: %v", b, err)
		}
		if len(req.Permissions) == 1 && req.Permissions["metadata"] == "read" {
			n := f.metadataTokens.Add(1)
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintf(w, `{"token":"meta-%d","expires_at":%q}`, n, time.Now().Add(time.Hour).Format(time.RFC3339))
			return
		}
		if len(req.Permissions) != 2 || req.Permissions["administration"] != "read" || req.Permissions["metadata"] != "read" {
			f.t.Errorf("token request asks for %s, want administration and metadata read", b)
		}
		n := f.tokens.Add(1)
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"token":"tok-%d","expires_at":%q}`, n, time.Now().Add(time.Hour).Format(time.RFC3339))
		return
	}
	if !strings.HasPrefix(r.Header.Get("Authorization"), "token tok-") {
		http.Error(w, "no token", http.StatusUnauthorized)
		return
	}
	switch {
	case r.URL.Path == "/installation/repositories":
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		per, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
		if f.shift && f.served.Add(1) == 2 {
			f.repos = f.repos[1:]
		}
		lo := min((page-1)*per, len(f.repos))
		hi := min(lo+per, len(f.repos))
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(f.repos), "repositories": f.repos[lo:hi]})
	case strings.HasSuffix(r.URL.Path, "/actions/permissions/fork-pr-contributor-approval"):
		repo := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/repos/"), "/actions/permissions/fork-pr-contributor-approval")
		p, ok := f.policies[repo]
		if !ok {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		fmt.Fprintf(w, `{"approval_policy":%q}`, p)
	default:
		http.NotFound(w, r)
	}
}

func newTestApp(t *testing.T, f *fakeGitHub) *App {
	t.Helper()
	k, p := testKey(t)
	f.t, f.key = t, k
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	a, err := NewApp("Iv23test", 42, p, srv.URL, "pumi/test")
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestRepositoriesAllPages(t *testing.T) {
	f := &fakeGitHub{}
	for i := range 250 {
		f.repos = append(f.repos, Repository{FullName: fmt.Sprintf("o/r%d", i), Private: i%2 == 0})
	}
	a := newTestApp(t, f)
	got, err := a.Repositories(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 250 || got[0].FullName != "o/r0" || !got[0].Private || got[249].FullName != "o/r249" {
		t.Fatalf("got %d repositories: first %+v", len(got), got[0])
	}
	if n := f.tokens.Load(); n != 1 {
		t.Fatalf("made %d installation tokens for one listing, want 1 (kept until it expires)", n)
	}
}

func TestForkPRContributorApproval(t *testing.T) {
	f := &fakeGitHub{policies: map[string]string{"o/pub": ApprovalAllExternalContributors}}
	a := newTestApp(t, f)
	got, err := a.ForkPRContributorApproval(context.Background(), "o/pub")
	if err != nil || got != ApprovalAllExternalContributors {
		t.Fatalf("got %q, %v", got, err)
	}
	_, err = a.ForkPRContributorApproval(context.Background(), "o/missing")
	var se *StatusError
	if !errors.As(err, &se) || se.StatusCode != http.StatusNotFound {
		t.Fatalf("err = %v, want a 404 StatusError", err)
	}
}

func TestTokenRenewedBeforeExpiry(t *testing.T) {
	f := &fakeGitHub{}
	a := newTestApp(t, f)
	ctx := context.Background()
	if _, err := a.Repositories(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	a.now = func() time.Time { return now.Add(56 * time.Minute) } // within tokenMargin of the hour the token lasts
	if _, err := a.Repositories(ctx); err != nil {
		t.Fatal(err)
	}
	if n := f.tokens.Load(); n != 2 {
		t.Fatalf("made %d tokens, want 2", n)
	}
}

func TestNewAppRejectsBadKey(t *testing.T) {
	if _, err := NewApp("Iv23test", 42, "-----BEGIN RSA PRIVATE KEY-----\nabc\n-----END RSA PRIVATE KEY-----\n", "", ""); err == nil {
		t.Fatal("no error for a broken key")
	}
}

func TestRepositoriesChangedWhileListing(t *testing.T) {
	f := &fakeGitHub{shift: true}
	for i := range 150 {
		f.repos = append(f.repos, Repository{FullName: fmt.Sprintf("o/r%03d", i)})
	}
	a := newTestApp(t, f)
	if got, err := a.Repositories(context.Background()); err == nil {
		t.Fatalf("no error for a listing that skipped a repository: got %d", len(got))
	}
}

func TestReady(t *testing.T) {
	_, p := testKey(t)
	var status atomic.Int32
	status.Store(http.StatusCreated)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c := int(status.Load()); c != http.StatusCreated {
			http.Error(w, "nope", c)
			return
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"token":"t","expires_at":%q}`, time.Now().Add(time.Hour).Format(time.RFC3339))
	}))
	defer srv.Close()

	a, err := NewApp("Iv23test", 42, p, srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	status.Store(http.StatusUnauthorized)
	if err := a.Ready(context.Background()); !Permanent(err) {
		t.Fatalf("401: err = %v, want a permanent error", err)
	}
	status.Store(http.StatusServiceUnavailable)
	if err := a.Ready(context.Background()); err == nil || Permanent(err) {
		t.Fatalf("503: err = %v, want an error to try again", err)
	}
	status.Store(http.StatusCreated)
	if err := a.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}

	// A server that cannot be reached is not permanent.
	srv.Close()
	b, err := NewApp("Iv23test", 42, p, srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Ready(context.Background()); err == nil || Permanent(err) {
		t.Fatalf("closed server: err = %v, want an error to try again", err)
	}
}

func TestPermanent(t *testing.T) {
	for code, want := range map[int]bool{400: true, 401: true, 403: true, 404: true, 422: true, 408: false, 429: false, 500: false, 502: false, 503: false} {
		err := fmt.Errorf("installation token: %w", &StatusError{StatusCode: code})
		if got := Permanent(err); got != want {
			t.Errorf("Permanent(%d) = %v, want %v", code, got, want)
		}
	}
	for _, se := range []*StatusError{
		{StatusCode: 403, Body: `{"message":"You have exceeded a secondary rate limit. Please wait a few minutes before you try again."}`},
		{StatusCode: 403, Body: `{"message":"API rate limit exceeded for installation ID 1."}`},
		{StatusCode: 401, Body: `{"message":"'Issued at' claim ('iat') must be an Integer representing a time in the past."}`},
		{StatusCode: 401, Body: `{"message":"'Expiration time' claim ('exp') is too far in the future"}`},
	} {
		if Permanent(se) {
			t.Errorf("Permanent(%d %s) = true, want false", se.StatusCode, se.Body)
		}
	}
	if !Permanent(&StatusError{StatusCode: 401, Body: `{"message":"A JSON web token could not be decoded"}`}) {
		t.Error("a JWT that cannot be decoded is not permanent")
	}
	if Permanent(errors.New("dial tcp: lookup api.github.com: server misbehaving")) || Permanent(nil) {
		t.Error("an error without a status is permanent")
	}
}

func TestMetadataToken(t *testing.T) {
	f := &fakeGitHub{}
	a := newTestApp(t, f)
	ctx := context.Background()
	for range 2 {
		tok, err := a.MetadataToken(ctx)
		if err != nil || tok != "meta-1" {
			t.Fatalf("token %q, %v", tok, err)
		}
	}
	if n := f.metadataTokens.Load(); n != 1 {
		t.Fatalf("made %d metadata tokens, want 1 (kept until it expires)", n)
	}
	// The token of the reads is a different one.
	if _, err := a.Repositories(ctx); err != nil {
		t.Fatal(err)
	}
	if n := f.tokens.Load(); n != 1 {
		t.Fatalf("made %d read tokens, want 1", n)
	}
}
