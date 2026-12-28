package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

// redisAPI mirrors apps/clouds /v1/redis: operations live on the cache, the
// connection is withheld until it is ready and each password is shown once.
type redisAPI struct {
	mu          sync.Mutex
	seq         int
	passwords   int
	caches      map[string]*client.Redis
	failCreate  bool
	oldPlatform bool // single caches only: no member_count
	hidden      bool // credentials that may not see the account: 404 for everything
}

func newRedisServer(t *testing.T) (*httptest.Server, *redisAPI) {
	t.Helper()
	redisPollInterval = 5 * time.Millisecond
	api := &redisAPI{caches: map[string]*client.Redis{}}
	reply := func(w http.ResponseWriter, value any) { _ = json.NewEncoder(w).Encode(value) }
	fail := func(w http.ResponseWriter, status int, code, message string) {
		w.WriteHeader(status)
		reply(w, map[string]string{"code": code, "message": message})
	}
	begin := func(cache *client.Redis, kind, status string) client.RedisMutation {
		api.seq++
		operation := client.RedisOperation{ID: fmt.Sprintf("op-%d", api.seq), Kind: kind, State: "queued"}
		cache.Operations = append([]client.RedisOperation{operation}, cache.Operations...)
		cache.Status = status
		return client.RedisMutation{Resource: *cache, OperationID: operation.ID}
	}
	// advance finishes the newest operation on the second read, as the worker would.
	advance := func(cache *client.Redis) {
		operation := &cache.Operations[0]
		switch {
		case operation.State == "queued":
			operation.State = "running"
		case operation.State != "running":
		case operation.Kind == "delete":
			delete(api.caches, cache.ID)
		case operation.Kind == "create" && api.failCreate:
			operation.State, operation.ErrorCode, operation.ErrorMessage = "failed", "POOL_REFUSED", "node pool not found"
			cache.Status = "failed"
		default:
			operation.State, cache.Status, cache.PasswordAvailable = "succeeded", "ready", true
			if operation.Kind == "upgrade" {
				cache.MemberCount = 2
				cache.PasswordAvailable = false
			}
			cache.Connection = &client.RedisConnection{Host: cache.Name + ".cache.internal", Port: 6379, Username: "default"}
			if cache.MemberCount == 2 {
				cache.Connection = &client.RedisConnection{Host: "a.cache.internal", Port: 6379, Username: "default",
					Members:   []string{"a.cache.internal", "b.cache.internal"},
					Sentinels: []string{"s1.cache.internal", "s2.cache.internal", "s3.cache.internal"}, SentinelPort: 26379, SentinelGroup: "cache"}
			}
		}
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
		account := r.URL.Query().Get("account_id")
		if v, ok := body["account_id"]; ok {
			account = fmt.Sprint(v)
		}
		if api.hidden {
			fail(w, http.StatusNotFound, "NOT_FOUND", "account not found")
			return
		}
		if account != "acc_net" {
			fail(w, http.StatusForbidden, "PERMISSION_DENIED", "Account access denied")
			return
		}
		if r.URL.Path == "/v1/redis" && r.Method == http.MethodPost {
			api.seq++
			policy := fmt.Sprint(body["eviction_policy"])
			if policy == "" {
				policy = "allkeys-lru"
			}
			cache := &client.Redis{ID: fmt.Sprintf("cache-%d", api.seq), AccountID: "7", Name: fmt.Sprint(body["name"]),
				Engine: client.RedisEngine{Name: "Valkey", Version: "9.0.0"}, Profile: fmt.Sprint(body["profile"]),
				EvictionPolicy: policy, PlacementKind: "node_pool", NodePoolID: fmt.Sprint(body["node_pool_id"]),
				CreatedAt: "2026-12-26T10:00:00.000Z"}
			if !api.oldPlatform {
				cache.MemberCount = 2
				if v, ok := body["member_count"].(float64); ok {
					cache.MemberCount = int64(v)
				}
			}
			api.caches[cache.ID] = cache
			reply(w, begin(cache, "create", "creating"))
			return
		}
		if r.URL.Path == "/v1/redis" {
			items := []client.Redis{}
			for _, cache := range api.caches {
				items = append(items, *cache)
			}
			reply(w, map[string]any{"items": items})
			return
		}
		parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/v1/redis/"), "/", 2)
		cache, ok := api.caches[parts[0]]
		if !ok {
			fail(w, http.StatusNotFound, "NOT_FOUND", "cache not found")
			return
		}
		action := r.Method
		if len(parts) == 2 {
			action += " " + parts[1]
		}
		switch action {
		case "GET":
			advance(cache)
			if _, ok := api.caches[cache.ID]; !ok {
				fail(w, http.StatusNotFound, "NOT_FOUND", "cache not found")
				return
			}
			reply(w, cache)
		case "GET tls/ca":
			reply(w, client.RedisCACertificate{PEM: "test-ca"})
		case "POST upgrade":
			if cache.MemberCount != 1 || body["member_count"] != float64(2) {
				fail(w, http.StatusConflict, "ALREADY_EXISTS", "member_count: the cache is already highly available")
				return
			}
			reply(w, begin(cache, "upgrade", "updating"))
		case "POST credentials/rotate":
			reply(w, begin(cache, "rotate", "rotating"))
		case "POST credentials/reveal":
			if !cache.PasswordAvailable {
				fail(w, http.StatusConflict, "ALREADY_EXISTS", "this password was already shown")
				return
			}
			cache.PasswordAvailable = false
			api.passwords++
			reply(w, client.RedisPassword{Password: fmt.Sprintf("generated-%d", api.passwords)})
		case "DELETE":
			reply(w, begin(cache, "delete", "deleting"))
		default:
			fail(w, http.StatusNotFound, "NOT_FOUND", action)
		}
	}))
	t.Cleanup(server.Close)
	return server, api
}

