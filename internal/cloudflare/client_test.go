package cloudflare

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestDecodeResponseDNSAccess(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		denied bool
	}{
		{http.StatusForbidden, `{"success":false,"errors":[{"code":9109,"message":"source IP denied"}]}`, true},
		{http.StatusUnauthorized, "Unauthorized", true},
		{http.StatusBadRequest, `{"success":false,"errors":[{"code":81057,"message":"record already exists"}]}`, false},
	} {
		var result apiResponse[DNSRecord]
		resp := &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}
		err := decodeResponse(resp, &result)
		if err == nil || errors.Is(err, ErrAccessDenied) != tc.denied {
			t.Errorf("HTTP %d: error = %v, want access denied = %t", tc.status, err, tc.denied)
		}
	}
}

type testTransport func(*http.Request) (*http.Response, error)

func (f testTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestRecoverOnlyOwnedPublicRESTRecord(t *testing.T) {
	client := New("test", "test")
	var record DNSRecord
	creates := 0
	client.http.Transport = testTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost {
			creates++
			if err := json.NewDecoder(req.Body).Decode(&record); err != nil {
				t.Fatal(err)
			}
			record.ID = "created"
			return nil, io.ErrUnexpectedEOF
		}
		var records []DNSRecord
		if record.ID != "" {
			records = append(records, record)
		}
		body, _ := json.Marshal(apiResponse[[]DNSRecord]{Success: true, Result: records})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body))}, nil
	})
	const host, ip = "vta-alice.example.org", "192.0.2.1"
	owner := client.ForRecordOwner("session-a")
	if _, err := owner.EnsureARecord(t.Context(), host, ip); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	if _, err := client.ForRecordOwner("session-b").EnsureARecord(t.Context(), host, ip); !errors.Is(err, ErrRecordOwner) {
		t.Fatal("adopted unrelated record")
	}
	if id, err := owner.EnsureARecord(t.Context(), host, ip); err != nil || id != "created" || creates != 1 || client.recordOwner != "" {
		t.Fatal("create retry lost ownership or modified shared client")
	}
}
