// Package github calls the parts of the GitHub REST API that the scaleset client does not cover, as the installation of
// a GitHub App.
package github

import (
	"bytes"
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	DefaultBaseURL = "https://api.github.com"
	apiVersion     = "2022-11-28"
	perPage        = 100
	// maxPages bounds the listing (10,000 repositories), so that a server that never ends the pages cannot loop it.
	maxPages = 100
	// tokenMargin is how long before it expires an installation token is replaced.
	tokenMargin = 5 * time.Minute
)

// The approval policies of workflows from pull requests of forks.
const (
	ApprovalAllExternalContributors = "all_external_contributors"
)

// Repository is a repository the installation can reach.
type Repository struct {
	FullName string `json:"full_name"`
	Private  bool   `json:"private"`
	Fork     bool   `json:"fork"`
	Archived bool   `json:"archived"`
	Disabled bool   `json:"disabled"`
}

// StatusError is a response with a status other than the one expected.
type StatusError struct {
	Method, Path string
	StatusCode   int
	Body         string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s %s: %d %s", e.Method, e.Path, e.StatusCode, e.Body)
}

// App is an installation of a GitHub App. It is safe for concurrent use.
type App struct {
	clientID       string
	installationID int64
	key            *rsa.PrivateKey
	baseURL        string
	http           *http.Client
	userAgent      string
	now            func() time.Time

	mu       sync.Mutex
	read     cachedToken
	metadata cachedToken
}

type cachedToken struct {
	token   string
	expires time.Time
}

// The permissions pumi asks the tokens of the installation for.
var (
	// readPermissions are what pumi reads with the API; the scaleset client gets tokens of its own for the rest.
	readPermissions = []byte(`{"permissions":{"administration":"read","metadata":"read"}}`)
	// metadataPermissions are the least a token can have, for a command that wants a token but reads public data.
	metadataPermissions = []byte(`{"permissions":{"metadata":"read"}}`)
)

// NewApp returns the installation installationID of the App clientID, with the PEM private key of the App.
// baseURL is DefaultBaseURL unless a test serves the API.
func NewApp(clientID string, installationID int64, pemKey, baseURL, userAgent string) (*App, error) {
	key, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(pemKey))
	if err != nil {
		return nil, fmt.Errorf("parse the App's private key: %w", err)
	}
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	return &App{
		clientID: clientID, installationID: installationID, key: key,
		baseURL:   strings.TrimSuffix(baseURL, "/"),
		http:      &http.Client{Timeout: 30 * time.Second},
		userAgent: userAgent,
		now:       time.Now,
	}, nil
}

func (a *App) jwt() (string, error) {
	iat := a.now().Add(-time.Minute)
	return jwt.NewWithClaims(jwt.SigningMethodRS256, &jwt.RegisteredClaims{
		IssuedAt:  jwt.NewNumericDate(iat),
		ExpiresAt: jwt.NewNumericDate(iat.Add(9 * time.Minute)),
		Issuer:    a.clientID,
	}).SignedString(a.key)
}

// installationToken returns a token of the installation, limited to reading. It is kept until shortly before it expires.
func (a *App) installationToken(ctx context.Context) (string, error) {
	return a.cachedToken(ctx, &a.read, readPermissions)
}

// MetadataToken returns a token of the installation with the metadata permission only, which reads nothing beyond
// public data. It is for gh, which refuses to run without a token. It is kept until shortly before it expires.
func (a *App) MetadataToken(ctx context.Context) (string, error) {
	return a.cachedToken(ctx, &a.metadata, metadataPermissions)
}

func (a *App) cachedToken(ctx context.Context, c *cachedToken, permissions []byte) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if c.token != "" && a.now().Add(tokenMargin).Before(c.expires) {
		return c.token, nil
	}
	j, err := a.jwt()
	if err != nil {
		return "", fmt.Errorf("sign the App's JWT: %w", err)
	}
	var out struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	path := fmt.Sprintf("/app/installations/%d/access_tokens", a.installationID)
	if _, err := a.do(ctx, http.MethodPost, path, "Bearer "+j, permissions, http.StatusCreated, &out); err != nil {
		return "", fmt.Errorf("installation token: %w", err)
	}
	if out.Token == "" {
		return "", errors.New("installation token: empty token in the response")
	}
	c.token, c.expires = out.Token, out.ExpiresAt
	return c.token, nil
}

func (a *App) get(ctx context.Context, path string, v any) error {
	tok, err := a.installationToken(ctx)
	if err != nil {
		return err
	}
	_, err = a.do(ctx, http.MethodGet, path, "token "+tok, nil, http.StatusOK, v)
	return err
}

