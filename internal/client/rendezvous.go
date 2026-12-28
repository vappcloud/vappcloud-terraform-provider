package client

// RendezvousCluster is the account's one Rendezvous service. An account has at
// most one, so it is read without an ID.
type RendezvousCluster struct {
	ID                   string  `json:"id"`
	ProviderConnectionID string  `json:"providerConnectionId"`
	NodePoolID           string  `json:"nodePoolId"`
	DesiredReplicaCount  int64   `json:"desiredReplicaCount"`
	ReadyReplicaCount    int64   `json:"readyReplicaCount"`
	Status               string  `json:"status"`
	MeshCIDR             string  `json:"meshCidr"`
	LastErrorCode        string  `json:"lastErrorCode"`
	LastErrorMessage     string  `json:"lastErrorMessage"`
	Revision             Version `json:"revision"`
	CreatedAt            string  `json:"createdAt"`
}
