package tools

var Names = []string{
	"bash",
	"edit",
	"grep",
	"view",
}

func Lookup(name string) bool {
	for _, n := range Names {
		if n == name {
			return true
		}
	}
	return false
}
