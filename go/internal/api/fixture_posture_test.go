package api

import "llmgw/internal/config"

// permitLegacyDataPlane opts a fixture into the pre-secure-defaults
// data-plane posture: static administrator keys authenticate /v1 and no
// per-caller rate limit applies. Fixtures use the static key as a
// convenient credential and issue far more than the default limit in one
// minute, so they opt in explicitly instead of depending on the
// defaults. The secure defaults themselves are pinned by
// TestStaticAdministratorKeysOnTheDataPlane and TestSecureDefaults, not
// by these fixtures.
func permitLegacyDataPlane(s *config.Settings) {
	s.AdminKeysOnDataPlane = true
	s.RateLimitPerMinute = 0
}
