package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

// volumeAPI mirrors apps/volume (numeric account and device, operations that
// finish later, keys in the request) and identity's personal SSH keys.
type volumeAPI struct {
	mu         sync.Mutex
	seq        int
	volumes    map[string]*client.Volume
	operations map[string]*client.VolumeOperation
	finish     map[string]func()
	keys       []client.SSHKey
	appUses    bool
	failNext   bool
}

func newVolumeServer(t *testing.T) (*httptest.Server, *volumeAPI) {
	t.Helper()
	volumePollInterval = 5 * time.Millisecond
	api := &volumeAPI{volumes: map[string]*client.Volume{}, operations: map[string]*client.VolumeOperation{}, finish: map[string]func(){}}
	reply := func(w http.ResponseWriter, value any) { _ = json.NewEncoder(w).Encode(value) }
	fail := func(w http.ResponseWriter, status int, code, message string) {
		w.WriteHeader(status)
		reply(w, map[string]string{"code": code, "message": message})
	}
	begin := func(kind string, done func()) client.VolumeOperation {
		api.seq++
		operation := &client.VolumeOperation{ID: fmt.Sprintf("op-%d", api.seq), Kind: kind, State: "pending"}
		api.operations[operation.ID], api.finish[operation.ID] = operation, done
		return *operation
	}
	size := func(value any) client.Version {
		n, _ := strconv.ParseInt(fmt.Sprint(value), 10, 64)
		return client.Version(n)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.mu.Lock()
		defer api.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if !requireSigV4(w, r) || (r.Method != http.MethodGet && !requireIdempotency(w, r)) {
			return
		}
		body := map[string]any{}
		if r.Method == http.MethodPost {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		switch path := r.URL.Path; {
		case path == "/v1/accounts/acc_net":
			reply(w, client.Account{ID: "acc_net", Name: "net", NumericID: 7})
			return
		case path == "/v1/vmms/vmm_public" || path == "/v1/vmms/vmm-internal":
			reply(w, client.VMMRef{ID: "vmm_public", VMMID: "vmm-internal", DeviceID: "dev_one"})
			return
		case path == "/v1/iam/ssh-keys" && r.Method == http.MethodGet:
			reply(w, client.SSHKeyList{Items: api.keys})
			return
		case path == "/v1/iam/ssh-keys":
			fields := strings.Fields(fmt.Sprint(body["public_key"]))
			public := fields[0] + " " + fields[1]
			for _, key := range api.keys {
				if key.PublicKey == public { // removed keys count too
					fail(w, http.StatusConflict, "ALREADY_EXISTS", "SSH key is already registered")
					return
				}
			}
			key := client.SSHKey{ID: fmt.Sprintf("key-%d", len(api.keys)+1), Name: fmt.Sprint(body["name"]), KeyType: fields[0],
				PublicKey: public, Fingerprint: "SHA256:" + fields[1], CreatedAt: "2026-12-26T10:00:00.000Z"}
			api.keys = append(api.keys, key)
			reply(w, key)
			return
		case strings.HasPrefix(path, "/v1/iam/ssh-keys/"):
			for i := range api.keys {
				if api.keys[i].ID == strings.TrimPrefix(path, "/v1/iam/ssh-keys/") {
					api.keys[i].RevokedAt = "2026-12-26T11:00:00.000Z"
				}
			}
			reply(w, map[string]bool{"ok": true})
			return
		}
		account := r.URL.Query().Get("account_id")
		if v, ok := body["account_id"]; ok {
			account = fmt.Sprint(v)
		}
		if account != "7" {
			fail(w, http.StatusForbidden, "PERMISSION_DENIED", "Account access denied")
			return
		}
		if strings.HasPrefix(r.URL.Path, "/v2/volume-operations/") {
			operation := api.operations[strings.TrimPrefix(r.URL.Path, "/v2/volume-operations/")]
			switch {
			case operation.State == "pending":
				operation.State = "running"
			case operation.State == "running" && api.failNext:
				api.failNext = false
				operation.State, operation.ErrorCode, operation.ErrorMessage = "failed", "NO_SPACE", "device disk is full"
			case operation.State == "running":
				operation.State = "succeeded"
				api.finish[operation.ID]()
			}
			reply(w, operation)
			return
		}
		if r.URL.Path == "/devices" {
			reply(w, map[string]any{"devices": []map[string]any{{"id": 41, "name": "one", "publicId": "dev_one"}}})
			return
		}
		key := fmt.Sprint(body["idempotency_key"])
		if r.Method == http.MethodDelete {
			key = r.URL.Query().Get("idempotency_key")
		}
		if r.Method != http.MethodGet && (key == "" || key == "<nil>") {
			fail(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Idempotency-Key is required")
			return
		}
		if r.URL.Path == "/v2/volumes" {
			if r.Method == http.MethodGet {
				list := []client.Volume{}
				for _, volume := range api.volumes {
					list = append(list, *volume)
				}
				reply(w, map[string]any{"volumes": list})
				return
			}
			if fmt.Sprint(body["device_id"]) != "41" {
				fail(w, http.StatusBadRequest, "INVALID_ARGUMENT", "device_id must be a positive integer")
				return
			}
			api.seq++
			volume := &client.Volume{ID: fmt.Sprintf("vol-%d", api.seq), DeviceID: 41, Name: fmt.Sprint(body["name"]),
				SizeBytes: size(body["size_bytes"]), StorageClass: fmt.Sprint(body["storage_class"]), ContentMode: "filesystem",
				FilesystemType: "ext4", ReclaimPolicy: fmt.Sprint(body["reclaim_policy"]), Health: "provisioning",
				CreatedAt: "2026-12-26T10:00:00.000Z"}
			api.volumes[volume.ID] = volume
			reply(w, client.VolumeMutation{Volume: *volume, Operation: begin("create", func() { volume.Health = "healthy" })})
			return
		}
		id, action, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v2/volumes/"), "/")
		volume, ok := api.volumes[id]
		if !ok {
			fail(w, http.StatusNotFound, "NOT_FOUND", "volume '"+id+"' not found")
			return
		}
		switch r.Method + " " + action {
		case "GET ":
			reply(w, volume)
		case "DELETE ":
			if volume.Attachment != nil {
				fail(w, http.StatusBadRequest, "FAILED_PRECONDITION", "attached volumes cannot be deleted")
				return
			}
			reply(w, begin("delete", func() { delete(api.volumes, id) }))
		case "POST expand":
			if !api.appUses {
				fail(w, http.StatusBadRequest, "FAILED_PRECONDITION", "local filesystem expansion requires a current writable vApp attachment")
				return
			}
			next := size(body["new_size_bytes"])
			reply(w, client.VolumeMutation{Volume: *volume, Operation: begin("expand", func() { volume.SizeBytes = next })})
		case "POST attach":
			target, _ := body["attachment"].(map[string]any)
			if target["vmm_id"] != "vmm-internal" || volume.Attachment != nil {
				fail(w, http.StatusBadRequest, "FAILED_PRECONDITION", "VMM is not running on the volume's device")
				return
			}
			volume.Attachment = &client.VolumeAttachment{TargetKind: "vmm_data", VMMID: "vmm-internal",
				MountPath: fmt.Sprint(target["mount_path"]), ReadOnly: target["read_only"] == true, State: "attaching"}
			reply(w, client.VolumeMutation{Volume: *volume, Operation: begin("attach", func() { volume.Attachment.State = "attached" })})
		case "POST detach":
			reply(w, client.VolumeMutation{Volume: *volume, Operation: begin("detach", func() { volume.Attachment = nil })})
		default:
			fail(w, http.StatusNotFound, "NOT_FOUND", r.Method+" "+r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)
	return server, api
}

func (api *volumeAPI) set(change func()) func() {
	return func() {
		api.mu.Lock()
		defer api.mu.Unlock()
		change()
	}
}

func (api *volumeAPI) checkEmpty(_ *terraform.State) error {
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.volumes) != 0 {
		return fmt.Errorf("%d volumes remain", len(api.volumes))
	}
	return nil
}

func volumeConfig(url string, size int, mount string) string {
	config := acceptanceProviderBlock(url) + fmt.Sprintf(`
resource "vappcloud_volume" "data" {
  account_id = "acc_net"
  device_id  = "dev_one"
  name       = "data"
  size_gb    = %d
}
`, size)
	if mount != "" {
		config += fmt.Sprintf(`
resource "vappcloud_volume_attachment" "data" {
  account_id = "acc_net"
  volume_id  = vappcloud_volume.data.id
  vmm_id     = "vmm_public"
  mount_path = %q
}
`, mount)
	}
	return config
}

func TestAccVolume(t *testing.T) {
	server, api := newVolumeServer(t)
	const volume, attachment = "vappcloud_volume.data", "vappcloud_volume_attachment.data"
	action := func(name string, want plancheck.ResourceActionType) resource.ConfigPlanChecks {
		return resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(name, want)}}
	}
	imported := func(name string) resource.TestStep {
		return resource.TestStep{ResourceName: name, ImportState: true, ImportStateVerify: true,
			ImportStateIdFunc: accountScopedImportID(name), ImportStateVerifyIgnore: []string{"timeouts"}}
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             api.checkEmpty,
		Steps: []resource.TestStep{
			{
				Config: volumeConfig(server.URL, 10, "/data"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(volume, "health", "healthy"),
					resource.TestCheckResourceAttr(volume, "reclaim_policy", "retain"),
					resource.TestCheckResourceAttr(volume, "filesystem_type", "ext4"),
					resource.TestCheckResourceAttr(attachment, "vmm_id", "vmm_public"),
					resource.TestCheckResourceAttr(attachment, "read_only", "false"),
				),
			},
			{Config: volumeConfig(server.URL, 10, "/data"), PlanOnly: true},
			imported(volume),
			imported(attachment),
			{
				Config:           volumeConfig(server.URL, 10, "/files"),
				ConfigPlanChecks: action(attachment, plancheck.ResourceActionDestroyBeforeCreate),
				Check:            resource.TestCheckResourceAttr(attachment, "mount_path", "/files"),
			},
			{Config: volumeConfig(server.URL, 5, "/files"), ExpectError: regexp.MustCompile(`A volume cannot shrink`)},
			{Config: volumeConfig(server.URL, 20, "/files"), ExpectError: regexp.MustCompile(`requires a current writable`)},
			{
				PreConfig:        api.set(func() { api.appUses = true }),
				Config:           volumeConfig(server.URL, 20, "/files"),
				ConfigPlanChecks: action(volume, plancheck.ResourceActionUpdate),
				Check:            resource.TestCheckResourceAttr(volume, "size_gb", "20"),
			},
			{
				// Detached outside Terraform: attached again.
				PreConfig: api.set(func() {
					for _, item := range api.volumes {
						item.Attachment = nil
					}
				}),
				Config:           volumeConfig(server.URL, 20, "/files"),
				ConfigPlanChecks: action(attachment, plancheck.ResourceActionCreate),
			},
			{
				Config: volumeConfig(server.URL, 20, ""),
				Check:  resource.TestCheckResourceAttr(volume, "size_gb", "20"),
			},
			{
				// Deleted outside Terraform: created again.
				PreConfig:        api.set(func() { clear(api.volumes) }),
				Config:           volumeConfig(server.URL, 20, ""),
				ConfigPlanChecks: action(volume, plancheck.ResourceActionCreate),
			},
		},
	})
}

