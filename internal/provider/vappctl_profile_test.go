package provider

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeVappctlConfig(t *testing.T, body string) {
	t.Helper()
	dir := t.TempDir()
	if body != "" {
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("VAPPCLOUD_CONFIG_DIR", dir)
}

// The shape vappctl writes (toml::to_string_pretty of its ConfigFile).
const vappctlConfig = `[profile.default]
sso_start_url = "https://api.vappcloud.ai"
api_url = "https://api.vappcloud.ai"
account_id = "acc_prod"

[profile.staging]
sso_start_url = "https://api.stage.4lock.net"
account_id = "acc_9ec476a05a312601"
duration_seconds = 3600
`

func TestLoadVappctlProfile(t *testing.T) {
	writeVappctlConfig(t, vappctlConfig)
	staging, found, err := loadVappctlProfile("staging")
	if err != nil || !found {
		t.Fatalf("staging: found=%v err=%v", found, err)
	}
	if staging.AccountID != "acc_9ec476a05a312601" || staging.APIURL != "https://api.stage.4lock.net" {
		t.Fatalf("staging = %+v (api_url should default to sso_start_url)", staging)
	}
	def, found, _ := loadVappctlProfile("default")
	if !found || def.APIURL != "https://api.vappcloud.ai" || def.AccountID != "acc_prod" {
		t.Fatalf("default = %+v found=%v", def, found)
	}
	if _, found, err := loadVappctlProfile("missing"); found || err != nil {
		t.Fatalf("missing profile: found=%v err=%v", found, err)
	}
	if _, _, err := loadVappctlProfile("../etc"); err == nil {
		t.Fatal("invalid profile names must be refused")
	}
}

func TestLoadVappctlProfileAbsentAndMalformed(t *testing.T) {
	writeVappctlConfig(t, "")
	if _, found, err := loadVappctlProfile("default"); found || err != nil {
		t.Fatalf("no config file: found=%v err=%v", found, err)
	}
	writeVappctlConfig(t, "[profile.default]\nsso_start_url = https://unquoted\n")
	if _, _, err := loadVappctlProfile("default"); err != nil {
		t.Fatalf("non-string values are skipped, not fatal: %v", err)
	}
	writeVappctlConfig(t, "[other]\nkey = \"v\"\n")
	if _, _, err := loadVappctlProfile("default"); err == nil || !strings.Contains(err.Error(), "unsupported section") {
		t.Fatalf("unknown sections fail closed: %v", err)
	}
}

func TestVappctlCredentialProcess(t *testing.T) {
	t.Setenv("VAPPCLOUD_VAPPCTL", "/opt/vapp cloud/vappctl")
	command, err := vappctlCredentialProcess("staging")
	if err != nil || command != `"/opt/vapp cloud/vappctl" sso credential-process --profile staging` {
		t.Fatalf("command = %q err=%v", command, err)
	}
	t.Setenv("VAPPCLOUD_VAPPCTL", "")
	t.Setenv("PATH", t.TempDir())
	if _, err := vappctlCredentialProcess("staging"); err == nil || !strings.Contains(err.Error(), "VAPPCLOUD_VAPPCTL") {
		t.Fatalf("missing vappctl must explain how to fix it: %v", err)
	}
}
