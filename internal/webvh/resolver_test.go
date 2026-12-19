package webvh

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

type clientFunc func(*http.Request) (*http.Response, error)

func (f clientFunc) Do(request *http.Request) (*http.Response, error) { return f(request) }

func testResolver(client httpClient, lookup func(context.Context, string) ([]net.IPAddr, error)) *Resolver {
	return &Resolver{
		client:           client,
		lookupIP:         lookup,
		maxResponseBytes: 32,
		now:              func() time.Time { return time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC) },
		clockSkew:        time.Minute,
	}
}

func TestResolverRejectsNonPublicDNSBeforeHTTP(t *testing.T) {
	called := false
	resolver := testResolver(
		clientFunc(func(*http.Request) (*http.Response, error) {
			called = true
			return nil, errors.New("must not be called")
		}),
		func(context.Context, string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP("10.0.0.1")}}, nil
		},
	)
	did := "did:webvh:Qmetio9KXzDkPXDpSQVyXSTcPVvj5ysHgMZt7y5ffRNDzD:internal.example"
	_, err := resolver.ResolveAuthenticationKey(context.Background(), did, did+"#key-0")
	if err == nil || called {
		t.Fatalf("error = %v, HTTP called = %v", err, called)
	}
}

func TestResolverBoundsResponseAndRejectsRedirect(t *testing.T) {
	publicLookup := func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}}, nil
	}
	tests := []struct {
		name   string
		client httpClient
		match  string
	}{
		{
			name: "oversized",
			client: clientFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(strings.Repeat("x", 33)))}, nil
			}),
			match: "response limit",
		},
		{
			name: "redirect",
			client: clientFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusFound, Body: io.NopCloser(strings.NewReader(""))}, nil
			}),
			match: "HTTP status 302",
		},
		{
			name: "network timeout",
			client: clientFunc(func(*http.Request) (*http.Response, error) {
				return nil, context.DeadlineExceeded
			}),
			match: "fetch DID log",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			resolver := testResolver(test.client, publicLookup)
			did := "did:webvh:Qmetio9KXzDkPXDpSQVyXSTcPVvj5ysHgMZt7y5ffRNDzD:persona.example"
			_, err := resolver.ResolveAuthenticationKey(context.Background(), did, did+"#key-0")
			if err == nil || !strings.Contains(err.Error(), test.match) {
				t.Fatalf("error = %v, want match %q", err, test.match)
			}
		})
	}
}

func TestNewResolverDisablesRedirectsAndProxy(t *testing.T) {
	resolver := NewResolver(time.Second)
	client := resolver.client.(*http.Client)
	if err := client.CheckRedirect(nil, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("CheckRedirect() error = %v", err)
	}
	transport := client.Transport.(*http.Transport)
	if transport.Proxy != nil {
		t.Fatal("resolver transport unexpectedly honors an HTTP proxy")
	}
}

func TestNewResolverWithIPLookupUsesInjectedResolver(t *testing.T) {
	lookups := 0
	resolver := NewResolverWithIPLookup(time.Second, func(context.Context, string) ([]net.IPAddr, error) {
		lookups++
		return []net.IPAddr{{IP: net.ParseIP("10.0.0.1")}}, nil
	})
	did := "did:webvh:Qmetio9KXzDkPXDpSQVyXSTcPVvj5ysHgMZt7y5ffRNDzD:internal.example"
	if err := resolver.ResolveDID(t.Context(), did); err == nil || !strings.Contains(err.Error(), "non-public") {
		t.Fatalf("ResolveDID() error = %v, want non-public address rejection", err)
	}
	if lookups != 1 {
		t.Fatalf("lookup calls = %d, want 1", lookups)
	}
}

func TestResolveDIDValidatesPublishedLog(t *testing.T) {
	fixture, err := os.ReadFile("testdata/rust-chain-simple.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	publicLookup := func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}}, nil
	}
	for _, tc := range []struct {
		name    string
		content string
		valid   bool
	}{
		{"valid", string(fixture), true},
		{"tampered", strings.Replace(string(fixture), "fuzz.example.com", "evil.example.com", 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolver := testResolver(clientFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(tc.content))}, nil
			}), publicLookup)
			resolver.maxResponseBytes = int64(len(fixture) + 100)
			if err := resolver.ResolveDID(context.Background(), rustFixtureDID); (err == nil) != tc.valid {
				t.Fatalf("ResolveDID() error = %v, want valid = %v", err, tc.valid)
			}
		})
	}
}

func TestResolveLogRevalidatesCachedHistory(t *testing.T) {
	fixture, err := os.ReadFile("testdata/rust-chain-simple.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	resolver := testResolver(clientFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Cache-Control") != "no-cache" {
			t.Fatal("no revalidation requested")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(fixture)))}, nil
	}), func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}}, nil
	})
	resolver.maxResponseBytes = int64(len(fixture))
	if _, err := resolver.ResolveLog(t.Context(), rustFixtureDID); err != nil {
		t.Fatal(err)
	}
}
