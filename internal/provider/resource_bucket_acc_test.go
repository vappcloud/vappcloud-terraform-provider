package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

type fakeBucket struct {
	versioning, encryption string
	blocked                bool
	tags                   []client.BucketTag
	revision               int
}

// bucketAPI mirrors apps/clouds /v1/object-storage: a bucket of a new account
// is prepared first, settings need the revision last read, a refused request
// answers 404 like a missing bucket.
type bucketAPI struct {
	mu        sync.Mutex
	preparing map[string]int
	buckets   map[string]*fakeBucket
	started   bool
	off       bool
	hasObject bool
	oneNode   bool
	keys      []client.BucketKey
	issued    int
}

func newBucketServer(t *testing.T) (*httptest.Server, *bucketAPI) {
	t.Helper()
	bucketPollInterval = 5 * time.Millisecond
	api := &bucketAPI{preparing: map[string]int{}, buckets: map[string]*fakeBucket{}}
	reply := func(w http.ResponseWriter, value any) { _ = json.NewEncoder(w).Encode(value) }
	fail := func(w http.ResponseWriter, status int, code, message string) {
		w.WriteHeader(status)
		reply(w, map[string]string{"code": code, "message": message})
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.mu.Lock()
		defer api.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if !requireSigV4(w, r) || (r.Method != http.MethodGet && !requireIdempotency(w, r)) {
			return
		}
		body := map[string]any{}
		if r.Method == http.MethodPost || r.Method == http.MethodPut {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		account := r.URL.Query().Get("account_id")
		if v, ok := body["account_id"]; ok {
			account = fmt.Sprint(v)
		}
		if account != "acc_net" || api.off {
			fail(w, http.StatusNotFound, "NOT_FOUND", "Object Storage is unavailable")
			return
		}
		if r.URL.Path == "/v1/object-storage" {
			storage := client.ObjectStorage{State: "disabled"}
			if api.started {
				storage.State, storage.Endpoint = "available", "https://storage.internal"
			}
			for name := range api.buckets {
				if api.preparing[name] > 0 {
					api.preparing[name]--
					storage.State = "provisioning"
					storage.PreparingBuckets = append(storage.PreparingBuckets, name)
					continue
				}
				storage.Buckets = append(storage.Buckets, client.BucketSummary{Name: name})
			}
			reply(w, storage)
			return
		}
		if r.URL.Path == "/v1/object-storage/buckets" && r.Method == http.MethodPost {
			name := fmt.Sprint(body["bucket"])
			bucket := &fakeBucket{versioning: "unversioned", encryption: fmt.Sprint(body["default_encryption"]),
				blocked: body["block_public_access"] == true}
			if body["versioning"] == true {
				bucket.versioning = "enabled"
			}
			state := "available"
			if !api.started {
				api.oneNode = body["single_node"] == true
				state, api.started, api.preparing[name] = "preparing", true, 2
			}
			api.buckets[name] = bucket
			reply(w, client.BucketCreateResult{State: state, Bucket: name, Region: "eu-central-1"})
			return
		}
		if id, ok := strings.CutPrefix(r.URL.Path, "/v1/object-storage/keys"); ok {
			if r.Method == http.MethodGet {
				listed := slices.Clone(api.keys)
				for i := range listed {
					listed[i].SecretKey = ""
				}
				reply(w, client.BucketKeyList{Keys: listed})
				return
			}
			api.keys = slices.DeleteFunc(api.keys, func(key client.BucketKey) bool { return "/"+key.AccessKey == id })
			reply(w, map[string]any{})
			return
		}
		name, setting, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v1/object-storage/buckets/"), "/")
		bucket, ok := api.buckets[name]
		if !ok {
			fail(w, http.StatusNotFound, "NOT_FOUND", "Bucket not found")
			return
		}
		revision := fmt.Sprintf("rev-%d", bucket.revision)
		if expected, ok := body["expected_revision"]; ok && expected != revision {
			fail(w, http.StatusConflict, "ABORTED", "changed; reload before saving")
			return
		}
		switch r.Method + " " + setting {
		case "POST keys":
			api.issued++
			key := client.BucketKey{AccessKey: fmt.Sprintf("vnd%017x", api.issued), SecretKey: fmt.Sprintf("secret-%d", api.issued),
				Bucket: name, Mode: fmt.Sprint(body["mode"]), Name: fmt.Sprint(body["name"]), Status: "active"}
			// The API keeps milliseconds.
			if expires := fmt.Sprint(body["expires_at"]); expires != "" {
				key.ExpiresAt = strings.TrimSuffix(expires, "Z") + ".000Z"
			}
			api.keys = append(api.keys, key)
			answer := key
			answer.Status = ""
			reply(w, answer)
			return
		case "GET properties":
			reply(w, client.BucketProperties{Region: "eu-central-1", ARN: "arn:aws:s3:::" + name, Tags: bucket.tags,
				TagRevision: revision, TagsState: "configured", DefaultEncryption: bucket.encryption, Versioning: bucket.versioning})
			return
		case "GET access":
			reply(w, client.BucketAccess{BucketBlocked: bucket.blocked})
			return
		case "GET encryption":
			reply(w, client.BucketEncryption{Algorithm: bucket.encryption, Revision: revision})
			return
		case "PUT versioning":
			bucket.versioning = fmt.Sprint(body["state"])
		case "PUT encryption":
			bucket.encryption = fmt.Sprint(body["algorithm"])
		case "PUT public-access-block":
			if body["expected_blocked"] != bucket.blocked {
				fail(w, http.StatusConflict, "ABORTED", "The public access setting changed")
				return
			}
			bucket.blocked = body["blocked"] == true
		case "PUT tags":
			raw, _ := json.Marshal(body["tags"])
			bucket.tags = nil
			_ = json.Unmarshal(raw, &bucket.tags)
		case "DELETE ":
			if r.URL.Query().Get("confirmation") != name {
				fail(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Type the exact bucket name to delete it")
				return
			}
			if api.hasObject {
				api.hasObject = false
				fail(w, http.StatusConflict, "FAILED_PRECONDITION", "Bucket still contains objects.")
				return
			}
			if slices.ContainsFunc(api.keys, func(key client.BucketKey) bool { return key.Bucket == name }) {
				fail(w, http.StatusConflict, "FAILED_PRECONDITION", "Bucket still has access keys.")
				return
			}
			delete(api.buckets, name)
		default:
			fail(w, http.StatusNotFound, "NOT_FOUND", r.Method+" "+setting)
			return
		}
		bucket.revision++
		reply(w, map[string]any{})
	}))
	t.Cleanup(server.Close)
	return server, api
}

