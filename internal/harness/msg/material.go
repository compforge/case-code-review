package msg

import chat "github.com/qiankunli/case-code-review/internal/transcript"

// MaterialMessage lets caller-owned messages register reusable content and
// project references without exposing their domain types to Harness.
// WithMaterialReference must clone the message. An empty ref clears only the
// request-local reference, preserving any committed compaction.
type MaterialMessage interface {
	chat.AgentMessage
	MaterialArtifact() chat.Artifact
	MaterialReference() string
	MaterialVisible() bool
	WithMaterialReference(ref string) MaterialMessage
}

// TransformMaterials only reuses a body registered and visible in this request.
// Historical registration never licenses a dangling reference.
func TransformMaterials(input chat.ProjectInput) []chat.AgentMessage {
	artifacts := Artifacts(input.Messages)
	if input.Artifacts != nil {
		artifacts = input.Artifacts.ListArtifacts()
	}
	return ProjectMaterials(input.Messages, artifacts)
}

func ProjectMaterials(messages []chat.AgentMessage, artifacts []chat.Artifact) []chat.AgentMessage {
	registered := make(map[string]bool, len(artifacts))
	for _, artifact := range artifacts {
		registered[artifact.ID()] = true
	}
	out := append([]chat.AgentMessage(nil), messages...)
	seen := make(map[string]string)
	for i, message := range out {
		original, ok := message.(MaterialMessage)
		if !ok {
			continue
		}
		value := original.WithMaterialReference("")
		out[i] = value
		artifact := value.MaterialArtifact()
		if !value.MaterialVisible() || artifact == nil {
			continue
		}
		id := artifact.ID()
		if !registered[id] {
			continue
		}
		if ref, exists := seen[id]; exists {
			candidate := value.WithMaterialReference(ref)
			if len(candidate.TextContent()) < len(value.TextContent()) {
				out[i] = candidate
			}
		} else if ref := value.MaterialReference(); ref != "" {
			seen[id] = ref
		}
	}
	return out
}