func redisConfig(url, name, extra string) string {
	return fmt.Sprintf(`
%s

resource "vappcloud_redis" "cache" {
  account_id   = "acc_net"
  name         = %q
  profile      = "cache-small"
  node_pool_id = "3f0c2a52-1111-4222-8333-444455556666"
  %s
}
`, acceptanceProviderBlock(url), name, extra)
}

func (api *redisAPI) checkEmpty(_ *terraform.State) error {
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.caches) != 0 {
		return fmt.Errorf("%d caches remain", len(api.caches))
	}
	return nil
}

func TestAccRedis(t *testing.T) {
	server, api := newRedisServer(t)
	api.oldPlatform = true
	const name = "vappcloud_redis.cache"
	action := func(want plancheck.ResourceActionType) resource.ConfigPlanChecks {
		return resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(name, want)}}
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             api.checkEmpty,
		Steps: []resource.TestStep{
			{
				Config: redisConfig(server.URL, "sessions", ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(name, "status", "ready"),
					resource.TestCheckResourceAttr(name, "eviction_policy", "allkeys-lru"),
					resource.TestCheckResourceAttr(name, "host", "sessions.cache.internal"),
					resource.TestCheckResourceAttr(name, "port", "6379"),
					resource.TestCheckResourceAttr(name, "password", "generated-1"),
					resource.TestCheckResourceAttr(name, "ca_certificate", "test-ca"),
				),
			},
			{Config: redisConfig(server.URL, "sessions", ""), PlanOnly: true},
			{
				Config:           redisConfig(server.URL, "sessions", "password_version = 1"),
				ConfigPlanChecks: action(plancheck.ResourceActionUpdate),
				Check:            resource.TestCheckResourceAttr(name, "password", "generated-2"),
			},
			{
				// Removing the number keeps the password.
				Config: redisConfig(server.URL, "sessions", ""),
				Check:  resource.TestCheckResourceAttr(name, "password", "generated-2"),
			},
			{
				ResourceName: name, ImportState: true, ImportStateVerify: true,
				ImportStateIdFunc:       accountScopedImportID(name),
				ImportStateVerifyIgnore: []string{"password", "timeouts"},
			},
			{
				Config:           redisConfig(server.URL, "sessions-two", ""),
				ConfigPlanChecks: action(plancheck.ResourceActionDestroyBeforeCreate),
				Check:            resource.TestCheckResourceAttr(name, "password", "generated-3"),
			},
		},
	})
}

