package provider

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

// fakeVappctl writes a stand-in `vappctl` that prints credential_process JSON
// and records its arguments, and points VAPPCLOUD_VAPPCTL at it.
func fakeVappctl(t *testing.T) (argsFile string) {
	t.Helper()
	dir := t.TempDir()
	argsFile = filepath.Join(dir, "args")
	script := "#!/bin/sh\necho \"$@\" > '" + argsFile + "'\n" +
		`echo '{"Version":1,"AccessKeyId":"VAPPASIAPROFILE","SecretAccessKey":"profile-secret","SessionToken":"` +
		acceptanceSessionToken() + `","Expiration":"2100-01-01T00:00:00Z"}'` + "\n"
	bin := filepath.Join(dir, "vappctl")
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VAPPCLOUD_VAPPCTL", bin)
	return argsFile
}

// `vappctl login` then an empty provider block: the provider signs with the
// default profile through vappctl and calls the profile's api_url.
func TestAccDefaultCredentialChainUsesVappctlProfile(t *testing.T) {
	if os.Getenv("TF_ACC") == "" {
		t.Skip("acceptance test")
	}
	clearCredentialEnvironment(t)
	var mu sync.Mutex
	var keys []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		keys = append(keys, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if !requireSigV4(w, r) {
			return
		}
		_, _ = w.Write([]byte(`{"items":[{"id":"marketplace_2","name":"lb http test","state":"published"}]}`))
	}))
	defer server.Close()
	writeVappctlConfig(t, "[profile.default]\nsso_start_url = \""+server.URL+"\"\naccount_id = \"acc_net\"\n")
	argsFile := fakeVappctl(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		Steps: []resource.TestStep{{
			Config: `
provider "vappcloud" {}

data "vappcloud_marketplace_applications" "all" {}
`,
			Check: resource.TestCheckResourceAttr("data.vappcloud_marketplace_applications.all", "items.0.id", "marketplace_2"),
		}},
	})
	args, _ := os.ReadFile(argsFile)
	if got := strings.TrimSpace(string(args)); got != "sso credential-process --profile default" {
		t.Fatalf("vappctl args = %q", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(keys) == 0 || !strings.Contains(keys[0], "Credential=VAPPASIAPROFILE/") {
		t.Fatalf("requests were not signed with the profile's credentials: %v", keys)
	}
}

func TestAccDefaultCredentialChainErrors(t *testing.T) {
	if os.Getenv("TF_ACC") == "" {
		t.Skip("acceptance test")
	}
	clearCredentialEnvironment(t)
	writeVappctlConfig(t, "")
	fakeVappctl(t)
	for name, tc := range map[string]struct{ config, err string }{
		"nothing configured":      {`provider "vappcloud" {}`, "Run `vappctl login`"},
		"explicit profile absent": {`provider "vappcloud" { profile = "prod" }`, "vappctl profile not found"},
		"profile and credentials": {`provider "vappcloud" {
  profile            = "prod"
  credential_process = "x"
}`, "Set profile, or another credential source"},
	} {
		t.Run(name, func(t *testing.T) {
			resource.Test(t, resource.TestCase{
				ProtoV6ProviderFactories: providerFactories(),
				Steps: []resource.TestStep{{
					Config:      tc.config + "\ndata \"vappcloud_marketplace_applications\" \"all\" {}\n",
					ExpectError: regexp.MustCompile(regexp.QuoteMeta(tc.err)),
				}},
			})
		})
	}
}
