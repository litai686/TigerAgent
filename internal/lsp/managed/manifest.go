package managed

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"sort"
)

//go:embed catalog.json
var catalogJSON []byte

// Manifest is the single source of truth for a managed language server.
type Manifest struct {
	Name         string            `json:"name"`
	DisplayName  string            `json:"displayName"`
	Runtime      RuntimeSpec       `json:"runtime"`
	Package      PackageSpec       `json:"package"`
	Command      string            `json:"command"`
	Args         []string          `json:"args,omitempty"`
	Env          map[string]string `json:"env,omitempty"`
	Entry        string            `json:"entry,omitempty"`
	FileTypes    []string          `json:"filetypes,omitempty"`
	RootMarkers  []string          `json:"rootMarkers,omitempty"`
	InitOptions  map[string]any    `json:"initOptions,omitempty"`
	Settings     map[string]any    `json:"settings,omitempty"`
	License      string            `json:"license"`
	Source       string            `json:"source"`
	Platforms    []string          `json:"platforms,omitempty"`
	AutoInstall  bool              `json:"autoInstall"`
	Large        bool              `json:"large,omitempty"`
	Experimental bool              `json:"experimental,omitempty"`
	Priority     int               `json:"priority,omitempty"`
	Primary      bool              `json:"primary,omitempty"`
	Guide        *Guide            `json:"guide,omitempty"`
}

// RuntimeSpec describes the runtime a server needs.
type RuntimeSpec struct {
	Kind           string `json:"kind"` // node, python, go, native
	MinVersion     string `json:"minVersion,omitempty"`
	MaxVersion     string `json:"maxVersion,omitempty"`
	ManagedVersion string `json:"managedVersion,omitempty"`
}

// PackageSpec describes how to install the server package.
type PackageSpec struct {
	Registry  string `json:"registry"` // npm, pypi, go
	Name      string `json:"name"`
	Version   string `json:"version"`
	Bin       string `json:"bin,omitempty"`
	Integrity string `json:"integrity,omitempty"`
}

// Guide is shown when the server cannot be installed automatically.
type Guide struct {
	URL     string `json:"url,omitempty"`
	Command string `json:"command,omitempty"`
	Note    string `json:"note,omitempty"`
}

var catalog map[string]Manifest

func init() {
	var list []Manifest
	if err := json.Unmarshal(catalogJSON, &list); err != nil {
		panic(fmt.Sprintf("managed LSP catalog is invalid: %v", err))
	}
	catalog = make(map[string]Manifest, len(list))
	for _, m := range list {
		catalog[m.Name] = m
	}
}

// Catalog returns the curated manifests sorted by name.
func Catalog() []Manifest {
	out := make([]Manifest, 0, len(catalog))
	for _, m := range catalog {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Lookup returns the manifest for name.
func Lookup(name string) (Manifest, bool) {
	m, ok := catalog[name]
	return m, ok
}

// AvailableOnPlatform reports whether the manifest ships for the current
// GOOS/GOARCH.
func (m Manifest) AvailableOnPlatform() bool {
	if len(m.Platforms) == 0 {
		return true
	}
	want := platformID()
	for _, p := range m.Platforms {
		if p == want {
			return true
		}
	}
	return false
}
