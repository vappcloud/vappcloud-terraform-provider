package client

import "time"

// KMS is an account's managed key service (GET /v1/kms). An account has at
// most one; its keys live in the running KMS.
type KMS struct {
	ID            string    `json:"id"`
	Status        string    `json:"status"`
	StatusReason  string    `json:"statusReason"`
	EngineVersion string    `json:"engineVersion"`
	Copies        []KMSCopy `json:"copies"`
	CACertificate string    `json:"caCertificate"`
	CreatedAt     time.Time `json:"createdAt"`
}

// KMSCopy is the KMS on one VMM. URL is empty until the copy was ready once.
type KMSCopy struct {
	VMMID string `json:"vmmId"`
	URL   string `json:"url"`
}

// KMSState wraps the account's KMS; KMS is nil when it has none.
type KMSState struct {
	KMS *KMS `json:"kms"`
}

type KMSKey struct {
	Name        string    `json:"name"`
	Description string    `json:"description"`
	State       string    `json:"state"`
	Version     int64     `json:"version"`
	RenewDays   int64     `json:"renewDays"`
	DeleteAt    string    `json:"deleteAt"`
	CreatedAt   time.Time `json:"createdAt"`
}

type KMSKeyList struct {
	Items []KMSKey `json:"items"`
}
