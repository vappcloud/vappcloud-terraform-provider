package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

// GET /zones takes the numeric account id and returns int64 ids as strings.
func TestAccZonesDataSource(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !requireSigV4(w, r) {
			return
		}
		switch {
		case r.URL.Path == "/v1/accounts/acc_net":
			_ = json.NewEncoder(w).Encode(client.Account{ID: "acc_net", Name: "net", NumericID: 7})
		case r.URL.Path == "/zones" && r.URL.Query().Get("account_id") == "7":
			_, _ = w.Write([]byte(`{"zones":[
				{"id":"18","name":"default","kind":"onprem","region":"default"},
				{"id":"22","name":"digitalocean-ams3","kind":"cloud","region":"ams3"},
				{"id":"20","name":"digitalocean-fra1","kind":"cloud","region":"fra1"}]}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":"INVALID_ARGUMENT","message":"account_id must be numeric"}`))
		}
	}))
	defer server.Close()
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		Steps: []resource.TestStep{{
			Config: fmt.Sprintf(`
%s

data "vappcloud_zones" "ams3" {
  account_id = "acc_net"
  kind       = "cloud"
  region     = "ams3"
}

data "vappcloud_zones" "all" { account_id = "acc_net" }
`, acceptanceProviderBlock(server.URL)),
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr("data.vappcloud_zones.ams3", "ids.#", "1"),
				resource.TestCheckResourceAttr("data.vappcloud_zones.ams3", "ids.0", "22"),
				resource.TestCheckResourceAttr("data.vappcloud_zones.ams3", "zones.0.name", "digitalocean-ams3"),
				resource.TestCheckResourceAttr("data.vappcloud_zones.all", "zones.#", "3"),
			),
		}},
	})
}
