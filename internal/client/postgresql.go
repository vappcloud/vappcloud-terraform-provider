package client

// Postgres is the /v1/postgresql view of a managed database. Its password is
// typed by the user and never returned.
type Postgres struct {
	ID            string              `json:"id"`
	AccountID     string              `json:"accountId"`
	Name          string              `json:"name"`
	Status        string              `json:"status"`
	StatusReason  string              `json:"statusReason"`
	EngineVersion string              `json:"engineVersion"`
	Profile       string              `json:"profile"`
	StorageBytes  Version             `json:"storageBytes"`
	NodePoolID    string              `json:"nodePoolId"`
	MemberCount   int64               `json:"memberCount"`
	Parameters    map[string]string   `json:"parameters"`
	Connection    *PostgresConnection `json:"connection,omitempty"`
	Operations    []PostgresOperation `json:"operations"`
	CreatedAt     string              `json:"createdAt"`
}

type PostgresConnection struct {
	Host     string `json:"host"`
	Port     int64  `json:"port"`
	Database string `json:"database"`
	User     string `json:"user"`
}

type PostgresOperation struct {
	ID           string `json:"id"`
	Kind         string `json:"kind"`
	State        string `json:"state"`
	ErrorCode    string `json:"errorCode"`
	ErrorMessage string `json:"errorMessage"`
}

// PostgresMutation carries the database and the operation that changes it,
// which is polled on the database itself. OperationID is empty when nothing
// had to change.
type PostgresMutation struct {
	Resource    Postgres `json:"resource"`
	OperationID string   `json:"operationId"`
}