func (a *App) do(ctx context.Context, method, path, auth string, body []byte, want int, v any) (*http.Response, error) {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.baseURL+path, r)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	req.Header.Set("Authorization", auth)
	if a.userAgent != "" {
		req.Header.Set("User-Agent", a.userAgent)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return resp, fmt.Errorf("%s %s: read the response: %w", method, path, err)
	}
	if resp.StatusCode != want {
		const max = 200
		s := strings.TrimSpace(string(b))
		if len(s) > max {
			s = s[:max] + "..."
		}
		return resp, &StatusError{Method: method, Path: path, StatusCode: resp.StatusCode, Body: s}
	}
	if err := json.Unmarshal(b, v); err != nil {
		return resp, fmt.Errorf("%s %s: decode the response: %w", method, path, err)
	}
	return resp, nil
}

// Repositories returns every repository the installation can reach (GET /installation/repositories, all pages).
// The pages are numbered, so a repository added or removed while they are read shifts them: a listing whose count does
// not match total_count is an error, so that a caller does not take a repository it skipped for one removed.
func (a *App) Repositories(ctx context.Context) ([]Repository, error) {
	var all []Repository
	seen := map[string]bool{}
	total := -1
	for page := 1; page <= maxPages; page++ {
		var out struct {
			TotalCount   int          `json:"total_count"`
			Repositories []Repository `json:"repositories"`
		}
		q := url.Values{"per_page": {fmt.Sprint(perPage)}, "page": {fmt.Sprint(page)}}
		if err := a.get(ctx, "/installation/repositories?"+q.Encode(), &out); err != nil {
			return nil, fmt.Errorf("list the installation's repositories: %w", err)
		}
		if total >= 0 && out.TotalCount != total {
			return nil, fmt.Errorf("list the installation's repositories: the total changed from %d to %d while listing", total, out.TotalCount)
		}
		total = out.TotalCount
		for _, r := range out.Repositories {
			k := strings.ToLower(r.FullName)
			if !seen[k] {
				seen[k] = true
				all = append(all, r)
			}
		}
		if len(out.Repositories) < perPage || len(all) >= total {
			if len(all) != total {
				return nil, fmt.Errorf("list the installation's repositories: got %d of total_count %d (changed while listing?)", len(all), total)
			}
			return all, nil
		}
	}
	return nil, fmt.Errorf("list the installation's repositories: more than %d pages", maxPages)
}

// ForkPRContributorApproval returns the policy of approving workflows from pull requests of forks of repository
// (owner/name), such as ApprovalAllExternalContributors.
func (a *App) ForkPRContributorApproval(ctx context.Context, repository string) (string, error) {
	owner, name, ok := strings.Cut(repository, "/")
	if !ok {
		return "", fmt.Errorf("repository must be owner/name: %q", repository)
	}
	var out struct {
		ApprovalPolicy string `json:"approval_policy"`
	}
	path := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name) + "/actions/permissions/fork-pr-contributor-approval"
	if err := a.get(ctx, path, &out); err != nil {
		return "", fmt.Errorf("fork pull request approval policy of %s: %w", repository, err)
	}
	if out.ApprovalPolicy == "" {
		return "", fmt.Errorf("fork pull request approval policy of %s: empty in the response", repository)
	}
	return out.ApprovalPolicy, nil
}

// Ready gets an installation token: it fails until the API can be reached, and when the App cannot authenticate.
func (a *App) Ready(ctx context.Context) error {
	_, err := a.installationToken(ctx)
	return err
}

// Permanent reports whether err is an answer of the API that trying again does not change, such as a failure to
// authenticate (401) or an installation that is not found (404). Errors that reaching the API or waiting may cure are
// not: a failed name lookup or connection, a timeout, a rate limit (429, or 403 that says so), a server error, and a
// JWT refused for its time claims, as while the clock of a host that just booted is not yet synchronized.
func Permanent(err error) bool {
	var se *StatusError
	if !errors.As(err, &se) {
		return false
	}
	body := strings.ToLower(se.Body)
	switch se.StatusCode {
	case http.StatusRequestTimeout, http.StatusTooManyRequests:
		return false
	case http.StatusForbidden:
		if strings.Contains(body, "rate limit") {
			return false
		}
	case http.StatusUnauthorized:
		// GitHub names the claim: "'Issued at' claim ('iat') must be ...", "'Expiration time' claim ('exp') is ...".
		if strings.Contains(body, "('iat')") || strings.Contains(body, "('exp')") {
			return false
		}
	}
	return se.StatusCode >= 400 && se.StatusCode < 500
}
