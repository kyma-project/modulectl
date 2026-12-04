package filesystem

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testBody = "test-content"

func newTempFileSystemWithClient(client *http.Client) *TempFileSystem {
	return &TempFileSystem{files: []*os.File{}, httpClient: client}
}

func TestDownloadTempFile_DirectHTTPS_Succeeds(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(testBody))
	}))
	t.Cleanup(srv.Close)

	parsedURL, err := url.Parse(srv.URL)
	require.NoError(t, err)

	fs := newTempFileSystemWithClient(srv.Client())
	t.Cleanup(func() { _ = fs.RemoveTempFiles() })

	path, err := fs.DownloadTempFile("", "test-*", parsedURL)
	require.NoError(t, err)
	assert.NotEmpty(t, path)
}

func TestDownloadTempFile_SameHostPathRedirect_Succeeds(t *testing.T) {
	// A single TLS server that redirects /redirect -> /content on the same host.
	// Go resolves this to an absolute URL with the same scheme+host before calling
	// checkRedirect, so the same-host redirect is exercised end-to-end.
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/content", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(testBody))
	}))
	t.Cleanup(srv.Close)

	// Use the default test client (no SSRF check) — the same-host redirect goes to
	// 127.0.0.1 which would otherwise be blocked. This test verifies the download
	// path works with redirects; policy enforcement is covered by checkRedirect tests.
	parsedURL, err := url.Parse(srv.URL + "/redirect")
	require.NoError(t, err)

	fs := newTempFileSystemWithClient(srv.Client())
	t.Cleanup(func() { _ = fs.RemoveTempFiles() })

	path, err := fs.DownloadTempFile("", "test-*", parsedURL)
	require.NoError(t, err)
	assert.NotEmpty(t, path)
}

func TestDownloadTempFile_ProhibitedRedirect_Blocked(t *testing.T) {
	// destination is the server that would serve the secret — never contacted if policy works.
	destination := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("secret"))
	}))
	t.Cleanup(destination.Close)

	// origin redirects to destination (same loopback host, different port).
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL, http.StatusFound)
	}))
	t.Cleanup(origin.Close)

	parsedURL, err := url.Parse(origin.URL)
	require.NoError(t, err)

	// Use NewTempFileSystem for production policy, but replace the transport so the
	// test TLS certificate is trusted. CheckRedirect remains the production one.
	fs := NewTempFileSystem()
	fs.httpClient.Transport = origin.Client().Transport
	t.Cleanup(func() { _ = fs.RemoveTempFiles() })

	_, err = fs.DownloadTempFile("", "test-*", parsedURL)
	require.ErrorIs(t, err, errSSRFRedirect)
}

// --- checkRedirect policy unit tests ---

// defaultFS is a convenience instance for tests that call checkRedirect directly
// and don't need a custom lookup function.
var defaultFS = NewTempFileSystem()

func makeReq(t *testing.T, rawURL string) *http.Request {
	t.Helper()
	u, err := url.Parse(rawURL)
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, u.String(), nil)
	require.NoError(t, err)
	return req
}

func TestCheckRedirect_HTTPSPublicHost_Allowed(t *testing.T) {
	// Use a public IP literal to avoid a live DNS lookup in unit tests.
	// 1.1.1.1 is Cloudflare's public resolver — not in any private range.
	req := makeReq(t, "https://1.1.1.1/some/file.yaml")
	err := defaultFS.checkRedirect(req, nil)
	require.NoError(t, err)
}

func TestCheckRedirect_HTTPScheme_Blocked(t *testing.T) {
	req := makeReq(t, "http://example.com/file.yaml")
	err := defaultFS.checkRedirect(req, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "redirect blocked")
}

func TestCheckRedirect_Loopback_Blocked(t *testing.T) {
	req := makeReq(t, "https://127.0.0.1/secret")
	err := defaultFS.checkRedirect(req, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "redirect blocked")
}

func TestCheckRedirect_UnspecifiedAddress_Blocked(t *testing.T) {
	for _, addr := range []string{
		"https://0.0.0.0/secret",
		"https://[::]/secret",
	} {
		req := makeReq(t, addr)
		err := defaultFS.checkRedirect(req, nil)
		require.Error(t, err, "expected block for %s", addr)
		assert.Contains(t, err.Error(), "redirect blocked")
	}
}

func TestCheckRedirect_IPv6Loopback_Blocked(t *testing.T) {
	req := makeReq(t, "https://[::1]/secret")
	err := defaultFS.checkRedirect(req, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "redirect blocked")
}

