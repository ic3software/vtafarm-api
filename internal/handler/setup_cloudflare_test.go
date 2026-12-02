package handler

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/ic3software/vtafarm-api/internal/cloudflare"
)

func TestCloudflareSetupError(t *testing.T) {
	status, err := cloudflareSetupError(cloudflare.ErrAccessDenied, "failed to create DNS record")
	if status != http.StatusFailedDependency || !strings.Contains(err.Error(), "contact your administrator") {
		t.Fatalf("denied access: got %d %v", status, err)
	}

	conflict := errors.New("record already exists")
	status, err = cloudflareSetupError(conflict, "failed to create DNS record")
	if status != http.StatusBadGateway || !errors.Is(err, conflict) {
		t.Fatalf("DNS record conflict: got %d %v", status, err)
	}
}
