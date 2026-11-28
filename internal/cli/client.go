package cli

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"os"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/version"
)

// maxResponseBytes caps how much of a hub response hubctl reads.
const maxResponseBytes = 16 << 20

// Client is a typed client for the hub's /api/v1 (spec 09 §7, doc 10 §11).
type Client struct {
	base  string // hub URL without a trailing slash
	token string // bearer API token; empty for the public auth routes
	http  *http.Client
}

// HubError is an error answer from the hub: its HTTP status and APIError body.
type HubError struct {
	Status     int
	Code       string
	Message    string
	RetryAfter string // Retry-After header of a 429
}

func (e *HubError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	switch e.Code {
	case api.CodeRateLimited:
		wait := "a minute"
		if e.RetryAfter != "" {
			wait = e.RetryAfter + " seconds"
		}
		return "too many attempts: the hub is rate limiting you; try again in " + wait
	case api.CodeUnauthenticated:
		return msg + " (your token is missing, expired or revoked: run hubctl login)"
	case api.CodePasswordChangeRequired:
		return msg + " (run hubctl user passwd, or change it in the portal)"
	}
	if e.Code != "" {
		return fmt.Sprintf("%s (HTTP %d, %s)", msg, e.Status, e.Code)
	}
	return fmt.Sprintf("%s (HTTP %d)", msg, e.Status)
}

// isHubCode reports whether err is a HubError with the given code.
func isHubCode(err error, code string) bool {
	var he *HubError
	return errors.As(err, &he) && he.Code == code
}

// isHubStatus reports whether err is a HubError with the given HTTP status.
func isHubStatus(err error, status int) bool {
	var he *HubError
	return errors.As(err, &he) && he.Status == status
}

// connection is how hubctl reaches a hub: its URL, the extra CA and the proxy.
type connection struct {
	hub      string
	caFile   string
	proxyURL string
	getenv   func(string) string
}

// httpClient builds an HTTP client that verifies the hub's certificate
// against the system roots plus caFile (never skipping verification, doc 11
// §2.5) and uses proxyURL, or else the HTTPS_PROXY / ALL_PROXY environment.
func (c connection) httpClient(jar http.CookieJar) (*http.Client, error) {
	roots, err := x509.SystemCertPool()
	if err != nil || roots == nil {
		roots = x509.NewCertPool()
	}
	if c.caFile != "" {
		pem, err := os.ReadFile(c.caFile)
		if err != nil {
			return nil, fmt.Errorf("read --ca-file: %w", err)
		}
		if !roots.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("--ca-file %s contains no PEM certificates", c.caFile)
		}
	}
	proxy, err := proxyFunc(c.proxyURL, c.getenv)
	if err != nil {
		return nil, err
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = proxy
	tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
	return &http.Client{
		Transport: tr,
		Jar:       jar,
		Timeout:   60 * time.Second,
		// A redirect means --hub is wrong (e.g. it points at the portal's
		// login page); following it could send the token elsewhere.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

// newClient returns a client for c with the given bearer token (may be empty).
func (c connection) newClient(token string) (*Client, error) {
	hc, err := c.httpClient(nil)
	if err != nil {
		return nil, err
	}
	return &Client{base: c.hub, token: token, http: hc}, nil
}

// newSessionClient returns a client that keeps the hub's session cookie in
// memory and sends no bearer token, for the session-only routes.
func (c connection) newSessionClient() (*Client, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, fmt.Errorf("create cookie jar: %w", err)
	}
	hc, err := c.httpClient(jar)
	if err != nil {
		return nil, err
	}
	return &Client{base: c.hub, http: hc}, nil
}

// get, post, patch and del call the hub; out may be nil.
func (c *Client) get(ctx context.Context, path string, out any) error {
	return c.do(ctx, http.MethodGet, path, nil, out, nil)
}

func (c *Client) post(ctx context.Context, path string, in, out any) error {
	return c.do(ctx, http.MethodPost, path, in, out, nil)
}

func (c *Client) patch(ctx context.Context, path string, in, out any) error {
	return c.do(ctx, http.MethodPatch, path, in, out, nil)
}

func (c *Client) del(ctx context.Context, path string) error {
	return c.do(ctx, http.MethodDelete, path, nil, nil, nil)
}

func (c *Client) do(ctx context.Context, method, path string, in, out any, header http.Header) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "hubctl/"+version.Version)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	for k, v := range header {
		req.Header[k] = v
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return transportError(c.base, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return fmt.Errorf("the hub at %s answered with a redirect to %q: check --hub (it must be the hub's public URL)",
			c.base, resp.Header.Get("Location"))
	}
	if resp.StatusCode >= 400 {
		return decodeHubError(resp)
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes))
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(out); err != nil {
		return fmt.Errorf("decode hub response to %s %s: %w", method, path, err)
	}
	return nil
}

// decodeHubError turns an error response into a HubError. Bodies that are not
// an APIError (e.g. a gateway error page) are not echoed.
func decodeHubError(resp *http.Response) error {
	he := &HubError{Status: resp.StatusCode, RetryAfter: resp.Header.Get("Retry-After")}
	var body api.APIError
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if json.Unmarshal(b, &body) == nil {
		he.Code, he.Message = body.Code, body.Error
	}
	return he
}

// transportError explains connection failures, above all an untrusted
// certificate: the fix is --ca-file, never skipping verification.
func transportError(hub string, err error) error {
	var hostErr x509.HostnameError
	if errors.As(err, &hostErr) {
		return fmt.Errorf("the hub's TLS certificate is not valid for this address (%w): use the hub's public URL with --hub", err)
	}
	var unknown x509.UnknownAuthorityError
	var verify *tls.CertificateVerificationError
	var invalid x509.CertificateInvalidError
	if errors.As(err, &unknown) || errors.As(err, &verify) || errors.As(err, &invalid) {
		return fmt.Errorf("cannot verify the TLS certificate of %s (%w): if the hub uses a private CA, "+
			"pass its CA certificate with --ca-file <ca.pem> (or set HUB_CA_FILE); hubctl never skips certificate verification", hub, err)
	}
	return fmt.Errorf("cannot reach the hub at %s: %w", hub, err)
}
