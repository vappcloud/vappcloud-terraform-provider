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
)

type object = map[string]any

// mailAPI mirrors /v1/mail and the rules that decide the order of things: an
// inbox needs its domain, an alias its inbox, and a domain with addresses stays.
type mailAPI struct {
	mu       sync.Mutex
	seq      int
	reads    int
	fail     string
	service  object
	settings object
	relayKey string
	items    map[string]map[string]object // kind -> ID -> item
	calls    []string
}

func newMailServer(t *testing.T) (*httptest.Server, *mailAPI) {
	t.Helper()
	mailPollInterval = 5 * time.Millisecond
	api := &mailAPI{items: map[string]map[string]object{}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.mu.Lock()
		defer api.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if !requireSigV4(w, r) || (r.Method != http.MethodGet && !requireIdempotency(w, r)) {
			return
		}
		status, answer := api.handle(r)
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(answer)
	}))
	t.Cleanup(server.Close)
	return server, api
}

func (api *mailAPI) handle(r *http.Request) (int, any) {
	refuse := func(status int, code, message string) (int, any) {
		return status, object{"code": code, "message": message}
	}
	switch r.URL.Path {
	case "/v1/accounts/acc_net":
		return 200, object{"id": "acc_net", "name": "net", "numericId": 7}
	case "/devices":
		return 200, object{"devices": []object{{"id": 11, "publicId": "dev_a"}, {"id": 12, "publicId": "dev_b"}}}
	}
	body := object{"account_id": r.URL.Query().Get("account_id")}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	if body["account_id"] != "acc_net" {
		return refuse(403, "PERMISSION_DENIED", "Account access denied")
	}
	route := strings.TrimPrefix(r.URL.Path, "/v1/mail")
	if r.Method != http.MethodGet {
		api.calls = append(api.calls, r.Method+" "+route)
	}
	if route == "" && r.Method == http.MethodPost {
		if api.service != nil {
			return refuse(409, "ALREADY_EXISTS", "This account already has a mail service")
		}
		api.seq++
		api.reads = 0
		api.service = object{"id": fmt.Sprintf("mail-%d", api.seq), "hostname": body["hostname"], "status": "creating", "profile": body["profile"],
			"storageBytes": body["storage_bytes"], "nodes": mailNodes(body["workers"]), "webmailUrl": "", "sendApiUrl": fmt.Sprintf("https://%s/api/v1/send", body["hostname"]),
			"hostnameRecords": []object{{"purpose": "mail_server", "type": "A", "name": body["hostname"], "value": "203.0.113.5", "priority": 0, "state": "missing"}}}
		api.settings = object{"spamLevel": "standard", "spamAction": "junk", "allowedSenders": []string{}, "blockedSenders": []string{}, "defaultQuotaBytes": "10737418240",
			"defaultDailyLimit": 1000, "maxMessageBytes": "26214400", "passwordMinLength": 10, "trashDays": 30, "logDays": 30, "keepDeletedDays": 30,
			"webmail": body["webmail"], "relay": nil, "revision": "1"}
		return 200, object{"resource": api.service}
	}
	if api.service == nil {
		if route == "" && r.Method == http.MethodGet {
			return 200, object{}
		}
		return refuse(404, "NOT_FOUND", "This account has no mail service")
	}
	switch {
	case route == "" && r.Method == http.MethodGet:
		if api.reads++; api.reads >= 3 {
			switch {
			case api.service["status"] == "deleting":
				api.service, api.items = nil, map[string]map[string]object{}
				return 200, object{}
			case api.fail != "":
				api.service["status"], api.service["operations"] = "failed", []object{{"state": "failed", "errorMessage": api.fail}}
			default:
				api.service["status"] = "ready"
			}
		}
		return 200, object{"service": api.service}
	case route == "":
		if r.URL.Query().Get("confirm_hostname") != api.service["hostname"] {
			return refuse(400, "INVALID_ARGUMENT", "confirm_hostname: enter the name")
		}
		api.reads, api.service["status"] = 0, "deleting"
		return 200, object{"resource": api.service}
	case route == "/resize":
		api.reads, api.service["status"], api.service["nodes"] = 0, "updating", mailNodes(body["workers"])
		return 200, object{"resource": api.service}
	case route == "/settings":
		if r.Method == http.MethodPut {
			next := body["settings"].(object)
			if next["revision"] != api.settings["revision"] {
				return refuse(409, "ABORTED", "Somebody changed this in the meantime")
			}
			if next["webmail"] != api.settings["webmail"] {
				api.reads, api.service["status"] = 0, "updating"
			}
			next["relay"] = api.settings["relay"]
			next["revision"] = api.settings["revision"].(string) + "1"
			api.settings = next
		}
		return 200, api.settings
	case route == "/relay":
		api.settings["relay"], api.relayKey = body["relay"], ""
		if relay, ok := body["relay"].(object); ok {
			password, _ := body["password"].(string)
			if relay["username"] != "" && password == "" {
				return refuse(400, "INVALID_ARGUMENT", "password: enter the password of the relay account")
			}
			api.relayKey = password
		}
		return 200, api.settings
	}
	return api.handleItem(r.Method, strings.Split(strings.TrimPrefix(route, "/"), "/"), body, refuse)
}

