package invitation

import "context"

// Contact is a single verified match in the selected provider workspace.
type Contact struct {
	Workspace   string `json:"workspace"`
	WorkspaceID string `json:"workspace_id"`
	Name        string `json:"name"`
	Recipient   string `json:"recipient"`
}

// Directory is optional. A carrier may also accept a verified address directly.
type Directory interface {
	Resolve(ctx context.Context, workspace, name string) (Contact, error)
}
