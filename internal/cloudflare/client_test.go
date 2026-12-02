package cloudflare

import (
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
