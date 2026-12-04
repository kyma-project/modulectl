package filesystem

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
)

const (
	httpGetTimeout = 20 * time.Second
	maxRedirects   = 10
)

var (
	errBadHTTPStatus    = errors.New("bad http status")
	errSSRFRedirect     = errors.New("redirect blocked: destination is a private or non-https address")
	errTooManyRedirects = errors.New("redirect blocked: too many redirects")
)

func privateRanges() []*net.IPNet {
	cidrs := []string{
		"0.0.0.0/32",     // unspecified IPv4 — connects to loopback on Linux
		"127.0.0.0/8",    // loopback
		"::/128",         // unspecified IPv6 — connects to loopback on Linux
		"::1/128",        // IPv6 loopback
		"10.0.0.0/8",     // RFC1918
		"172.16.0.0/12",  // RFC1918
		"192.168.0.0/16", // RFC1918
		"169.254.0.0/16", // link-local / cloud metadata
		"fe80::/10",      // IPv6 link-local
		"fc00::/7",       // IPv6 unique-local (fc00::/7 covers fc00:: and fd00::)
	}
	ranges := make([]*net.IPNet, 0, len(cidrs))
	for _, cidr := range cidrs {
		_, ipNet, _ := net.ParseCIDR(cidr)
		ranges = append(ranges, ipNet)
	}
	return ranges
}

func isPrivateIP(host string) bool {
	// Strip zone identifier from scoped IPv6 literals (e.g. "fe80::1%eth0") so
	// net.ParseIP can classify them; zone IDs are not part of the routable address.
	if i := strings.IndexByte(host, '%'); i != -1 {
		host = host[:i]
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return slices.ContainsFunc(privateRanges(), func(r *net.IPNet) bool {
		return r.Contains(ip)
	})
}

type hostResolver interface {
	LookupHost(ctx context.Context, host string) ([]string, error)
}

// resolveAndValidate resolves host, checks every returned IP against the private
// ranges, and returns the first address suitable for dialing. When called from
// DialContext it also pins the connection — the same resolved IP is used to dial,
// closing the DNS-rebinding window.
func resolveAndValidate(ctx context.Context, resolver hostResolver, host string) (string, error) {
	addrs, err := resolver.LookupHost(ctx, host)
	if err != nil {
		return "", fmt.Errorf("failed to resolve host %s: %w", host, err)
	}
	if slices.ContainsFunc(addrs, isPrivateIP) {
		return "", errSSRFRedirect
	}
	if len(addrs) == 0 {
		return "", fmt.Errorf("no addresses resolved for %s", host) //nolint:err113 // one-off diagnostic error
	}
	return addrs[0], nil
}

type TempFileSystem struct {
	files      []*os.File
	httpClient *http.Client
}

func NewTempFileSystem() *TempFileSystem {
	return newTempFileSystemWithDialer(&net.Resolver{PreferGo: true})
}

// newTempFileSystemWithDialer wires up an HTTP client whose DialContext resolves
// hostnames using resolver, validates every IP, and pins the connection to the
// validated address — closing the DNS-rebinding window for direct connections.
//
// # Proxy environments
//
// modulectl only fetches HTTPS URLs (enforced upstream in the module-config reader
// and in checkRedirect). HTTPS traffic through a proxy always uses the HTTP CONNECT
// method: the client asks the proxy to open a raw TCP tunnel to the target host,
// then performs the TLS handshake through that tunnel. A non-CONNECT ("plain HTTP")
// proxy cannot be used for HTTPS at all — it would have to terminate TLS to inspect
// or rewrite the request, which still requires CONNECT to establish the tunnel first.
//
// Because CONNECT proxies are pure TCP tunnels, all HTTP traffic — including redirect
// responses — flows through the tunnel directly to this client. checkRedirect and
// DialContext therefore see every redirect regardless of whether a proxy is in use:
//
//   - checkRedirect fires before any new connection is opened, blocking non-HTTPS
//     redirects and redirects to private IP literals.
//   - For a redirect to a new host, Go opens a fresh CONNECT tunnel to that host;
//     DialContext then resolves the hostname, validates all returned IPs, and pins
//     the connection — the proxy is involved only as a TCP forwarder and has no
//     influence over which IP is validated or dialed inside the tunnel.
//
// DNS-rebinding protection therefore holds in proxied environments just as well as
// in direct ones.
func newTempFileSystemWithDialer(resolver hostResolver) *TempFileSystem {
	tfs := &TempFileSystem{
		files: []*os.File{},
	}
	dialer := &net.Dialer{}
	//nolint:forcetypeassert // http.DefaultTransport is always *http.Transport
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("invalid address %s: %w", addr, err)
		}
		// Skip resolution for IP literals — checkRedirect already validated them.
		if net.ParseIP(host) == nil {
			resolved, resolveErr := resolveAndValidate(ctx, resolver, host)
			if resolveErr != nil {
				return nil, resolveErr
			}
			addr = net.JoinHostPort(resolved, port)
		}
		return dialer.DialContext(ctx, network, addr)
	}
	tfs.httpClient = &http.Client{
		Timeout:       httpGetTimeout,
		CheckRedirect: tfs.checkRedirect,
		Transport:     transport,
	}
	return tfs
}

func (fs *TempFileSystem) DownloadTempFile(dir, pattern string, url *url.URL) (string, error) {
	bytes, err := fs.getBytesFromURL(url)
	if err != nil {
		return "", fmt.Errorf("failed to download file from %s: %w", url, err)
	}

	tmpFile, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", fmt.Errorf("failed to create temp file with pattern %s: %w", pattern, err)
	}
	defer tmpFile.Close()
	fs.files = append(fs.files, tmpFile)
	if _, err := tmpFile.Write(bytes); err != nil {
		return "", fmt.Errorf("failed to write to temp file %s: %w", tmpFile.Name(), err)
	}
	return tmpFile.Name(), nil
}

// FileExists checks if a file exists at the given filePath and is a regular file.
func (fs *TempFileSystem) FileExists(filePath string) (bool, error) {
	info, err := os.Stat(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil // File does not exist
		}
		return false, fmt.Errorf("failed to stat file %s: %w", filePath, err)
	}
	return info.Mode().IsRegular(), nil
}

func (fs *TempFileSystem) RemoveTempFiles() []error {
	var errs []error
	for _, file := range fs.files {
		err := os.Remove(file.Name())
		if err != nil {
			errs = append(errs, err)
		}
	}
	fs.files = []*os.File{}
	return errs
}

func (fs *TempFileSystem) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return errTooManyRedirects
	}
	// Relative redirects have no host — the client resolves them against the original
	// (already-validated) host, so they cannot change scheme or destination.
	if !req.URL.IsAbs() {
		return nil
	}
	if req.URL.Scheme != "https" {
		return errSSRFRedirect
	}
	host := req.URL.Hostname()
	// Block private IP literals unconditionally. Hostname-based redirects are
	// validated by DialContext (direct) or by the egress proxy (proxied path).
	if isPrivateIP(host) {
		return errSSRFRedirect
	}
	return nil
}

func (fs *TempFileSystem) getBytesFromURL(url *url.URL) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), httpGetTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create HTTP GET request for %s: %w", url, err)
	}

	resp, err := fs.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("HTTP GET request failed for %s: %w", url, err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			err = fmt.Errorf("failed to close response body: %w", closeErr)
		}
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf(
			"received status code %d for GET request to %s: %w",
			resp.StatusCode,
			url,
			errBadHTTPStatus,
		)
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body from %s: %w", url, err)
	}

	return data, nil
}