func mailNodes(workers any) []object {
	nodes := []object{}
	for _, worker := range workers.([]any) {
		item := worker.(object)
		nodes = append(nodes, object{"deviceId": item["device_id"], "vmmId": item["vmm_id"]})
	}
	return nodes
}

func (api *mailAPI) has(kind, field string, value any) object {
	for _, item := range api.items[kind] {
		if item[field] == value {
			return item
		}
	}
	return nil
}

var mailFields = map[string]string{"alias_of": "aliasOf", "dns_mode": "dnsMode", "plus_addressing": "plusAddressing", "unknown_recipients": "unknownRecipients",
	"catch_all_address": "catchAllAddress", "quota_bytes": "quotaBytes", "daily_limit": "dailyLimit", "can_send": "canSend", "delivers_to": "deliversTo",
	"can_send_as": "canSendAs", "internal_only": "internalOnly", "allowed_senders": "allowedSenders"}

func (api *mailAPI) handleItem(method string, parts []string, body object, refuse func(int, string, string) (int, any)) (int, any) {
	kind := parts[0]
	if len(parts) == 1 && method == http.MethodGet {
		list := []object{}
		for _, item := range api.items[kind] {
			list = append(list, item)
		}
		return 200, object{"items": list}
	}
	domainOf := func(address any) any { return strings.SplitN(address.(string), "@", 2)[1] }
	var item object
	if len(parts) == 1 {
		api.seq++
		item = object{"id": fmt.Sprintf("%s-%d", kind, api.seq), "status": "active"}
		switch kind {
		case "domains":
			for key, value := range (object{"status": "pending", "statusReason": "records are missing", "dnsMode": "manual", "unknownRecipients": "reject", "plusAddressing": true,
				"records": []object{{"purpose": "receiving", "type": "MX", "name": body["name"], "value": api.service["hostname"], "priority": 10, "state": "missing"}}}) {
				item[key] = value
			}
		case "inboxes":
			if api.has("domains", "name", domainOf(body["address"])) == nil {
				return refuse(400, "INVALID_ARGUMENT", "address: add the domain first")
			}
			item["quotaBytes"], item["dailyLimit"], item["canSend"] = "10737418240", 1000, true
		case "addresses":
			for _, to := range body["delivers_to"].([]any) {
				if domain := domainOf(to); api.has("domains", "name", domain) != nil && api.has("inboxes", "address", to) == nil {
					return refuse(400, "INVALID_ARGUMENT", fmt.Sprintf("delivers_to: %s does not exist", to))
				}
			}
		case "apps":
			item["username"] = "app-" + item["id"].(string)
		}
		if api.items[kind] == nil {
			api.items[kind] = map[string]object{}
		}
		api.items[kind][item["id"].(string)] = item
	} else if item = api.items[kind][parts[1]]; item == nil {
		return refuse(404, "NOT_FOUND", "This item no longer exists")
	}
	secret := ""
	switch {
	case method == http.MethodGet:
		return 200, item
	case method == http.MethodDelete:
		if kind == "domains" {
			for _, inbox := range api.items["inboxes"] {
				if domainOf(inbox["address"]) == item["name"] {
					return refuse(409, "FAILED_PRECONDITION", "Remove the address first")
				}
			}
		}
		if kind == "inboxes" && api.has("domains", "catchAllAddress", item["address"]) != nil {
			return refuse(409, "FAILED_PRECONDITION", "address: it receives the mail for unknown addresses")
		}
		delete(api.items[kind], parts[1])
		return 200, item
	case len(parts) > 2 && parts[2] == "password":
		item["password"] = body["password"]
		return 200, object{"inbox": item}
	case len(parts) > 2 || len(parts) == 1:
		api.seq++
		secret = fmt.Sprintf("secret-%d", api.seq)
	}
	for key, value := range body {
		if wrapped, ok := value.(object); ok && wrapped["items"] != nil {
			value = wrapped["items"]
		}
		if name := mailFields[key]; name != "" {
			key = name
		}
		if key == "forwarding" {
			if forwarding := value.(object); len(forwarding["to"].([]any)) == 0 {
				value = nil
			} else {
				value = object{"to": forwarding["to"], "keepCopy": forwarding["keep_copy"]}
			}
		}
		if key == "account_id" || key == "dnsMode" && value == "" {
			continue
		}
		item[key] = value
	}
	if item["unknownRecipients"] == "reject" {
		item["catchAllAddress"] = ""
	}
	switch {
	case kind == "apps" && secret != "":
		return 200, object{"app": item, "password": secret, "apiKey": "key-" + secret}
	case kind == "webhooks" && secret != "":
		return 200, object{"webhook": item, "secret": secret}
	case kind == "inboxes" && len(parts) == 1:
		return 200, object{"inbox": item}
	}
	return 200, item
}

