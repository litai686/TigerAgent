package config

// resetProviderState resets any global provider-loading state between
// tests. The previous catwalk-driven implementation reset the embedded
// catalog cache and the catwalk/hyper syncers; in the config-driven model
// those globals no longer exist, so there is nothing to reset here. It is
// kept as a no-op so existing callers (store_test.go, scopeb_race_test.go,
// update_model_bench_test.go) continue to compile.
func resetProviderState() {}
