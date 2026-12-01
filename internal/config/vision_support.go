package config

// ModelSupportsImages reports whether provider/model is known to accept image
// inputs. Every built-in tigerAgent model name is served by the image backend
// pool, so it always does, even before the pool-backed display provider is
// injected. Any name is accepted on purpose: vision resolves the built-in
// provider by name alone (see internal/vision), and configs or still-open
// browser tabs written before the display model was renamed
// (agent-models → adm-models) keep working.
//
// Unknown providers/models return false: the caller (settings validation)
// treats that as "cannot prove it supports images" and rejects the choice,
// matching the desktop-side check it replaces.
func (c *Config) ModelSupportsImages(provider, model string) bool {
	if provider == "tigerAgent" {
		return true
	}
	if c == nil || c.Providers == nil {
		return false
	}
	pc, ok := c.Providers.Get(provider)
	if !ok {
		return false
	}
	for _, m := range pc.Models {
		if m.ID == model {
			return m.SupportsImages
		}
	}
	return false
}
