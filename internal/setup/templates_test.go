package setup

import (
	"testing"

	"github.com/ic3software/vtafarm-api/internal/model"
	"github.com/pelletier/go-toml/v2"
)

func TestVtaOnlyRecipeSelectsListenerFromAssignedHostname(t *testing.T) {
	for _, tc := range []struct{ name, domain, subdomain, bind, url string }{
		{"private", "", "", "127.0.0.1", ""},
		{"legacy", "example.test", "vta-alice", "0.0.0.0", "https://vta-alice.example.test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := model.SetupSession{Mode: model.ModeVtaOnly, Domain: tc.domain, Subdomain: tc.subdomain, MediatorDid: "did:web:mediator.example.test", VtaDidUrl: "https://dids.example.test/alice-vta"}
			rendered, err := RenderVtaSetupTOML(&s, VaultSecrets{})
			if err != nil {
				t.Fatal(err)
			}
			var recipe struct {
				PublicURL     *string `toml:"public_url"`
				RestLocalOnly bool    `toml:"rest_local_only"`
				Server        struct{ Host string }
				Services      struct{ Rest, TSP, DIDComm bool }
				Messaging     struct{ DID string }
				VtaDID        struct{ URL string } `toml:"vta_did"`
			}
			if err := toml.Unmarshal([]byte(rendered), &recipe); err != nil {
				t.Fatal(err)
			}
			if recipe.Server.Host != tc.bind || recipe.RestLocalOnly != (tc.url == "") || (recipe.PublicURL == nil) != (tc.url == "") || (recipe.PublicURL != nil && *recipe.PublicURL != tc.url) {
				t.Fatal("unexpected REST listener or advertised URL")
			}
			if !recipe.Services.Rest || !recipe.Services.TSP || !recipe.Services.DIDComm || recipe.Messaging.DID != s.MediatorDid || recipe.VtaDID.URL != s.VtaDidUrl {
				t.Fatal("missing VTA services, mediator or DID hosting path")
			}
		})
	}
}
