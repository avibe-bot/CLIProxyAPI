package auth

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
)

// The model list saved for a credential is restored after a restart only when
// its route matches the route it was probed on. The User-Agent is part of that
// route, so the reader must resolve it the way the probe does.
func TestAntigravityPersistedCatalogRouteFollowsClientProfile(t *testing.T) {
	const credentialUA = "antigravity/hub/2.39.0 (aidev_client; os_type=linux; arch=amd64; cl=1038497264)"
	for _, tc := range []struct {
		name, profile, platform string
		auth                    *Auth
		wantUA                  string
	}{
		{name: "cli with platform", profile: "cli", platform: "linux/amd64", auth: &Auth{}, wantUA: misc.AntigravityCLIUserAgentForPlatform("linux/amd64")},
		{name: "cli without platform", profile: "cli", auth: &Auth{}, wantUA: misc.AntigravityCLIUserAgent()},
		{name: "hub with platform", profile: "hub", platform: "linux/amd64", auth: &Auth{}, wantUA: misc.AntigravityUserAgentForPlatform("linux/amd64")},
		{name: "hub without platform", profile: "hub", auth: &Auth{}, wantUA: misc.AntigravityUserAgent()},
		{name: "credential value wins over cli", profile: "cli", platform: "linux/amd64", auth: &Auth{Attributes: map[string]string{"user_agent": credentialUA}}, wantUA: credentialUA},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{Antigravity: config.AntigravityConfig{ClientProfile: tc.profile, UserAgentPlatform: tc.platform}}
			got, _ := antigravityPersistedCatalogRoute(tc.auth, cfg)
			if want := AntigravityCatalogRouteFingerprint("", tc.wantUA); got == "" || got != want {
				t.Fatalf("persisted route = %q, want the probe route %q for %q", got, want, tc.wantUA)
			}
		})
	}
}