func (api *bucketAPI) set(change func()) func() {
	return func() {
		api.mu.Lock()
		defer api.mu.Unlock()
		change()
	}
}

func (api *bucketAPI) checkEmpty(_ *terraform.State) error {
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.buckets) != 0 {
		return fmt.Errorf("%d buckets remain", len(api.buckets))
	}
	return nil
}

func bucketConfig(url, name, extra string) string {
	return fmt.Sprintf(`
%s

resource "vappcloud_bucket" "files" {
  account_id = "acc_net"
  name       = %q
  %s
}
`, acceptanceProviderBlock(url), name, extra)
}

func TestAccBucket(t *testing.T) {
	server, api := newBucketServer(t)
	const name = "vappcloud_bucket.files"
	changed := `
  versioning          = true
  default_encryption  = "AES256"
  block_public_access = false
  tags                = { team = "web", env = "stage" }`
	action := func(want plancheck.ResourceActionType) resource.ConfigPlanChecks {
		return resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(name, want)}}
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             api.checkEmpty,
		Steps: []resource.TestStep{
			{
				// The first bucket waits for the storage service.
				Config: bucketConfig(server.URL, "app-files", ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(name, "id", "app-files"),
					resource.TestCheckResourceAttr(name, "region", "eu-central-1"),
					resource.TestCheckResourceAttr(name, "versioning", "false"),
					resource.TestCheckResourceAttr(name, "block_public_access", "true"),
					resource.TestCheckResourceAttr(name, "endpoint", "https://storage.internal"),
					resource.TestCheckNoResourceAttr(name, "tags.%"),
				),
			},
			{Config: bucketConfig(server.URL, "app-files", ""), PlanOnly: true},
			{
				Config:           bucketConfig(server.URL, "app-files", changed),
				ConfigPlanChecks: action(plancheck.ResourceActionUpdate),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(name, "versioning", "true"),
					resource.TestCheckResourceAttr(name, "default_encryption", "AES256"),
					resource.TestCheckResourceAttr(name, "block_public_access", "false"),
					resource.TestCheckResourceAttr(name, "tags.team", "web"),
				),
			},
			{
				ResourceName: name, ImportState: true, ImportStateVerify: true,
				ImportStateIdFunc:       accountScopedImportID(name),
				ImportStateVerifyIgnore: []string{"timeouts"},
			},
			{
				// Versioning becomes suspended, which reads back as false.
				Config: bucketConfig(server.URL, "app-files", ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(name, "versioning", "false"),
					resource.TestCheckNoResourceAttr(name, "tags.%"),
				),
			},
			{
				// A refusal is not a missing bucket: it must not leave the state.
				PreConfig:   api.set(func() { api.off = true }),
				Config:      bucketConfig(server.URL, "app-files", ""),
				ExpectError: regexp.MustCompile(`Unable to read the bucket`),
			},
			{
				PreConfig: api.set(func() { api.off = false }),
				Config:    bucketConfig(server.URL, "app-files", ""),
				PlanOnly:  true,
			},
			{
				// Deleted outside Terraform: created again.
				PreConfig:        api.set(func() { delete(api.buckets, "app-files") }),
				Config:           bucketConfig(server.URL, "app-files", ""),
				ConfigPlanChecks: action(plancheck.ResourceActionCreate),
			},
			{
				PreConfig:   api.set(func() { api.hasObject = true }),
				Config:      bucketConfig(server.URL, "app-files-two", ""),
				ExpectError: regexp.MustCompile(`Bucket still contains objects`),
			},
			{
				Config:           bucketConfig(server.URL, "app-files-two", `tags = { env = "stage" }`),
				ConfigPlanChecks: action(plancheck.ResourceActionDestroyBeforeCreate),
				Check:            resource.TestCheckResourceAttr(name, "tags.env", "stage"),
			},
		},
	})
}