func TestAccVolumeFailures(t *testing.T) {
	server, api := newVolumeServer(t)
	api.failNext = true
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             api.checkEmpty,
		Steps: []resource.TestStep{
			{Config: volumeConfig(server.URL, 10, ""), ExpectError: regexp.MustCompile(`(?s)NO_SPACE.*device disk is full`)},
			{Config: strings.ReplaceAll(volumeConfig(server.URL, 10, ""), "dev_one", "dev_two"), ExpectError: regexp.MustCompile(`device dev_two is not in this account`)},
		},
	})
}

func TestAccSSHKey(t *testing.T) {
	server, api := newVolumeServer(t)
	const name = "vappcloud_ssh_key.laptop"
	config := func(title, key string) string {
		return acceptanceProviderBlock(server.URL) + fmt.Sprintf(`
resource "vappcloud_ssh_key" "laptop" {
  name       = %q
  public_key = %q
}
`, title, key)
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy: func(_ *terraform.State) error {
			for _, key := range api.keys {
				if key.RevokedAt == "" {
					return fmt.Errorf("key %s remains", key.ID)
				}
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: config("laptop", "ssh-ed25519 AAAAone me@laptop"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(name, "key_type", "ssh-ed25519"),
					resource.TestCheckResourceAttr(name, "public_key", "ssh-ed25519 AAAAone me@laptop"),
				),
			},
			{Config: config("laptop", "ssh-ed25519 AAAAone me@laptop"), PlanOnly: true},
			{ResourceName: name, ImportState: true, ImportStateVerify: true, ImportStateVerifyIgnore: []string{"public_key"}},
			{Config: config("desktop", "ssh-ed25519 AAAAone me@laptop"), ExpectError: regexp.MustCompile(`An SSH key cannot be renamed`)},
			{
				Config: config("laptop", "ssh-ed25519 AAAAone other-comment"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(name, plancheck.ResourceActionUpdate)}},
			},
			{
				Config: config("desktop", "ssh-ed25519 AAAAtwo"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(name, plancheck.ResourceActionDestroyBeforeCreate)}},
				Check: resource.TestCheckResourceAttr(name, "name", "desktop"),
			},
			{Config: config("laptop", "ssh-ed25519 AAAAone"), ExpectError: regexp.MustCompile(`already registered`)},
		},
	})
}
