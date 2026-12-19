package webvh

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"golang.org/x/net/idna"

	"github.com/ic3software/vtafarm-api/internal/didresolver"
)

const (
	DefaultMaxResponseBytes = 1 << 20
	DefaultTimeout          = 5 * time.Second
)

type httpClient interface {
	Do(*http.Request) (*http.Response, error)
}

// Resolver fetches and cryptographically validates a did:webvh v1.0 history
// before selecting the exact authentication key named by kid.
type Resolver struct {
	client           httpClient
	lookupIP         func(context.Context, string) ([]net.IPAddr, error)
	maxResponseBytes int64
	now              func() time.Time
	clockSkew        time.Duration
}

// NewResolver constructs a resolver with normal TLS verification, no
// redirects, public-address-only dialing, and bounded response/time limits.
func NewResolver(timeout time.Duration) *Resolver {
	return NewResolverWithIPLookup(timeout, net.DefaultResolver.LookupIPAddr)
}

// NewResolverWithIPLookup constructs a resolver using lookup for both the
// public-address check and the outbound connection. Callers that already use
// propagation-aware DNS can avoid a stale host-level negative cache without
// weakening the resolver's public-address restriction.
func NewResolverWithIPLookup(timeout time.Duration, lookup func(context.Context, string) ([]net.IPAddr, error)) *Resolver {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	if lookup == nil {
		lookup = net.DefaultResolver.LookupIPAddr
	}
	return &Resolver{
		client:           NewPublicHTTPClient(timeout, lookup),
		lookupIP:         lookup,
		maxResponseBytes: DefaultMaxResponseBytes,
		now:              time.Now,
		clockSkew:        didresolver.DefaultClockSkew,
	}
}

// NewPublicHTTPClient validates the resolved peer at dial time and verifies TLS against the original hostname.
func NewPublicHTTPClient(timeout time.Duration, lookup func(context.Context, string) ([]net.IPAddr, error)) *http.Client {
	dialer := &net.Dialer{Timeout: timeout}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		addresses, err := lookup(ctx, host)
		if err != nil {
			return nil, err
		}
		for _, resolved := range addresses {
			if !IsPublicAddress(resolved.IP) {
				continue
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(resolved.IP.String(), port))
		}
		return nil, errors.New("host has no public IP address")
	}

	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (r *Resolver) ResolveAuthenticationKey(ctx context.Context, did, kid string) (ed25519.PublicKey, error) {
	document, err := r.ResolveDocument(ctx, did)
	if err != nil {
		return nil, err
	}
	return didresolver.AuthenticationKeyFromDocument(document, did, kid)
}

// ResolveDID checks that a public DID log is reachable and cryptographically valid.
func (r *Resolver) ResolveDID(ctx context.Context, did string) error {
	_, err := r.ResolveDocument(ctx, did)
	return err
}

// HostingBaseURL derives the public hosting origin from a daemon's root DID.
// A path-scoped daemon DID cannot unambiguously name the base for child DIDs.
func HostingBaseURL(did string) (string, error) {
	logURL, _, err := resolutionURL(did)
	if err != nil {
		return "", err
	}
	if logURL.Path != "/.well-known/did.jsonl" {
		return "", errors.New("DID hosting DID must identify the host root")
	}
	return "https://" + logURL.Host, nil
}

// ResolveDocument returns the current DID document only after validating the
// complete did:webvh history.
func (r *Resolver) ResolveDocument(ctx context.Context, did string) ([]byte, error) {
	body, err := r.fetchLog(ctx, did, false)
	if err != nil {
		return nil, err
	}
	return r.ValidateLog(body, did)
}

// ResolveLog returns the verified history for version-checked updates.
func (r *Resolver) ResolveLog(ctx context.Context, did string) ([]byte, error) {
	body, err := r.fetchLog(ctx, did, true)
	if err != nil {
		return nil, err
	}
	if _, err := r.ValidateLog(body, did); err != nil {
		return nil, err
	}
	return body, nil
}