func (api *mailAPI) set(change func()) func() {
	return func() {
		api.mu.Lock()
		defer api.mu.Unlock()
		change()
	}
}

func (api *mailAPI) check(problem func() string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		api.mu.Lock()
		defer api.mu.Unlock()
		if message := problem(); message != "" {
			return fmt.Errorf("%s", message)
		}
		return nil
	}
}

func mailConfig(url, service, rest string) string {
	return fmt.Sprintf(`
%s

resource "vappcloud_mail" "main" {
  account_id  = "acc_net"
  hostname    = "mail.example.com"
  profile     = "mail-small"
  storage_gib = 20
  %s
}
%s
`, acceptanceProviderBlock(url), service, rest)
}

const (
	oneMailServer  = "servers = [{ device_id = \"dev_a\", vmm_id = \"vmm-a\" }]\n"
	twoMailServers = "servers = [{ device_id = \"dev_a\", vmm_id = \"vmm-a\" }, { device_id = \"dev_b\", vmm_id = \"vmm-b\" }]\n"
	openMail       = "deletion_protection = false\n"
)

func TestAccMail(t *testing.T) {
	server, api := newMailServer(t)
	const name = "vappcloud_mail.main"
	action := func(want plancheck.ResourceActionType) resource.ConfigPlanChecks {
		return resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(name, want)}}
	}
	relay := func(version int, password string) string {
		return fmt.Sprintf(`relay = { host = "smtp.example.net", port = 587, security = "starttls", username = "me", password_wo = %q, password_wo_version = %d }`+"\n", password, version)
	}
	key := func(want string) resource.TestCheckFunc {
		return api.check(func() string {
			if api.relayKey != want {
				return fmt.Sprintf("relay password %q, want %q", api.relayKey, want)
			}
			return ""
		})
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy: api.check(func() string {
			if api.service != nil {
				return "the mail service remains"
			}
			return ""
		}),
		Steps: []resource.TestStep{
			{Config: mailConfig(server.URL, "servers = []", ""), ExpectError: regexp.MustCompile(`at least 1`)},
			{Config: strings.Replace(mailConfig(server.URL, oneMailServer, ""), "mail.example.com", "example.com", 1), ExpectError: regexp.MustCompile(`name inside your`)},
			{
				Config: mailConfig(server.URL, oneMailServer+"log_days = 7", ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(name, "status", "ready"),
					resource.TestCheckResourceAttr(name, "log_days", "7"),
					resource.TestCheckResourceAttr(name, "default_quota_mib", "10240"),
					resource.TestCheckResourceAttr(name, "send_api_url", "https://mail.example.com/api/v1/send"),
					resource.TestCheckResourceAttr(name, "hostname_records.0.value", "203.0.113.5"),
				),
			},
			{Config: mailConfig(server.URL, oneMailServer+"log_days = 7", ""), PlanOnly: true},
			{ResourceName: name, ImportState: true, ImportStateVerify: true, ImportStateIdFunc: accountScopedImportID(name), ImportStateVerifyIgnore: []string{"timeouts"}},
			{
				Config:           mailConfig(server.URL, twoMailServers+relay(1, "first"), ""),
				ConfigPlanChecks: action(plancheck.ResourceActionUpdate),
				Check: resource.ComposeAggregateTestCheckFunc(resource.TestCheckResourceAttr(name, "servers.#", "2"),
					resource.TestCheckResourceAttr(name, "log_days", "30"), resource.TestCheckNoResourceAttr(name, "relay.password_wo"), key("first")),
			},
			// A new password goes out only with a new number.
			{Config: mailConfig(server.URL, twoMailServers+relay(1, "second"), ""), PlanOnly: true},
			{Config: mailConfig(server.URL, twoMailServers+relay(2, "second"), ""), Check: key("second")},
			{Config: mailConfig(server.URL, twoMailServers+"webmail = false", ""), Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckNoResourceAttr(name, "relay.host"), resource.TestCheckResourceAttr(name, "webmail", "false"), key(""))},
			{Config: strings.Replace(mailConfig(server.URL, twoMailServers, ""), "mail-small", "mail-large", 1), ExpectError: regexp.MustCompile(`Deletion protection is on`)},
			// A server that was removed in the Console comes back.
			{
				PreConfig: api.set(func() { api.service["nodes"] = api.service["nodes"].([]object)[:1] }),
				Config:    mailConfig(server.URL, openMail+twoMailServers, ""),
				Check: api.check(func() string {
					if len(api.service["nodes"].([]object)) != 2 {
						return "the second server is missing"
					}
					return ""
				}),
			},
			{
				Config:           mailConfig(server.URL, openMail+strings.Replace(oneMailServer, "vmm-a", "vmm-c", 1), ""),
				ConfigPlanChecks: action(plancheck.ResourceActionDestroyBeforeCreate),
			},
			{PreConfig: api.set(func() { api.service = nil }), Config: mailConfig(server.URL, openMail+oneMailServer, ""), Check: resource.TestCheckResourceAttr(name, "status", "ready")},
		},
	})
}

