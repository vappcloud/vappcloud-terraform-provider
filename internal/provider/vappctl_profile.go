package provider

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// vappctlProfile is one `[profile.NAME]` section of ~/.vappcloud/config.toml,
// written by `vappctl login` / `vappctl sso configure`. It holds no secrets.
type vappctlProfile struct {
	SSOStartURL string
	APIURL      string
	AccountID   string
}

var (
	profileNamePattern    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	profileSectionPattern = regexp.MustCompile(`^\[profile\.(?:"([A-Za-z0-9_-]{1,64})"|([A-Za-z0-9_-]{1,64}))\]$`)
	profileKeyPattern     = regexp.MustCompile(`^([a-z_]+)\s*=\s*(.*)$`)
)

// vappctlConfigPath is $VAPPCLOUD_CONFIG_DIR/config.toml, else ~/.vappcloud/config.toml.
func vappctlConfigPath() (string, error) {
	if dir := strings.TrimSpace(os.Getenv("VAPPCLOUD_CONFIG_DIR")); dir != "" {
		return filepath.Join(dir, "config.toml"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot locate the vappctl configuration: %w", err)
	}
	return filepath.Join(home, ".vappcloud", "config.toml"), nil
}

// loadVappctlProfile reads one profile. found is false when the file or the
// profile does not exist. Only the machine-written shape is accepted
// (`[profile.NAME]` headers and `key = "string"` lines); anything else fails
// closed rather than guessing.
func loadVappctlProfile(name string) (profile vappctlProfile, found bool, err error) {
	if !profileNamePattern.MatchString(name) {
		return profile, false, fmt.Errorf("invalid profile name %q: use letters, digits, '-' and '_' (1-64)", name)
	}
	path, err := vappctlConfigPath()
	if err != nil {
		return profile, false, err
	}
	file, err := os.Open(path) // #nosec G304 -- the user's own vappctl configuration file.
	if errors.Is(err, os.ErrNotExist) {
		return profile, false, nil
	}
	if err != nil {
		return profile, false, fmt.Errorf("read %s: %w", path, err)
	}
	defer func() { _ = file.Close() }() // read-only: a close error cannot lose data
	current := ""
	scanner := bufio.NewScanner(file)
	for line := 1; scanner.Scan(); line++ {
		text := strings.TrimSpace(scanner.Text())
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		if strings.HasPrefix(text, "[") {
			match := profileSectionPattern.FindStringSubmatch(text)
			if match == nil {
				return vappctlProfile{}, false, fmt.Errorf("%s:%d: unsupported section %q", path, line, text)
			}
			current = match[1] + match[2]
			if current == name {
				found = true
			}
			continue
		}
		match := profileKeyPattern.FindStringSubmatch(text)
		if match == nil {
			return vappctlProfile{}, false, fmt.Errorf("%s:%d: unsupported line", path, line)
		}
		if current != name {
			continue
		}
		value := strings.TrimSpace(match[2])
		if !strings.HasPrefix(value, `"`) {
			continue // numbers such as duration_seconds are not needed here
		}
		unquoted, err := strconv.Unquote(value)
		if err != nil {
			return vappctlProfile{}, false, fmt.Errorf("%s:%d: invalid string for %s", path, line, match[1])
		}
		switch match[1] {
		case "sso_start_url":
			profile.SSOStartURL = unquoted
		case "api_url":
			profile.APIURL = unquoted
		case "account_id":
			profile.AccountID = unquoted
		}
	}
	if err := scanner.Err(); err != nil {
		return vappctlProfile{}, false, fmt.Errorf("read %s: %w", path, err)
	}
	if found && profile.APIURL == "" {
		profile.APIURL = profile.SSOStartURL
	}
	return profile, found, nil
}

// vappctlCredentialProcess is the credential_process command for a profile:
// $VAPPCLOUD_VAPPCTL, else `vappctl` from PATH.
func vappctlCredentialProcess(profileName string) (string, error) {
	binary := strings.TrimSpace(os.Getenv("VAPPCLOUD_VAPPCTL"))
	if binary == "" {
		found, err := exec.LookPath("vappctl")
		if err != nil {
			return "", errors.New("vappctl was not found on PATH; install it or set VAPPCLOUD_VAPPCTL to its path")
		}
		binary = found
	}
	if strings.ContainsAny(binary, "\"\\\n\r") {
		return "", fmt.Errorf("unsupported vappctl path %q", binary)
	}
	return fmt.Sprintf("%q sso credential-process --profile %s", binary, profileName), nil
}
