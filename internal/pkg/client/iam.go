// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/hanzoai/runner/internal/pkg/custody"
)

// Tokens gives the IAM access token a runner presents, fresh for the moment of the
// call. The runner is its owner's: the token is a person's, narrowed to the `runner`
// scope, and what Hanzo Factory lets it do is serve the repositories of that owner.
type Tokens interface {
	Token(ctx context.Context) (string, error)
}

// leeway is how long before a token expires that a new one is asked for, so a token
// never lapses between being chosen and being read by Hanzo Factory.
const (
	leeway            = time.Minute
	iamAttemptTimeout = 20 * time.Second
	iamMaxAttempts    = 4 // initial attempt + 3 retries with 1s, 2s, 4s exponential backoff
	iamRetryBaseDelay = time.Second
)

// Account is the runner credential of one owner, a person or an organization, issued to
// that owner by Hanzo IAM. It is a file, which the runner exchanges at IAM for access
// tokens that last minutes (RFC 7523); IAM names the owner, so the runner never says whose
// it is and no secret of a shared application is held. The file is read at each exchange,
// because its owner replaces it before it expires.
type Account struct {
	issuer      string
	assertion   string // file path or inline JWT when inline is true
	inline      bool   // assertion holds a raw JWT rather than a file path
	audience    string
	private     bool // the file is its reader's alone: a host's broker, whose steps run as another user
	http        *http.Client
	maxAttempts int           // bounded retry attempts; defaults to iamMaxAttempts
	retryDelay  time.Duration // base exponential backoff delay (d, 2d, 4d); defaults to iamRetryBaseDelay

	mu      sync.Mutex
	token   string
	expires time.Time
	url     string // the token endpoint, found once in the issuer's discovery document
}

// isInlineJWT reports whether v looks like a compact JWS/JWT (header.payload.sig)
// rather than a filesystem path, enabling zero-Secret, zero-sidecar Native Hanzo IAM
// authentication inside ephemeral microVM runner pods.
func isInlineJWT(v string) bool {
	s := strings.TrimSpace(v)
	if s == "" || strings.ContainsAny(s, "/\\\n\r\t ") {
		return false
	}
	parts := strings.Split(s, ".")
	return len(parts) == 3 && parts[0] != "" && parts[1] != "" && parts[2] != ""
}

// AccountFromEnv reads the credential from HANZO_IAM_ISSUER and HANZO_IAM_ASSERTION (the
// file it is in), and the audience the token is asked for from HANZO_IAM_AUDIENCE: the
// Factory's own client id, hanzo-git, when unset.
func AccountFromEnv() (*Account, error) { return accountFromEnv(false) }

// HostAccountFromEnv is AccountFromEnv for a host's broker, whose steps run as the runner's user and
// must not read the credential: the file must be a plain file, not a link, owned by the user that reads
// it, with no permission for group or other. That is checked now, so a broker whose credential others can
// read does not start, and again at each exchange, so a file that is made readable later is not sent.
func HostAccountFromEnv() (*Account, error) { return accountFromEnv(true) }

func accountFromEnv(private bool) (*Account, error) {
	rawAssertion := strings.TrimSpace(os.Getenv("HANZO_IAM_ASSERTION"))
	rawIssuer := strings.TrimRight(strings.TrimSpace(os.Getenv("HANZO_IAM_ISSUER")), "/")
	inline := !private && isInlineJWT(rawAssertion)
	a := &Account{
		issuer:      rawIssuer,
		assertion:   rawAssertion,
		inline:      inline,
		audience:    os.Getenv("HANZO_IAM_AUDIENCE"),
		private:     private,
		maxAttempts: iamMaxAttempts,
		retryDelay:  iamRetryBaseDelay,
	}
	if a.audience == "" {
		a.audience = "hanzo-git"
	}
	for name, v := range map[string]string{"HANZO_IAM_ISSUER": a.issuer, "HANZO_IAM_ASSERTION": a.assertion} {
		if v == "" {
			return nil, fmt.Errorf("%s is not set: the runner signs in with its owner's Hanzo IAM runner credential", name)
		}
	}
	issuerURL, err := validateIAMURL("HANZO_IAM_ISSUER", a.issuer)
	if err != nil {
		return nil, err
	}
	httpClient, err := newIAMHTTPClient(issuerURL, os.Getenv("HANZO_IAM_ZAP_ADDR"), pqTLSPath)
	if err != nil {
		return nil, err
	}
	a.http = httpClient
	if inline {
		// Scrub from process env immediately once captured in memory so child
		// workflow step processes never inherit the runner's IAM assertion.
		_ = os.Unsetenv("HANZO_IAM_ASSERTION")
	}
	if private {
		if _, err := a.credential(); err != nil {
			return nil, err
		}
	}
	return a, nil
}

// credential returns the assertion JWT — directly from memory when inline, or
// read from disk (enforcing private custody when private is true).
func (a *Account) credential() ([]byte, error) {
	if a.inline {
		return []byte(a.assertion), nil
	}
	if !a.private {
		return os.ReadFile(a.assertion)
	}
	f, err := custody.Open(a.assertion)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, 1<<20))
}

