package client

// SSHKey is one of the signed-in person's own keys (/v1/iam/ssh-keys).
type SSHKey struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	KeyType     string `json:"keyType"`
	PublicKey   string `json:"publicKey"`
	Fingerprint string `json:"fingerprint"`
	CreatedAt   string `json:"createdAt"`
	RevokedAt   string `json:"revokedAt"`
}

type SSHKeyList struct {
	Items []SSHKey `json:"items"`
}

// Volume is the /v2/volumes view. It names its device by number.
type Volume struct {
	ID             string            `json:"volumeId"`
	DeviceID       int64             `json:"deviceId"`
	Name           string            `json:"name"`
	SizeBytes      Version           `json:"sizeBytes"`
	StorageClass   string            `json:"storageClass"`
	ContentMode    string            `json:"contentMode"`
	FilesystemType string            `json:"filesystemType"`
	ReclaimPolicy  string            `json:"reclaimPolicy"`
	Health         string            `json:"health"`
	Attachment     *VolumeAttachment `json:"attachment,omitempty"`
	CreatedAt      string            `json:"createdAt"`
}

type VolumeAttachment struct {
	TargetKind string `json:"targetKind"`
	VMMID      string `json:"vmmId"`
	MountPath  string `json:"mountPath"`
	ReadOnly   bool   `json:"readOnly"`
	State      string `json:"state"`
}

type VolumeOperation struct {
	ID           string `json:"operationId"`
	Kind         string `json:"kind"`
	State        string `json:"state"`
	ErrorCode    string `json:"errorCode"`
	ErrorMessage string `json:"errorMessage"`
}

type VolumeMutation struct {
	Volume    Volume          `json:"volume"`
	Operation VolumeOperation `json:"operation"`
}

// DeviceNumbers is the part of GET /devices that maps public IDs to numbers.
type DeviceNumbers struct {
	Devices []struct {
		ID       int64  `json:"id"`
		PublicID string `json:"publicId"`
	} `json:"devices"`
}

// VMMRef maps a public VMM ID to the one the volume API uses.
type VMMRef struct {
	ID       string `json:"id"`
	VMMID    string `json:"vmmId"`
	DeviceID string `json:"deviceId"`
}
