package privatevta

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"reflect"
	"regexp"

	"github.com/pelletier/go-toml/v2"
)

var (
	publicLine = regexp.MustCompile(`(?m)^public_url[ \t]*=.*\n`)
	hostLine   = regexp.MustCompile(`(?m)^host[ \t]*=[ \t]*["'](0\.0\.0\.0|127\.0\.0\.1)["'][ \t]*$`)
)

// Only rewrite the two fields owned by the Farm. Reparse and compare the
// entire result so a similarly named key or multiline value cannot be damaged.
func (m *migration) config(raw []byte, private bool) ([]byte, error) {
	var before, after map[string]any
	if toml.Unmarshal(raw, &before) != nil || before["vta_did"] != m.s.VtaDid {
		return nil, errors.New("invalid config.toml or VTA DID mismatch")
	}
	messaging, _ := before["messaging"].(map[string]any)
	if messaging["mediator_did"] != m.s.MediatorDid {
		return nil, errors.New("configured mediator differs from the session")
	}
	server, _ := before["server"].(map[string]any)
	services, _ := before["services"].(map[string]any)
	if server["port"] != int64(8100) || services["rest"] != true || services["webauthn"] == true || (services["didcomm"] != true && services["tsp"] != true) {
		return nil, errors.New("unsupported listener, WebAuthn or transport settings")
	}
	current := server["host"] == "127.0.0.1" && before["public_url"] == nil
	if !current && (server["host"] != "0.0.0.0" || before["public_url"] != m.url()) {
		return nil, errors.New("unexpected public_url or bind address")
	}
	if current == private {
		return raw, nil
	}
	result := raw
	if private {
		delete(before, "public_url")
		server["host"] = "127.0.0.1"
		result = publicLine.ReplaceAll(raw, nil)
	} else {
		before["public_url"] = m.url()
		server["host"] = "0.0.0.0"
		result = append(fmt.Appendf(nil, "public_url = %q\n", m.url()), raw...)
	}
	result = hostLine.ReplaceAllLiteral(result, fmt.Appendf(nil, "host = %q", server["host"]))
	if toml.Unmarshal(result, &after) != nil || !reflect.DeepEqual(before, after) {
		return nil, errors.New("cannot safely patch this TOML layout")
	}
	return result, nil
}

func (m *migration) readConfig(ctx context.Context, pod string) ([]byte, error) {
	raw, err := m.exec(ctx, pod, []string{"sh", "-ec", `test -f config.toml && test ! -L config.toml && test "$(wc -c <config.toml)" -lt 1048576 && cat config.toml`}, nil)
	if err != nil {
		return nil, errors.New("cannot read VTA config.toml")
	}
	return raw, nil
}

func (m *migration) writeConfig(ctx context.Context, pod string, raw, desired []byte) error {
	if bytes.Equal(raw, desired) {
		return nil
	}
	_, err := m.exec(ctx, pod, []string{"sh", "-ec", `umask 077
tmp=$(mktemp ./config.toml.XXXXXXXX)
trap 'rm -f "$tmp"' EXIT
cat > "$tmp"
test "$(sha256sum config.toml | cut -d' ' -f1)" = "$1"
test "$(sha256sum "$tmp" | cut -d' ' -f1)" = "$2"
mv "$tmp" config.toml`, "config", fmt.Sprintf("%x", sha256.Sum256(raw)), fmt.Sprintf("%x", sha256.Sum256(desired))}, desired)
	if err != nil {
		return errors.New("atomic config.toml update failed")
	}
	return nil
}
