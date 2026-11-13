package tools

// Names is the ordered catalogue of built-in tool names. It stays sorted so
// schema diffs remain reviewable.
var Names = []string{
	"bash",
	"edit",
	"grep",
	"view",
}

// Lookup reports whether name is part of the catalogue.
func Lookup(name string) bool {
	for _, n := range Names {
		if n == name {
			return true
		}
	}
	return false
}