// Token is the owner's access token, asked for again a minute before it expires.
func (a *Account) Token(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.token != "" && time.Until(a.expires) > leeway {
		return a.token, nil
	}
	endpoint, err := a.endpoint(ctx)
	if err != nil {
		return "", err
	}
	raw, err := a.credential()
	if err != nil {
		return "", fmt.Errorf("read the runner credential: %w", err)
	}
	form := url.Values{
		"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
		"assertion":  {strings.TrimSpace(string(raw))},
		"resource":   {a.audience},
		"scope":      {"runner"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var granted struct {
		Access  string `json:"access_token"`
		Expires int64  `json:"expires_in"`
	}
	if err := a.do(req, &granted); err != nil {
		return "", fmt.Errorf("sign in with the runner credential: %w", err)
	}
	if granted.Access == "" || granted.Expires <= 0 {
		return "", errors.New("the issuer granted no access token")
	}
	a.token, a.expires = granted.Access, time.Now().Add(time.Duration(granted.Expires)*time.Second)
	return a.token, nil
}

// endpoint finds the token endpoint in the issuer's discovery document, once.
// It tries RFC 8414 root discovery first and, when the issuer does not already
// end in /v1/iam, falls back to /v1/iam/.well-known/openid-configuration with
// the same strict issuer equality check.
func (a *Account) endpoint(ctx context.Context) (string, error) {
	if a.url != "" {
		return a.url, nil
	}
	candidates := []string{a.issuer + "/.well-known/openid-configuration"}
	if !strings.HasSuffix(a.issuer, "/v1/iam") {
		candidates = append(candidates, a.issuer+"/v1/iam/.well-known/openid-configuration")
	}
	var lastErr error
	for _, u := range candidates {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			lastErr = err
			continue
		}
		var found struct {
			Issuer string `json:"issuer"`
			Token  string `json:"token_endpoint"`
		}
		if err := a.do(req, &found); err != nil {
			// An address that did not answer is worth asking again, whatever the
			// other one refuses.
			if lastErr == nil || !Transient(lastErr) {
				lastErr = err
			}
			continue
		}
		if strings.TrimRight(found.Issuer, "/") != a.issuer || found.Token == "" {
			return "", fmt.Errorf("%s is not the issuer it says it is", a.issuer)
		}
		if _, err := validateIAMURL("token_endpoint", found.Token); err != nil {
			return "", fmt.Errorf("discover %s: %w", a.issuer, err)
		}
		a.url = found.Token
		return a.url, nil
	}
	return "", fmt.Errorf("discover %s: %w", a.issuer, lastErr)
}

// Refusal is an answer of the issuer's other than 200.
type Refusal struct {
	Code   int
	Status string
}

func (r *Refusal) Error() string { return r.Status }

func (a *Account) do(req *http.Request, into any) error {
	attempts := a.maxAttempts
	if attempts <= 0 {
		attempts = iamMaxAttempts
	}
	baseDelay := a.retryDelay
	if baseDelay <= 0 {
		baseDelay = iamRetryBaseDelay
	}
	ctx := req.Context()
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		attemptReq := req
		if attempt > 0 {
			if req.Body != nil && req.Body != http.NoBody && req.GetBody == nil {
				return lastErr
			}
			attemptReq = req.Clone(ctx)
			if req.GetBody != nil {
				body, err := req.GetBody()
				if err != nil {
					return err
				}
				attemptReq.Body = body
			}
		}
		err := a.doOnce(attemptReq, into)
		if err == nil {
			return nil
		}
		lastErr = err
		if ctx.Err() != nil || !Transient(err) || attempt+1 >= attempts {
			return err
		}
		wait := baseDelay << attempt
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
	}
	return lastErr
}

func (a *Account) doOnce(req *http.Request, into any) error {
	resp, err := a.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// A refusal is definitive even if reading its error body would time out.
	if resp.StatusCode != http.StatusOK {
		return &Refusal{Code: resp.StatusCode, Status: resp.Status}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	return json.Unmarshal(body, into)
}

// Brokered is the credential of a runner that holds none. A pod's runner runs the job and
// its steps, so the credential is held by a second container, the pod's broker
// (`runner broker`), which presents it on each call; what the runner sends is a
// placeholder the broker replaces.
type Brokered struct{}

// Token is the placeholder.
func (Brokered) Token(context.Context) (string, error) { return "brokered", nil }

// StaticToken presents an explicit bearer token from RUNNER_REGISTRATION_TOKEN.
type StaticToken string

// Token returns the explicit bearer token.
func (t StaticToken) Token(context.Context) (string, error) { return string(t), nil }

// RegistrationTokenFromEnv returns RUNNER_REGISTRATION_TOKEN when configured.
func RegistrationTokenFromEnv() string {
	return strings.TrimSpace(os.Getenv("RUNNER_REGISTRATION_TOKEN"))
}

// BrokerFromEnv is where the pod's broker is, from HANZO_RUNNER_BROKER, or empty when the
// runner holds its own credential.
func BrokerFromEnv() string { return strings.TrimRight(os.Getenv("HANZO_RUNNER_BROKER"), "/") }

// TokensFromEnv is how this runner signs in: through the pod's broker when
// HANZO_RUNNER_BROKER names one, otherwise via RUNNER_REGISTRATION_TOKEN or IAM AccountFromEnv.
func TokensFromEnv() (Tokens, error) {
	if BrokerFromEnv() != "" {
		for _, name := range []string{"HANZO_IAM_ASSERTION", "HANZO_IAM_ISSUER", "RUNNER_REGISTRATION_TOKEN"} {
			if os.Getenv(name) != "" {
				return nil, fmt.Errorf("%s is set beside HANZO_RUNNER_BROKER: the container that runs the job holds no credential", name)
			}
		}
		return Brokered{}, nil
	}
	if tok := RegistrationTokenFromEnv(); tok != "" {
		return StaticToken(tok), nil
	}
	return AccountFromEnv()
}