// The option counts when the storage service starts, and changes nothing later.
func TestAccBucketOnOneNode(t *testing.T) {
	for want, option := range map[bool]string{true: "single_node = true", false: ""} {
		server, api := newBucketServer(t)
		const name = "vappcloud_bucket.files"
		resource.Test(t, resource.TestCase{
			ProtoV6ProviderFactories: providerFactories(),
			CheckDestroy:             api.checkEmpty,
			Steps: []resource.TestStep{
				{
					Config: bucketConfig(server.URL, "app-files", option),
					Check: func(*terraform.State) error {
						api.mu.Lock()
						defer api.mu.Unlock()
						if api.oneNode != want {
							return fmt.Errorf("storage on one node: %t, want %t", api.oneNode, want)
						}
						return nil
					},
				},
				{Config: bucketConfig(server.URL, "app-files", option), PlanOnly: true},
				{
					Config: bucketConfig(server.URL, "app-files", "single_node = false"),
					ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(name, plancheck.ResourceActionUpdate)}},
					Check: resource.TestCheckResourceAttr(name, "single_node", "false"),
				},
			},
		})
	}
}

func TestAccBucketDoesNotTakeOverAnExistingOne(t *testing.T) {
	server, api := newBucketServer(t)
	api.started = true
	api.buckets["app-files"] = &fakeBucket{versioning: "unversioned", encryption: "none", blocked: true}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		Steps: []resource.TestStep{{
			Config:      bucketConfig(server.URL, "app-files", ""),
			ExpectError: regexp.MustCompile(`The bucket already exists`),
		}},
	})
	if len(api.buckets) != 1 {
		t.Fatal("the existing bucket was changed")
	}
}

func TestAccBucketStorageOff(t *testing.T) {
	server, api := newBucketServer(t)
	api.off = true
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		Steps: []resource.TestStep{{
			Config:      bucketConfig(server.URL, "app-files", ""),
			ExpectError: regexp.MustCompile(`Object Storage is not available`),
		}},
	})
}

func TestAccBucketAccessKey(t *testing.T) {
	server, api := newBucketServer(t)
	const name = "vappcloud_bucket_access_key.app"
	config := func(mode, extra string) string {
		return bucketConfig(server.URL, "app-files", "") + fmt.Sprintf(`
resource "vappcloud_bucket_access_key" "app" {
  account_id = vappcloud_bucket.files.account_id
  bucket     = vappcloud_bucket.files.name
  name       = "web app"
  mode       = %q
  %s
}
`, mode, extra)
	}
	action := func(want plancheck.ResourceActionType) resource.ConfigPlanChecks {
		return resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(name, want)}}
	}
	const expires = `expires_at = "2099-06-30T00:00:00Z"`
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		// The bucket is refused while a key uses it, so this also checks the order.
		CheckDestroy: api.checkEmpty,
		Steps: []resource.TestStep{
			{Config: config("write", ""), ExpectError: regexp.MustCompile(`read_only`)},
			{Config: config("read_only", `expires_at = "2099-06-30"`), ExpectError: regexp.MustCompile(`Invalid time`)},
			{
				Config: config("read_write", ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(name, "id", "vnd00000000000000001"),
					resource.TestCheckResourceAttr(name, "access_key", "vnd00000000000000001"),
					resource.TestCheckResourceAttr(name, "secret_key", "secret-1"),
					resource.TestCheckNoResourceAttr(name, "expires_at"),
				),
			},
			// The list has no secret: the state keeps it.
			{Config: config("read_write", ""), PlanOnly: true},
			{
				Config:           config("read_only", expires),
				ConfigPlanChecks: action(plancheck.ResourceActionDestroyBeforeCreate),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(name, "secret_key", "secret-2"),
					resource.TestCheckResourceAttr(name, "expires_at", "2099-06-30T00:00:00Z"),
				),
			},
			{Config: config("read_only", expires), PlanOnly: true},
			{
				ResourceName: name, ImportState: true, ImportStateVerify: true,
				ImportStateIdFunc:       accountScopedImportID(name),
				ImportStateVerifyIgnore: []string{"secret_key"},
			},
			{
				// A refusal is not a missing key: it must not leave the state.
				PreConfig:   api.set(func() { api.off = true }),
				Config:      config("read_only", expires),
				ExpectError: regexp.MustCompile(`Unable to read the`),
			},
			{
				// Deleted outside Terraform: created again.
				PreConfig:        api.set(func() { api.off, api.keys = false, nil }),
				Config:           config("read_only", expires),
				ConfigPlanChecks: action(plancheck.ResourceActionCreate),
				Check:            resource.TestCheckResourceAttr(name, "secret_key", "secret-3"),
			},
		},
	})
	if len(api.keys) != 0 {
		t.Fatalf("%d keys remain", len(api.keys))
	}
}
