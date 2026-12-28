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