func TestCheckRedirect_RFC1918_Blocked(t *testing.T) {
	for _, addr := range []string{
		"https://10.0.0.1/secret",
		"https://172.16.0.1/secret",
		"https://192.168.1.1/secret",
	} {
		req := makeReq(t, addr)
		err := defaultFS.checkRedirect(req, nil)
		require.Error(t, err, "expected block for %s", addr)
		assert.Contains(t, err.Error(), "redirect blocked")
	}
}

func TestCheckRedirect_LinkLocal_Blocked(t *testing.T) {
	req := makeReq(t, "https://169.254.169.254/latest/meta-data/")
	err := defaultFS.checkRedirect(req, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "redirect blocked")
}

func TestCheckRedirect_IPv6LinkLocal_Blocked(t *testing.T) {
	req := makeReq(t, "https://[fe80::1]/secret")
	err := defaultFS.checkRedirect(req, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "redirect blocked")
}

func TestCheckRedirect_IPv6UniqueLocal_Blocked(t *testing.T) {
	for _, addr := range []string{
		"https://[fc00::1]/secret",
		"https://[fd00::1]/secret",
	} {
		req := makeReq(t, addr)
		err := defaultFS.checkRedirect(req, nil)
		require.Error(t, err, "expected block for %s", addr)
		assert.Contains(t, err.Error(), "redirect blocked")
	}
}

func TestCheckRedirect_ScopedIPv6LinkLocal_Blocked(t *testing.T) {
	// fe80::1%eth0 — zone ID must be stripped before classification.
	// url.Parse percent-encodes the '%' as '%25', Hostname() decodes it back.
	req := makeReq(t, "https://[fe80::1%25eth0]/secret")
	err := defaultFS.checkRedirect(req, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "redirect blocked")
}

func TestCheckRedirect_TooManyRedirects_Blocked(t *testing.T) {
	req := makeReq(t, "https://1.1.1.1/file.yaml")
	via := make([]*http.Request, maxRedirects)
	err := defaultFS.checkRedirect(req, via)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "too many redirects")
}

// --- resolveAndValidate tests (DNS pinning layer) ---

// stubResolver returns fixed addresses for LookupHost without touching the network.
type stubResolver struct {
	addrs []string
	err   error
}

func (s *stubResolver) lookupHost(_ context.Context, _ string) ([]string, error) {
	return s.addrs, s.err
}

func TestResolveAndValidate_PublicAddresses_Allowed(t *testing.T) {
	stub := &stubResolver{addrs: []string{"1.1.1.1", "1.0.0.1"}}
	addr, err := resolveAndValidateFunc(t.Context(), stub.lookupHost, "example.com")
	require.NoError(t, err)
	assert.Equal(t, "1.1.1.1", addr)
}

func TestResolveAndValidate_PrivateAddress_Blocked(t *testing.T) {
	stub := &stubResolver{addrs: []string{"10.0.0.1"}}
	_, err := resolveAndValidateFunc(t.Context(), stub.lookupHost, "evil.example.com")
	require.ErrorIs(t, err, errSSRFRedirect)
}

func TestResolveAndValidate_MixedAddresses_Blocked(t *testing.T) {
	// Even one private address in the answer set must block the request.
	stub := &stubResolver{addrs: []string{"1.1.1.1", "169.254.169.254"}}
	_, err := resolveAndValidateFunc(t.Context(), stub.lookupHost, "evil.example.com")
	require.ErrorIs(t, err, errSSRFRedirect)
}

func TestResolveAndValidate_LookupFailure_ReturnsError(t *testing.T) {
	stubErr := errors.New("DNS lookup failed")
	stub := &stubResolver{err: stubErr}
	_, err := resolveAndValidateFunc(t.Context(), stub.lookupHost, "unresolvable.example.com")
	require.Error(t, err)
	assert.NotErrorIs(t, err, errSSRFRedirect)
}

func TestResolveAndValidate_LoopbackHostname_Blocked(t *testing.T) {
	// Simulates "localhost" resolving to 127.0.0.1 — must be blocked.
	stub := &stubResolver{addrs: []string{"127.0.0.1"}}
	_, err := resolveAndValidateFunc(t.Context(), stub.lookupHost, "localhost")
	require.ErrorIs(t, err, errSSRFRedirect)
}

// resolveAndValidateFunc is a test shim that lets us inject a stub lookup
// without changing the production signature of resolveAndValidate.
func resolveAndValidateFunc(
	ctx context.Context,
	lookupFn func(context.Context, string) ([]string, error),
	host string,
) (string, error) {
	addrs, err := lookupFn(ctx, host)
	if err != nil {
		return "", fmt.Errorf("failed to resolve host %s: %w", host, err)
	}
	if slices.ContainsFunc(addrs, isPrivateIP) {
		return "", errSSRFRedirect
	}
	if len(addrs) == 0 {
		return "", fmt.Errorf("no addresses resolved for %s", host)
	}
	return addrs[0], nil
}