func TestAccMailCreateProblems(t *testing.T) {
	server, api := newMailServer(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		Steps: []resource.TestStep{
			{
				PreConfig:   api.set(func() { api.service = object{"id": "mail-console", "hostname": "mail.other.com", "status": "ready"} }),
				Config:      mailConfig(server.URL, oneMailServer, ""),
				ExpectError: regexp.MustCompile(`(?s)already has a mail service.*acc_net/mail-console`),
			},
			{
				PreConfig:   api.set(func() { api.service, api.fail = nil, "The database could not start: no room" }),
				Config:      mailConfig(server.URL, oneMailServer, ""),
				ExpectError: regexp.MustCompile(`could not start: no room`),
			},
			// The failed service is in the state and is replaced.
			{
				PreConfig: api.set(func() { api.fail = "" }),
				Config:    mailConfig(server.URL, openMail+oneMailServer, ""),
				Check:     resource.TestCheckResourceAttr("vappcloud_mail.main", "status", "ready"),
			},
		},
	})
}

func TestAccMailItems(t *testing.T) {
	server, api := newMailServer(t)
	config := func(inbox, app, webhook string) string {
		return mailConfig(server.URL, openMail+oneMailServer, fmt.Sprintf(`
resource "vappcloud_mail_domain" "main" {
  account_id = vappcloud_mail.main.account_id
  name       = "example.com"
}
resource "vappcloud_mail_domain" "other" {
  account_id = vappcloud_mail.main.account_id
  name       = "example.org"
  use        = "alias"
  alias_of   = vappcloud_mail_domain.main.name
  dns_mode   = "manual"
}
resource "vappcloud_mail_inbox" "anna" {
  account_id  = vappcloud_mail.main.account_id
  address     = "anna@${vappcloud_mail_domain.main.name}"
  %s
}
resource "vappcloud_mail_address" "sales" {
  account_id  = vappcloud_mail.main.account_id
  address     = "sales@${vappcloud_mail_domain.main.name}"
  kind        = "group"
  delivers_to = [vappcloud_mail_inbox.anna.address, "partner@elsewhere.net"]
}
resource "vappcloud_mail_catch_all" "main" {
  account_id = vappcloud_mail.main.account_id
  domain_id  = vappcloud_mail_domain.main.id
  address    = vappcloud_mail_inbox.anna.address
}
resource "vappcloud_mail_app" "shop" {
  account_id      = vappcloud_mail.main.account_id
  name            = "Shop"
  allowed_senders = ["*@${vappcloud_mail_domain.main.name}"]
  %s
}
resource "vappcloud_mail_webhook" "shop" {
  account_id = vappcloud_mail.main.account_id
  url        = "https://app.example.com/mail"
  %s
}
`, inbox, app, webhook))
	}
	const (
		inbox = "vappcloud_mail_inbox.anna"
		app   = "vappcloud_mail_app.shop"
		hook  = "vappcloud_mail_webhook.shop"
		first = `password_wo = "first-password"`
		event = `events = ["message.failed"]`
	)
	stored := func(field string, want any) resource.TestCheckFunc {
		return api.check(func() string {
			if got := api.has("inboxes", "address", "anna@example.com")[field]; fmt.Sprint(got) != fmt.Sprint(want) {
				return fmt.Sprintf("%s is %v, want %v", field, got, want)
			}
			return ""
		})
	}
	imported := func(name string, ignore ...string) resource.TestStep {
		return resource.TestStep{ResourceName: name, ImportState: true, ImportStateVerify: true, ImportStateIdFunc: accountScopedImportID(name), ImportStateVerifyIgnore: ignore}
	}
	var password string
	remember := func(state *terraform.State) error {
		password = state.RootModule().Resources[app].Primary.Attributes["password"]
		return nil
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy: api.check(func() string {
			if api.service != nil {
				return "the mail service remains"
			}
			return ""
		}),
		Steps: []resource.TestStep{
			{Config: config(`password_wo = "short"`, "", event), ExpectError: regexp.MustCompile(`between 8 and 200`)},
			{
				Config: config(first, "", event),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("vappcloud_mail_domain.main", "records.0.type", "MX"),
					resource.TestCheckResourceAttr("vappcloud_mail_domain.main", "status", "pending"),
					resource.TestCheckResourceAttr(inbox, "quota_mib", "10240"),
					resource.TestCheckNoResourceAttr(inbox, "password_wo"),
					resource.TestCheckResourceAttr("vappcloud_mail_catch_all.main", "address", "anna@example.com"),
					resource.TestCheckResourceAttrSet(app, "api_key"),
					resource.TestCheckResourceAttrSet(hook, "secret"),
					stored("password", "first-password"), remember,
				),
			},
			{Config: config(first, "", event), PlanOnly: true},
			imported("vappcloud_mail_domain.main"), imported("vappcloud_mail_domain.other"), imported(inbox, "password_wo", "password_wo_version"),
			imported("vappcloud_mail_address.sales"), imported("vappcloud_mail_catch_all.main"),
			imported(app, "password", "api_key", "secret_version"), imported(hook, "secret", "secret_version"),
			{
				Config: config(`password_wo = "second-password"
  password_wo_version = 1
  name        = "Anna"
  aliases     = ["a.nna@example.com"]
  quota_mib   = 0
  suspended   = true
  forwarding  = { to = ["anna@elsewhere.net"], keep_copy = false }`, "paused = true", event+"\n  paused = true"),
				Check: resource.ComposeAggregateTestCheckFunc(
					stored("password", "second-password"), stored("status", "suspended"), stored("quotaBytes", "0"), stored("aliases", "[a.nna@example.com]"),
					resource.TestCheckResourceAttr(inbox, "forwarding.keep_copy", "false"),
					resource.TestCheckResourceAttr(app, "paused", "true"),
					func(state *terraform.State) error {
						if got := state.RootModule().Resources[app].Primary.Attributes["password"]; got != password {
							return fmt.Errorf("a pause changed the password from %q to %q", password, got)
						}
						return nil
					},
				),
			},
			// What is taken out of the configuration ends; the space stays, because it is not named any more.
			{
				Config: config(first+"\n  password_wo_version = 1", "secret_version = 1", event+"\n  secret_version = 1"),
				Check: resource.ComposeAggregateTestCheckFunc(
					stored("forwarding", nil), stored("status", "active"), stored("aliases", "[]"), stored("quotaBytes", "0"), stored("password", "second-password"),
					func(state *terraform.State) error {
						if got := state.RootModule().Resources[app].Primary.Attributes["password"]; got == password || got == "" {
							return fmt.Errorf("secret_version gave no new password")
						}
						return nil
					},
				),
			},
			// Items that were deleted elsewhere are made again.
			{
				PreConfig: api.set(func() { delete(api.items, "apps"); delete(api.items, "webhooks"); delete(api.items, "addresses") }),
				Config:    config(first+"\n  password_wo_version = 1", "", event),
				Check:     resource.TestCheckResourceAttrSet(app, "password"),
			},
			{Config: mailConfig(server.URL, openMail+oneMailServer, ""), Check: api.check(func() string {
				if len(api.items["domains"])+len(api.items["inboxes"]) > 0 {
					return "items remain"
				}
				return ""
			})},
		},
	})
}
