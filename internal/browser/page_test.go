package browser

import "testing"

func TestRedactURLDropsCredentialsAndQuery(t *testing.T) {
	got := redactURL("https://user:pass@example.com:8443/path?token=secret#frag")
	want := "https://example.com:8443/path"
	if got != want {
		t.Fatalf("redactURL() = %q, want %q", got, want)
	}
}
