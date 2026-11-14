package config

// ModelSupportsImages reports whether provider/model is known to accept image
// inputs. The built-in vision model (tigerAgent/agent-models) always does,
// even before the pool-backed display provider is injected.
//
// Unknown providers/models return false: the caller (settings validation)
// treats that as "cannot prove it supports images" and rejects the choice,
// matching the desktop-side check it replaces.
func (c *Config) ModelSupportsImages(provider, model string) bool {
	if provider == "tigerAgent" {
		return model == DisplayModelName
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
