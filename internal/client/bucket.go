package client

// ObjectStorage is the /v1/object-storage view of an account: its storage
// service and the buckets in it. Buckets still being created are only named
// in PreparingBuckets.
type ObjectStorage struct {
	State            string          `json:"state"`
	Endpoint         string          `json:"endpoint"`
	Buckets          []BucketSummary `json:"buckets"`
	PreparingBuckets []string        `json:"preparingBuckets"`
}

type BucketSummary struct {
	Name string `json:"name"`
}

type BucketCreateResult struct {
	State  string `json:"state"`
	Bucket string `json:"bucket"`
	Region string `json:"region"`
}

type BucketTag struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type BucketProperties struct {
	Region            string      `json:"region"`
	ARN               string      `json:"arn"`
	Tags              []BucketTag `json:"tags"`
	TagRevision       string      `json:"tagRevision"`
	TagsState         string      `json:"tagsState"`
	DefaultEncryption string      `json:"defaultEncryption"`
	Versioning        string      `json:"versioning"`
}

type BucketAccess struct {
	BucketBlocked bool `json:"bucketBlocked"`
}

type BucketEncryption struct {
	Algorithm string `json:"algorithm"`
	Revision  string `json:"revision"`
}

// BucketKey is an S3 key of one bucket. Only the answer to its creation has
// the secret.
type BucketKey struct {
	AccessKey string `json:"accessKey"`
	SecretKey string `json:"secretKey"`
	Bucket    string `json:"bucket"`
	Mode      string `json:"mode"`
	Name      string `json:"name"`
	ExpiresAt string `json:"expiresAt"`
	Status    string `json:"status"`
}

type BucketKeyList struct {
	Keys []BucketKey `json:"keys"`
}
