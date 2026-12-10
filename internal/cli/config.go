package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/eirueimi/unified-cd/internal/headercmd"
	"gopkg.in/yaml.v3"
)

// Config holds the CLI configuration.
type Config struct {
	Server string `yaml:"server"`
	Token  string `yaml:"token"`
	// Headers are extra HTTP headers ("Key: Value") added to every request to
	// Server — e.g. an IAP identity token in "Proxy-Authorization" when the
	// controller sits behind an identity-aware proxy. Applied only to requests
	// whose host matches Server, so they never leak to the OIDC issuer during
	// `login`. `--header`/`-H` and $UNIFIED_HEADER add to this list.
	Headers []string `yaml:"headers,omitempty"`
	// HeaderCommands run a command per process and send its output as a header
	// to Server only (e.g. a Google IAP ID token). Validated when the file is
	// loaded.
	HeaderCommands []headercmd.Command `yaml:"headerCommands,omitempty"`
	// RefreshToken, TokenExpiry, LoginClient and LoginRelay are written by SSO
	// login so the CLI can refresh Token before it expires. TokenExpiry is the
	// id_token exp. LoginClient is "device" or "browser"; LoginRelay is true
	// when the device flow went through the controller relay.
	RefreshToken string    `yaml:"refreshToken,omitempty"`
	TokenExpiry  time.Time `yaml:"tokenExpiry,omitempty"`
	LoginClient  string    `yaml:"loginClient,omitempty"`
	LoginRelay   bool      `yaml:"loginRelay,omitempty"`
}

// LoadConfig reads configuration from a YAML file at the given path.
// Returns an empty config (no error) if the file does not exist.
func LoadConfig(path string) (Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Config{}, nil
		}
		return Config{}, err
	}
	var c Config
	if err := yaml.Unmarshal(b, &c); err != nil {
		return Config{}, err
	}
	if err := headercmd.Validate(c.HeaderCommands); err != nil {
		return Config{}, fmt.Errorf("config %s: %w", path, err)
	}
	return c, nil
}

// SaveConfig writes configuration to a YAML file at the given path, creating
// its parent directory if needed. The write is atomic (temporary file in the
// same directory, then rename) and the file mode is 0600.
func SaveConfig(path string, c Config) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := yaml.Marshal(c)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	fail := func(err error) error {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := renameReplace(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

const (
	renameRetryFor  = 2 * time.Second
	renameRetryStep = 50 * time.Millisecond
)

// isRenameBusy reports whether a rename error means the destination is
// temporarily held open by another process.
func isRenameBusy(err error) bool {
	return errors.Is(err, fs.ErrPermission) || isSharingViolation(err)
}

// renameReplace renames src over dst. On Windows the rename fails while
// another process, for example an antivirus scanner or a concurrent reader, has
// dst open: with access denied (fs.ErrPermission) or with a sharing or lock
// violation (ERROR_SHARING_VIOLATION, ERROR_LOCK_VIOLATION; see
// isRenameBusy). Those errors are retried every 50 ms for up to 2 s and the
// last error is returned. Elsewhere, and for any other error, it is a plain
// os.Rename.
func renameReplace(src, dst string) error {
	err := os.Rename(src, dst)
	if runtime.GOOS != "windows" {
		return err
	}
	deadline := time.Now().Add(renameRetryFor)
	for err != nil && isRenameBusy(err) && time.Now().Before(deadline) {
		time.Sleep(renameRetryStep)
		err = os.Rename(src, dst)
	}
	return err
}

// DefaultConfigPath returns the default configuration file path.
func DefaultConfigPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return home + "/.config/unified-cd/config.yaml"
}
