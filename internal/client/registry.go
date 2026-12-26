package client

import "time"

// Registry is an account's managed package registry (GET /v1/registry). An
// account has at most one; its repositories live in the running registry.
type Registry struct {
	ID            string    `json:"id"`
	Status        string    `json:"status"`
	StatusReason  string    `json:"statusReason"`
	EngineVersion string    `json:"engineVersion"`
	StorageBytes  Version   `json:"storageBytes"`
	VMMID         string    `json:"vmmId"`
	URL           string    `json:"url"`
	CreatedAt     time.Time `json:"createdAt"`
}

// RegistryState wraps the account's registry; Registry is nil when it has none.
type RegistryState struct {
	Registry *Registry `json:"registry"`
}

type RegistryRepository struct {
	Name         string `json:"name"`
	Format       string `json:"format"`
	URL          string `json:"url"`
	KeepVersions int64  `json:"keepVersions"`
}

type RegistryRepositoryList struct {
	Items []RegistryRepository `json:"items"`
}