func TestAccRedisFailedCreateIsKept(t *testing.T) {
	server, api := newRedisServer(t)
	api.failCreate = true
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             api.checkEmpty,
		Steps: []resource.TestStep{{
			Config:      redisConfig(server.URL, "sessions", ""),
			ExpectError: regexp.MustCompile(`(?s)POOL_REFUSED.*node pool not found`),
		}},
	})
}

func TestAccRedisCopies(t *testing.T) {
	server, api := newRedisServer(t)
	const name = "vappcloud_redis.cache"
	action := func(want plancheck.ResourceActionType) resource.ConfigPlanChecks {
		return resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(name, want)}}
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             api.checkEmpty,
		Steps: []resource.TestStep{
			{Config: redisConfig(server.URL, "sessions", "member_count = 3"), ExpectError: regexp.MustCompile(`member_count`)},
			{
				Config: redisConfig(server.URL, "sessions", "member_count = 1"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(name, "member_count", "1"),
					resource.TestCheckResourceAttr(name, "host", "sessions.cache.internal"),
					resource.TestCheckResourceAttr(name, "members.#", "1"),
					resource.TestCheckResourceAttr(name, "sentinels.#", "0"),
					resource.TestCheckNoResourceAttr(name, "sentinel_port"),
				),
			},
			{Config: redisConfig(server.URL, "sessions", "member_count = 1"), PlanOnly: true},
			// Removing the number keeps the copies.
			{Config: redisConfig(server.URL, "sessions", ""), PlanOnly: true},
			{
				Config:           redisConfig(server.URL, "sessions", "member_count = 2"),
				ConfigPlanChecks: action(plancheck.ResourceActionUpdate),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(name, "member_count", "2"),
					resource.TestCheckResourceAttr(name, "host", "a.cache.internal"),
					resource.TestCheckResourceAttr(name, "members.#", "2"),
					resource.TestCheckResourceAttr(name, "sentinels.#", "3"),
					resource.TestCheckResourceAttr(name, "sentinel_port", "26379"),
					resource.TestCheckResourceAttr(name, "sentinel_group", "cache"),
					resource.TestCheckResourceAttr(name, "password", "generated-1"),
				),
			},
			{
				ResourceName: name, ImportState: true, ImportStateVerify: true,
				ImportStateIdFunc:       accountScopedImportID(name),
				ImportStateVerifyIgnore: []string{"password", "timeouts"},
			},
			{
				Config:           redisConfig(server.URL, "sessions", "member_count = 1"),
				ConfigPlanChecks: action(plancheck.ResourceActionDestroyBeforeCreate),
				Check:            resource.TestCheckResourceAttr(name, "member_count", "1"),
			},
			{
				// Both changes in one apply.
				Config: redisConfig(server.URL, "sessions", "member_count = 2\n  password_version = 1"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(name, "member_count", "2"),
					resource.TestCheckResourceAttr(name, "password", "generated-3"),
				),
			},
		},
	})
}

func TestAccRedisCopiesOnOldPlatform(t *testing.T) {
	server, api := newRedisServer(t)
	api.oldPlatform = true
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             api.checkEmpty,
		Steps: []resource.TestStep{
			{
				Config:      redisConfig(server.URL, "sessions", "member_count = 2"),
				ExpectError: regexp.MustCompile(`The platform ignored member_count`),
			},
			{
				Config: redisConfig(server.URL, "sessions", ""),
				Check:  resource.TestCheckResourceAttr("vappcloud_redis.cache", "member_count", "1"),
			},
			{Config: redisConfig(server.URL, "sessions", ""), PlanOnly: true},
		},
	})
}

// Credentials that lost access get 404 for everything: the cache must stay in the state.
func TestAccRedisHiddenAccountKeepsState(t *testing.T) {
	server, api := newRedisServer(t)
	hide := func(hidden bool) func() {
		return func() {
			api.mu.Lock()
			defer api.mu.Unlock()
			api.hidden = hidden
		}
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             api.checkEmpty,
		Steps: []resource.TestStep{
			{Config: redisConfig(server.URL, "sessions", "")},
			{PreConfig: hide(true), Config: redisConfig(server.URL, "sessions", ""), ExpectError: regexp.MustCompile(`Unable to read`)},
			{PreConfig: hide(false), Config: redisConfig(server.URL, "sessions", ""), PlanOnly: true},
		},
	})
}