func (r *Resolver) fetchLog(ctx context.Context, did string, revalidate bool) ([]byte, error) {
	if r == nil || r.client == nil || r.lookupIP == nil || r.now == nil || r.maxResponseBytes <= 0 || r.clockSkew < 0 {
		return nil, errors.New("did:webvh resolver is not configured")
	}
	logURL, host, err := resolutionURL(did)
	if err != nil {
		return nil, err
	}
	addresses, err := r.lookupIP(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("DID host DNS lookup failed: %w", err)
	}
	if len(addresses) == 0 {
		return nil, errors.New("DID host has no addresses")
	}
	for _, address := range addresses {
		if !IsPublicAddress(address.IP) {
			return nil, errors.New("DID host resolves to a non-public address")
		}
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, logURL.String(), nil)
	if err != nil {
		return nil, errors.New("create DID log request")
	}
	request.Header.Set("Accept", "application/jsonl, application/x-jsonlines;q=0.9")
	if revalidate {
		request.Header.Set("Cache-Control", "no-cache")
	}
	response, err := r.client.Do(request)
	if err != nil {
		return nil, errors.New("fetch DID log")
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("DID log returned HTTP status %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, r.maxResponseBytes+1))
	if err != nil {
		return nil, errors.New("read DID log")
	}
	return body, nil
}

// ValidateLog checks the local signer's output before sending it to the host.
func (r *Resolver) ValidateLog(body []byte, did string) ([]byte, error) {
	if int64(len(body)) > r.maxResponseBytes {
		return nil, errors.New("DID log exceeds the response limit")
	}
	document, err := validateLog(body, did, r.now(), r.clockSkew)
	if err != nil {
		return nil, fmt.Errorf("validate DID log: %w", err)
	}
	return document, nil
}

func resolutionURL(did string) (*url.URL, string, error) {
	if len(did) > 2048 {
		return nil, "", errors.New("did:webvh identifier is too long")
	}
	rest, ok := strings.CutPrefix(did, "did:webvh:")
	if !ok || strings.ContainsAny(did, "?#\"\\ ") {
		return nil, "", errors.New("invalid did:webvh identifier")
	}
	for _, char := range did {
		if unicode.IsControl(char) {
			return nil, "", errors.New("invalid did:webvh identifier")
		}
	}
	parts := strings.Split(rest, ":")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return nil, "", errors.New("invalid did:webvh identifier")
	}
	if _, err := parseSHA256Multihash(parts[0]); err != nil {
		return nil, "", errors.New("invalid did:webvh SCID")
	}
	hostPort, err := url.PathUnescape(parts[1])
	if err != nil || strings.ContainsAny(hostPort, "/?#@") {
		return nil, "", errors.New("invalid did:webvh host")
	}

	host := hostPort
	port := ""
	if strings.Contains(hostPort, ":") {
		host, port, err = net.SplitHostPort(hostPort)
		if err != nil || host == "" {
			return nil, "", errors.New("invalid did:webvh host and port")
		}
		portNumber, parseErr := strconv.ParseUint(port, 10, 16)
		if parseErr != nil || portNumber == 0 {
			return nil, "", errors.New("invalid did:webvh port")
		}
	}
	if net.ParseIP(host) != nil || strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return nil, "", errors.New("IP literals and localhost are not valid did:webvh hosts")
	}
	host, err = idna.Lookup.ToASCII(strings.ToLower(host))
	if err != nil || host == "" || strings.Contains(host, "..") {
		return nil, "", errors.New("invalid did:webvh domain")
	}

	path := "/.well-known/did.jsonl"
	if len(parts) > 2 {
		segments := make([]string, 0, len(parts)-2)
		for _, part := range parts[2:] {
			decoded, err := url.PathUnescape(part)
			if err != nil || decoded == "" || decoded == "." || decoded == ".." || strings.Contains(decoded, "/") {
				return nil, "", errors.New("invalid did:webvh path")
			}
			segments = append(segments, decoded)
		}
		path = "/" + strings.Join(segments, "/") + "/did.jsonl"
	}
	authority := host
	if port != "" {
		authority = net.JoinHostPort(host, port)
	}
	return &url.URL{Scheme: "https", Host: authority, Path: path}, host, nil
}

var blockedAddressPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001:db8::/32"),
}

// IsPublicAddress reports whether the DID resolver permits connections to ip.
func IsPublicAddress(ip net.IP) bool {
	address, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	address = address.Unmap()
	if !address.IsGlobalUnicast() || address.IsPrivate() || address.IsLoopback() || address.IsLinkLocalUnicast() {
		return false
	}
	for _, prefix := range blockedAddressPrefixes {
		if prefix.Contains(address) {
			return false
		}
	}
	return true
}

var _ didresolver.AuthenticationKeyResolver = (*Resolver)(nil)
