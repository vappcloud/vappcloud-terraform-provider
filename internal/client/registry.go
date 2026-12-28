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

// RegistryKey is an access key of the registry; the API never lists its secret.
type RegistryKey struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Access    string    `json:"access"`
	CreatedAt time.Time `json:"createdAt"`
	ExpiresAt time.Time `json:"expiresAt"`
	Expired   bool      `json:"expired"`
}

type RegistryKeyList struct {
	Items []RegistryKey `json:"items"`
}

// RegistryKeyCreated answers a create. Secret is set only when the platform
// made the secret itself.
type RegistryKeyCreated struct {
	Key    RegistryKey `json:"key"`
	Secret string      `json:"secret"`
}
