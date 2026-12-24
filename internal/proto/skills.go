package proto

type SkillDiscoveryState int

const (
	SkillStateNormal SkillDiscoveryState = iota
	SkillStateError
)

type SkillState struct {
	Name  string              `json:"name"`
	Path  string              `json:"path"`
	State SkillDiscoveryState `json:"state"`
	Error string              `json:"error,omitempty"`
}

type SkillsEvent struct {
	States []SkillState `json:"states"`
}
