package config

// Protocol identifies the API wire format / provider family a provider
// speaks. It replaces catwalk.Type as the config-driven provider
// classification: the runtime now keys provider behaviour off this value
// rather than a vendor catalog.
//
// The string values intentionally match the previous catwalk.Type values so
// existing tigerAgent.json files (which set "type": "openai", "anthropic", …)
// remain compatible.
type Protocol string

const (
	ProtocolOpenAI       Protocol = "openai"
	ProtocolOpenAICompat Protocol = "openai-compat"
	ProtocolAnthropic    Protocol = "anthropic"
	ProtocolGoogle       Protocol = "google"
	ProtocolGoogleVertex Protocol = "google-vertex"
	ProtocolBedrock      Protocol = "bedrock"
	ProtocolOpenRouter   Protocol = "openrouter"
	ProtocolVercel       Protocol = "vercel"
	ProtocolAzure        Protocol = "azure"
)

// KnownProviderTypes lists the protocols tigerAgent recognises. It mirrors the
// previous catwalk.KnownProviderTypes() set and is used to validate a
// provider's declared protocol during config load.
func KnownProviderTypes() []Protocol {
	return []Protocol{
		ProtocolOpenAI,
		ProtocolOpenAICompat,
		ProtocolAnthropic,
		ProtocolGoogle,
		ProtocolGoogleVertex,
		ProtocolBedrock,
		ProtocolOpenRouter,
		ProtocolVercel,
		ProtocolAzure,
	}
}
